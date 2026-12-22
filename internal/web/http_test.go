package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tombreit/surl/internal/auth"
	"github.com/tombreit/surl/internal/config"
	"github.com/tombreit/surl/internal/model"
	"github.com/tombreit/surl/internal/store"
)

// newTestServer starts the real handler chain over a real database, with the
// development authentication backend standing in for Active Directory.
// newTestStore opens a real database in a temp directory, so the handler tests
// exercise the same SQL the service runs.
func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return st
}

func newTestServer(t *testing.T) (*httptest.Server, *http.Client) {
	return newTestServerWithStore(t, nil)
}

func newTestServerWithStore(t *testing.T, seed func(*store.Store)) (*httptest.Server, *http.Client) {
	return newTestServerWith(t, seed, config.Brand{})
}

// newTestServerWithBrand starts a server for an installation that has branded
// itself, which is how the optional configuration is exercised end to end.
func newTestServerWithBrand(t *testing.T, brand config.Brand) (*httptest.Server, *http.Client) {
	return newTestServerWith(t, nil, brand)
}

func newTestServerWith(t *testing.T, seed func(*store.Store), brand config.Brand) (*httptest.Server, *http.Client) {
	t.Helper()

	srv := httptest.NewUnstartedServer(http.NotFoundHandler())
	base := "http://" + srv.Listener.Addr().String()

	cfg := config.Config{
		BaseURL:       base,
		DataDir:       t.TempDir(),
		SecureCookies: false,
		SlugLength:    7,
		Brand:         brand,
	}
	st := newTestStore(t)
	if seed != nil {
		seed(st)
	}

	app, err := New(cfg, st, "")
	if err != nil {
		t.Fatal(err)
	}
	// With no directory configured, New chains the local accounts alone. Put
	// the stand-in directory after them, as production has the real one.
	app.auth = auth.Chain{auth.NewLocal(st), testDirectory{}}
	srv.Config.Handler = app.Handler()
	srv.Start()
	t.Cleanup(srv.Close)

	jar, _ := cookiejar.New(nil)
	client := &http.Client{
		Jar: jar,
		// Inspect each redirect rather than following it.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return srv, client
}

// testPassword signs anyone in through testDirectory.
const testPassword = "test"

// testDirectory stands in for Active Directory: any username signs in with
// testPassword, and "alice" and "admin" are in the administrator group. As in
// the real one, an account also answers to its mail address, and the attempt
// is reserved under the account's own name before the password is looked at.
type testDirectory struct{}

func (testDirectory) Insecure() string { return "" }

func (testDirectory) Authenticate(_ context.Context, identifier, password string, reserve auth.Reserve) (model.User, error) {
	username, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(identifier)), "@")
	if username == "" || password == "" {
		return model.User{}, auth.ErrInvalidCredentials
	}
	if !reserve(username) {
		return model.User{}, auth.ErrTooManyAttempts
	}
	if password != testPassword {
		return model.User{}, auth.ErrInvalidCredentials
	}
	return model.User{
		Username:    username,
		DisplayName: username,
		Email:       username + "@example.invalid",
		IsAdmin:     username == "alice" || username == "admin",
	}, nil
}

func login(t *testing.T, srv *httptest.Server, c *http.Client, user string) {
	t.Helper()
	if got := tryLogin(t, srv, c, user, testPassword); got != http.StatusSeeOther {
		t.Fatalf("login returned %d, want 303", got)
	}
}

