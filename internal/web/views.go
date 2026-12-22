package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tombreit/surl/internal/auth"
	"github.com/tombreit/surl/internal/backup"
	"github.com/tombreit/surl/internal/model"
	"github.com/tombreit/surl/internal/store"
)

// --- public handlers --------------------------------------------------------

func (a *App) handleHealthz(w http.ResponseWriter, r *http.Request) {
	// Deliberately touches nothing: it is the deploy gate and the liveness
	// probe, and it must not fail because the database is briefly busy.
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write([]byte("ok\n"))
}

// handleReady is the readiness probe. Unlike /healthz it asks the database, so
// a monitor can tell "the process is up" from "it can answer a redirect".
func (a *App) handleReady(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := a.store.Ping(ctx); err != nil {
		slog.Warn("readiness check failed", "err", err)
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte("database unavailable\n"))
		return
	}
	w.Write([]byte("ok\n"))
}

func (a *App) handleRobots(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write([]byte("User-agent: *\nDisallow: /manage/\n"))
}

// staticFiles serves the embedded assets. Built once: the file system does
// not change while the process runs.
var staticFiles = http.FileServerFS(staticFS)

func (a *App) handleStatic(w http.ResponseWriter, r *http.Request) {
	// Requests arrive as /static/<hash>/<file>. Drop the hash segment before
	// looking the file up; it exists only to make the URL change when the
	// content does.
	rest := strings.TrimPrefix(r.URL.Path, "/static/")
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		rest = rest[i+1:]
	}
	// A bare /static/ names no file. Serving the directory index would list
	// the assets; refuse instead.
	if rest == "" {
		http.NotFound(w, r)
		return
	}
	// Answered here rather than by the file server, so a miss does not go out
	// under the year-long cache header below: an asset added in the next
	// release would otherwise stay a 404 in every cache that saw the miss.
	if _, err := fs.Stat(staticFS, "static/"+rest); err != nil {
		http.NotFound(w, r)
		return
	}

	// A hash that is not the current one is still served rather than refused:
	// during a redeploy a page already in a browser will ask for the previous
	// URL, and answering with the current file is better than breaking it.
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")

	// A shallow copy with the hash gone from the path. The embedded tree is
	// rooted at "static", so the path keeps that one segment.
	req := *r
	u := *r.URL
	u.Path = "/static/" + rest
	req.URL = &u
	staticFiles.ServeHTTP(w, &req)
}

func (a *App) handleRoot(w http.ResponseWriter, r *http.Request) {
	// The root of the short domain is not a slug. Send people who land here to
	// the backend, which will ask them to sign in.
	http.Redirect(w, r, "/manage/", http.StatusFound)
}

// handleManageBare answers /manage without the trailing slash.
//
// ServeMux would add the slash itself, except that "GET /{slug}" matches the
// bare path exactly and an exact match takes precedence over the redirect. So
// without this route the backend's address, typed the way everyone types it,
// answered "Unknown short link".
func (a *App) handleManageBare(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/manage/", http.StatusMovedPermanently)
}

// handleRedirect is the whole point of the service.
func (a *App) handleRedirect(w http.ResponseWriter, r *http.Request) {
	a.resolve(w, r, r.PathValue("slug"))
}

// handleFallback answers every GET that no other route claims.
//
// Two kinds of request end up here. One is a short link that picked up a
// trailing slash on its way through an e-mail or a CMS — /abc/ — which is
// resolved as the link it plainly is. The other is everything else, which gets
// a branded 404 rather than Go's plain-text one: somebody who mistyped a
// printed address should still be able to tell what service they reached.
func (a *App) handleFallback(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if rest != "" && !strings.Contains(rest, "/") {
		a.resolve(w, r, rest)
		return
	}
	a.renderError(w, r, http.StatusNotFound, "Nothing here",
		"There is no page at this address.")
}

