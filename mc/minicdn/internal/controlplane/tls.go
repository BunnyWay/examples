package controlplane

// The admin port is exposed as raw TCP on the anycast IP, so the control
// plane terminates TLS itself. Which certificate it serves, best first:
//
//  1. the Let's Encrypt certificate of ADMIN_HOSTNAME, issued by the
//     certificate worker like any zone hostname's;
//  2. a self-signed certificate kept in the database and shared by every
//     instance, so that all of them (which answer on the same anycast IP,
//     and are all replaced on every deploy) present the same certificate
//     and a browser exception made once keeps working;
//  3. until the database is reachable, a self-signed certificate made in
//     memory at startup, so even the 503 page is served over TLS.

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"strings"
	"sync/atomic"
	"time"

	"minicdn/internal/store"
)

const (
	// selfSignedKey is the meta key of the shared self-signed certificate:
	// its PEM certificate followed by its PEM private key. The meta table
	// has no config-version trigger, so replacing it does not make every
	// edge re-render nginx.
	selfSignedKey = "admin_tls_self_signed"

	selfSignedLifetime = 365 * 24 * time.Hour
	// A self-signed certificate is replaced when it expires within this,
	// like issued certificates are renewed.
	selfSignedRenewBefore = 30 * 24 * time.Hour

	certRefreshInterval = time.Minute

	selfSignedName = "minicdn admin" // the subject's common name
)

// Kinds of certificate, as logged.
const (
	certIssued    = "issued"
	certShared    = "shared self-signed"
	certEphemeral = "ephemeral self-signed"
)

// certSource hands the current certificate to the TLS stack and replaces
// it when a better or newer one becomes available.
type certSource struct {
	log     *slog.Logger
	current atomic.Pointer[tls.Certificate]
	names   []string // what a self-signed certificate must cover
}

// newCertSource starts with an in-memory self-signed certificate.
func newCertSource(cfg Config, log *slog.Logger) (*certSource, error) {
	c := &certSource{log: log, names: selfSignedNames(cfg)}
	certPEM, keyPEM, err := newSelfSigned(c.names, time.Now())
	if err != nil {
		return nil, err
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, err
	}
	c.set(certEphemeral, &cert)
	return c, nil
}

// GetCertificate is the tls.Config hook. Every handshake gets the current
// certificate, whatever name the client asked for: a client that connects
// by IP sends no name at all.
func (c *certSource) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return c.current.Load(), nil
}

// set switches to cert and logs the change. Only the refresh loop (and
// newCertSource before it) calls set, so the compare-and-log needs no lock.
func (c *certSource) set(kind string, cert *tls.Certificate) {
	if old := c.current.Load(); old != nil && string(old.Certificate[0]) == string(cert.Certificate[0]) {
		return
	}
	c.current.Store(cert)
	sum := sha256.Sum256(cert.Certificate[0])
	c.log.Info("admin TLS certificate in use", "kind", kind,
		"sha256", hex.EncodeToString(sum[:]), "names", leafNames(cert.Leaf), "not_after", cert.Leaf.NotAfter)
}

