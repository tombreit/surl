package web

import (
	"embed"
	"errors"
	"html/template"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/tombreit/surl/internal/auth"
	"github.com/tombreit/surl/internal/config"
	"github.com/tombreit/surl/internal/store"
)

//go:embed templates/*.html
var templatesFS embed.FS

//go:embed static
var staticFS embed.FS

// zone says which half of the URL namespace a route belongs to.
//
// Everything administrative lives under /manage/, so the reverse proxy can gate
// the whole backend with a single <Location> block, and so the set of names
// that cannot be used as slugs stays down to a handful.
type zone int

const (
	zonePublic zone = iota
	zoneBackend
)

// route is one entry in the table that builds the mux. Keeping the table
// explicit is what lets the zone split be asserted rather than assumed.
type route struct {
	pattern string
	zone    zone
	handler http.HandlerFunc
}

// App holds everything a request needs.
type App struct {
	cfg     config.Config
	store   *store.Store
	auth    auth.Authenticator
	build   buildInfo
	tmpl    map[string]*template.Template
	hits    *hitBuffer
	limiter *loginLimiter

	// loginSlots holds one token per sign-in being checked right now; see
	// maxConcurrentLogins.
	loginSlots chan struct{}

	// untrustedForwardWarning makes sure a proxy missing from
	// SURL_TRUSTED_PROXIES is reported once, not on every sign-in.
	untrustedForwardWarning sync.Once
}

// New wires up the application.
// commit is the full hash the binary was built from, or empty if unknown.
func New(cfg config.Config, st *store.Store, commit string) (*App, error) {
	a := &App{
		cfg:     cfg,
		store:   st,
		build:   newBuildInfo(commit),
		limiter: newLoginLimiter(),

		loginSlots: make(chan struct{}, maxConcurrentLogins),
	}

	// Local administrator accounts always come first, so they keep working when
	// the directory does not — which is the entire reason they exist.
	chain := auth.Chain{auth.NewLocal(st)}

	if cfg.LDAP.Configured() {
		if err := cfg.LDAP.Validate(); err != nil {
			return nil, err
		}
		chain = append(chain, cfg.LDAP)
	} else {
		slog.Warn("no directory configured (AUTH_LDAP_* is unset): " +
			"only local administrator accounts can sign in")
	}
	a.auth = chain

	if err := a.parseTemplates(); err != nil {
		return nil, err
	}
	a.hits = newHitBuffer(st)

	return a, nil
}

// routes returns the complete route table.
func (a *App) routes() []route {
	return []route{
		// --- public zone: must work from anywhere -----------------------
		{"GET /healthz", zonePublic, a.handleHealthz},
		{"GET /healthz/ready", zonePublic, a.handleReady},
		{"GET /robots.txt", zonePublic, a.handleRobots},
		{"GET /static/", zonePublic, a.handleStatic},
		{"GET /qr/{slug}", zonePublic, a.handleQR},
		{"GET /{slug}", zonePublic, a.handleRedirect},
		{"GET /{$}", zonePublic, a.handleRoot},
		// Whatever nothing above claims: a short link with a trailing slash, or
		// the branded 404. Not "GET /{slug}/{$}", which ServeMux refuses as a
		// conflict with "GET /static/".
		{"GET /", zonePublic, a.handleFallback},

		// --- backend zone: IP-gated at the proxy, LDAP-authenticated ----
		{"GET /manage", zoneBackend, a.handleManageBare},
		{"GET /manage/login", zoneBackend, a.handleLoginForm},
		{"POST /manage/login", zoneBackend, a.handleLoginSubmit},
		{"POST /manage/logout", zoneBackend, a.requireAuth(a.handleLogout)},
		{"GET /manage/signed-out", zoneBackend, a.handleSignedOut},
		{"GET /manage/{$}", zoneBackend, a.requireAuth(a.handleList)},
		{"POST /manage/links", zoneBackend, a.requireAuth(a.handleCreate)},
		{"GET /manage/links/{slug}", zoneBackend, a.requireAuth(a.handleDetail)},
		{"POST /manage/links/{slug}", zoneBackend, a.requireAuth(a.handleUpdate)},
		{"POST /manage/links/{slug}/disable", zoneBackend, a.requireAuth(a.handleDisable)},
		{"POST /manage/links/{slug}/enable", zoneBackend, a.requireAuth(a.handleEnable)},
		{"POST /manage/links/{slug}/delete", zoneBackend, a.requireAdmin(a.handleDelete)},
		{"GET /manage/api/slug-available", zoneBackend, a.requireAuth(a.handleSlugAvailable)},
		{"GET /manage/export.csv", zoneBackend, a.requireAdmin(a.handleExportCSV)},
	}
}