// tryLogin submits the sign-in form and returns the status code.
func tryLogin(t *testing.T, srv *httptest.Server, c *http.Client, user, password string) int {
	t.Helper()
	resp, err := c.PostForm(srv.URL+"/manage/login", url.Values{
		"username": {user}, "password": {password},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// TestFullJourney walks the path a real user takes.
func TestFullJourney(t *testing.T) {
	srv, c := newTestServer(t)
	login(t, srv, c, "alice")

	// Create a link.
	resp, err := c.PostForm(srv.URL+"/manage/links", url.Values{
		"target_url": {"https://www.example.org/a/very/long/address"},
		"notes":      {"printed on the foyer poster"},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("create returned %d, want 303", resp.StatusCode)
	}
	slug := slugFromLocation(t, resp)
	if slug == "" {
		t.Fatal("create did not return a slug")
	}

	// The redirect itself: a bare 302, no interstitial.
	resp, _ = c.Get(srv.URL + "/" + slug)
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Errorf("redirect returned %d, want 302", resp.StatusCode)
	}
	if got := resp.Header.Get("Location"); got != "https://www.example.org/a/very/long/address" {
		t.Errorf("redirect Location = %q", got)
	}
	if !strings.Contains(resp.Header.Get("Cache-Control"), "no-store") {
		t.Error("redirect is missing no-store, so an intermediary could cache it")
	}

	// Withdraw it, and confirm it reports 410 rather than vanishing.
	resp, _ = c.PostForm(srv.URL+"/manage/links/"+slug+"/disable", url.Values{})
	resp.Body.Close()

	resp, _ = c.Get(srv.URL + "/" + slug)
	resp.Body.Close()
	if resp.StatusCode != http.StatusGone {
		t.Errorf("withdrawn link returned %d, want 410 Gone", resp.StatusCode)
	}

	// A name that never existed is a plain 404.
	resp, _ = c.Get(srv.URL + "/neverexisted")
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown slug returned %d, want 404", resp.StatusCode)
	}
}

func TestUnauthenticatedCannotCreate(t *testing.T) {
	srv, c := newTestServer(t)

	resp, err := c.PostForm(srv.URL+"/manage/links", url.Values{
		"target_url": {"https://example.org"},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous create returned %d, want 401 — there must be no public create mode",
			resp.StatusCode)
	}
}

func TestCrossOriginPostIsRefused(t *testing.T) {
	srv, c := newTestServer(t)

	req, _ := http.NewRequest("POST", srv.URL+"/manage/login",
		strings.NewReader("username=alice&password="+testPassword))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Sec-Fetch-Site", "cross-site")

	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin POST returned %d, want 403", resp.StatusCode)
	}
}

// TestLoginNextIsNotAnOpenRedirect: an open redirect on the sign-in page of a
// URL shortener would be a particularly bad joke.
func TestLoginNextIsNotAnOpenRedirect(t *testing.T) {
	srv, c := newTestServer(t)

	for _, hostile := range []string{
		"https://evil.example",
		"//evil.example",
		"/etc/passwd",
		"http://evil.example/manage/",
		"/manage/\r\nX-Injected: 1",
		// Start with /manage/ but resolve to a short link, which redirects
		// anywhere.
		"/manage/../abc",
		"/manage/%2e%2e/abc",
		"/manage/%2E%2E/abc",
		"/manage/./../abc",
		"/manage/\t/../abc",
	} {
		resp, err := c.PostForm(srv.URL+"/manage/login", url.Values{
			"username": {"alice"}, "password": {testPassword}, "next": {hostile},
		})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()

		loc := resp.Header.Get("Location")
		if !strings.HasPrefix(loc, "/manage/") || strings.HasPrefix(loc, "//") {
			t.Errorf("next=%q redirected to %q, which leaves the backend", hostile, loc)
		}
	}
}

// TestSafeNextKeepsWhatIsHarmless: the cleaning must not break a real return
// address, trailing slash and query included.
func TestSafeNextKeepsWhatIsHarmless(t *testing.T) {
	for next, want := range map[string]string{
		"/manage/":                    "/manage/",
		"/manage/links/abc":           "/manage/links/abc",
		"/manage/links/abc/":          "/manage/links/abc/",
		"/manage/?scope=all&q=a/../b": "/manage/?scope=all&q=a/../b",
		"/manage/links/../links/abc":  "/manage/links/abc",
		"/manage/..":                  "/manage/",
		"/manage":                     "/manage/",
		"":                            "/manage/",
	} {
		if got := safeNext(next); got != want {
			t.Errorf("safeNext(%q) = %q, want %q", next, got, want)
		}
	}
}

// TestSecurityHeadersOnEveryResponse: the headers come from middleware, so a
// public response carries them as much as a backend page does.
func TestSecurityHeadersOnEveryResponse(t *testing.T) {
	srv, c := newTestServer(t)

	for _, p := range []string{"/healthz", "/manage/login", "/neverexisted"} {
		resp, err := c.Get(srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		h := resp.Header
		if !strings.Contains(h.Get("Content-Security-Policy"), "object-src 'none'") {
			t.Errorf("%s: CSP %q does not refuse plugins", p, h.Get("Content-Security-Policy"))
		}
		if h.Get("Cross-Origin-Opener-Policy") != "same-origin" {
			t.Errorf("%s: Cross-Origin-Opener-Policy = %q", p, h.Get("Cross-Origin-Opener-Policy"))
		}
		if !strings.Contains(h.Get("Permissions-Policy"), "camera=()") {
			t.Errorf("%s: Permissions-Policy = %q", p, h.Get("Permissions-Policy"))
		}
	}
}

// TestMissingAssetIsNotCachedForever: only a file that exists goes out under
// the immutable header.
func TestMissingAssetIsNotCachedForever(t *testing.T) {
	srv, c := newTestServer(t)

	resp, err := c.Get(srv.URL + assetURL("does-not-exist.css"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("a missing asset returned %d, want 404", resp.StatusCode)
	}
	if strings.Contains(resp.Header.Get("Cache-Control"), "immutable") {
		t.Errorf("a missing asset was marked %q", resp.Header.Get("Cache-Control"))
	}
}

// TestSigningInAgainEndsTheOldSession: the cookie a new sign-in replaces must
// not go on working for anyone who kept a copy of it.
func TestSigningInAgainEndsTheOldSession(t *testing.T) {
	srv, c := newTestServer(t)
	u, _ := url.Parse(srv.URL)

	login(t, srv, c, "alice")
	first := c.Jar.Cookies(u)

	// The sign-in form redirects a signed-in visitor, but a POST still signs in.
	login(t, srv, c, "alice")

	stale := newClient()
	stale.Jar.SetCookies(u, first)
	resp, err := stale.Get(srv.URL + "/manage/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || !strings.HasPrefix(resp.Header.Get("Location"), "/manage/login") {
		t.Errorf("the replaced session still works: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}

	if page := get(t, c, srv.URL+"/manage/"); !strings.Contains(page, "Your links") {
		t.Error("the new session does not work")
	}
}

// TestLoginLimiterCountsAttempts: an attempt counts from the moment it is
// made, a refused one leaves nothing behind on any key, and a released or
// aged-out one is gone.
func TestLoginLimiterCountsAttempts(t *testing.T) {
	l := newLoginLimiter()
	now := time.Now().UTC()

	for range l.maxPerAccount {
		if !l.Attempt([]string{"user:bob", "ip:192.0.2.1"}, now) {
			t.Fatal("an attempt under the limit was refused")
		}
	}
	if l.Attempt([]string{"user:bob", "ip:192.0.2.2"}, now) {
		t.Errorf("%d attempts did not block the account", l.maxPerAccount)
	}

	// The address has a higher limit of its own, used up here without naming
	// an account.
	for range l.maxPerAddress - l.maxPerAccount {
		if !l.Attempt([]string{"ip:192.0.2.1"}, now) {
			t.Fatal("an address was refused under its limit")
		}
	}

	// Refused on the address, so the made-up usernames must not be stored:
	// otherwise they would grow the map one request at a time.
	for i := range 1000 {
		if l.Attempt([]string{fmt.Sprintf("user:made-up-%d", i), "ip:192.0.2.1"}, now) {
			t.Fatal("an attempt from a blocked address was allowed")
		}
	}
	if n := len(l.attempts); n != 2 {
		t.Fatalf("refused attempts left %d keys in the limiter, want the 2 real ones", n)
	}

	// A released attempt no longer counts.
	l.Release([]string{"user:bob", "ip:192.0.2.1"}, now)
	if !l.Attempt([]string{"user:bob", "ip:192.0.2.3"}, now) {
		t.Error("a released attempt still counted")
	}

	if !l.Attempt([]string{"user:bob"}, now.Add(l.window+time.Second)) {
		t.Error("the key was still blocked after the window")
	}
}

// TestSuccessClearsTheAccountNotTheAddress: a correct password ends the count
// for that account, and gives the address back that one attempt only.
func TestSuccessClearsTheAccountNotTheAddress(t *testing.T) {
	l := newLoginLimiter()
	start := time.Now().UTC()

	keys := []string{"user:bob", "account:bob", "ip:192.0.2.1"}
	for i := range 3 {
		if !l.Attempt(keys, start.Add(time.Duration(i)*time.Second)) {
			t.Fatal("an attempt under the limit was refused")
		}
	}
	l.Succeed(keys, start.Add(2*time.Second))

	for key, want := range map[string]int{"user:bob": 0, "account:bob": 0, "ip:192.0.2.1": 2} {
		if got := len(l.attempts[key]); got != want {
			t.Errorf("%s has %d attempts after a success, want %d", key, got, want)
		}
	}
}

// TestOwnSignInDoesNotRefillTheAddress: somebody with an account of their own
// must not be able to guess at everybody else's for ever by signing in as
// themselves in between.
func TestOwnSignInDoesNotRefillTheAddress(t *testing.T) {
	srv, c := newTestServer(t)
	limit := newLoginLimiter().maxPerAddress

	for i := range limit {
		if got := tryLogin(t, srv, c, fmt.Sprintf("victim-%d", i), "guess"); got != http.StatusUnauthorized {
			t.Fatalf("guess %d answered %d, want 401", i+1, got)
		}
		if i%4 == 3 && i+1 < limit {
			login(t, srv, c, "mallory")
		}
	}
	if got := tryLogin(t, srv, c, "one-more-victim", "guess"); got != http.StatusTooManyRequests {
		t.Fatalf("guess %d answered %d, want 429", limit+1, got)
	}
}

// TestEverySpellingSharesOneAccountLimit: an account reached by name and by
// mail address is one account, with one set of guesses.
func TestEverySpellingSharesOneAccountLimit(t *testing.T) {
	srv, c := newTestServer(t)

	for i := range newLoginLimiter().maxPerAccount {
		name := []string{"bob", "bob@example.invalid", "BOB@other.invalid"}[i%3]
		if got := tryLogin(t, srv, c, name, "guess"); got != http.StatusUnauthorized {
			t.Fatalf("guess %d as %q answered %d, want 401", i+1, name, got)
		}
	}
	// A spelling not used so far, and the right password: refused all the same,
	// because the password must not be tried any more.
	if got := tryLogin(t, srv, c, "bob@third.invalid", testPassword); got != http.StatusTooManyRequests {
		t.Fatalf("a new spelling of a blocked account answered %d, want 429", got)
	}
	// Somebody else on the same address is not affected.
	login(t, srv, c, "carol")
}

// TestAddressKeyCountsAnIPv6Network: one IPv6 client can pick any address in
// its /64, so the /64 is what is counted. IPv4 addresses stand for themselves.
func TestAddressKeyCountsAnIPv6Network(t *testing.T) {
	key := func(s string) string { return addressKey(netip.MustParseAddr(s)) }

	if key("2001:db8:0:1::1") != key("2001:db8:0:1:ffff::2") {
		t.Error("two addresses in one /64 are counted separately")
	}
	if key("2001:db8:0:1::1") == key("2001:db8:0:2::1") {
		t.Error("two different /64s are counted together")
	}
	if key("192.0.2.1") == key("192.0.2.2") {
		t.Error("two IPv4 addresses are counted together")
	}
}

// TestLoginLimiterHoldsUnderConcurrency: a burst for one account must not get
// more attempts than the limit because they all arrived before any had failed.
func TestLoginLimiterHoldsUnderConcurrency(t *testing.T) {
	l := newLoginLimiter()
	now := time.Now().UTC()

	var wg sync.WaitGroup
	var allowed atomic.Int32
	for i := range 200 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if l.Attempt([]string{"user:bob", fmt.Sprintf("ip:192.0.2.%d", i%250)}, now) {
				allowed.Add(1)
			}
		}()
	}
	wg.Wait()
	if got := int(allowed.Load()); got != l.maxPerAccount {
		t.Fatalf("%d concurrent attempts on one account got through, want %d", got, l.maxPerAccount)
	}
}

// TestLoginRefusesOverlongUsername: a username longer than any directory
// account is refused before it is used for anything, even with a password the
// directory would accept.
func TestLoginRefusesOverlongUsername(t *testing.T) {
	srv, c := newTestServer(t)

	resp, err := c.PostForm(srv.URL+"/manage/login", url.Values{
		"username": {strings.Repeat("a", maxUsernameLen+1)}, "password": {testPassword},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("overlong username returned %d, want 401", resp.StatusCode)
	}
}

func TestRejectsDangerousTargets(t *testing.T) {
	srv, c := newTestServer(t)
	login(t, srv, c, "alice")

	for _, target := range []string{
		"javascript:alert(1)",
		"data:text/html,<script>alert(1)</script>",
		"file:///etc/passwd",
		"https://example.org/a b",
		// A user name before an @ disguises where the link really goes.
		"https://user@example.org/",
		"https://www.bank.example@evil.example/login",
		"mailto:someone@example.org",
		// This service itself: a loop, or one short link hidden behind another.
		srv.URL + "/abc",
		strings.ToUpper(srv.URL) + "/abc",
	} {
		resp, err := c.PostForm(srv.URL+"/manage/links", url.Values{"target_url": {target}})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("target %q returned %d, want 400", target, resp.StatusCode)
		}
	}

	// A bare address with a "://" in its query is still a bare address.
	resp, err := c.PostForm(srv.URL+"/manage/links", url.Values{
		"target_url": {"example.org/?next=https://example.com/"},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Errorf("a bare address with a URL in its query returned %d, want 303", resp.StatusCode)
	}
}

func TestReservedSlugRefused(t *testing.T) {
	srv, c := newTestServer(t)
	login(t, srv, c, "alice")

	for _, slug := range []string{"manage", "static", "healthz", "qr", "p", "robots.txt"} {
		resp, err := c.PostForm(srv.URL+"/manage/links", url.Values{
			"target_url": {"https://example.org"}, "slug": {slug},
		})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("reserved slug %q was accepted (%d)", slug, resp.StatusCode)
		}
	}
}

// TestOwnerOnlyEditing: one person's link is not another's to change.
func TestOwnerOnlyEditing(t *testing.T) {
	srv, alice := newTestServer(t)
	login(t, srv, alice, "alice")

	resp, _ := alice.PostForm(srv.URL+"/manage/links", url.Values{
		"target_url": {"https://example.org/alices"},
	})
	resp.Body.Close()
	slug := slugFromLocation(t, resp)

	// bob is not an admin in the test directory.
	jar, _ := cookiejar.New(nil)
	bob := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	login(t, srv, bob, "bob")

	resp, _ = bob.PostForm(srv.URL+"/manage/links/"+slug, url.Values{
		"target_url": {"https://hijacker.example"},
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("another user edited the link (%d), want 403", resp.StatusCode)
	}

	// Only an admin may hard-delete.
	resp, _ = bob.PostForm(srv.URL+"/manage/links/"+slug+"/delete", url.Values{})
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("a non-admin deleted a link (%d), want 403", resp.StatusCode)
	}
}

// TestLinkPageIsOwnerOnly covers the read side of the same rule: the page
// shows the notes, the creator and the visit counts, so a name typed into the
// address bar must not open somebody else's link.
func TestLinkPageIsOwnerOnly(t *testing.T) {
	srv, carol := newTestServer(t)
	login(t, srv, carol, "carol") // not an admin

	resp, _ := carol.PostForm(srv.URL+"/manage/links", url.Values{
		"target_url": {"https://example.org/carols"},
		"notes":      {"internal: budget code 4711"},
	})
	resp.Body.Close()
	slug := slugFromLocation(t, resp)

	bob := newClient()
	login(t, srv, bob, "bob") // not an admin either
	resp, err := bob.Get(srv.URL + "/manage/links/" + slug)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("another user opened the link page (%d), want 403", resp.StatusCode)
	}
	if strings.Contains(string(body), "budget code") {
		t.Fatal("the notes leaked into the refusal page")
	}

	admin := newClient()
	login(t, srv, admin, "admin")
	resp, err = admin.Get(srv.URL + "/manage/links/" + slug)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("an administrator could not open the link page (%d)", resp.StatusCode)
	}

	resp, err = carol.Get(srv.URL + "/manage/links/" + slug)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("the owner could not open the link page (%d)", resp.StatusCode)
	}
}

