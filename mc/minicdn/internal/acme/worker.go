// Package acme issues and renews TLS certificates for zone hostnames, and
// for the admin hostname (ADMIN_HOSTNAME) if one is set, with an ACME CA
// such as Let's Encrypt, using the HTTP-01 challenge.
//
// The control plane never receives the CA's validation request itself: it
// writes the challenge response into the database and every edge answers
// /.well-known/acme-challenge/<token> from there. That is why issuance is
// skipped while no edge node is alive.
package acme

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	xacme "golang.org/x/crypto/acme"

	"minicdn/internal/store"
)

const (
	// Let's Encrypt certificates last 90 days; renewing 30 days early is
	// what LE recommends and leaves plenty of room for retries.
	renewBefore = 30 * 24 * time.Hour

	// A claim stops other control plane instances (and the next tick) from
	// starting the same order. If we crash mid-order the hostname becomes
	// due again once the claim runs out.
	claimDuration = 15 * time.Minute
	issueTimeout  = 5 * time.Minute

	// An edge that has not sent a heartbeat for this long is considered
	// offline and cannot be relied on to answer a challenge.
	nodeOfflineAfter = 2 * time.Minute
	blockedRetry     = time.Minute

	maxErrorLength = 500
)

// LetsEncryptURL is the production directory of Let's Encrypt.
const LetsEncryptURL = xacme.LetsEncryptURL

// Client is the part of *acme.Client the worker uses. Tests replace it with
// a fake CA.
type Client interface {
	AuthorizeOrder(ctx context.Context, id []xacme.AuthzID, opt ...xacme.OrderOption) (*xacme.Order, error)
	GetAuthorization(ctx context.Context, url string) (*xacme.Authorization, error)
	HTTP01ChallengeResponse(token string) (string, error)
	Accept(ctx context.Context, chal *xacme.Challenge) (*xacme.Challenge, error)
	WaitAuthorization(ctx context.Context, url string) (*xacme.Authorization, error)
	WaitOrder(ctx context.Context, url string) (*xacme.Order, error)
	CreateOrderCert(ctx context.Context, url string, csr []byte, bundle bool) (der [][]byte, certURL string, err error)
	FetchCert(ctx context.Context, url string, bundle bool) ([][]byte, error)
}

// Config configures the ACME account.
type Config struct {
	DirectoryURL string
	Email        string // optional contact for expiry notices
	// InsecureSkipVerify disables TLS verification of the CA. Only for a
	// local test CA such as Pebble.
	InsecureSkipVerify bool
	// AnycastIP is the edge address users should point DNS at. It is only
	// used in messages and may be empty.
	AnycastIP string
}

// Fetcher fetches a URL and returns up to a few hundred bytes of its body.
// The pre-flight check uses it; tests replace it to avoid the network.
type Fetcher func(ctx context.Context, url string) (string, error)

// Worker periodically issues certificates for hostnames that need one.
type Worker struct {
	store  *store.Store
	cfg    Config
	log    *slog.Logger
	client Client // set on first use, once the account is registered
	fetch  Fetcher
	now    func() time.Time
	wake   chan struct{}
}

// NewWorker returns a worker; call Run to start it.
func NewWorker(st *store.Store, cfg Config, log *slog.Logger) *Worker {
	if cfg.DirectoryURL == "" {
		cfg.DirectoryURL = LetsEncryptURL
	}
	return &Worker{
		store: st,
		cfg:   cfg,
		log:   log,
		fetch: fetchChallenge,
		now:   time.Now,
		wake:  make(chan struct{}, 1),
	}
}

// Run checks for work every interval, and whenever Wake is called, until
// ctx is cancelled.
func (w *Worker) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := w.RunOnce(ctx); err != nil && ctx.Err() == nil {
			w.log.Error("certificate run failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-w.wake:
		}
	}
}

// Wake asks the worker to look for work now instead of at the next tick.
func (w *Worker) Wake() {
	select {
	case w.wake <- struct{}{}:
	default: // a wake-up is already queued
	}
}