// Handler builds the full middleware chain.
func (a *App) Handler() http.Handler {
	mux := http.NewServeMux()
	for _, rt := range a.routes() {
		var h http.Handler = rt.handler
		// Only a route that takes a form gets to parse one. All of those are
		// under /manage/, which the proxy keeps to trusted networks, so what a
		// stranger posts to a public path is refused by the mux with its body
		// and its Content-Type unread. Written as "not GET" so that a route
		// added later is limited unless it plainly needs no limit.
		if !strings.HasPrefix(rt.pattern, http.MethodGet+" ") {
			h = limitBody(h)
		}
		mux.Handle(rt.pattern, h)
	}

	// Cross-origin protection is the Go 1.25 standard-library CSRF defence. It
	// inspects only unsafe methods, so wrapping the entire mux leaves the
	// redirect and QR paths untouched, and it needs no tokens in any form.
	//
	// It checks Sec-Fetch-Site, falling back to comparing Origin against Host.
	// That depends on the reverse proxy passing Host through unchanged
	// (ProxyPreserveHost On); if that were ever turned off, every POST here
	// would start returning 403.
	cop := http.NewCrossOriginProtection()
	for _, origin := range []string{a.cfg.BaseURL, a.cfg.AdminBaseURL} {
		if origin == "" {
			continue
		}
		if err := cop.AddTrustedOrigin(origin); err != nil {
			slog.Warn("could not register trusted origin", "origin", origin, "err", err)
		}
	}
	cop.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		slog.Warn("cross-origin request denied", "path", r.URL.Path,
			"origin", r.Header.Get("Origin"),
			"sec_fetch_site", r.Header.Get("Sec-Fetch-Site"))
		http.Error(w, "cross-origin request denied", http.StatusForbidden)
	}))

	return a.logging(a.recoverPanics(cop.Handler(a.securityHeaders(mux))))
}

// recoverPanics turns a panicking handler into a logged 500.
//
// net/http recovers a panic on its own, but all it does is drop the
// connection and print the stack through the standard logger: the person sees
// a blank page and the operator has nothing in the structured log to find. This
// is not defence against any known panic — there is none — it is what makes
// an unknown one visible when it happens.
func (a *App) recoverPanics(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			v := recover()
			if v == nil {
				return
			}
			// The one panic that is a signal, not a bug: a handler asking the
			// server to abort the response. Leave it to net/http.
			if v == http.ErrAbortHandler {
				panic(v)
			}
			slog.Error("panic in handler", "method", r.Method, "path", r.URL.Path,
				"err", v, "stack", string(debug.Stack()))
			// Too late for a status code if the handler had started writing.
			// Asked through an interface, so any wrapper that can answer it
			// does, whatever order the middleware ends up in.
			if rec, ok := w.(interface{ Wrote() bool }); ok && rec.Wrote() {
				return
			}
			a.renderError(w, r, http.StatusInternalServerError, "Something went wrong", "")
		}()
		next.ServeHTTP(w, r)
	})
}

// maxBodyBytes bounds every request body. The largest thing anyone sends is
// the create form — a 4096-character address and 2000 characters of notes,
// percent-encoded — so this is generous, and it stops a multi-megabyte POST, to
// the unauthenticated sign-in form above all, from being read at all.
const maxBodyBytes = 64 << 10

// limitBody reads the form of a request that carries one, within maxBodyBytes,
// before the handler sees it.
//
// Parsing it here rather than leaving it to FormValue is what makes an
// oversized request an error: FormValue discards the parse error, so a
// truncated form would reach the handlers as an empty one and be answered as
// if every field had been left blank.
func limitBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
			if err := r.ParseForm(); err != nil {
				var tooBig *http.MaxBytesError
				if errors.As(err, &tooBig) {
					http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
					return
				}
				http.Error(w, "malformed request", http.StatusBadRequest)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (a *App) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		// The UI loads nothing from anywhere else, so the policy can be strict.
		// object-src is spelled out although default-src covers it: plugins
		// are the one kind of content no page here has a use for at all.
		h.Set("Content-Security-Policy",
			"default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; "+
				"object-src 'none'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		// A page opened from here — a destination, the QR generator — gets no
		// handle on this window, even from a link that forgot rel="noopener".
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		// Nothing here needs a camera, a microphone or a location.
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		next.ServeHTTP(w, r)
	})
}

func (a *App) logging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		slog.Debug("request", "method", r.Method, "path", r.URL.Path,
			"status", rec.status, "dur", time.Since(start))
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	wrote  bool // whether anything has gone out yet
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.wrote = true
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	s.wrote = true
	return s.ResponseWriter.Write(b)
}

// Wrote reports whether the response has started.
func (s *statusRecorder) Wrote() bool { return s.wrote }

// Unwrap is what lets http.ResponseController, and net/http's own optimised
// paths such as sending a file with io.ReaderFrom, reach the real writer
// through this one.
func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }
