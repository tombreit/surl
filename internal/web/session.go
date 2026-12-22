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
	"slices"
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

	// Signing in again, or as somebody else, replaces the cookie; the session
	// it named must not stay valid behind it for the rest of its twelve hours.
	if old, err := r.Cookie(a.cookieName()); err == nil && old.Value != "" {
		if err := a.store.DeleteSession(r.Context(), tokenKey(old.Value)); err != nil {
			slog.Warn("delete replaced session", "err", err)
		}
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
//
// The two kinds of key have limits of their own. An account's is low, because
// it has to stay below the number of failures that locks the account in the
// directory. An address may belong to a whole office behind one gateway, so it
// is allowed more; what its limit stops is one client trying a few passwords
// on every account in turn.
type loginLimiter struct {
	mu            sync.Mutex
	attempts      map[string][]time.Time
	window        time.Duration
	maxPerAccount int
	maxPerAddress int
}

func newLoginLimiter() *loginLimiter {
	return &loginLimiter{
		attempts:      make(map[string][]time.Time),
		window:        15 * time.Minute,
		maxPerAccount: 5,
		maxPerAddress: 20,
	}
}

// addressPrefix marks the keys that stand for a client address. Every other
// key stands for an account.
const addressPrefix = "ip:"

func (l *loginLimiter) maxFor(key string) int {
	if strings.HasPrefix(key, addressPrefix) {
		return l.maxPerAddress
	}
	return l.maxPerAccount
}

// Attempt reserves one attempt on every key, or on none of them, and reports
// whether it may go ahead.
//
// The reservation is made before the password is checked, and it counts as a
// failure until the caller says otherwise with Succeed or Release. Checking first
// and recording the failure only once the directory had answered left a
// window as long as a bind: a burst of requests for one account all passed the
// check before any of them failed, and every one of them reached Active
// Directory — the lockout this limiter exists to prevent.
//
// A refused attempt stores nothing, on any key. Otherwise a stream of made-up
// usernames from one address, refused on the address, would still grow the
// map one username at a time.
func (l *loginLimiter) Attempt(keys []string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	cutoff := now.Add(-l.window)
	allowed := true
	for _, key := range keys {
		kept := l.attempts[key][:0]
		for _, t := range l.attempts[key] {
			if t.After(cutoff) {
				kept = append(kept, t)
			}
		}
		if len(kept) == 0 {
			delete(l.attempts, key)
		} else {
			l.attempts[key] = kept
		}
		if len(kept) >= l.maxFor(key) {
			allowed = false
		}
	}
	if !allowed {
		return false
	}
	for _, key := range keys {
		l.attempts[key] = append(l.attempts[key], now)
	}
	return true
}

// Release gives back an attempt reserved at the given time that turned out
// not to be a failure: a correct password outside the required group, or a
// directory that could not be asked.
func (l *loginLimiter) Release(keys []string, at time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, key := range keys {
		l.release(key, at)
	}
}

// release does the work of Release for one key. The caller holds the lock.
func (l *loginLimiter) release(key string, at time.Time) {
	ts := l.attempts[key]
	if i := slices.Index(ts, at); i >= 0 {
		ts = slices.Delete(ts, i, i+1)
	}
	if len(ts) == 0 {
		delete(l.attempts, key)
	} else {
		l.attempts[key] = ts
	}
}

// Succeed records that the attempt reserved at the given time was a correct
// sign-in.
//
// The account's counters are cleared: whoever knows the password was not
// guessing it. The address only gets this one attempt back. Clearing it too
// would let anyone with an account of their own guess at everybody else's
// without end, by signing in as themselves whenever the limit came close.
func (l *loginLimiter) Succeed(keys []string, at time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, key := range keys {
		if strings.HasPrefix(key, addressPrefix) {
			l.release(key, at)
		} else {
			delete(l.attempts, key)
		}
	}
}

// maxConcurrentLogins bounds how many sign-ins are checked at once.
//
// Each one costs a bcrypt comparison and two TLS connections to a domain
// controller. The per-key limits cap how many a single address or account
// gets; this caps what everyone together can make the service and the
// directory do at the same moment.
const maxConcurrentLogins = 8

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

// limiterKeys returns the identities a login attempt is counted against before
// anything is known about it: the name as typed, and the address it came from.
// The account the name turns out to mean is added later; see accountKey.
func limiterKeys(username string, ip netip.Addr) []string {
	keys := []string{"user:" + strings.ToLower(strings.TrimSpace(username))}
	if ip.IsValid() {
		keys = append(keys, addressKey(ip))
	}
	return keys
}

// addressKey is the limiter key for a client address. An IPv6 client usually
// has a whole /64 to pick its address from, so the /64 is what gets counted.
func addressKey(ip netip.Addr) string {
	if ip.Is6() {
		if p, err := ip.Prefix(64); err == nil {
			return addressPrefix + p.String()
		}
	}
	return addressPrefix + ip.String()
}

// accountKey is the limiter key for a directory account under its own name, as
// opposed to whatever was typed to reach it. A prefix of its own, so that
// typing the account name does not count twice on one key.
func accountKey(account string) string { return "account:" + account }