// TestManageWithoutSlashRedirects: the backend's address, typed the way
// everyone types it, must not answer "Unknown short link".
func TestManageWithoutSlashRedirects(t *testing.T) {
	srv, c := newTestServer(t)
	resp, err := c.Get(srv.URL + "/manage")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMovedPermanently {
		t.Fatalf("GET /manage returned %d, want 301", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "/manage/" {
		t.Fatalf("Location = %q, want /manage/", loc)
	}
}

// TestHeadIsNotAVisit: link checkers and mail scanners ask with HEAD, and they
// must neither be refused nor counted as people.
func TestHeadIsNotAVisit(t *testing.T) {
	st := newTestStore(t)
	app, err := New(config.Config{BaseURL: "http://short.test", DataDir: t.TempDir(), SlugLength: 7}, st, "")
	if err != nil {
		t.Fatal(err)
	}
	link := &model.Link{Slug: "abc2345", TargetURL: "https://example.org/", CreatedBy: "alice",
		CreatedAt: time.Now().UTC()}
	if err := st.CreateLink(context.Background(), link); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(app.Handler())
	defer srv.Close()
	c := newClient()

	resp, err := c.Head(srv.URL + "/abc2345")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "https://example.org/" {
		t.Fatalf("HEAD answered %d %q, want 302 to the destination", resp.StatusCode, resp.Header.Get("Location"))
	}
	if n := len(app.hits.ch); n != 0 {
		t.Fatalf("a HEAD was counted as a visit (%d buffered)", n)
	}

	resp, err = c.Get(srv.URL + "/abc2345")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if n := len(app.hits.ch); n != 1 {
		t.Fatalf("a GET was not counted as a visit (%d buffered)", n)
	}
}

// TestTemplateErrorIsA500: a page is rendered into a buffer before anything is
// sent, so a template that fails halfway produces an error page rather than a
// 200 with half a page.
func TestTemplateErrorIsA500(t *testing.T) {
	st := newTestStore(t)
	app, err := New(config.Config{BaseURL: "http://short.test", DataDir: t.TempDir(), SlugLength: 7}, st, "")
	if err != nil {
		t.Fatal(err)
	}
	// Fails at execution, not at parse: a function returning an error aborts
	// the template halfway through, after "before" has been produced.
	app.tmpl["broken.html"] = template.Must(template.New("broken.html").
		Funcs(template.FuncMap{"boom": func() (string, error) { return "", errors.New("boom") }}).
		Parse(`<p>before</p>{{ boom }}<p>after</p>`))

	rec := httptest.NewRecorder()
	app.render(rec, httptest.NewRequest(http.MethodGet, "/x", nil), http.StatusOK, "broken.html", nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "before") {
		t.Fatal("part of the broken page was sent")
	}
	if !strings.Contains(rec.Body.String(), "Something went wrong") {
		t.Fatal("the branded error page was not rendered instead")
	}
}

// TestBackendPagesAreNotCached: the backend shows notes, names and addresses;
// the public pages show nothing worth withholding from a cache.
func TestBackendPagesAreNotCached(t *testing.T) {
	srv, c := newTestServer(t)

	resp, err := c.Get(srv.URL + "/manage/login")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Errorf("sign-in page Cache-Control = %q, want no-store", cc)
	}

	login(t, srv, c, "alice")
	resp, err = c.Get(srv.URL + "/manage/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Errorf("list page Cache-Control = %q, want no-store", cc)
	}
	resp, err = c.Get(srv.URL + "/manage/export.csv")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Errorf("CSV export Cache-Control = %q, want no-store", cc)
	}

	resp, err = newClient().Get(srv.URL + "/neverexisted")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if cc := resp.Header.Get("Cache-Control"); cc != "" {
		t.Errorf("public 404 page Cache-Control = %q, want none", cc)
	}
}