// resolve answers for one short link, named as it arrived in the path.
//
// It answers with a bare 302 and no interstitial page, ever: a short link
// should feel like the destination, not like a stop on the way.
func (a *App) resolve(w http.ResponseWriter, r *http.Request, raw string) {
	// Punctuation from the sentence around a pasted link goes first, so that
	// "(see s.example.org/abc)" still arrives at abc.
	slug := model.NormaliseSlug(model.TrimPasted(raw))
	now := time.Now().UTC()

	link, err := a.store.BySlug(r.Context(), slug)
	if errors.Is(err, store.ErrNotFound) {
		// A hard-deleted link still has a tombstone, so it can be told apart
		// from a slug that never existed.
		if retired, _ := a.store.RetiredSlug(r.Context(), slug); retired {
			a.renderGone(w, r, slug, "This short link has been withdrawn.")
			return
		}
		a.renderError(w, r, http.StatusNotFound, "Unknown short link",
			"There is no short link with that name.")
		return
	}
	if err != nil {
		slog.Error("lookup slug", "slug", slug, "err", err)
		a.renderError(w, r, http.StatusInternalServerError, "Something went wrong", "")
		return
	}

	switch {
	case link.Disabled():
		a.renderGone(w, r, slug, "This short link has been retired by its owner.")
		return
	case link.Expired(now):
		a.renderGone(w, r, slug, "This short link has expired.")
		return
	}

	// A HEAD is a link checker or a mail scanner asking whether the address
	// still answers, not a person following it, so it is not a visit.
	if r.Method != http.MethodHead {
		a.hits.record(link.ID, now)
	}

	// Always 302, never 301. A browser that has seen a permanent redirect may
	// keep using it long after the destination changes, and there is no way to
	// call it back — which would destroy the one thing this service promises,
	// that the owner can correct where a printed link points.
	//
	// no-store matters as much as the status code: without it an intermediary
	// may cache even a 302.
	w.Header().Set("Cache-Control", "private, max-age=0, no-store")
	w.Header().Set("X-Robots-Tag", "noindex")
	http.Redirect(w, r, link.TargetURL, http.StatusFound)
}

// handleQR serves the QR image for a slug. Public, because it encodes only the
// public short URL that the holder already has.
func (a *App) handleQR(w http.ResponseWriter, r *http.Request) {
	slug := model.NormaliseSlug(strings.TrimSuffix(r.PathValue("slug"), ".svg"))
	link, err := a.store.BySlug(r.Context(), slug)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	// Encodes the name as it is written, not the canonical form: the QR code
	// and the printed link beside it must read the same. Either resolves.
	serveQR(w, r, a.shortURL(link.Display))
}

// --- backend handlers -------------------------------------------------------

func (a *App) handleLoginForm(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.currentUser(r); ok {
		http.Redirect(w, r, "/manage/", http.StatusFound)
		return
	}
	a.render(w, r, http.StatusOK, "login.html", map[string]any{
		"Title":    "Sign in",
		"Next":     safeNext(r.URL.Query().Get("next")),
		"Username": "",
	})
}

