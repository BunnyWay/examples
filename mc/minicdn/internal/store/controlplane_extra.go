package store

// Queries used only by the control plane that the core store did not need.

import (
	"context"
	"fmt"
	"time"
)

// GetOrCreateMeta returns the value stored under key. If there is none, it
// stores value first. When several instances race, all of them end up with
// the value of whichever insert won, which makes it safe for generating
// shared secrets on first start.
func (s *Store) GetOrCreateMeta(ctx context.Context, key, value string) (string, error) {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT (key) DO NOTHING`, key, value)
	if err != nil {
		return "", fmt.Errorf("create meta %q: %w", key, err)
	}
	return s.GetMeta(ctx, key)
}

// ClaimCertificate marks hostname as pending until until, unless another
// attempt already holds it (status pending with a retry time in the future)
// or it already has a certificate valid beyond validBeyond. It reports
// whether the claim succeeded, so control plane instances never order the
// same certificate twice: the second check matters when another instance
// finished an order after this one decided the hostname was due. The
// previous error is cleared: from now on the attempt in progress is what
// matters.
func (s *Store) ClaimCertificate(ctx context.Context, hostname string, until, validBeyond time.Time) (bool, error) {
	now := time.Now().Unix()
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO certificates (hostname, status, next_attempt_at, updated_at)
		VALUES (?, 'pending', ?, ?)
		ON CONFLICT (hostname) DO UPDATE SET
			status = 'pending', last_error = '', next_attempt_at = excluded.next_attempt_at,
			updated_at = excluded.updated_at
		WHERE NOT (certificates.status = 'pending' AND certificates.next_attempt_at > ?)
			AND NOT (certificates.status = 'issued' AND certificates.not_after > ?)`,
		hostname, toUnix(until), now, now, toUnix(validBeyond))
	if err != nil {
		return false, fmt.Errorf("claim certificate %s: %w", hostname, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("claim certificate %s: %w", hostname, err)
	}
	return n > 0, nil
}

// DeferCertificate records why issuance could not even be attempted, without
// counting it as a failed attempt: nothing was sent to the CA, so there is no
// reason to back off. It leaves alone a row that another instance is working
// on (a live claim, which has no error) or has meanwhile issued.
func (s *Store) DeferCertificate(ctx context.Context, hostname, reason string, retryAt time.Time) error {
	now := time.Now().Unix()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO certificates (hostname, status, last_error, next_attempt_at, updated_at)
		VALUES (?, 'pending', ?, ?, ?)
		ON CONFLICT (hostname) DO UPDATE SET
			status = 'pending', last_error = excluded.last_error,
			next_attempt_at = excluded.next_attempt_at, updated_at = excluded.updated_at
		WHERE certificates.status <> 'issued'
			AND NOT (certificates.status = 'pending' AND certificates.last_error = ''
				AND certificates.next_attempt_at > ?)`,
		hostname, reason, toUnix(retryAt), now, now)
	if err != nil {
		return fmt.Errorf("defer certificate %s: %w", hostname, err)
	}
	return nil
}

// ResetCertificateBackoff makes a failed or pending hostname due immediately
// and forgets earlier failures. Issued certificates are left alone.
func (s *Store) ResetCertificateBackoff(ctx context.Context, hostname string) error {
	res, err := s.db.ExecContext(ctx, `
		UPDATE certificates SET attempts = 0, next_attempt_at = 0, updated_at = ?
		WHERE hostname = ? AND status IN ('pending', 'failed')`,
		time.Now().Unix(), hostname)
	if err != nil {
		return fmt.Errorf("reset certificate %s: %w", hostname, err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrNotFound
	}
	return nil
}
