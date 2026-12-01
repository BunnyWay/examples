package web

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Sessions are stateless: the cookie carries an expiry and a random session
// ID, signed with HMAC. The signing key is derived from a secret stored in
// the database (so every instance accepts every session, and restarts do
// not log anyone out) and from the admin password (so changing the password
// ends all existing sessions).

const (
	sessionCookie   = "minicdn_session"
	sessionLifetime = 7 * 24 * time.Hour

	loginWindow      = 15 * time.Minute
	loginMaxFailures = 5
)

type sessions struct {
	key []byte
}

func newSessions(secret, password string) *sessions {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("session-key\x00" + password))
	return &sessions{key: mac.Sum(nil)}
}

func (s *sessions) sign(payload string) string {
	mac := hmac.New(sha256.New, s.key)
	mac.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// issue returns a new cookie value and its expiry.
func (s *sessions) issue(now time.Time) (string, time.Time) {
	id := make([]byte, 16)
	rand.Read(id)
	expires := now.Add(sessionLifetime)
	payload := strconv.FormatInt(expires.Unix(), 10) + "." + hex.EncodeToString(id)
	return payload + "." + s.sign(payload), expires
}

// verify returns the session ID of a valid, unexpired cookie value.
func (s *sessions) verify(value string, now time.Time) (string, bool) {
	i := strings.LastIndexByte(value, '.')
	if i < 0 {
		return "", false
	}
	payload, sig := value[:i], value[i+1:]
	if !hmac.Equal([]byte(sig), []byte(s.sign(payload))) {
		return "", false
	}
	expiry, id, ok := strings.Cut(payload, ".")
	if !ok {
		return "", false
	}
	exp, err := strconv.ParseInt(expiry, 10, 64)
	if err != nil || now.Unix() >= exp {
		return "", false
	}
	return id, true
}

// csrfToken is bound to the session, so a token from one session is useless
// in another and nothing needs to be stored.
func (s *sessions) csrfToken(sessionID string) string {
	return s.sign("csrf\x00" + sessionID)
}

type sessionKey struct{}

func sessionID(ctx context.Context) string {
	id, _ := ctx.Value(sessionKey{}).(string)
	return id
}

// requireSession lets the request through only with a valid session cookie
// and, for POST requests, a valid CSRF token. Browsers are sent to the login
// page; the live-update script gets a 401 so it can stop polling.
func (s *Server) requireSession(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var id string
		if c, err := r.Cookie(sessionCookie); err == nil {
			id, _ = s.sessions.verify(c.Value, time.Now())
		}
		if id == "" {
			if strings.HasPrefix(r.URL.Path, "/live/") {
				http.Error(w, "session expired, please log in again", http.StatusUnauthorized)
				return
			}
			next := r.URL.RequestURI()
			if r.Method != http.MethodGet {
				next = "/" // a form posted with an expired session cannot be replayed
			}
			http.Redirect(w, r, "/login?next="+url.QueryEscape(next), http.StatusSeeOther)
			return
		}
		if r.Method == http.MethodPost {
			r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
			want := s.sessions.csrfToken(id)
			if subtle.ConstantTimeCompare([]byte(r.PostFormValue("csrf")), []byte(want)) != 1 {
				http.Error(w, "invalid or missing CSRF token; reload the page and try again", http.StatusForbidden)
				return
			}
		}
		next(w, r.WithContext(context.WithValue(r.Context(), sessionKey{}, id)))
	}
}

type loginPage struct {
	Next    string
	Error   string
	Blocked bool
}

func (s *Server) handleLoginForm(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusOK, "login.html", loginPage{Next: safeNext(r.URL.Query().Get("next"))})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	next := safeNext(r.PostFormValue("next"))
	client := clientIP(r)
	now := time.Now()

	if wait := s.limiter.blockedFor(client, now); wait > 0 {
		s.render(w, r, http.StatusTooManyRequests, "login.html", loginPage{
			Next:    next,
			Error:   fmt.Sprintf("Too many failed attempts. Try again in %s.", shortDuration(wait.Round(time.Minute)+time.Minute)),
			Blocked: true,
		})
		return
	}

	// Compare hashes so the comparison takes the same time whatever the
	// length of the input.
	got := sha256.Sum256([]byte(r.PostFormValue("password")))
	want := sha256.Sum256([]byte(s.cfg.AdminPassword))
	if subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
		s.limiter.fail(client, now)
		s.log.Warn("failed login", "client", client)
		s.render(w, r, http.StatusUnauthorized, "login.html", loginPage{Next: next, Error: "Wrong password."})
		return
	}
	s.limiter.reset(client)

	value, expires := s.sessions.issue(now)
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    value,
		Path:     "/",
		Expires:  expires,
		MaxAge:   int(sessionLifetime.Seconds()),
		HttpOnly: true,
		Secure:   isHTTPS(r),
		SameSite: http.SameSiteLaxMode,
	})
	s.log.Info("login", "client", client)
	http.Redirect(w, r, next, http.StatusSeeOther)
}

// handleLogout clears the cookie. It needs no session (or CSRF token): the
// worst a forged logout can do is log someone out. Sessions are stateless,
// so a copied cookie stays valid until it expires; changing ADMIN_PASSWORD
// revokes all of them.
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   isHTTPS(r),
		SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// isHTTPS reports whether the browser used HTTPS. The admin port is
// exposed directly, with no proxy in front of it, so only the connection
// itself counts: an X-Forwarded-Proto header would come from the client.
func isHTTPS(r *http.Request) bool {
	return r.TLS != nil
}

// clientIP identifies a client for login throttling. Nothing sits in front
// of the server, so the remote address is the client's own, while
// X-Forwarded-For would be whatever the client chose to send (a fresh value
// per attempt would dodge the throttle).
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// safeNext only allows redirects to local paths after login.
func safeNext(next string) string {
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.HasPrefix(next, "/\\") {
		return "/"
	}
	return next
}

// loginLimiter blocks a client after loginMaxFailures failed logins within
// loginWindow. It is in memory and per instance, which is enough to make
// guessing a decent password impractical.
type loginLimiter struct {
	mu      sync.Mutex
	clients map[string]*loginFailures
}

type loginFailures struct {
	count int
	first time.Time
}

func newLoginLimiter() *loginLimiter {
	return &loginLimiter{clients: make(map[string]*loginFailures)}
}

func (l *loginLimiter) blockedFor(client string, now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	f := l.clients[client]
	if f == nil || f.count < loginMaxFailures {
		return 0
	}
	if wait := f.first.Add(loginWindow).Sub(now); wait > 0 {
		return wait
	}
	delete(l.clients, client)
	return 0
}

func (l *loginLimiter) fail(client string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	// Forget old entries so the map cannot grow without bound.
	for k, f := range l.clients {
		if now.Sub(f.first) > loginWindow {
			delete(l.clients, k)
		}
	}
	f := l.clients[client]
	if f == nil {
		f = &loginFailures{first: now}
		l.clients[client] = f
	}
	f.count++
}

func (l *loginLimiter) reset(client string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.clients, client)
}