func (a *App) handleLoginSubmit(w http.ResponseWriter, r *http.Request) {
	// PostFormValue, not FormValue: a field is only ever taken from the body
	// of the form, never from a query string somebody hung on the address.
	username := strings.TrimSpace(r.PostFormValue("username"))
	password := r.PostFormValue("password")
	next := safeNext(r.PostFormValue("next"))
	now := time.Now().UTC()
	ip := clientIP(r, a.cfg.TrustedProxies)
	if peer, untrusted := forwardedByUntrustedPeer(r, a.cfg.TrustedProxies); untrusted {
		a.untrustedForwardWarning.Do(func() {
			slog.Warn("X-Forwarded-For ignored: the peer is not in SURL_TRUSTED_PROXIES, "+
				"so failed sign-ins are counted against its address. If it is your "+
				"reverse proxy, add exactly this address", "peer", peer.String())
		})
	}

	fail := func(status int, msg string) {
		a.render(w, r, status, "login.html", map[string]any{
			"Title":    "Sign in",
			"Error":    msg,
			"Next":     next,
			"Username": username,
		})
	}

	// account is the directory's own name for the account, once the directory
	// has found one.
	var account string

	// refused leaves one line per refused sign-in, saying where it came from
	// and which account it was aimed at: the way to notice guessing, and what
	// something like fail2ban can act on.
	//
	// Never the name as typed: a refused sign-in is where a password typed into
	// the username field ends up. An account the directory found is not that.
	refused := func(reason string) {
		slog.Warn("sign-in refused", "reason", reason, "ip", ip.String(), "account", account)
	}

	// No directory account name comes anywhere near this long. Refusing it
	// before it becomes a limiter key keeps a multi-megabyte form field from
	// being held in memory as one.
	if len(username) > maxUsernameLen {
		refused("username too long")
		fail(http.StatusUnauthorized, "That username or password was not accepted.")
		return
	}

	// Reserved before the password is checked, and kept as a failure unless
	// the answer turns out to be something else; see loginLimiter.Attempt.
	keys := limiterKeys(username, ip)
	tooMany := func() {
		refused("rate limited")
		fail(http.StatusTooManyRequests,
			"Too many failed sign-in attempts. Please wait a few minutes and try again.")
	}
	if !a.limiter.Attempt(keys, now) {
		tooMany()
		return
	}

	select {
	case a.loginSlots <- struct{}{}:
		defer func() { <-a.loginSlots }()
	case <-r.Context().Done():
		// Nobody is waiting for the answer, and nothing was tried.
		a.limiter.Release(keys, now)
		return
	}

	// The directory calls this with the account's own name before it tries the
	// password. From then on that key shares the fate of the others.
	reserve := func(name string) bool {
		account = name
		key := accountKey(name)
		if !a.limiter.Attempt([]string{key}, now) {
			return false
		}
		keys = append(keys, key)
		return true
	}

	user, err := a.auth.Authenticate(r.Context(), username, password, reserve)
	switch {
	case errors.Is(err, auth.ErrTooManyAttempts):
		tooMany()
		return
	case errors.Is(err, auth.ErrInvalidCredentials):
		refused("invalid credentials")
		// The typed name is not recorded. A refused sign-in is where a password
		// typed into the username field ends up, and the audit trail is kept
		// in every nightly snapshot. unrecognisedActor still records that it
		// happened, and when.
		a.audit(r.Context(), now, unrecognisedActor, "login_denied", "", "invalid credentials")
		// Deliberately does not say whether the account exists.
		fail(http.StatusUnauthorized, "That username or password was not accepted.")
		return
	case errors.Is(err, auth.ErrNotAuthorised):
		a.limiter.Release(keys, now)
		refused("not in required group")
		a.audit(r.Context(), now, strings.ToLower(username), "login_denied", "", "not in required group")
		// A correct password with the wrong group deserves an actionable
		// message; a wrong password must not get one.
		fail(http.StatusForbidden,
			"Your account is not authorised to use this service. Please contact IT if you think it should be.")
		return
	case err != nil:
		a.limiter.Release(keys, now)
		slog.Error("authentication backend error", "err", err)
		fail(http.StatusInternalServerError,
			"The directory service could not be reached. Please try again shortly.")
		return
	}

	a.limiter.Succeed(keys, now)
	if err := a.startSession(w, r, user); err != nil {
		slog.Error("create session", "err", err)
		fail(http.StatusInternalServerError, "Could not start a session.")
		return
	}
	a.audit(r.Context(), now, user.Username, "login", "", "")

	http.Redirect(w, r, next, http.StatusSeeOther)
}

// unrecognisedActor stands in the audit trail for a name that was typed but not
// accepted.
const unrecognisedActor = "(unrecognised)"

// audit appends to the trail. A failure cannot fail the sign-in it records,
// but it must not vanish either: the log says more about a refused attempt, but
// is gone after a while, and the trail keeps it for longer.
func (a *App) audit(ctx context.Context, at time.Time, actor, action, slug, detail string) {
	if err := a.store.AddEvent(ctx, at, actor, action, slug, detail); err != nil {
		slog.Warn("audit trail write failed", "action", action, "actor", actor, "err", err)
	}
}

func (a *App) handleLogout(w http.ResponseWriter, r *http.Request) {
	a.endSession(w, r)
	http.Redirect(w, r, "/manage/signed-out", http.StatusSeeOther)
}

// handleSignedOut confirms that the session is gone.
//
// Redirecting straight back to the sign-in form leaves it ambiguous whether
// anything happened — the same screen appears whether you signed out or your
// session simply expired.
func (a *App) handleSignedOut(w http.ResponseWriter, r *http.Request) {
	a.render(w, r, http.StatusOK, "signed-out.html", map[string]any{
		"Title": "Signed out",
	})
}

func (a *App) handleList(w http.ResponseWriter, r *http.Request) {
	a.renderList(w, r, http.StatusOK, nil, "")
}