// TestSlugAvailabilityIsJSON decodes the answer with a real JSON parser, so a
// message with a character outside ASCII cannot quietly break the live check.
func TestSlugAvailabilityIsJSON(t *testing.T) {
	srv, c := newTestServer(t)
	login(t, srv, c, "alice")

	for _, slug := range []string{"free-name", "manage", "1"} {
		resp, err := c.Get(srv.URL + "/manage/api/slug-available?slug=" + slug)
		if err != nil {
			t.Fatal(err)
		}
		var got struct {
			Available bool   `json:"available"`
			Reason    string `json:"reason"`
		}
		err = json.NewDecoder(resp.Body).Decode(&got)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("slug %q: answer is not JSON: %v", slug, err)
		}
		if got.Available != (slug == "free-name") {
			t.Errorf("slug %q: available = %v, reason %q", slug, got.Available, got.Reason)
		}
		if !got.Available && got.Reason == "" {
			t.Errorf("slug %q: refused without a reason", slug)
		}
	}
}

// TestFormFieldsComeFromTheBodyOnly: a value hung on the query string must not
// stand in for a field the form did not send.
func TestFormFieldsComeFromTheBodyOnly(t *testing.T) {
	srv, c := newTestServer(t)
	login(t, srv, c, "alice")

	resp, err := c.PostForm(srv.URL+"/manage/links?target_url=https://example.org/from-query", url.Values{})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("create with the address only in the query string returned %d, want 400", resp.StatusCode)
	}
	if !strings.Contains(string(body), "Please enter the address") {
		t.Fatal("the form was not told the address is missing")
	}
}

// TestFormMessageNeverEchoesInternalErrors: only a userError reaches the page.
func TestFormMessageNeverEchoesInternalErrors(t *testing.T) {
	if got := formMessage(userError("Please try a shorter name.")); got != "Please try a shorter name." {
		t.Errorf("user error was rewritten: %q", got)
	}
	internal := fmt.Errorf("sqlite: %w", errors.New("database is locked (5)"))
	if got := formMessage(internal); strings.Contains(got, "sqlite") || strings.Contains(got, "locked") {
		t.Errorf("internal error reached the page: %q", got)
	}
	// A tampered expiry choice is a user error too, worded without echoing.
	if _, err := parseExpiry("<script>", "", time.Now()); err == nil || strings.Contains(err.Error(), "<script>") {
		t.Errorf("tampered expiry option: %v", err)
	}
}

// TestPanicBecomesA500 proves a handler that blows up produces a logged,
// branded error page rather than a dropped connection.
func TestPanicBecomesA500(t *testing.T) {
	st := newTestStore(t)
	app, err := New(config.Config{BaseURL: "http://short.test", DataDir: t.TempDir(), SlugLength: 7}, st, "")
	if err != nil {
		t.Fatal(err)
	}
	boom := app.logging(app.recoverPanics(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("something unforeseen")
	})))
	rec := httptest.NewRecorder()
	boom.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/manage/", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "Something went wrong") {
		t.Fatal("the branded error page was not rendered")
	}

	// A panic after the response has started cannot be turned into a 500, and
	// must not be turned into a second header either.
	late := app.logging(app.recoverPanics(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("partial"))
		panic("mid-write")
	})))
	rec = httptest.NewRecorder()
	late.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "partial" {
		t.Fatalf("a mid-write panic altered the response: %d %q", rec.Code, rec.Body.String())
	}
}

func TestQRIsPublic(t *testing.T) {
	srv, c := newTestServer(t)
	login(t, srv, c, "alice")

	resp, _ := c.PostForm(srv.URL+"/manage/links", url.Values{
		"target_url": {"https://example.org/public"},
	})
	resp.Body.Close()
	slug := slugFromLocation(t, resp)

	// A fresh client with no session at all.
	anon := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}

	resp, err := anon.Get(srv.URL + "/qr/" + slug + ".svg")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("QR returned %d to an anonymous caller, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "image/svg+xml") {
		t.Errorf("QR Content-Type = %q", ct)
	}

}

// TestPreviewPageIsGone: the /p/ interstitial was removed, but the prefix stays
// reserved so it can never be handed out as somebody's short link.
func TestPreviewPageIsGone(t *testing.T) {
	srv, c := newTestServer(t)
	login(t, srv, c, "alice")

	resp, _ := c.PostForm(srv.URL+"/manage/links", url.Values{
		"target_url": {"https://example.org/gone"},
	})
	resp.Body.Close()
	slug := slugFromLocation(t, resp)

	resp, err := c.Get(srv.URL + "/p/" + slug)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("the removed preview page answered %d, want 404", resp.StatusCode)
	}

	if !model.IsReserved("p") {
		t.Error(`"p" is no longer reserved; it could be issued as a slug and resurrect the old prefix`)
	}
}

// TestReservedCoversEveryRoute is the guarantee that keeps the two zones from
// drifting: every first path segment the mux owns must be unavailable as a
// slug, or a link with that name would be silently unreachable.
func TestReservedCoversEveryRoute(t *testing.T) {
	app := &App{}
	for first := range app.routePrefixes() {
		if !model.IsReserved(first) {
			t.Errorf("a route owns the name %q, but it is not in the Reserved set: "+
				"a link called %q would be unreachable", first, first)
		}
	}
}