// RunOnce issues certificates for every hostname that is due, one at a time.
func (w *Worker) RunOnce(ctx context.Context) error {
	hostnames, err := w.store.HostnamesNeedingCertificate(ctx, renewBefore)
	if err != nil {
		return err
	}
	if len(hostnames) == 0 {
		return nil
	}
	client, blocked, err := w.prepare(ctx)
	if err != nil {
		return err
	}
	for _, h := range hostnames {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := w.process(ctx, client, blocked, h); err != nil {
			return err
		}
	}
	return nil
}

// prepare returns an ACME client, or the reason why no order can be placed
// right now. Only database errors are returned as errors.
func (w *Worker) prepare(ctx context.Context) (Client, string, error) {
	live, err := w.edgesLive(ctx)
	if err != nil {
		return nil, "", err
	}
	if !live {
		// Ordering now would burn a failed validation against the CA's rate
		// limit, because nobody can answer the challenge.
		return nil, "waiting for a live edge node to answer the HTTP-01 challenge", nil
	}
	client, err := w.account(ctx)
	if err != nil {
		w.log.Error("ACME account unavailable", "err", err)
		return nil, truncate("cannot use the ACME account: " + err.Error()), nil
	}
	return client, "", nil
}

// process handles one due hostname. If blocked is set, it only records the
// reason, without counting an attempt: nothing was sent to the CA, so there
// is nothing to back off from. Issuance failures are recorded on the
// certificate row; only database errors are returned.
func (w *Worker) process(ctx context.Context, client Client, blocked, hostname string) error {
	if blocked != "" {
		return w.store.DeferCertificate(ctx, hostname, blocked, w.now().Add(blockedRetry))
	}

	// Let's Encrypt limits failed validations, so first check ourselves that
	// the hostname reaches our edges. Until it does, re-check every minute
	// without backing off: a certificate appears soon after DNS is fixed.
	problem, err := w.preflight(ctx, hostname)
	if err != nil {
		return err
	}
	if problem != "" {
		reason := fmt.Sprintf("%s does not reach the edges yet: %s.", hostname, problem)
		if w.cfg.AnycastIP != "" {
			reason += " Point its A record at " + w.cfg.AnycastIP + "."
		}
		w.log.Info("certificate waiting for DNS", "hostname", hostname, "problem", problem)
		return w.store.DeferCertificate(ctx, hostname, truncate(reason), w.now().Add(blockedRetry))
	}

	// Remember the attempt count before we claim, for the backoff.
	var attempts int
	if c, err := w.store.GetCertificate(ctx, hostname); err == nil {
		attempts = c.Attempts
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}

	claimed, err := w.store.ClaimCertificate(ctx, hostname, w.now().Add(claimDuration), w.now().Add(renewBefore))
	if err != nil {
		return err
	}
	if !claimed {
		// Another instance is ordering it right now, or just finished.
		w.log.Info("certificate is handled by another instance", "hostname", hostname)
		return nil
	}

	w.log.Info("issuing certificate", "hostname", hostname)
	issueCtx, cancel := context.WithTimeout(ctx, issueTimeout)
	notAfter, err := w.issue(issueCtx, client, hostname)
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			// Shutting down; the claim expires and the next start retries.
			return ctx.Err()
		}
		var acmeErr *xacme.Error
		if errors.As(err, &acmeErr) && acmeErr.ProblemType == "urn:ietf:params:acme:error:accountDoesNotExist" {
			w.client = nil // register again on the next attempt
		}
		retry := Backoff(attempts)
		w.log.Warn("certificate issuance failed", "hostname", hostname, "err", err, "retry_in", retry)
		return w.store.MarkCertificateFailed(ctx, hostname, truncate(err.Error()), w.now().Add(retry))
	}
	w.log.Info("certificate issued", "hostname", hostname, "not_after", notAfter)
	return nil
}