// renderList draws the list page, optionally with the create form filled back
// in after a rejected submission.
//
// Sending someone to a dead-end error page and making them retype a note and a
// destination is a poor way to report a rejected name — especially
// one they cannot have predicted, like a name retired years ago.
func (a *App) renderList(w http.ResponseWriter, r *http.Request, status int, form map[string]string, formError string) {
	u := userFrom(r.Context())
	q := r.URL.Query().Get("q")
	all := u.IsAdmin && r.URL.Query().Get("scope") == "all"
	order := store.ParseOrder(r.URL.Query().Get("sort"))

	// One more than the page size, so a full page can be told apart from a
	// page that happens to be exactly full.
	const pageSize = 500
	links, err := a.store.ListLinks(r.Context(), store.ListOptions{
		Owner: u.Username,
		All:   all,
		Query: q,
		Order: order,
		Limit: pageSize + 1,
	})
	if err != nil {
		slog.Error("list links", "err", err)
		a.renderError(w, r, http.StatusInternalServerError, "Something went wrong", "")
		return
	}

	capped := len(links) > pageSize
	if capped {
		links = links[:pageSize]
	}

	data := map[string]any{
		"Title":     "Short links",
		"Links":     links,
		"Query":     q,
		"AllScope":  all,
		"Count":     len(links),
		"Capped":    capped,
		"Sort":      string(order),
		"Now":       time.Now().UTC(),
		"MinExpiry": time.Now().UTC().Format("2006-01-02"),
		"Form":      form,
		"FormError": formError,
		// The optional settings start folded away, and open when they hold
		// something: a form sent back after a rejection must not hide what was
		// typed, least of all the field the complaint is about.
		"FormOpen": form["slug"] != "" || form["notes"] != "" || form["expires_on"] != "" ||
			(form["expiry"] != "" && form["expiry"] != "never"),
		// Whether everything handleCreate refuses when empty has been filled
		// in: the preview shows the real name only then, and preview.js keeps
		// the button off until then. Filled, not valid: a wrong address is
		// still sent, so the browser's own message can point at it.
		"FormComplete": form["target_url"] != "" &&
			(form["expiry"] != "custom" || form["expires_on"] != ""),
	}

	// The live search asks for the results on their own, so typing does not
	// rebuild and resend the create form on every keystroke.
	if r.URL.Query().Get("partial") == "1" {
		a.renderPartial(w, r, "links.html", "results", data)
		return
	}

	// The create form previews the link before it is saved, which needs its
	// random name drawn now rather than at save time. A form sent back after a
	// rejection keeps the name it was showing, as long as that is still free.
	data["Suggested"] = a.suggestSlug(r.Context(), form["suggested"])

	a.render(w, r, status, "links.html", data)
}

// suggestSlug returns a generated name that is free right now, keeping keep if
// it still is one. Nothing is held by this: the name is claimed only when the
// link is saved, and handleCreate draws another if it has gone by then.
func (a *App) suggestSlug(ctx context.Context, keep string) string {
	n := a.cfg.SlugLength
	candidate := keep
	for attempt := 0; attempt < 8; attempt++ {
		if model.IsGeneratedSlug(candidate, n) {
			if free, err := a.store.SlugAvailable(ctx, candidate); err == nil && free {
				return candidate
			}
		}
		candidate = model.GenerateSlug(n)
	}
	return candidate
}

// formValues collects the create and edit fields, so a rejected submission can
// be handed straight back rather than discarded.
func formValues(r *http.Request) map[string]string {
	form := map[string]string{}
	for _, name := range []string{"target_url", "slug", "suggested", "notes", "expiry", "expires_on"} {
		form[name] = strings.TrimSpace(r.PostFormValue(name))
	}
	return form
}