// TestReservedSlugsInUse covers the other direction: a name reserved after a
// link already had it. Such links are made here directly through the store,
// which does not validate, because the interface would refuse them — exactly
// as it would refuse them today, but not on the day they were created.
func TestReservedSlugsInUse(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	for _, slug := range []string{"healthz", "docs", "annual-report"} {
		if err := st.CreateLink(ctx, &model.Link{
			Slug: slug, TargetURL: "https://example.org/" + slug,
			CreatedBy: "alice", CreatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
	}

	app := &App{store: st}
	shadowed, atRisk, err := app.reservedSlugsInUse(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// /healthz is a real route, so that link cannot be reached at all.
	if !slices.Equal(shadowed, []string{"healthz"}) {
		t.Errorf("shadowed = %v, want [healthz]", shadowed)
	}
	// "docs" is reserved but has no route: it still works, for now.
	if !slices.Equal(atRisk, []string{"docs"}) {
		t.Errorf("atRisk = %v, want [docs]", atRisk)
	}
}

// TestBackendRoutesAreAllUnderManage is what makes a single <Location> block in
// the reverse proxy sufficient to gate the whole administrative interface.
//
// The documented rule is LocationMatch "^/manage(/|$)": everything beneath the
// prefix, plus the bare prefix itself, which only redirects to the slash form.
func TestBackendRoutesAreAllUnderManage(t *testing.T) {
	app := &App{}
	for _, rt := range app.routes() {
		pattern := rt.pattern
		if i := strings.IndexByte(pattern, ' '); i >= 0 {
			pattern = pattern[i+1:]
		}
		switch rt.zone {
		case zoneBackend:
			if pattern != "/manage" && !strings.HasPrefix(pattern, "/manage/") {
				t.Errorf("backend route %q is outside /manage/, so the proxy's IP gate would not cover it",
					rt.pattern)
			}
		case zonePublic:
			if strings.HasPrefix(pattern, "/manage/") {
				t.Errorf("public route %q sits under /manage/ and would be blocked by the IP gate",
					rt.pattern)
			}
		}
	}
}

// TestAssetsAreServedUnderAHashedPath covers the caching contract.
//
// Assets go out with a one-year immutable cache, which is only safe because the
// path carries a content hash. The JavaScript is a set of ES modules importing
// each other by relative path, so they must resolve under that same hashed
// directory — a "?v=" query string could not do this, since it cannot be
// attached to a static import specifier.
func TestAssetsAreServedUnderAHashedPath(t *testing.T) {
	srv, c := newTestServer(t)

	entry := assetURL("surl.js")
	if !strings.HasPrefix(entry, "/static/") || strings.Contains(entry, "?") {
		t.Fatalf("asset URL %q is not a hashed path", entry)
	}

	resp, err := c.Get(srv.URL + entry)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("entry module returned %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Errorf("Content-Type = %q; a module served as anything else is refused by the browser", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Errorf("Cache-Control = %q, want an immutable cache", cc)
	}

	// Every module the entry point imports must resolve under the same hashed
	// directory, or a redeploy would leave a page mixing old and new files.
	dir := entry[:strings.LastIndex(entry, "/")+1]
	imports := regexp.MustCompile(`from "\./([^"]+)"`).FindAllStringSubmatch(string(body), -1)
	if len(imports) == 0 {
		t.Fatal("the entry module imports nothing; this test is no longer checking anything")
	}
	for _, m := range imports {
		r, err := c.Get(srv.URL + dir + m[1])
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Errorf("imported module %q returned %d from %s", m[1], r.StatusCode, dir)
		}
	}

	// The stylesheet must change URL when it changes, or browsers would hold a
	// year-old copy.
	if assetURL("surl.css") == assetURL("surl.js") {
		t.Error("two different assets produced the same URL")
	}
}

// TestRejectedCreateKeepsWhatWasTyped: a refused submission must come back as
// the form, not a dead-end error page.
//
// Some rejections cannot be predicted — a name retired years ago is still
// reserved — so this path will be hit however good the instant validation is.
// Making someone retype a destination and a note to learn that is a
// poor way to report it.
func TestRejectedCreateKeepsWhatWasTyped(t *testing.T) {
	srv, c := newTestServer(t)
	login(t, srv, c, "alice")

	// Take a name, then withdraw and delete it, so it is reserved but gone.
	resp, err := c.PostForm(srv.URL+"/manage/links", url.Values{
		"target_url": {"https://example.org/first"},
		"slug":       {"retired"},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	resp, _ = c.PostForm(srv.URL+"/manage/links/retired/delete", url.Values{})
	resp.Body.Close()

	// Now try to reuse it, with real work typed alongside.
	const notes = "printed on the foyer poster"
	resp, err = c.PostForm(srv.URL+"/manage/links", url.Values{
		"target_url": {"https://example.org/second"},
		"slug":       {"retired"},
		"notes":      {notes},
	})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	page := string(body)

	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("reusing a retired name returned %d, want 409", resp.StatusCode)
	}
	for _, want := range []string{notes, "https://example.org/second", "retired"} {
		if !strings.Contains(page, want) {
			t.Errorf("the rejected form lost %q; the person would have to type it again", want)
		}
	}
	if !strings.Contains(page, "never reused") {
		t.Error("the response does not say why the name was refused")
	}
	// Everything needed is filled in, so the preview shows the real thing
	// rather than the placeholders of an empty form.
	if !strings.Contains(page, `data-preview-slug>retired<`) {
		t.Error("the preview of the rejected form does not show the name that was typed")
	}
	if !strings.Contains(page, `data-empty-text="…">https://example.org/second<`) {
		t.Error("the preview of the rejected form does not show the destination that was typed")
	}
	// The refused name is among the optional settings, which start folded
	// away; sent back, they must be open, or the field at fault is hidden.
	if !strings.Contains(page, `<details class="more" open>`) {
		t.Error("the optional settings came back folded, hiding the refused name")
	}
	// It must be the form, not an error page.
	if !strings.Contains(page, `action="/manage/links"`) {
		t.Error("the rejection did not come back as the create form")
	}
}

// TestRejectedEditKeepsWhatWasTyped is the same promise on the edit form.
func TestRejectedEditKeepsWhatWasTyped(t *testing.T) {
	srv, c := newTestServer(t)
	login(t, srv, c, "alice")

	resp, _ := c.PostForm(srv.URL+"/manage/links", url.Values{
		"target_url": {"https://example.org/original"},
	})
	resp.Body.Close()
	slug := slugFromLocation(t, resp)

	const notes = "a note worth keeping"
	resp, err := c.PostForm(srv.URL+"/manage/links/"+slug, url.Values{
		"target_url": {"javascript:alert(1)"}, // refused
		"notes":      {notes},
	})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	page := string(body)

	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("got %d, want 400", resp.StatusCode)
	}
	if !strings.Contains(page, notes) {
		t.Error("the rejected edit lost the notes that were typed alongside it")
	}
	// The stored destination must be untouched by a refused edit.
	stored, err := newTestStoreLink(t, srv, c, slug)
	if err != nil {
		t.Fatal(err)
	}
	if stored != "https://example.org/original" {
		t.Errorf("a refused edit changed the stored destination to %q", stored)
	}
}

// newTestStoreLink reads a link's current destination back off its detail page,
// which is where the stored value is shown.
func newTestStoreLink(t *testing.T, srv *httptest.Server, c *http.Client, slug string) (string, error) {
	t.Helper()
	resp, err := c.Get(srv.URL + "/manage/links/" + slug)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	m := regexp.MustCompile(`https://example\.org/\w+`).FindString(string(body))
	return m, nil
}

// TestCapabilityTiers pins down the two groups the directory distinguishes.
//
// Ordinary users — everyone under AUTH_LDAP_USERS_DN — may create links and
// manage the ones they created. Administrators — members of
// SURL_LDAP_ADMIN_GROUP — may list, edit and delete every link.
//
// In the test directory "alice" and "admin" are administrators and
// everyone else is not, which stands in for that group membership.
func TestCapabilityTiers(t *testing.T) {
	srv, admin := newTestServer(t)
	login(t, srv, admin, "alice") // an administrator

	bob := newClient()
	login(t, srv, bob, "bob") // an ordinary user

	// Each creates a link.
	resp, _ := bob.PostForm(srv.URL+"/manage/links", url.Values{
		"target_url": {"https://example.org/bobs"}, "notes": {"Bob link"},
	})
	resp.Body.Close()
	bobsSlug := slugFromLocation(t, resp)

	resp, _ = admin.PostForm(srv.URL+"/manage/links", url.Values{
		"target_url": {"https://example.org/alices"}, "notes": {"Alice link"},
	})
	resp.Body.Close()

	t.Run("an ordinary user sees only their own", func(t *testing.T) {
		page := get(t, bob, srv.URL+"/manage/")
		if !strings.Contains(page, "Bob link") {
			t.Error("bob cannot see his own link")
		}
		if strings.Contains(page, "Alice link") {
			t.Error("bob can see somebody else's link")
		}
	})

	t.Run("scope=all is ignored for an ordinary user", func(t *testing.T) {
		page := get(t, bob, srv.URL+"/manage/?scope=all")
		if strings.Contains(page, "Alice link") {
			t.Error("an ordinary user widened their own scope by asking for it")
		}
	})

	t.Run("an administrator can list everyone's", func(t *testing.T) {
		page := get(t, admin, srv.URL+"/manage/?scope=all")
		if !strings.Contains(page, "Bob link") || !strings.Contains(page, "Alice link") {
			t.Error("an administrator cannot see every link")
		}
	})

	t.Run("an administrator can edit and delete somebody else's", func(t *testing.T) {
		resp, err := admin.PostForm(srv.URL+"/manage/links/"+bobsSlug, url.Values{
			"target_url": {"https://example.org/corrected"},
		})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("an administrator could not edit another user's link (%d)", resp.StatusCode)
		}

		resp, _ = admin.PostForm(srv.URL+"/manage/links/"+bobsSlug+"/delete", url.Values{})
		resp.Body.Close()
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("an administrator could not delete another user's link (%d)", resp.StatusCode)
		}
	})
}

