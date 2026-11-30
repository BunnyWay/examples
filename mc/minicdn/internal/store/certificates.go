package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// CertStatus is the state of the latest issuance attempt for a hostname.
type CertStatus string

const (
	CertPending CertStatus = "pending"
	CertIssued  CertStatus = "issued"
	CertFailed  CertStatus = "failed"
)

// Certificate is the TLS certificate of one hostname. A renewal that is
// pending or failed keeps the previous CertPEM/KeyPEM in place.
type Certificate struct {
	Hostname      string     `json:"hostname"`
	CertPEM       string     `json:"-"`
	KeyPEM        string     `json:"-"`
	NotAfter      time.Time  `json:"not_after"`
	IssuedAt      time.Time  `json:"issued_at"`
	Status        CertStatus `json:"status"`
	LastError     string     `json:"last_error"`
	Attempts      int        `json:"attempts"`
	NextAttemptAt time.Time  `json:"next_attempt_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
}

const certificateColumns = `hostname, cert_pem, key_pem, not_after, issued_at, status,
	last_error, attempts, next_attempt_at, updated_at`

// ListCertificates returns all certificates ordered by hostname.
func (s *Store) ListCertificates(ctx context.Context) ([]Certificate, error) {
	certs, err := listCertificates(ctx, s.db, `ORDER BY hostname`)
	if err != nil {
		return nil, fmt.Errorf("list certificates: %w", err)
	}
	return certs, nil
}

// GetCertificate returns the certificate of hostname, or ErrNotFound.
func (s *Store) GetCertificate(ctx context.Context, hostname string) (Certificate, error) {
	c, err := scanCertificate(s.db.QueryRowContext(ctx,
		`SELECT `+certificateColumns+` FROM certificates WHERE hostname = ?`, hostname))
	if errors.Is(err, sql.ErrNoRows) {
		return Certificate{}, ErrNotFound
	}
	if err != nil {
		return Certificate{}, fmt.Errorf("get certificate %s: %w", hostname, err)
	}
	return c, nil
}

// SaveIssuedCertificate stores a freshly issued certificate and clears any
// previous error.
func (s *Store) SaveIssuedCertificate(ctx context.Context, hostname, certPEM, keyPEM string, notAfter time.Time) error {
	now := time.Now().Unix()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO certificates (hostname, cert_pem, key_pem, not_after, issued_at, status, updated_at)
		VALUES (?, ?, ?, ?, ?, 'issued', ?)
		ON CONFLICT (hostname) DO UPDATE SET
			cert_pem = excluded.cert_pem, key_pem = excluded.key_pem,
			not_after = excluded.not_after, issued_at = excluded.issued_at,
			status = 'issued', last_error = '', attempts = 0, next_attempt_at = 0,
			updated_at = excluded.updated_at`,
		hostname, certPEM, keyPEM, toUnix(notAfter), now, now)
	if err != nil {
		return fmt.Errorf("save certificate %s: %w", hostname, err)
	}
	return nil
}

// MarkCertificatePending records that issuance has started. If the process
// dies mid-issuance, the hostname becomes due again at retryAt.
func (s *Store) MarkCertificatePending(ctx context.Context, hostname string, retryAt time.Time) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO certificates (hostname, status, next_attempt_at, updated_at)
		VALUES (?, 'pending', ?, ?)
		ON CONFLICT (hostname) DO UPDATE SET
			status = 'pending', next_attempt_at = excluded.next_attempt_at,
			updated_at = excluded.updated_at`,
		hostname, toUnix(retryAt), time.Now().Unix())
	if err != nil {
		return fmt.Errorf("mark certificate %s pending: %w", hostname, err)
	}
	return nil
}

// MarkCertificateFailed records a failed attempt; the hostname becomes due
// again at retryAt.
func (s *Store) MarkCertificateFailed(ctx context.Context, hostname, errMsg string, retryAt time.Time) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO certificates (hostname, status, last_error, attempts, next_attempt_at, updated_at)
		VALUES (?, 'failed', ?, 1, ?, ?)
		ON CONFLICT (hostname) DO UPDATE SET
			status = 'failed', last_error = excluded.last_error,
			attempts = attempts + 1, next_attempt_at = excluded.next_attempt_at,
			updated_at = excluded.updated_at`,
		hostname, errMsg, toUnix(retryAt), time.Now().Unix())
	if err != nil {
		return fmt.Errorf("mark certificate %s failed: %w", hostname, err)
	}
	return nil
}