func (a *App) handleCreate(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	now := time.Now().UTC()

	form := formValues(r)

	target, err := a.normaliseTarget(form["target_url"])
	if err != nil {
		a.renderList(w, r, http.StatusBadRequest, form, formMessage(err))
		return
	}
	if err := checkNotes(form["notes"]); err != nil {
		a.renderList(w, r, http.StatusBadRequest, form, formMessage(err))
		return
	}

	// Validated as typed, so capitals are judged on their merits; stored under
	// the canonical form, so the link resolves however it is later typed.
	chosen := form["slug"]
	if msg := model.ValidateCustomSlug(chosen); msg != "" {
		a.renderList(w, r, http.StatusBadRequest, form, msg)
		return
	}
	slug := model.NormaliseSlug(chosen)

	expires, err := parseExpiry(form["expiry"], form["expires_on"], now)
	if err != nil {
		a.renderList(w, r, http.StatusBadRequest, form, formMessage(err))
		return
	}

	link := &model.Link{
		TargetURL:     target,
		Notes:         form["notes"],
		CreatedBy:     u.Username,
		CreatedByName: u.DisplayName,
		CreatedByMail: u.Email,
		CreatedAt:     now,
		ExpiresAt:     expires,
	}

	if slug != "" {
		link.Slug = slug
		link.Display = chosen
		if err := a.store.CreateLink(r.Context(), link); err != nil {
			if errors.Is(err, store.ErrSlugTaken) {
				a.renderList(w, r, http.StatusConflict, form,
					"That name is already taken. Names are never reused, not even after a link is withdrawn, so please choose another.")
				return
			}
			slog.Error("create link", "err", err)
			a.renderError(w, r, http.StatusInternalServerError, "Something went wrong", "")
			return
		}
	} else {
		// The first try is the name the preview showed, so what is saved is what
		// was seen. It comes back from the browser, so it is taken only if it
		// has exactly the shape of a generated name. After that, and on the
		// astronomically unlikely collision, a fresh one is drawn rather than
		// failing.
		var lastErr error
		for attempt := 0; attempt < 8; attempt++ {
			link.Slug = model.GenerateSlug(a.cfg.SlugLength)
			if attempt == 0 && model.IsGeneratedSlug(form["suggested"], a.cfg.SlugLength) {
				link.Slug = form["suggested"]
			}
			link.Display = link.Slug
			lastErr = a.store.CreateLink(r.Context(), link)
			if lastErr == nil {
				break
			}
			if !errors.Is(lastErr, store.ErrSlugTaken) {
				slog.Error("create link", "err", lastErr)
				a.renderError(w, r, http.StatusInternalServerError, "Something went wrong", "")
				return
			}
		}
		if lastErr != nil {
			a.renderError(w, r, http.StatusInternalServerError, "Could not allocate a short link",
				"Please try again.")
			return
		}
	}

	http.Redirect(w, r, "/manage/links/"+url.PathEscape(link.Slug)+"?created", http.StatusSeeOther)
}

func (a *App) handleDetail(w http.ResponseWriter, r *http.Request) {
	link, ok := a.linkForRequest(w, r)
	if !ok {
		return
	}
	a.renderDetail(w, r, http.StatusOK, link, nil, "")
}

// renderDetail draws the link page, optionally with the edit form filled back
// in after a rejected change.
func (a *App) renderDetail(w http.ResponseWriter, r *http.Request, status int,
	link *model.Link, form map[string]string, formError string) {

	const window = 30
	hits, err := a.store.DailyHits(r.Context(), link.ID, window)
	if err != nil {
		slog.Warn("daily hits", "err", err)
	}
	series := dailySeries(hits, window, time.Now().UTC())

	shortURL := a.shortURL(link.Display)

	a.render(w, r, status, "link.html", map[string]any{
		"Title":    "Short link " + link.Display,
		"Link":     link,
		"ShortURL": shortURL,
		// Empty unless an external generator is configured, in which case the
		// page offers it beside the plain SVG drawn here.
		"QRGeneratorURL": a.cfg.Brand.QRGeneratorFor(shortURL),
		"Hits":           series,
		"MaxHits":        maxHits(series),
		"Now":            time.Now().UTC(),
		"MinExpiry":      time.Now().UTC().Format("2006-01-02"),
		"CanEdit":        a.mayEdit(userFrom(r.Context()), link),
		"Form":           form,
		"FormError":      formError,
		"BackURL":        "/manage/",
		"BackLabel":      "All links",
		// The result panel says what just happened, so the frame must not say
		// it again above the fold.
		"FlashInline": true,
	})
}

func (a *App) handleUpdate(w http.ResponseWriter, r *http.Request) {
	link, ok := a.linkForRequest(w, r)
	if !ok {
		return
	}
	u := userFrom(r.Context())
	now := time.Now().UTC()
	form := formValues(r)

	target, err := a.normaliseTarget(form["target_url"])
	if err != nil {
		a.renderDetail(w, r, http.StatusBadRequest, link, form, formMessage(err))
		return
	}
	if err := checkNotes(form["notes"]); err != nil {
		a.renderDetail(w, r, http.StatusBadRequest, link, form, formMessage(err))
		return
	}
	expires, err := parseExpiry(form["expiry"], form["expires_on"], now)
	if err != nil {
		a.renderDetail(w, r, http.StatusBadRequest, link, form, formMessage(err))
		return
	}

	var detail string
	if target != link.TargetURL {
		detail = "target: " + link.TargetURL + " -> " + target
	}

	link.TargetURL = target
	link.Notes = form["notes"]
	link.ExpiresAt = expires

	if err := a.store.UpdateLink(r.Context(), link, u.Username, detail); err != nil {
		slog.Error("update link", "err", err)
		a.renderError(w, r, http.StatusInternalServerError, "Something went wrong", "")
		return
	}
	http.Redirect(w, r, "/manage/links/"+url.PathEscape(link.Slug)+"?saved", http.StatusSeeOther)
}