// issue runs the RFC 8555 order flow for one hostname and stores the result.
func (w *Worker) issue(ctx context.Context, client Client, hostname string) (time.Time, error) {
	order, err := client.AuthorizeOrder(ctx, xacme.DomainIDs(hostname))
	if err != nil {
		return time.Time{}, fmt.Errorf("create order: %w", err)
	}

	for _, authzURL := range order.AuthzURLs {
		authz, err := client.GetAuthorization(ctx, authzURL)
		if err != nil {
			return time.Time{}, fmt.Errorf("get authorization: %w", err)
		}
		if authz.Status != xacme.StatusPending {
			continue // already valid from an earlier order
		}
		if err := w.solveHTTP01(ctx, client, hostname, authz); err != nil {
			return time.Time{}, err
		}
	}

	orderURL := order.URI
	order, err = client.WaitOrder(ctx, orderURL)
	if err != nil {
		return time.Time{}, fmt.Errorf("wait for order: %w", err)
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return time.Time{}, err
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader,
		&x509.CertificateRequest{DNSNames: []string{hostname}}, key)
	if err != nil {
		return time.Time{}, err
	}
	chain, err := finalize(ctx, client, orderURL, order.FinalizeURL, csr)
	if err != nil {
		return time.Time{}, err
	}

	certPEM, notAfter, err := encodeChain(chain, hostname)
	if err != nil {
		return time.Time{}, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return time.Time{}, err
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

	err = w.store.SaveIssuedCertificate(ctx, hostname, certPEM, string(keyPEM), notAfter)
	return notAfter, err
}

// preflight checks that hostname reaches an edge the way the CA would check
// it: a random value is published as a challenge and fetched back over
// http://<hostname>/.well-known/acme-challenge/<token>. It returns why the
// hostname is not reachable, or "" if it is; errors are database errors.
func (w *Worker) preflight(ctx context.Context, hostname string) (string, error) {
	token, value := randomToken(), randomToken()
	if err := w.store.PutChallenge(ctx, token, value, hostname); err != nil {
		return "", err
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		w.store.DeleteChallenge(cleanupCtx, token)
	}()

	got, err := w.fetch(ctx, "http://"+hostname+"/.well-known/acme-challenge/"+token)
	switch {
	case err != nil:
		return err.Error(), nil
	case strings.TrimSpace(got) != value:
		return "it answered the test challenge wrongly, so it points somewhere other than the edges", nil
	}
	return "", nil
}

// fetchChallenge is the real Fetcher. The hostname is admin-supplied but
// validated as a DNS name (no IP literals), so the request is kept minimal
// to limit SSRF use: fixed path, port 80, no redirects, short timeout,
// small body.
func fetchChallenge(ctx context.Context, url string) (string, error) {
	client := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	res, err := client.Do(req)
	if err != nil {
		var dnsErr *net.DNSError
		if errors.As(err, &dnsErr) {
			return "", errors.New("its name does not resolve")
		}
		return "", errors.New("no HTTP answer on port 80")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d for the test challenge", res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 512))
	return string(body), err
}

func randomToken() string {
	b := make([]byte, 24)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// finalize submits the CSR and downloads the certificate chain.
//
// CAs may answer the finalize request with a "processing" order and no
// Location header. CreateOrderCert in the x/crypto versions that still
// support Go 1.25 then polls an empty URL and fails although the order goes
// on to succeed, so in that case we poll the order ourselves. (Newer x/crypto
// has CreateCertFromOrder, which fixes this.)
func finalize(ctx context.Context, client Client, orderURL, finalizeURL string, csr []byte) ([][]byte, error) {
	chain, _, err := client.CreateOrderCert(ctx, finalizeURL, csr, true)
	if err == nil {
		return chain, nil
	}
	order, waitErr := client.WaitOrder(ctx, orderURL)
	if waitErr != nil || order.Status != xacme.StatusValid {
		return nil, fmt.Errorf("finalize order: %w", err)
	}
	chain, err = client.FetchCert(ctx, order.CertURL, true)
	if err != nil {
		return nil, fmt.Errorf("download certificate: %w", err)
	}
	return chain, nil
}

// solveHTTP01 publishes the challenge response through the database, tells
// the CA to validate, and waits for the verdict.
func (w *Worker) solveHTTP01(ctx context.Context, client Client, hostname string, authz *xacme.Authorization) error {
	var chal *xacme.Challenge
	for _, c := range authz.Challenges {
		if c.Type == "http-01" {
			chal = c
			break
		}
	}
	if chal == nil {
		return errors.New("the CA offered no http-01 challenge")
	}

	keyAuth, err := client.HTTP01ChallengeResponse(chal.Token)
	if err != nil {
		return err
	}
	// The edges must be able to answer before the CA starts asking.
	if err := w.store.PutChallenge(ctx, chal.Token, keyAuth, hostname); err != nil {
		return err
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := w.store.DeleteChallenge(cleanupCtx, chal.Token); err != nil {
			w.log.Warn("could not delete challenge", "hostname", hostname, "err", err)
		}
	}()

	if _, err := client.Accept(ctx, chal); err != nil {
		return fmt.Errorf("accept challenge: %w", err)
	}
	if _, err := client.WaitAuthorization(ctx, authz.URI); err != nil {
		return fmt.Errorf("validation: %w", err)
	}
	return nil
}

// account returns a client for the registered ACME account, registering it
// on first use. The account key is kept in the database per directory URL,
// so every instance shares one account and switching between staging and
// production does not reuse a key across CAs.
func (w *Worker) account(ctx context.Context) (Client, error) {
	if w.client != nil {
		return w.client, nil
	}

	newKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalECPrivateKey(newKey)
	if err != nil {
		return nil, err
	}
	stored, err := w.store.GetOrCreateMeta(ctx, "acme_account_key "+w.cfg.DirectoryURL,
		string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})))
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode([]byte(stored))
	if block == nil {
		return nil, errors.New("stored account key is not PEM")
	}
	key, err := x509.ParseECPrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse stored account key: %w", err)
	}

	client := &xacme.Client{
		Key:          key,
		DirectoryURL: w.cfg.DirectoryURL,
		UserAgent:    "minicdn",
	}
	if w.cfg.InsecureSkipVerify {
		client.HTTPClient = &http.Client{Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		}}
	}

	acct := &xacme.Account{}
	if w.cfg.Email != "" {
		acct.Contact = []string{"mailto:" + w.cfg.Email}
	}
	if _, err := client.Register(ctx, acct, xacme.AcceptTOS); err != nil && !errors.Is(err, xacme.ErrAccountAlreadyExists) {
		return nil, fmt.Errorf("register: %w", err)
	}
	w.client = client
	return client, nil
}