// TestLocalAdminSignsInAndIsMarked covers the break-glass account end to end,
// including that the interface says so on every page.
func TestLocalAdminSignsInAndIsMarked(t *testing.T) {
	srv, c := newTestServerWithStore(t, func(st *store.Store) {
		hash, err := auth.HashPassword("a break glass password")
		if err != nil {
			t.Fatal(err)
		}
		err = st.CreateLocalAdmin(context.Background(), model.LocalAdmin{
			Username:     "breakglass",
			DisplayName:  "Break Glass",
			PasswordHash: hash,
			CreatedAt:    time.Now().UTC(),
		})
		if err != nil {
			t.Fatal(err)
		}
	})

	resp, err := c.PostForm(srv.URL+"/manage/login", url.Values{
		"username": {"breakglass"}, "password": {"a break glass password"},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("the local account could not sign in (%d)", resp.StatusCode)
	}

	page := get(t, c, srv.URL+"/manage/")
	if !strings.Contains(page, "local account") {
		t.Error("the interface does not say this session bypassed the directory")
	}

	// It is an administrator, so the everyone scope is available.
	if resp, err := c.Get(srv.URL + "/manage/?scope=all"); err == nil {
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("the local account is not an administrator (%d)", resp.StatusCode)
		}
	}
}

// slugFromLocation reads the new link's name out of a redirect.
//
// Parses the URL rather than trimming a prefix: the redirect carries a marker
// like ?created so the page can confirm what happened, and a prefix trim would
// silently fold that into the slug.
func slugFromLocation(t *testing.T, resp *http.Response) string {
	t.Helper()
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("redirect Location %q is not a URL: %v", resp.Header.Get("Location"), err)
	}
	slug := path.Base(loc.Path)
	if slug == "" || slug == "." || slug == "/" {
		t.Fatalf("no slug in redirect Location %q", resp.Header.Get("Location"))
	}
	return slug
}

func newClient() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

func get(t *testing.T, c *http.Client, url string) string {
	t.Helper()
	resp, err := c.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return string(body)
}

// TestLiveSearchPartial covers the fragment the search box fetches as you type.
//
// It must be the results alone — sending the whole page back on every keystroke
// would rebuild the create form and throw away anything half-typed in it.
func TestLiveSearchPartial(t *testing.T) {
	srv, c := newTestServer(t)
	login(t, srv, c, "alice")

	for _, l := range []struct{ target, notes string }{
		{"https://example.org/annual", "Annual report"},
		{"https://example.org/other", "Something else"},
	} {
		resp, _ := c.PostForm(srv.URL+"/manage/links", url.Values{
			"target_url": {l.target}, "notes": {l.notes},
		})
		resp.Body.Close()
	}

	full := get(t, c, srv.URL+"/manage/")
	if !strings.Contains(full, "<form method=\"post\" action=\"/manage/links\">") {
		t.Fatal("the full page is missing the create form; the fixture is wrong")
	}

	partial := get(t, c, srv.URL+"/manage/?q=annual&partial=1")

	if strings.Contains(partial, "<html") || strings.Contains(partial, "Shorten a link") {
		t.Error("the partial returned the whole page, which would discard a half-typed form")
	}
	if !strings.Contains(partial, "Annual report") {
		t.Error("the partial does not contain the matching link")
	}
	if strings.Contains(partial, "Something else") {
		t.Error("the partial ignored the search term")
	}

	// A search with no matches still has to say so, rather than coming back blank.
	empty := get(t, c, srv.URL+"/manage/?q=zzznothing&partial=1")
	if !strings.Contains(empty, "Nothing matched") {
		t.Error("an empty result set produced no explanation")
	}

	// The same block is used in the page and in the fragment, so they agree.
	if !strings.Contains(full, "Annual report") {
		t.Error("the page and the fragment disagree about what a result looks like")
	}
}

// TestSortingThroughTheInterface checks the ordering reaches the page, survives
// the live-search partial, and cannot be steered by a hostile value.
func TestSortingThroughTheInterface(t *testing.T) {
	srv, c := newTestServer(t)
	login(t, srv, c, "alice")

	for i, note := range []string{"First link", "Second link", "Third link"} {
		resp, err := c.PostForm(srv.URL+"/manage/links", url.Values{
			"target_url": {fmt.Sprintf("https://example.org/%d", i)},
			"notes":      {note},
		})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("creating %q returned %d; the fixture is wrong", note, resp.StatusCode)
		}
	}

	t.Run("the chosen order is reflected in the control", func(t *testing.T) {
		page := get(t, c, srv.URL+"/manage/?sort=visits")
		if !strings.Contains(page, `value="visits" selected`) {
			t.Error("the sort control does not show the chosen order")
		}
		if !strings.Contains(page, "most visited first") {
			t.Error("the list does not say how it is ordered")
		}
	})

	t.Run("least used shows when a link was last followed", func(t *testing.T) {
		page := get(t, c, srv.URL+"/manage/?sort=unused")
		if !strings.Contains(page, "never used") {
			t.Error("the retirement view does not mark links nobody has followed")
		}
	})

	t.Run("the partial honours it too", func(t *testing.T) {
		partial := get(t, c, srv.URL+"/manage/?sort=visits&partial=1")
		if strings.Contains(partial, "<html") {
			t.Fatal("the partial returned a whole page")
		}
		if !strings.Contains(partial, "most visited first") {
			t.Error("searching while sorted lost the ordering")
		}
	})

	// A value from the query string must never reach the ORDER BY clause.
	t.Run("a hostile value falls back rather than failing", func(t *testing.T) {
		resp, err := c.Get(srv.URL + "/manage/?sort=" + url.QueryEscape("id; DROP TABLE links"))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("got %d; a stale or hostile sort should still show a list", resp.StatusCode)
		}
		if !strings.Contains(string(body), "First link") {
			t.Error("the list did not render")
		}
	})
}

