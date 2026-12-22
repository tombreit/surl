package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tombreit/surl/internal/model"
)

// assetHash is one content hash covering every embedded static file.
//
// Assets are served under /static/<hash>/…, so a redeploy changes every asset
// URL and the year-long immutable cache below is safe.
//
// One hash for the whole directory rather than one per file, because the
// JavaScript is a set of ES modules that import each other by relative path.
// A "?v=" query string cannot be attached to a static import specifier, but a
// versioned directory means every import inherits the right cache key for
// free.
var assetHash = func() string {
	entries, err := staticFS.ReadDir("static")
	if err != nil {
		return "dev"
	}

	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	slices.Sort(names) // stable order, so the hash is reproducible

	sum := sha256.New()
	for _, name := range names {
		body, err := staticFS.ReadFile("static/" + name)
		if err != nil {
			continue
		}
		sum.Write([]byte(name))
		sum.Write(body)
	}
	return hex.EncodeToString(sum.Sum(nil)[:6])
}()

func assetURL(name string) string {
	return "/static/" + assetHash + "/" + name
}

// fitClass buckets a short link by length, in steps of two characters, so the
// stylesheet can size it to fit its cell on one line (see "one line" in
// surl.css). The token is set in a monospace, so its width is exactly its
// length times one advance. preview.js mirrors this for the live preview.
func fitClass(s string) string {
	const lo, hi = 12, 100
	n := (utf8.RuneCountInString(s) + 1) / 2 * 2
	return fmt.Sprintf("fit-%d", max(lo, min(n, hi)))
}

func (a *App) parseTemplates() error {
	funcs := template.FuncMap{
		"asset": assetURL,
		"fit":   fitClass,
		"date": func(t time.Time) string {
			if t.IsZero() {
				return "—"
			}
			return t.Format("2 Jan 2006")
		},
		"datetime": func(t time.Time) string {
			if t.IsZero() {
				return "—"
			}
			return t.Format("2 Jan 2006 15:04 MST")
		},
		"optdate": func(t *time.Time) string {
			if t == nil {
				return "never"
			}
			return t.Format("2 Jan 2006")
		},
		"isodate": func(t *time.Time) string {
			if t == nil {
				return ""
			}
			return t.Format("2006-01-02")
		},
		"truncate": func(n int, s string) string {
			if len(s) <= n {
				return s
			}
			return strings.ToValidUTF8(s[:n-1], "") + "…"
		},
		"pct": func(v, max int64) int {
			if max <= 0 {
				return 0
			}
			return int(v * 100 / max)
		},
	}

	pages, err := fs.Glob(templatesFS, "templates/*.html")
	if err != nil {
		return err
	}

	a.tmpl = make(map[string]*template.Template)
	for _, page := range pages {
		name := page[len("templates/"):]
		if name == "base.html" {
			continue
		}
		t, err := template.New("base.html").Funcs(funcs).
			ParseFS(templatesFS, "templates/base.html", page)
		if err != nil {
			return fmt.Errorf("parse template %s: %w", name, err)
		}
		a.tmpl[name] = t
	}
	return nil
}