// edgesLive reports whether at least one edge node has sent a heartbeat
// recently.
func (w *Worker) edgesLive(ctx context.Context) (bool, error) {
	nodes, err := w.store.ListNodes(ctx)
	if err != nil {
		return false, err
	}
	for _, n := range nodes {
		if w.now().Sub(n.LastSeen) < nodeOfflineAfter {
			return true, nil
		}
	}
	return false, nil
}

// Backoff is how long to wait after the given number of earlier failed
// attempts. Let's Encrypt limits failed validations per hour, so a broken
// hostname must quickly stop being retried.
func Backoff(previousAttempts int) time.Duration {
	steps := []time.Duration{5 * time.Minute, 15 * time.Minute, time.Hour, 6 * time.Hour}
	if previousAttempts < len(steps) {
		return steps[max(previousAttempts, 0)]
	}
	return 24 * time.Hour
}

// encodeChain converts a DER chain to PEM, checking that the leaf is valid
// for hostname, and returns the leaf's expiry.
func encodeChain(chain [][]byte, hostname string) (string, time.Time, error) {
	if len(chain) == 0 {
		return "", time.Time{}, errors.New("the CA returned an empty certificate chain")
	}
	leaf, err := x509.ParseCertificate(chain[0])
	if err != nil {
		return "", time.Time{}, fmt.Errorf("parse certificate: %w", err)
	}
	if err := leaf.VerifyHostname(hostname); err != nil {
		return "", time.Time{}, err
	}
	var b strings.Builder
	for _, der := range chain {
		pem.Encode(&b, &pem.Block{Type: "CERTIFICATE", Bytes: der})
	}
	return b.String(), leaf.NotAfter, nil
}

func truncate(s string) string {
	if len(s) <= maxErrorLength {
		return s
	}
	return s[:maxErrorLength] + "…"
}
