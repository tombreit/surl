package web

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/tombreit/surl/internal/model"
)

const sessionTTL = 12 * time.Hour

// maxUsernameLen bounds a sign-in name, which also becomes a rate-limiter key.
const maxUsernameLen = 256

type ctxKey struct{}

// cookieName returns the session cookie's name.
//
// The __Host- prefix pins the cookie to this exact origin and requires Secure,
// Path=/ and no Domain. Browsers reject it over plain http, which would
// silently break local development, so the prefix is only used when secure
// cookies are on.
func (a *App) cookieName() string {
	if a.cfg.SecureCookies {
		return "__Host-surl_session"
	}
	return "surl_session"
}

// tokenKey is what the sessions table stores in place of the token itself.
//
// Only the browser ever holds the token. A copy of the database — and every
// nightly snapshot is one — then holds nothing that could be replayed as a
// cookie. A plain SHA-256 is enough for that: 128 random bits cannot be walked
// back from their hash, and salts and slow hashes exist to protect guessable
// passwords, which a token is not.
func tokenKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (a *App) startSession(w http.ResponseWriter, r *http.Request, u model.User) error {
	// rand.Text returns 26 base32 characters with at least 128 bits of
	// randomness — exactly what a session token needs, with no hand-rolled
	// encoding to get wrong.
	token := rand.Text()
	now := time.Now().UTC()

	if err := a.store.CreateSession(r.Context(), tokenKey(token), u, now, now.Add(sessionTTL)); err != nil {
		return err
	}

	http.SetCookie(w, &http.Cookie{
		Name:     a.cookieName(),
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   a.cfg.SecureCookies,
		// Lax is the independent second layer of CSRF defence: a cross-site
		// POST carries no cookie at all, so it arrives unauthenticated and
		// requireAuth turns it away even on a browser that sends neither
		// Sec-Fetch-Site nor Origin.
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(sessionTTL.Seconds()),
	})
	return nil
}

func (a *App) endSession(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(a.cookieName()); err == nil && c.Value != "" {
		if err := a.store.DeleteSession(r.Context(), tokenKey(c.Value)); err != nil {
			slog.Warn("delete session", "err", err)
		}
	}
	http.SetCookie(w, &http.Cookie{
		Name:     a.cookieName(),
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   a.cfg.SecureCookies,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
}

func (a *App) currentUser(r *http.Request) (model.User, bool) {
	c, err := r.Cookie(a.cookieName())
	if err != nil || c.Value == "" {
		return model.User{}, false
	}
	u, err := a.store.LookupSession(r.Context(), tokenKey(c.Value), time.Now().UTC())
	if err != nil {
		return model.User{}, false
	}
	return u, true
}

// userFrom returns the authenticated user attached by requireAuth.
func userFrom(ctx context.Context) model.User {
	u, _ := ctx.Value(ctxKey{}).(model.User)
	return u
}

func (a *App) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u, ok := a.currentUser(r)
		if !ok {
			if r.Method != http.MethodGet {
				http.Error(w, "session expired, please sign in again", http.StatusUnauthorized)
				return
			}
			// Only ever hand back a local path under the backend prefix. An
			// attacker-supplied absolute URL here would turn the login page
			// into an open redirect, which would be a particularly bad joke in
			// a service whose entire job is redirecting.
			dest := r.URL.EscapedPath()
			if !strings.HasPrefix(dest, "/manage/") {
				dest = "/manage/"
			}
			http.Redirect(w, r, "/manage/login?next="+url.QueryEscape(dest), http.StatusFound)
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, u)))
	}
}

// requireAdmin gates the few actions reserved for the admin group.
func (a *App) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return a.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		if !userFrom(r.Context()).IsAdmin {
			a.renderError(w, r, http.StatusForbidden, "Administrator access required",
				"This action is limited to the service administrators.")
			return
		}
		next(w, r)
	})
}

// --- login rate limiting ----------------------------------------------------

// loginLimiter throttles failed logins.
//
// This is not optional. A login form in front of Active Directory without
// throttling is an account-lockout amplifier: anyone on the network could lock
// out every account in the institute by guessing passwords a handful of times
// per user.
type loginLimiter struct {
	mu       sync.Mutex
	attempts map[string][]time.Time
	window   time.Duration
	max      int
}

func newLoginLimiter() *loginLimiter {
	return &loginLimiter{
		attempts: make(map[string][]time.Time),
		window:   15 * time.Minute,
		max:      5,
	}
}

// Allow reports whether another attempt may be made for this key.
func (l *loginLimiter) Allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	cutoff := now.Add(-l.window)
	kept := l.attempts[key][:0]
	for _, t := range l.attempts[key] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	// A key with no recent failures is not stored: every attempt is checked
	// here, including ones then refused on another key, so storing it would
	// let a stream of made-up usernames grow the map at request rate.
	if len(kept) == 0 {
		delete(l.attempts, key)
		return true
	}
	l.attempts[key] = kept
	return len(kept) < l.max
}

// Fail records a failed attempt.
func (l *loginLimiter) Fail(key string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.attempts[key] = append(l.attempts[key], now)
}

// Reset clears the counter after a successful login.
func (l *loginLimiter) Reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.attempts, key)
}

// gc drops counters that have aged out, so the map cannot grow without bound.
func (l *loginLimiter) gc(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	cutoff := now.Add(-l.window)
	for k, ts := range l.attempts {
		var kept []time.Time
		for _, t := range ts {
			if t.After(cutoff) {
				kept = append(kept, t)
			}
		}
		if len(kept) == 0 {
			delete(l.attempts, k)
		} else {
			l.attempts[k] = kept
		}
	}
}

// limiterKeys returns the identities a login attempt is counted against: the
// account being targeted, and the address doing the targeting.
func limiterKeys(username string, ip netip.Addr) []string {
	keys := []string{"user:" + strings.ToLower(strings.TrimSpace(username))}
	if ip.IsValid() {
		keys = append(keys, "ip:"+ip.String())
	}
	return keys
}