// TestCustomSlugKeepsItsCapitals is the whole of the mixed-case bargain: the
// name is printed the way it was written, resolves however it is typed, and
// cannot be claimed twice by respelling it.
func TestCustomSlugKeepsItsCapitals(t *testing.T) {
	srv, c := newTestServer(t)
	login(t, srv, c, "alice")

	resp, err := c.PostForm(srv.URL+"/manage/links", url.Values{
		"target_url": {"https://example.org/annual"},
		"slug":       {"AnnualReport"},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("creating a capitalised name got %d, want 303", resp.StatusCode)
	}

	// The redirect goes to the canonical name; the page shows the chosen one.
	page := getBody(t, c, srv.URL+"/manage/links/annualreport")
	if !strings.Contains(page, "AnnualReport") {
		t.Error("the detail page does not show the name as it was typed")
	}

	// Whatever case a reader types, the short link resolves — that is what
	// keeps a name readable on a poster without becoming a trap.
	for _, typed := range []string{"AnnualReport", "annualreport", "ANNUALREPORT", "aNnUaLrEpOrT"} {
		anon := newClient()
		resp, err := anon.Get(srv.URL + "/" + typed)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusFound {
			t.Errorf("GET /%s answered %d, want a 302 redirect", typed, resp.StatusCode)
			continue
		}
		if got := resp.Header.Get("Location"); got != "https://example.org/annual" {
			t.Errorf("GET /%s redirected to %q", typed, got)
		}
	}

	// And the name is taken, however it is respelled.
	for _, again := range []string{"annualreport", "ANNUALreport", "AnnualReport"} {
		resp, err := c.PostForm(srv.URL+"/manage/links", url.Values{
			"target_url": {"https://example.org/hijack"},
			"slug":       {again},
		})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusConflict {
			t.Errorf("re-claiming the name as %q got %d, want 409", again, resp.StatusCode)
		}
	}
}

// TestSlugAvailabilityIgnoresCase mirrors the same rule in the live check that
// runs while the name is being typed.
func TestSlugAvailabilityIgnoresCase(t *testing.T) {
	srv, c := newTestServer(t)
	login(t, srv, c, "alice")

	resp, _ := c.PostForm(srv.URL+"/manage/links", url.Values{
		"target_url": {"https://example.org/taken"},
		"slug":       {"Jobs"},
	})
	resp.Body.Close()

	for _, ask := range []string{"jobs", "JOBS", "Jobs"} {
		body := getBody(t, c, srv.URL+"/manage/api/slug-available?slug="+ask)
		if !strings.Contains(body, `"available":false`) {
			t.Errorf("asking for %q said the name is free: %s", ask, body)
		}
	}

	body := getBody(t, c, srv.URL+"/manage/api/slug-available?slug=NotTakenYet")
	if !strings.Contains(body, `"available":true`) {
		t.Errorf("a free capitalised name was refused: %s", body)
	}
}

// TestQRGeneratorLinkIsOptional: the external generator appears only when the
// installation configures one, and carries the short link when it asks for it.
func TestQRGeneratorLinkIsOptional(t *testing.T) {
	srv, c := newTestServer(t)
	login(t, srv, c, "alice")

	resp, _ := c.PostForm(srv.URL+"/manage/links", url.Values{
		"target_url": {"https://example.org/qr"},
	})
	resp.Body.Close()
	slug := slugFromLocation(t, resp)

	if page := getBody(t, c, srv.URL+"/manage/links/"+slug); strings.Contains(page, "Print-ready QR code") {
		t.Error("the external QR generator was offered without one being configured")
	}

	// Now an installation that has one.
	srv2, c2 := newTestServerWithBrand(t, config.Brand{
		Name:           "SURL",
		QRGeneratorURL: "https://qr.example.org/make?data={url}",
	})
	login(t, srv2, c2, "alice")

	resp, _ = c2.PostForm(srv2.URL+"/manage/links", url.Values{
		"target_url": {"https://example.org/qr"},
	})
	resp.Body.Close()
	slug = slugFromLocation(t, resp)

	page := getBody(t, c2, srv2.URL+"/manage/links/"+slug)
	// Readable in the query, exactly as it would be typed.
	want := "https://qr.example.org/make?data=" + srv2.URL + "/" + slug
	if !strings.Contains(page, html.EscapeString(want)) {
		t.Errorf("the detail page does not link the external generator at %q", want)
	}
}

// TestForgivingSlugPaths: a short link that picked up a trailing slash, or the
// punctuation of the sentence around it, still resolves in any case, and
// anything else unknown gets the branded 404 rather than Go's plain text.
func TestForgivingSlugPaths(t *testing.T) {
	srv, c := newTestServer(t)
	login(t, srv, c, "alice")

	resp, _ := c.PostForm(srv.URL+"/manage/links", url.Values{
		"target_url": {"https://example.org/forgiving"},
	})
	resp.Body.Close()
	slug := slugFromLocation(t, resp)

	for _, p := range []string{"/" + slug + "/", "/" + slug + ".", "/" + strings.ToUpper(slug) + ")", "/" + slug + "%22"} {
		resp, err := c.Get(srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if loc := resp.Header.Get("Location"); resp.StatusCode != http.StatusFound || loc != "https://example.org/forgiving" {
			t.Errorf("%s answered %d → %q, want 302 to the destination", p, resp.StatusCode, loc)
		}
	}

	for _, p := range []string{"/a/b/c", "/nothing-here/"} {
		resp, err := c.Get(srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s answered %d, want 404", p, resp.StatusCode)
		}
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
			t.Errorf("%s: the 404 is not the branded page (Content-Type %q)", p, ct)
		}
	}
}

// TestReadiness: /healthz/ready answers from the database, and says so when it
// cannot.
func TestReadiness(t *testing.T) {
	srv, c := newTestServer(t)
	resp, err := c.Get(srv.URL + "/healthz/ready")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("ready answered %d with a working database, want 200", resp.StatusCode)
	}

	closed, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	closed.Close()
	a := &App{store: closed}
	rec := httptest.NewRecorder()
	a.handleReady(rec, httptest.NewRequest("GET", "/healthz/ready", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("ready answered %d with the database closed, want 503", rec.Code)
	}
}

// TestOversizedRequestsAreRefused: the sign-in form is unauthenticated, so a
// huge body is turned away before it is read into memory, and notes are
// bounded like every other field.
func TestOversizedRequestsAreRefused(t *testing.T) {
	srv, c := newTestServer(t)

	resp, err := c.PostForm(srv.URL+"/manage/login", url.Values{
		"username": {"alice"}, "password": {strings.Repeat("x", maxBodyBytes)},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("an oversized sign-in answered %d, want 413", resp.StatusCode)
	}

	login(t, srv, c, "alice")
	for n, want := range map[int]int{
		maxNotesLen:     http.StatusSeeOther,
		maxNotesLen + 1: http.StatusBadRequest,
	} {
		resp, err := c.PostForm(srv.URL+"/manage/links", url.Values{
			"target_url": {"https://example.org/notes"},
			"notes":      {strings.Repeat("n", n)},
		})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("notes of %d characters answered %d, want %d", n, resp.StatusCode, want)
		}
	}
}

// TestPublicPathsNeverParseAForm: the public half of the service takes no forms,
// so nothing a stranger posts there may reach the form parser. Both requests
// below are ones the parser would answer itself, with 413 and 400.
func TestPublicPathsNeverParseAForm(t *testing.T) {
	srv, c := newTestServer(t)

	for _, p := range []string{"/", "/abc", "/qr/abc", "/healthz", "/no/such/path"} {
		for name, req := range map[string]struct{ contentType, body string }{
			"oversized body":         {"application/x-www-form-urlencoded", "a=" + strings.Repeat("x", maxBodyBytes)},
			"malformed content type": {"application/x-www-form-urlencoded; =", "a=b"},
		} {
			resp, err := c.Post(srv.URL+p, req.contentType, strings.NewReader(req.body))
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusMethodNotAllowed {
				t.Errorf("POST %s with %s answered %d, want 405", p, name, resp.StatusCode)
			}
		}
	}
}

// TestPublicRoutesOnlyAnswerGET is what the test above rests on: a route that
// takes a form belongs in the backend, behind the proxy's network restriction.
func TestPublicRoutesOnlyAnswerGET(t *testing.T) {
	for _, rt := range (&App{}).routes() {
		if rt.zone == zonePublic && !strings.HasPrefix(rt.pattern, "GET ") {
			t.Errorf("public route %q accepts something other than GET", rt.pattern)
		}
	}
}

// TestVersionIsNotPublic: the footer names the running commit to somebody signed
// in, not to whoever tries an address or has only got as far as the sign-in page.
func TestVersionIsNotPublic(t *testing.T) {
	srv, c := newTestServer(t)
	const marker = `class="build"`

	for _, path := range []string{"/no-such-link", "/manage/login", "/manage/no-such-page"} {
		if page := get(t, c, srv.URL+path); strings.Contains(page, marker) {
			t.Errorf("%s names the version to somebody not signed in", path)
		}
	}
	resp, err := c.PostForm(srv.URL+"/manage/login", url.Values{"username": {"bob"}, "password": {"wrong"}})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	page, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("refused sign-in answered %d, want 401", resp.StatusCode)
	}
	if strings.Contains(string(page), marker) {
		t.Error("a refused sign-in names the version")
	}

	login(t, srv, c, "bob")
	for _, path := range []string{"/manage/", "/no-such-link"} {
		if page := get(t, c, srv.URL+path); !strings.Contains(page, marker) {
			t.Errorf("%s does not name the version to somebody signed in", path)
		}
	}
}