// HostnamesNeedingCertificate returns the hostnames of enabled auto-TLS
// zones, plus the admin hostname if one is set (see SetAdminHostname),
// that have no certificate yet, whose retry time has come after a failed or
// abandoned attempt, or whose certificate expires within renewBefore.
func (s *Store) HostnamesNeedingCertificate(ctx context.Context, renewBefore time.Duration) ([]string, error) {
	now := time.Now()
	rows, err := s.db.QueryContext(ctx, `
		WITH wanted (hostname) AS (
			SELECT h.hostname
			FROM hostnames h
			JOIN zones z ON z.id = h.zone_id
			WHERE z.enabled = 1 AND z.auto_tls = 1
			UNION
			SELECT ? WHERE ? <> ''
		)
		SELECT w.hostname
		FROM wanted w
		LEFT JOIN certificates c ON c.hostname = w.hostname
		WHERE c.hostname IS NULL
			OR (c.status IN ('pending', 'failed') AND c.next_attempt_at <= ?)
			OR (c.status = 'issued' AND c.not_after <= ?)
		ORDER BY w.hostname`,
		s.adminHostname, s.adminHostname, now.Unix(), now.Add(renewBefore).Unix())
	if err != nil {
		return nil, fmt.Errorf("list hostnames needing certificates: %w", err)
	}
	defer rows.Close()

	var hostnames []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, err
		}
		hostnames = append(hostnames, h)
	}
	return hostnames, rows.Err()
}

// DeleteCertificate removes the certificate of hostname, if any.
func (s *Store) DeleteCertificate(ctx context.Context, hostname string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM certificates WHERE hostname = ?`, hostname); err != nil {
		return fmt.Errorf("delete certificate %s: %w", hostname, err)
	}
	return nil
}

func listCertificates(ctx context.Context, q querier, where string) ([]Certificate, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+certificateColumns+` FROM certificates `+where)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var certs []Certificate
	for rows.Next() {
		c, err := scanCertificate(rows)
		if err != nil {
			return nil, err
		}
		certs = append(certs, c)
	}
	return certs, rows.Err()
}

func scanCertificate(row interface{ Scan(...any) error }) (Certificate, error) {
	var (
		c                                       Certificate
		notAfter, issuedAt, nextAttempt, update int64
	)
	err := row.Scan(&c.Hostname, &c.CertPEM, &c.KeyPEM, &notAfter, &issuedAt, &c.Status,
		&c.LastError, &c.Attempts, &nextAttempt, &update)
	if err != nil {
		return Certificate{}, err
	}
	c.NotAfter = fromUnix(notAfter)
	c.IssuedAt = fromUnix(issuedAt)
	c.NextAttemptAt = fromUnix(nextAttempt)
	c.UpdatedAt = fromUnix(update)
	return c, nil
}

// Challenge is a pending ACME HTTP-01 challenge. Edges answer
// /.well-known/acme-challenge/<Token> with KeyAuth.
type Challenge struct {
	Token     string    `json:"token"`
	KeyAuth   string    `json:"key_auth"`
	Hostname  string    `json:"hostname"`
	CreatedAt time.Time `json:"created_at"`
}

// PutChallenge stores (or replaces) a challenge.
func (s *Store) PutChallenge(ctx context.Context, token, keyAuth, hostname string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO acme_challenges (token, key_auth, hostname, created_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (token) DO UPDATE SET
			key_auth = excluded.key_auth, hostname = excluded.hostname,
			created_at = excluded.created_at`,
		token, keyAuth, hostname, time.Now().Unix())
	if err != nil {
		return fmt.Errorf("put challenge: %w", err)
	}
	return nil
}

// GetChallenge returns the challenge for token, or ErrNotFound.
func (s *Store) GetChallenge(ctx context.Context, token string) (Challenge, error) {
	var (
		c         Challenge
		createdAt int64
	)
	err := s.db.QueryRowContext(ctx, `
		SELECT token, key_auth, hostname, created_at FROM acme_challenges WHERE token = ?`,
		token).Scan(&c.Token, &c.KeyAuth, &c.Hostname, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Challenge{}, ErrNotFound
	}
	if err != nil {
		return Challenge{}, fmt.Errorf("get challenge: %w", err)
	}
	c.CreatedAt = fromUnix(createdAt)
	return c, nil
}

// DeleteChallenge removes the challenge for token, if any.
func (s *Store) DeleteChallenge(ctx context.Context, token string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM acme_challenges WHERE token = ?`, token); err != nil {
		return fmt.Errorf("delete challenge: %w", err)
	}
	return nil
}

// PruneChallenges deletes challenges created before cutoff and returns how
// many were removed.
func (s *Store) PruneChallenges(ctx context.Context, cutoff time.Time) (int64, error) {
	return s.prune(ctx, `DELETE FROM acme_challenges WHERE created_at < ?`, cutoff)
}

// prune runs a "DELETE ... WHERE <time> < ?" statement and returns the number
// of deleted rows.
func (s *Store) prune(ctx context.Context, query string, cutoff time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, query, cutoff.Unix())
	if err != nil {
		return 0, fmt.Errorf("prune: %w", err)
	}
	return res.RowsAffected()
}