func (a *App) handleDisable(w http.ResponseWriter, r *http.Request) { a.setDisabled(w, r, true) }
func (a *App) handleEnable(w http.ResponseWriter, r *http.Request)  { a.setDisabled(w, r, false) }

func (a *App) setDisabled(w http.ResponseWriter, r *http.Request, disabled bool) {
	link, ok := a.linkForRequest(w, r)
	if !ok {
		return
	}
	if err := a.store.SetDisabled(r.Context(), link, disabled, userFrom(r.Context()).Username); err != nil {
		slog.Error("set disabled", "err", err)
		a.renderError(w, r, http.StatusInternalServerError, "Something went wrong", "")
		return
	}

	marker := "?restored"
	if disabled {
		marker = "?withdrawn"
	}
	http.Redirect(w, r, "/manage/links/"+url.PathEscape(link.Slug)+marker, http.StatusSeeOther)
}

// handleDelete removes a link permanently. Admin only.
//
// The slug stays reserved afterwards: slug_history keeps a tombstone, so the
// name can never be handed out again pointing somewhere else.
func (a *App) handleDelete(w http.ResponseWriter, r *http.Request) {
	link, ok := a.linkForRequest(w, r)
	if !ok {
		return
	}
	if err := a.store.HardDelete(r.Context(), link, userFrom(r.Context()).Username); err != nil {
		slog.Error("hard delete", "err", err)
		a.renderError(w, r, http.StatusInternalServerError, "Something went wrong", "")
		return
	}
	http.Redirect(w, r, "/manage/?deleted="+url.QueryEscape(link.Display), http.StatusSeeOther)
}

func (a *App) handleSlugAvailable(w http.ResponseWriter, r *http.Request) {
	chosen := strings.TrimSpace(r.URL.Query().Get("slug"))
	resp := func(ok bool, reason string) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(struct {
			Available bool   `json:"available"`
			Reason    string `json:"reason"`
		}{ok, reason})
	}

	if chosen == "" {
		resp(true, "")
		return
	}
	if msg := model.ValidateCustomSlug(chosen); msg != "" {
		resp(false, msg)
		return
	}
	// Availability is a question about the name, not its spelling: asking for
	// "AnnualReport" must be refused once "annualreport" exists.
	free, err := a.store.SlugAvailable(r.Context(), model.NormaliseSlug(chosen))
	if err != nil {
		resp(false, "Could not check availability.")
		return
	}
	if !free {
		resp(false, "That name is already taken. Capitals do not make it a different name.")
		return
	}
	resp(true, "")
}