// render draws a whole page.
//
// The template is executed into a buffer first and only then sent. Written
// straight to the connection, a template error halfway down would leave the
// person with a 200 and half a page; buffered, it is a 500 and a log line,
// which is what it is. The pages are small, so the copy costs nothing.
func (a *App) render(w http.ResponseWriter, r *http.Request, status int, name string, data map[string]any) {
	t, ok := a.tmpl[name]
	if !ok {
		http.Error(w, "template "+name+" not found", http.StatusInternalServerError)
		return
	}

	if data == nil {
		data = map[string]any{}
	}
	u, loggedIn := a.pageUser(r)
	data["User"] = u
	data["LoggedIn"] = loggedIn
	data["BaseURL"] = a.cfg.BaseURL
	// Shown in the backend and to anyone signed in. That includes the sign-in
	// page: the warning is for whoever is about to type a password there. A
	// visitor who followed a printed link to a 410 page does not need to hear
	// about the authentication backend.
	backend := strings.HasPrefix(r.URL.Path, "/manage/")
	if loggedIn || backend {
		data["InsecureWarning"] = a.auth.Insecure()
	}
	// The exact commit names the exact version of every library in the binary,
	// and with it whatever has been fixed since. Only for somebody signed in,
	// so not on the sign-in page either.
	if loggedIn {
		data["Build"] = a.build
	}
	data["Brand"] = a.brand()
	if _, ok := data["Flash"]; !ok {
		data["Flash"] = flashFor(r)
	}

	var buf bytes.Buffer
	if err := t.Execute(&buf, data); err != nil {
		slog.Error("render template", "name", name, "err", err)
		if name == "error.html" {
			// The error page itself is broken; there is nothing left to draw.
			http.Error(w, "Something went wrong", http.StatusInternalServerError)
			return
		}
		a.renderError(w, r, http.StatusInternalServerError, "Something went wrong", "")
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// Backend pages show notes, names and addresses; nothing on a shared
	// machine should keep a copy once the tab is closed.
	if loggedIn || backend {
		w.Header().Set("Cache-Control", "no-store")
	}
	w.WriteHeader(status)
	w.Write(buf.Bytes())
}

// pageUser returns who is signed in, reusing what requireAuth already looked
// up so a backend page costs one session query, not two. Public pages, which
// have no requireAuth, still ask the database.
func (a *App) pageUser(r *http.Request) (model.User, bool) {
	if u := userFrom(r.Context()); u.Username != "" {
		return u, true
	}
	return a.currentUser(r)
}

// brandData prepares the brand for a template.
//
// The logo has to be marked template.URL: html/template rejects a data: URI in
// a src attribute otherwise, replacing it with #ZgotmplZ. That filter is there
// to stop an attacker-supplied javascript: URL, and the value here comes from
// the operator's own configuration, decoded and checked at startup — it is not
// user input.
type brandData struct {
	Name            string
	Tagline         string
	ContactEmail    string
	LogoDataURI     template.URL
	LogoDarkDataURI template.URL
	PrivacyURL      string
	ImprintURL      string
}

func (a *App) brand() brandData {
	return brandData{
		Name:            a.cfg.Brand.Name,
		Tagline:         a.cfg.Brand.Tagline,
		ContactEmail:    a.cfg.Brand.ContactEmail,
		LogoDataURI:     template.URL(a.cfg.Brand.LogoDataURI),
		LogoDarkDataURI: template.URL(a.cfg.Brand.LogoDarkDataURI),
		PrivacyURL:      a.cfg.Brand.PrivacyURL,
		ImprintURL:      a.cfg.Brand.ImprintURL,
	}
}

// renderPartial writes one named block from a page's template set.
//
// Searching this way keeps a single definition of what a result looks like:
// the block rendered into the page and the block sent back as you type are the
// same one.
func (a *App) renderPartial(w http.ResponseWriter, r *http.Request, page, block string, data map[string]any) {
	t, ok := a.tmpl[page]
	if !ok {
		http.Error(w, "template "+page+" not found", http.StatusInternalServerError)
		return
	}

	u, loggedIn := a.pageUser(r)
	data["User"] = u
	data["LoggedIn"] = loggedIn
	data["BaseURL"] = a.cfg.BaseURL
	data["Brand"] = a.brand()

	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, block, data); err != nil {
		slog.Error("render partial", "page", page, "block", block, "err", err)
		http.Error(w, "Something went wrong", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// A fragment is only ever meaningful to the page that asked for it.
	w.Header().Set("Cache-Control", "no-store")
	w.Write(buf.Bytes())
}

func (a *App) renderError(w http.ResponseWriter, r *http.Request, status int, title, detail string) {
	a.render(w, r, status, "error.html", map[string]any{
		"Title":  title,
		"Detail": detail,
		"Status": status,
	})
}

// renderGone answers 410 for a link that existed and was retired.
//
// 410 rather than 404 is not pedantry: it tells crawlers and link checkers the
// difference between "wrong address" and "deliberately withdrawn", and it is
// the visible half of the promise that a slug is never reused.
func (a *App) renderGone(w http.ResponseWriter, r *http.Request, slug, detail string) {
	a.render(w, r, http.StatusGone, "error.html", map[string]any{
		"Title":  "This short link is no longer active",
		"Detail": detail,
		"Status": http.StatusGone,
		"Slug":   slug,
	})
}