// run refreshes the certificate from the database now and then every
// certRefreshInterval, which picks up issuance and renewal without a
// restart. On error the current certificate stays in use.
func (c *certSource) run(ctx context.Context, st *store.Store, adminHostname string) {
	ticker := time.NewTicker(certRefreshInterval)
	defer ticker.Stop()
	for {
		kind, cert, err := loadAdminCertificate(ctx, st, adminHostname, c.names, time.Now(), c.log)
		switch {
		case err == nil:
			c.set(kind, cert)
		case ctx.Err() == nil:
			c.log.Warn("could not refresh the admin TLS certificate, keeping the current one", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// loadAdminCertificate returns the best certificate the database offers:
// the issued certificate of adminHostname if there is a usable one, else
// the shared self-signed certificate, created or replaced as needed.
func loadAdminCertificate(ctx context.Context, st *store.Store, adminHostname string, names []string, now time.Time, log *slog.Logger) (string, *tls.Certificate, error) {
	if adminHostname != "" {
		c, err := st.GetCertificate(ctx, adminHostname)
		switch {
		case errors.Is(err, store.ErrNotFound):
		case err != nil:
			return "", nil, err
		case c.CertPEM != "":
			cert, err := tls.X509KeyPair([]byte(c.CertPEM), []byte(c.KeyPEM))
			switch {
			case err != nil:
				log.Warn("stored certificate of the admin hostname is unusable", "hostname", adminHostname, "err", err)
			case now.After(cert.Leaf.NotAfter):
				// Renewal has been failing for a month. A self-signed
				// certificate warns no more than an expired one does.
			default:
				return certIssued, &cert, nil
			}
		}
	}

	stored, err := st.EnsureMeta(ctx, selfSignedKey,
		func(v string) bool { return selfSignedUsable(v, names, now) },
		func() (string, error) {
			certPEM, keyPEM, err := newSelfSigned(names, now)
			return string(certPEM) + string(keyPEM), err
		})
	if err != nil {
		return "", nil, err
	}
	// The value holds both PEM blocks; each parser skips the other's.
	cert, err := tls.X509KeyPair([]byte(stored), []byte(stored))
	if err != nil {
		return "", nil, fmt.Errorf("shared self-signed certificate: %w", err)
	}
	return certShared, &cert, nil
}

// selfSignedUsable reports whether the stored self-signed certificate
// parses, covers every name in names and is not about to expire.
func selfSignedUsable(stored string, names []string, now time.Time) bool {
	cert, err := tls.X509KeyPair([]byte(stored), []byte(stored))
	if err != nil || now.Add(selfSignedRenewBefore).After(cert.Leaf.NotAfter) {
		return false
	}
	for _, n := range names {
		if cert.Leaf.VerifyHostname(n) != nil {
			return false
		}
	}
	return true
}

// selfSignedNames lists what a self-signed certificate covers: the admin
// hostname and the anycast IP when set, and the loopback names for local
// use. Every instance computes the same list from the same environment,
// which is what lets them agree on one shared certificate.
func selfSignedNames(cfg Config) []string {
	var names []string
	if cfg.AdminHostname != "" {
		names = append(names, cfg.AdminHostname)
	}
	if ip := net.ParseIP(cfg.AnycastIP); ip != nil {
		names = append(names, ip.String())
	}
	return append(names, "localhost", "127.0.0.1", "::1")
}

// newSelfSigned returns a PEM certificate and ECDSA P-256 key valid for
// names (DNS names or IP addresses).
func newSelfSigned(names []string, now time.Time) (certPEM, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: selfSignedName},
		NotBefore:             now.Add(-time.Hour), // tolerate clock skew
		NotAfter:              now.Add(selfSignedLifetime),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	for _, n := range names {
		if ip := net.ParseIP(n); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		} else {
			tmpl.DNSNames = append(tmpl.DNSNames, n)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), nil
}

// leafNames lists the names a certificate is valid for, for the log.
func leafNames(leaf *x509.Certificate) string {
	names := append([]string(nil), leaf.DNSNames...)
	for _, ip := range leaf.IPAddresses {
		names = append(names, ip.String())
	}
	return strings.Join(names, ",")
}

// httpErrorLog passes net/http's own error messages to slog. On a port
// open to the internet, failed TLS handshakes are routine (scanners, and
// browsers that refuse a self-signed certificate), so they are only
// logged at debug level.
type httpErrorLog struct{ log *slog.Logger }

func (h httpErrorLog) Write(p []byte) (int, error) {
	msg := strings.TrimSpace(string(p))
	level := slog.LevelWarn
	if strings.Contains(msg, "TLS handshake error") {
		level = slog.LevelDebug
	}
	h.log.Log(context.Background(), level, msg)
	return len(p), nil
}