// handleExportCSV hands over the whole record, withdrawn and expired links
// included. It is what a successor system would be migrated from.
func (a *App) handleExportCSV(w http.ResponseWriter, r *http.Request) {
	links, err := a.store.AllLinks(r.Context())
	if err != nil {
		http.Error(w, "export failed", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Disposition",
		`attachment; filename="surl-links-`+time.Now().UTC().Format("20060102")+`.csv"`)

	if err := backup.ExportCSV(w, links); err != nil {
		// Too late for a status code; the response is already going out.
		slog.Error("export csv", "err", err)
	}
}

// --- feedback ---------------------------------------------------------------

// flash is the confirmation shown after an action that changed something.
//
// Creating a link was the weakest moment in the interface: it redirected to the
// detail page with nothing to say anything had happened. Each message uses the
// same verb as the button that caused it, so "Withdraw this link" produces
// "Withdrawn" rather than a differently-worded surprise.
type flash struct {
	Text string
	Tone string // "good" or "warn"
}

// flashFor maps a redirect marker to a fixed message.
//
// Nothing from the request is ever echoed, so no caller can put words on the
// page. The one exception is a slug, and only when it looks like one.
func flashFor(r *http.Request) *flash {
	q := r.URL.Query()
	switch {
	case q.Has("created"):
		return &flash{Text: "Created. Copy the short link below.", Tone: "good"}
	case q.Has("saved"):
		return &flash{Text: "Saved. The change is live for everyone who has the link.", Tone: "good"}
	case q.Has("withdrawn"):
		return &flash{Text: "Withdrawn. Anyone following it is now told it is no longer active.", Tone: "warn"}
	case q.Has("restored"):
		return &flash{Text: "Back in service.", Tone: "good"}
	case q.Has("deleted"):
		name := strings.TrimSpace(q.Get("deleted"))
		if model.ValidateCustomSlug(name) != "" {
			return &flash{Text: "Deleted. The name stays reserved.", Tone: "warn"}
		}
		return &flash{Text: "Deleted " + name + ". The name stays reserved and can never be reused.", Tone: "warn"}
	}
	return nil
}

// --- helpers ----------------------------------------------------------------

// linkForRequest loads the link named in the path and checks that the caller
// may see it.
//
// Reading is gated the same as writing. The page shows the notes, the
// creator's name and address and the visit counts, none of which is anyone
// else's business — the listing already shows each person only their own
// links, and a page that could be reached by typing a name into the address
// bar would quietly undo that.
func (a *App) linkForRequest(w http.ResponseWriter, r *http.Request) (*model.Link, bool) {
	slug := model.NormaliseSlug(r.PathValue("slug"))
	link, err := a.store.BySlug(r.Context(), slug)
	if errors.Is(err, store.ErrNotFound) {
		a.renderError(w, r, http.StatusNotFound, "Unknown short link",
			"There is no short link with that name.")
		return nil, false
	}
	if err != nil {
		slog.Error("load link", "slug", slug, "err", err)
		a.renderError(w, r, http.StatusInternalServerError, "Something went wrong", "")
		return nil, false
	}

	u := userFrom(r.Context())
	if !a.mayEdit(u, link) {
		a.renderError(w, r, http.StatusForbidden, "Not your short link",
			"Only the person who created a short link, or an administrator, can see or change it.")
		return nil, false
	}
	return link, true
}

func (a *App) mayEdit(u model.User, l *model.Link) bool {
	return u.IsAdmin || (u.Username != "" && u.Username == l.CreatedBy)
}

// shortURL builds the public URL for a slug.
//
// It is always derived from configuration and NEVER from the request's Host
// header. Host-header poisoning in a URL shortener would mint QR codes pointing
// at somebody else's domain, and a printed QR code cannot be recalled.
func (a *App) shortURL(slug string) string {
	return a.cfg.BaseURL + "/" + slug
}

// safeNext keeps the post-login redirect inside the backend.
//
// Anything else — an absolute URL, a protocol-relative //evil.example, a path
// outside /manage/ — is discarded. An open redirect on the sign-in page of a
// URL shortener would be a particularly bad joke.
//
// The prefix is checked on the cleaned path, not the one that arrived:
// "/manage/../abc" starts with /manage/, but http.Redirect and the browser both
// resolve it to /abc, which is a short link and can send anyone anywhere. A
// percent-encoded dot is refused outright, because browsers resolve "%2e%2e"
// as ".." too and path.Clean does not.
func safeNext(next string) string {
	const fallback = "/manage/"
	if next == "" || strings.HasPrefix(next, "//") ||
		strings.Contains(strings.ToLower(next), "%2e") {
		return fallback
	}
	for i := 0; i < len(next); i++ {
		if c := next[i]; c == '\\' || c < 0x20 || c == 0x7f {
			return fallback
		}
	}

	p, query, hasQuery := strings.Cut(next, "?")
	cleaned := path.Clean(p)
	if strings.HasSuffix(p, "/") && cleaned != "/" {
		cleaned += "/"
	}
	if !strings.HasPrefix(cleaned, "/manage/") {
		return fallback
	}
	if hasQuery {
		cleaned += "?" + query
	}
	return cleaned
}

// userError is a refusal written for the person who submitted the form, and
// the only kind of error a form handler puts on the page.
//
// Keeping it a distinct type is what stops an internal error — a driver
// message, a stack of wrapped causes — from being rendered as if it were
// advice. formMessage makes the distinction; the helpers below only ever
// produce this type.
type userError string

func (e userError) Error() string { return string(e) }

// formMessage returns the text a rejected form should show. Anything that is
// not a userError is a bug or an outage, logged and answered generically.
func formMessage(err error) string {
	var ue userError
	if errors.As(err, &ue) {
		return string(ue)
	}
	slog.Error("form handler returned a non-user error", "err", err)
	return "Something went wrong. Please try again."
}

// schemeRe matches an address that already says which scheme it uses.
// Anything else is taken to be a bare web address and given https — including
// "example.org/?next=https://x", which merely contains "://" further along.
var schemeRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*://`)

// normaliseTarget validates and cleans a destination URL.
func (a *App) normaliseTarget(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", userError("Please enter the address the short link should point to.")
	}
	if len(raw) > 4096 {
		return "", userError("That address is too long (the limit is 4096 characters).")
	}
	// The schema rejects this too, but catching it here means the person gets
	// an explanation instead of a constraint violation.
	if strings.ContainsAny(raw, " \t\r\n") {
		return "", userError("That address contains a space. Please check it and try again.")
	}

	// A bare "example.org/page" is what people paste; assume https.
	if !schemeRe.MatchString(raw) {
		raw = "https://" + raw
	}

	u, err := url.Parse(raw)
	if err != nil {
		return "", userError("That does not look like a valid web address.")
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return "", userError(fmt.Sprintf(
			"Short links can only point to http:// or https:// addresses, not %s://.", u.Scheme))
	}
	if u.Host == "" {
		return "", userError("That address is missing a host name.")
	}
	// https://www.bank.example@evil.example/ goes to evil.example. A user name
	// in a destination has no honest use in a short link, and it is the classic
	// way of disguising where a link really leads.
	if u.User != nil {
		return "", userError("That address has a name and an @ in front of the host, which is a common way " +
			"of disguising where a link really goes. Please give the address without it.")
	}
	if a.isOwnHost(u.Hostname()) {
		return "", userError("A short link cannot point at this service itself: it would either loop " +
			"or hide one short link behind another.")
	}
	return u.String(), nil
}