// TestRefusedSignInIsLogged: a refusal can be traced to an address and to the
// account it was aimed at, and never repeats what was typed, which may be a
// password.
func TestRefusedSignInIsLogged(t *testing.T) {
	srv, c := newTestServer(t)

	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	const typed = "bob@hunter2.invalid"
	for range newLoginLimiter().maxPerAccount {
		tryLogin(t, srv, c, typed, "guess")
	}
	tryLogin(t, srv, c, "bob", "guess")

	out := log.String()
	for _, want := range []string{
		`msg="sign-in refused" reason="invalid credentials" ip=127.0.0.1 account=bob`,
		`msg="sign-in refused" reason="rate limited" ip=127.0.0.1 account=bob`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the log lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "hunter2") {
		t.Errorf("the log repeats the name as typed:\n%s", out)
	}
}

// TestSessionTokenIsNotStored: the database holds only a hash of the session
// token, so a copy of it — and every nightly snapshot is one — holds nothing
// that works as a cookie.
func TestSessionTokenIsNotStored(t *testing.T) {
	var st *store.Store
	srv, c := newTestServerWithStore(t, func(s *store.Store) { st = s })
	login(t, srv, c, "alice")

	u, _ := url.Parse(srv.URL)
	var token string
	for _, ck := range c.Jar.Cookies(u) {
		if ck.Name == "surl_session" {
			token = ck.Value
		}
	}
	if token == "" {
		t.Fatal("no session cookie after signing in")
	}

	ctx := context.Background()
	now := time.Now().UTC()
	if _, err := st.LookupSession(ctx, token, now); err == nil {
		t.Error("the raw session token is stored in the database")
	}
	if user, err := st.LookupSession(ctx, tokenKey(token), now); err != nil || user.Username != "alice" {
		t.Errorf("the hashed token does not find the session: %v, %+v", err, user)
	}
}

// TestLegalLinksOnPublicPages: an imprint and a privacy notice, where they are
// configured, can be reached from the pages strangers see, a 404 included.
func TestLegalLinksOnPublicPages(t *testing.T) {
	notFound := func(c *http.Client, base string) string {
		t.Helper()
		resp, err := c.Get(base + "/no-such-link")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return string(body)
	}

	srv, c := newTestServerWithBrand(t, config.Brand{
		Name:       "SURL",
		PrivacyURL: "https://www.example.org/privacy",
		ImprintURL: "https://www.example.org/imprint",
	})
	page := notFound(c, srv.URL)
	for _, want := range []string{`href="https://www.example.org/privacy"`, `href="https://www.example.org/imprint"`} {
		if !strings.Contains(page, want) {
			t.Errorf("the 404 page has no %s", want)
		}
	}

	srv2, c2 := newTestServer(t)
	if strings.Contains(notFound(c2, srv2.URL), `class="legal"`) {
		t.Error("legal links were shown without being configured")
	}
}

// TestCreatedFlashIsShownWithTheLinkItself: the confirmation and the short link
// it is about are one panel, not a message floating above an unrelated page.
func TestCreatedFlashIsShownWithTheLinkItself(t *testing.T) {
	srv, c := newTestServer(t)
	login(t, srv, c, "alice")

	resp, _ := c.PostForm(srv.URL+"/manage/links", url.Values{
		"target_url": {"https://example.org/flash"},
	})
	resp.Body.Close()
	slug := slugFromLocation(t, resp)

	page := getBody(t, c, srv.URL+"/manage/links/"+slug+"?created")
	if strings.Contains(page, `class="flash`) {
		t.Error("the detail page still renders the standalone flash bar as well as the result panel")
	}
	if !strings.Contains(page, `class="result good"`) {
		t.Error("a freshly created link is not shown in a success-toned result panel")
	}
	// The short link has to be a link, opening in its own tab.
	if !strings.Contains(page, `id="short-url"`) || !strings.Contains(page, `target="_blank"`) {
		t.Error("the short URL is not rendered as a link that opens in a new tab")
	}
}

// getBody fetches a page and returns it as a string.
func getBody(t *testing.T, c *http.Client, url string) string {
	t.Helper()
	resp, err := c.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return string(body)
}

// TestPreviewedNameIsTheOneSaved covers the preview beside the create form: the
// random name it shows before saving is the name the link gets, and a name
// slipped in through the same field is not taken as it stands.
func TestPreviewedNameIsTheOneSaved(t *testing.T) {
	srv, c := newTestServer(t)
	login(t, srv, c, "alice")

	page := get(t, c, srv.URL+"/manage/")
	if !strings.Contains(page, `<details class="more">`) {
		t.Error("a fresh create form does not start with the optional settings folded")
	}
	m := regexp.MustCompile(`name="suggested" value="([^"]+)"`).FindStringSubmatch(page)
	if m == nil {
		t.Fatal("the create form carries no previewed name")
	}
	// Nothing has been filled in yet, so the preview holds a placeholder
	// where the name will go, and the name itself is not shown as if made.
	if !strings.Contains(page, `class="is-placeholder">…<`) {
		t.Error("an empty create form does not show a placeholder in the preview")
	}
	if strings.Contains(page, `data-preview-slug>`+m[1]+`<`) {
		t.Error("an empty create form already shows the name as if the link existed")
	}
	if !strings.Contains(page, `data-empty-text="…" class="is-empty">…<`) {
		t.Error("an empty create form does not show a placeholder for the destination")
	}
	// The button is only ever switched off by the script, so that a page
	// without scripting still has a button that works.
	if !strings.Contains(page, `<button type="submit" class="button-go" data-preview-go>Create link</button>`) {
		t.Error("the create button is not rendered enabled")
	}

	// The preview only shows the real name once the form is complete. A
	// custom expiry without a date is not complete, address or no address.
	resp, err := c.PostForm(srv.URL+"/manage/links", url.Values{
		"target_url": {"https://example.org/undated"},
		"suggested":  {m[1]},
		"expiry":     {"custom"},
	})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("a custom expiry without a date returned %d, want 400", resp.StatusCode)
	}
	if !strings.Contains(string(body), `class="is-placeholder">…<`) {
		t.Error("the form sent back for a missing date shows a name in the preview")
	}
	if !strings.Contains(string(body), `data-empty-text="…">https://example.org/undated<`) {
		t.Error("the form sent back for a missing date lost the destination from the preview")
	}

	resp, err = c.PostForm(srv.URL+"/manage/links", url.Values{
		"target_url": {"https://example.org/previewed"},
		"suggested":  {m[1]},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := slugFromLocation(t, resp); got != m[1] {
		t.Errorf("saved as %q, but the preview showed %q", got, m[1])
	}

	// Reserved, the wrong shape, or already taken: each is replaced by a
	// fresh random name rather than saved.
	for _, slipped := range []string{"metrics", "Not-Random", "abc", m[1]} {
		resp, err := c.PostForm(srv.URL+"/manage/links", url.Values{
			"target_url": {"https://example.org/slipped"},
			"suggested":  {slipped},
		})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("creating with suggested=%q returned %d, want 303", slipped, resp.StatusCode)
		}
		if got := slugFromLocation(t, resp); got == strings.ToLower(slipped) {
			t.Errorf("a suggested name of %q was saved as it stood", slipped)
		}
	}
}

// TestBrandNameBesideTaglineWithLogo: a logo takes the name's place in the
// mark cell, and the name moves in front of the tagline rather than vanishing.
func TestBrandNameBesideTaglineWithLogo(t *testing.T) {
	srv, c := newTestServer(t)
	if page := getBody(t, c, srv.URL+"/manage/login"); strings.Contains(page, `class="tagline-name"`) {
		t.Error("the name was repeated beside the tagline with no logo in its place")
	}

	srv2, c2 := newTestServerWithBrand(t, config.Brand{
		Name:        "Example Links",
		Tagline:     "Short links for the institute",
		LogoDataURI: "data:image/svg+xml;base64,PHN2Zy8+",
	})
	page := getBody(t, c2, srv2.URL+"/manage/login")
	if !strings.Contains(page, `<strong class="tagline-name" aria-hidden="true">Example Links</strong>Short links for the institute`) {
		t.Error("with a logo, the name does not appear in front of the tagline")
	}
}