// isOwnHost reports whether host is a name this service answers on.
func (a *App) isOwnHost(host string) bool {
	host = strings.TrimSuffix(host, ".")
	for _, origin := range []string{a.cfg.BaseURL, a.cfg.AdminBaseURL} {
		u, err := url.Parse(origin)
		if origin == "" || err != nil {
			continue
		}
		if strings.EqualFold(strings.TrimSuffix(u.Hostname(), "."), host) {
			return true
		}
	}
	return false
}

// maxNotesLen bounds the notes on a link: a few sentences for colleagues, not
// a document store. The textareas carry the same limit as maxlength.
const maxNotesLen = 2000

// checkNotes refuses notes too long to keep.
//
// Browsers submit a textarea's line breaks as CRLF but count each as one
// character against maxlength, so they are counted the same way here.
func checkNotes(notes string) error {
	if utf8.RuneCountInString(strings.ReplaceAll(notes, "\r\n", "\n")) > maxNotesLen {
		return userError(fmt.Sprintf("The notes are too long (the limit is %d characters).", maxNotesLen))
	}
	return nil
}

// parseExpiry turns the form's expiry choice into a timestamp.
func parseExpiry(choice, on string, now time.Time) (*time.Time, error) {
	add := func(d time.Duration) *time.Time {
		t := now.Add(d)
		return &t
	}
	switch choice {
	case "", "never":
		return nil, nil
	case "1h":
		return add(time.Hour), nil
	case "1d":
		return add(24 * time.Hour), nil
	case "1w":
		return add(7 * 24 * time.Hour), nil
	case "1m":
		return add(30 * 24 * time.Hour), nil
	case "1y":
		return add(365 * 24 * time.Hour), nil
	case "custom":
		if strings.TrimSpace(on) == "" {
			return nil, userError("Please pick a date, or choose \"never expires\".")
		}
		t, err := time.ParseInLocation("2006-01-02", on, time.UTC)
		if err != nil {
			return nil, userError("Please give the date as YYYY-MM-DD.")
		}
		// Expire at the end of the chosen day, which is what people mean.
		t = t.Add(24*time.Hour - time.Second)
		if !t.After(now) {
			return nil, userError("That date is in the past.")
		}
		return &t, nil
	default:
		// Only a form that was tampered with sends anything else, so this is
		// still worded for a person, without echoing what they sent.
		return nil, userError("Please choose one of the offered expiry options.")
	}
}

// dailySeries pads the recorded days out to a full window ending today.
//
// The store only holds days that saw a visit, so a link used once would
// otherwise draw a single bar stretched across the whole chart, which reads as
// "busy every day" — the opposite of the truth. Empty days have to be drawn as
// empty.
func dailySeries(recorded []store.DailyHit, days int, now time.Time) []store.DailyHit {
	byDay := make(map[string]int64, len(recorded))
	for _, h := range recorded {
		byDay[h.Day] = h.Hits
	}

	series := make([]store.DailyHit, 0, days)
	for i := days - 1; i >= 0; i-- {
		day := now.AddDate(0, 0, -i).Format("2006-01-02")
		series = append(series, store.DailyHit{Day: day, Hits: byDay[day]})
	}
	return series
}

func maxHits(hits []store.DailyHit) int64 {
	var m int64 = 1
	for _, h := range hits {
		if h.Hits > m {
			m = h.Hits
		}
	}
	return m
}
