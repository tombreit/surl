package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/tombreit/surl/internal/model"
)

// newTestStore opens a real database in a temp directory.
//
// Deliberately a file and not :memory:, so WAL mode and the two-pool
// arrangement are actually exercised — an in-memory database would give each
// pool its own private copy and hide exactly the bugs this is meant to catch.
func newTestStore(t *testing.T) *Store {
	t.Helper()

	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	if err := st.Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	var mode string
	if err := st.rw.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(mode, "wal") {
		t.Fatalf("journal_mode = %q, want wal", mode)
	}
	return st
}

func testLink(slug, target string) *model.Link {
	return &model.Link{
		Slug:          slug,
		TargetURL:     target,
		CreatedBy:     "alice",
		CreatedByName: "Alice Example",
		CreatedAt:     time.Now().UTC(),
	}
}

// TestMigrationsAreIdempotent: migrate runs on every start, so running it twice
// must be a no-op rather than an error.
func TestMigrationsAreIdempotent(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	for i := 0; i < 3; i++ {
		if err := st.Migrate(); err != nil {
			t.Fatalf("migrate run %d: %v", i+1, err)
		}
	}

	var version int
	if err := st.rw.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version == 0 {
		t.Error("user_version is still 0 after migrating")
	}
}

// TestDowngradeIsRefused: a database written by a newer surl would be corrupted
// by an older binary, so it must be refused at startup rather than silently
// left alone.
func TestDowngradeIsRefused(t *testing.T) {
	st := newTestStore(t)

	var version int
	if err := st.rw.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}

	// Pretend a newer binary has been here: a schema version above what this
	// one ships.
	if _, err := st.rw.Exec(fmt.Sprintf("PRAGMA user_version = %d", version+1)); err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(); err == nil {
		t.Fatal("a database at a higher schema version was accepted")
	}
}

func TestLinkLifecycle(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()

	l := testLink("jobs", "https://example.org/jobs")
	if err := s.CreateLink(ctx, l); err != nil {
		t.Fatalf("create: %v", err)
	}
	if l.ID == 0 {
		t.Fatal("create did not set the id")
	}

	// A duplicate must be refused.
	if err := s.CreateLink(ctx, testLink("jobs", "https://elsewhere.example")); !errors.Is(err, ErrSlugTaken) {
		t.Fatalf("duplicate slug: got %v, want ErrSlugTaken", err)
	}

	got, err := s.BySlug(ctx, "jobs")
	if err != nil {
		t.Fatal(err)
	}
	if got.TargetURL != l.TargetURL || !got.Active(now) {
		t.Fatalf("round-trip mismatch: %+v", got)
	}

	// Edit the destination.
	got.TargetURL = "https://example.org/vacancies"
	got.Notes = "moved after the site relaunch"
	if err := s.UpdateLink(ctx, got, "alice", "target changed"); err != nil {
		t.Fatal(err)
	}
	got, _ = s.BySlug(ctx, "jobs")
	if got.TargetURL != "https://example.org/vacancies" {
		t.Errorf("edit did not persist: %q", got.TargetURL)
	}

	// Withdraw: still present, no longer active.
	if err := s.SetDisabled(ctx, got, true, "alice"); err != nil {
		t.Fatal(err)
	}
	got, _ = s.BySlug(ctx, "jobs")
	if !got.Disabled() || got.Active(now) {
		t.Error("withdrawn link is still active")
	}

	// Restore.
	if err := s.SetDisabled(ctx, got, false, "alice"); err != nil {
		t.Fatal(err)
	}
	got, _ = s.BySlug(ctx, "jobs")
	if got.Disabled() {
		t.Error("link did not come back into service")
	}
}

// TestSlugIsNeverReissued is the promise the whole design rests on: a printed
// short link must never start pointing somewhere else.
func TestSlugIsNeverReissued(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	l := testLink("poster", "https://example.org/original")
	if err := s.CreateLink(ctx, l); err != nil {
		t.Fatal(err)
	}

	// An admin retracts it completely.
	if err := s.HardDelete(ctx, l, "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BySlug(ctx, "poster"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("hard delete left the link behind: %v", err)
	}

	// The tombstone must survive, so the redirect can answer 410 rather than 404.
	retired, err := s.RetiredSlug(ctx, "poster")
	if err != nil || !retired {
		t.Fatalf("RetiredSlug = %v, %v; want true", retired, err)
	}

	// And the name must never be handed out again.
	if free, _ := s.SlugAvailable(ctx, "poster"); free {
		t.Fatal("a hard-deleted slug became available again")
	}
	if err := s.CreateLink(ctx, testLink("poster", "https://hijacker.example")); !errors.Is(err, ErrSlugTaken) {
		t.Fatalf("a retired slug was reissued: %v", err)
	}
}

func TestExpiry(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()

	past := now.Add(-time.Hour)
	future := now.Add(time.Hour)

	expired := testLink("gone", "https://example.org/a")
	expired.ExpiresAt = &past
	if err := s.CreateLink(ctx, expired); err != nil {
		t.Fatal(err)
	}

	live := testLink("here", "https://example.org/b")
	live.ExpiresAt = &future
	if err := s.CreateLink(ctx, live); err != nil {
		t.Fatal(err)
	}

	got, _ := s.BySlug(ctx, "gone")
	if !got.Expired(now) || got.Active(now) {
		t.Error("a link past its expiry is still active")
	}

	stored, _ := s.BySlug(ctx, "here")
	if !stored.Active(now) {
		t.Error("a link with a future expiry is not active")
	}

	// Both still exist: the CSV export carries expired links too, because a
	// successor system has to know the name was used.
	all, err := s.AllLinks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Errorf("AllLinks returned %d links, want both the expired and the live one", len(all))
	}
}

func TestSearchAcrossAllFields(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	a := testLink("aaa111", "https://example.org/annual-report")
	a.Notes = "printed on the foyer poster"
	if err := s.CreateLink(ctx, a); err != nil {
		t.Fatal(err)
	}

	b := testLink("bbb222", "https://other.example/thing")
	if err := s.CreateLink(ctx, b); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ name, query, want string }{
		{"by slug", "aaa1", "aaa111"},
		{"by destination", "annual-report", "aaa111"},
		{"by notes", "foyer", "aaa111"},
		{"case insensitive", "ANNUAL", "aaa111"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := s.ListLinks(ctx, ListOptions{Owner: "alice", Query: tc.query, Limit: 50})
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 1 || got[0].Slug != tc.want {
				t.Fatalf("query %q returned %d links, want just %s", tc.query, len(got), tc.want)
			}
		})
	}

	// LIKE wildcards in user input must be treated as literal text.
	got, err := s.ListLinks(ctx, ListOptions{Owner: "alice", Query: "%", Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("a search for %% matched %d links; wildcards must be escaped", len(got))
	}
}

func TestOwnershipScoping(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	mine := testLink("mine11", "https://example.org/1")
	if err := s.CreateLink(ctx, mine); err != nil {
		t.Fatal(err)
	}
	theirs := testLink("their1", "https://example.org/2")
	theirs.CreatedBy = "bob"
	if err := s.CreateLink(ctx, theirs); err != nil {
		t.Fatal(err)
	}

	own, _ := s.ListLinks(ctx, ListOptions{Owner: "alice", Limit: 50})
	if len(own) != 1 || own[0].Slug != "mine11" {
		t.Errorf("owner scope returned %d links, want only alice's", len(own))
	}

	all, _ := s.ListLinks(ctx, ListOptions{Owner: "alice", All: true, Limit: 50})
	if len(all) != 2 {
		t.Errorf("admin scope returned %d links, want both", len(all))
	}
}

func TestHitsAreAggregatedNotLogged(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	l := testLink("count1", "https://example.org/x")
	if err := s.CreateLink(ctx, l); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	var batch []Hit
	for i := 0; i < 25; i++ {
		batch = append(batch, Hit{LinkID: l.ID, Day: now.Format("2006-01-02"), At: now})
	}
	if err := s.RecordHits(ctx, batch); err != nil {
		t.Fatal(err)
	}

	got, _ := s.BySlug(ctx, "count1")
	if got.HitCount != 25 {
		t.Errorf("hit_count = %d, want 25", got.HitCount)
	}

	daily, err := s.DailyHits(ctx, l.ID, 30)
	if err != nil {
		t.Fatal(err)
	}
	// 25 visits must collapse into ONE row for the day, not 25 rows: there is
	// no per-click record, by design.
	if len(daily) != 1 || daily[0].Hits != 25 {
		t.Fatalf("daily aggregates = %+v, want a single row of 25", daily)
	}
}

func TestSessions(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()

	u := model.User{Username: "alice", DisplayName: "Alice", Email: "a@example.test", IsAdmin: true}
	if err := s.CreateSession(ctx, "token-live", u, now, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSession(ctx, "token-stale", u, now.Add(-2*time.Hour), now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}

	got, err := s.LookupSession(ctx, "token-live", now)
	if err != nil || got.Username != "alice" || !got.IsAdmin {
		t.Fatalf("live session lookup: %+v, %v", got, err)
	}

	if _, err := s.LookupSession(ctx, "token-stale", now); !errors.Is(err, ErrNotFound) {
		t.Error("an expired session was accepted")
	}

	// Logging out must actually revoke, which is the whole reason sessions are
	// server-side rather than signed cookies.
	if err := s.DeleteSession(ctx, "token-live"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LookupSession(ctx, "token-live", now); !errors.Is(err, ErrNotFound) {
		t.Error("session survived being deleted")
	}

	if n, err := s.GCSessions(ctx, now); err != nil || n != 1 {
		t.Errorf("GCSessions removed %d rows (%v), want 1", n, err)
	}
}

// TestSchemaRejectsBadTargets checks the database-level guards, which hold even
// if someone edits the file with the sqlite3 CLI.
func TestSchemaRejectsBadTargets(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	for _, tc := range []struct{ name, target string }{
		{"javascript scheme", "javascript:alert(1)"},
		{"data scheme", "data:text/html,<script>"},
		{"file scheme", "file:///etc/passwd"},
		{"contains a space", "https://example.org/a b"},
		{"contains a tab", "https://example.org/a\tb"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := s.CreateLink(ctx, testLink("t"+strings.ReplaceAll(tc.name, " ", "")[:5], tc.target))
			if err == nil {
				t.Fatalf("the schema accepted %q", tc.target)
			}
			// A bad value is not a name clash. Reporting it as one would send
			// the person looking for a link that does not exist.
			if errors.Is(err, ErrSlugTaken) {
				t.Fatalf("a CHECK violation on %q was reported as ErrSlugTaken", tc.target)
			}
		})
	}
}

// TestTableRebuildKeepsReferencingRows guards a trap in the migration runner.
//
// Anything SQLite's ALTER TABLE cannot express — dropping a column, changing a
// type, altering a constraint — is done as a table rebuild: create a new table,
// copy the rows, DROP the original, rename. Migrations bracket that with
// "PRAGMA foreign_keys = off", which is a SILENT NO-OP inside a transaction.
//
// link_hits_daily references links with ON DELETE CASCADE, so if enforcement
// were left on, dropping links mid-migration would quietly delete every visit
// count in the database. This runs exactly that shape of migration and checks
// the data is still there.
func TestTableRebuildKeepsReferencingRows(t *testing.T) {
	// Start from the real schema.
	store := newTestStore(t)
	rw := store.rw
	ctx := context.Background()

	l := testLink("rebuild", "https://example.org/rebuild")
	if err := store.CreateLink(ctx, l); err != nil {
		t.Fatal(err)
	}
	day := time.Now().UTC().Format("2006-01-02")
	if err := store.RecordHits(ctx, []Hit{{LinkID: l.ID, Day: day, At: time.Now().UTC()}}); err != nil {
		t.Fatal(err)
	}

	var before int
	if err := rw.QueryRow(`SELECT count(*) FROM link_hits_daily`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if before == 0 {
		t.Fatal("no hit rows to lose; the test would prove nothing")
	}

	// A rebuild of links, in the shape the shipped migrations use.
	rebuild := `
PRAGMA foreign_keys = off;
CREATE TABLE ` + "`new_links`" + ` (
  id INTEGER PRIMARY KEY, slug TEXT NOT NULL, target_url TEXT NOT NULL,
  notes TEXT NOT NULL DEFAULT '',
  created_by TEXT NOT NULL, created_by_name TEXT NOT NULL DEFAULT '',
  created_by_mail TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL, expires_at TEXT, disabled_at TEXT, disabled_by TEXT,
  hit_count INTEGER NOT NULL DEFAULT 0, last_hit_at TEXT,
  department TEXT NOT NULL DEFAULT ''
) STRICT;
INSERT INTO new_links (id, slug, target_url, notes, created_by,
  created_by_name, created_by_mail, created_at, updated_at, expires_at,
  disabled_at, disabled_by, hit_count, last_hit_at)
 SELECT id, slug, target_url, notes, created_by, created_by_name,
  created_by_mail, created_at, updated_at, expires_at, disabled_at, disabled_by,
  hit_count, last_hit_at FROM links;
DROP TABLE links;
ALTER TABLE new_links RENAME TO links;
CREATE UNIQUE INDEX links_slug ON links (slug);
PRAGMA foreign_keys = on;
`

	fsys := fstest.MapFS{}
	entries, _ := fs.Glob(migrationsFS, "migrations/*.sql")
	for _, name := range entries {
		b, _ := fs.ReadFile(migrationsFS, name)
		fsys[name] = &fstest.MapFile{Data: b}
	}
	fsys["migrations/29990101000000_rebuild.sql"] = &fstest.MapFile{Data: []byte(rebuild)}

	if err := migrateFS(rw, fsys); err != nil {
		t.Fatalf("rebuild migration failed: %v", err)
	}

	var after int
	if err := rw.QueryRow(`SELECT count(*) FROM link_hits_daily`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("visit counts went from %d rows to %d across a table rebuild: "+
			"foreign key enforcement was left on during the migration", before, after)
	}

	// And enforcement must be back on afterwards, or the running service would
	// silently accept broken references.
	var fk int
	if err := rw.QueryRow(`PRAGMA foreign_keys`).Scan(&fk); err != nil {
		t.Fatal(err)
	}
	if fk != 1 {
		t.Error("foreign key enforcement was not restored after migrating")
	}
}

// TestOpenCreatesTheDataDirectory: `surl admin add` is often the first command
// run on a new machine, and it should not fail because nothing has made the
// directory yet.
func TestOpenCreatesTheDataDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "var", "lib", "surl")

	st, err := Open(dir)
	if err != nil {
		t.Fatalf("Open on a path that does not exist yet: %v", err)
	}
	defer st.Close()

	if err := st.Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	if _, err := os.Stat(filepath.Join(dir, "surl.db")); err != nil {
		t.Errorf("the database was not created: %v", err)
	}
}

// TestListOrdering covers the three ways of looking at the list.
func TestListOrdering(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()

	// Three links, created oldest first, with visits that do not follow the
	// same order — so an ordering that silently fell back to "newest" would
	// be caught rather than coincidentally agreeing.
	for _, l := range []struct {
		slug   string
		visits int
		lastAt *time.Time
	}{
		{"oldest", 50, ptr(now.Add(-90 * 24 * time.Hour))},
		{"middle", 5, nil}, // never followed
		{"newest", 20, ptr(now.Add(-1 * time.Hour))},
	} {
		link := testLink(l.slug, "https://example.org/"+l.slug)
		if err := s.CreateLink(ctx, link); err != nil {
			t.Fatal(err)
		}
		if l.visits > 0 {
			var batch []Hit
			for i := 0; i < l.visits; i++ {
				batch = append(batch, Hit{LinkID: link.ID, Day: now.Format("2006-01-02"), At: now})
			}
			if err := s.RecordHits(ctx, batch); err != nil {
				t.Fatal(err)
			}
		}
		// RecordHits stamps last_hit_at as "now"; set the ages the test needs.
		if _, err := s.rw.ExecContext(ctx,
			`UPDATE links SET last_hit_at = ? WHERE id = ?`, model.NullTS(l.lastAt), link.ID); err != nil {
			t.Fatal(err)
		}
	}

	order := func(o Order) []string {
		t.Helper()
		links, err := s.ListLinks(ctx, ListOptions{Owner: "alice", Order: o, Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		var slugs []string
		for _, l := range links {
			slugs = append(slugs, l.Slug)
		}
		return slugs
	}

	t.Run("newest first is the default", func(t *testing.T) {
		if got := order(OrderNewest); !slices.Equal(got, []string{"newest", "middle", "oldest"}) {
			t.Errorf("got %v", got)
		}
		// An unset Order must behave as the default rather than as no ORDER BY.
		if got := order(""); !slices.Equal(got, []string{"newest", "middle", "oldest"}) {
			t.Errorf("the zero Order did not fall back to newest: %v", got)
		}
	})

	t.Run("most visited", func(t *testing.T) {
		if got := order(OrderVisits); !slices.Equal(got, []string{"oldest", "newest", "middle"}) {
			t.Errorf("got %v, want them by visit count", got)
		}
	})

	// The retirement view: a link nobody has ever followed is the first thing
	// you want to see, and NULL is not "recently used".
	t.Run("least used puts never-followed links first", func(t *testing.T) {
		got := order(OrderUnused)
		if !slices.Equal(got, []string{"middle", "oldest", "newest"}) {
			t.Errorf("got %v, want never-used first then oldest last-visit", got)
		}
	})
}

// TestParseOrder: a value from a request must never reach the ORDER BY clause.
func TestParseOrder(t *testing.T) {
	for raw, want := range map[string]Order{
		"newest":                 OrderNewest,
		"visits":                 OrderVisits,
		"unused":                 OrderUnused,
		"":                       OrderNewest,
		"id":                     OrderNewest,
		"hit_count":              OrderNewest,
		"created_at; DROP TABLE": OrderNewest,
		"NEWEST":                 OrderNewest,
	} {
		if got := ParseOrder(raw); got != want {
			t.Errorf("ParseOrder(%q) = %q, want %q", raw, got, want)
		}
	}
}

func ptr(t time.Time) *time.Time { return &t }

// TestDeleteLocalAdminKeepsTheLastAccount: removing the only local
// administrator would leave the service unreachable during the outage the
// account exists for, so it must be refused — from inside the store's
// transaction, where two concurrent removals cannot both get past it.
func TestDeleteLocalAdminKeepsTheLastAccount(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	sole := model.LocalAdmin{Username: "breitner", PasswordHash: "x", CreatedAt: time.Now().UTC()}
	if err := s.CreateLocalAdmin(ctx, sole); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteLocalAdmin(ctx, "breitner"); !errors.Is(err, ErrLastLocalAdmin) {
		t.Fatalf("DeleteLocalAdmin on the only account: got %v, want ErrLastLocalAdmin", err)
	}
	if _, err := s.LocalAdmin(ctx, "breitner"); err != nil {
		t.Fatalf("the sole administrator was deleted anyway: %v", err)
	}

	// With a second account, either of the two may go.
	standby := model.LocalAdmin{Username: "standby", PasswordHash: "x", CreatedAt: time.Now().UTC()}
	if err := s.CreateLocalAdmin(ctx, standby); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteLocalAdmin(ctx, "breitner"); err != nil {
		t.Fatalf("DeleteLocalAdmin with two accounts: %v", err)
	}
	if err := s.DeleteLocalAdmin(ctx, "standby"); !errors.Is(err, ErrLastLocalAdmin) {
		t.Fatalf("removing the last remaining account: got %v, want ErrLastLocalAdmin", err)
	}

	// An account that does not exist is still an error, not a silent success.
	if err := s.DeleteLocalAdmin(ctx, "ghost"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteLocalAdmin on a missing account: got %v, want ErrNotFound", err)
	}
}

// TestLocalAdminChangesEndSessions: a changed password or a removed account
// must not leave a browser signed in with the old one. A directory session
// under the same name is not the local account's, and is left alone.
func TestLocalAdminChangesEndSessions(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()

	for _, name := range []string{"breitner", "standby"} {
		if err := s.CreateLocalAdmin(ctx, model.LocalAdmin{Username: name, PasswordHash: "x", CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	session := func(token, name string, local bool) {
		t.Helper()
		u := model.User{Username: name, IsAdmin: true, Local: local}
		if err := s.CreateSession(ctx, token, u, now, now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	alive := func(token string) bool {
		_, err := s.LookupSession(ctx, token, now)
		return err == nil
	}

	session("local-1", "breitner", true)
	session("directory-1", "breitner", false)
	session("other-1", "standby", true)

	if err := s.SetLocalAdminPassword(ctx, "breitner", "y"); err != nil {
		t.Fatal(err)
	}
	if alive("local-1") {
		t.Error("a session started with the old password survived the change")
	}
	if !alive("directory-1") || !alive("other-1") {
		t.Error("changing one local password ended sessions that were not that account's")
	}

	session("local-2", "breitner", true)
	if err := s.DeleteLocalAdmin(ctx, "breitner"); err != nil {
		t.Fatal(err)
	}
	if alive("local-2") {
		t.Error("a session of a removed account survived the removal")
	}

	// Refusing to remove the last account ends nothing.
	if err := s.DeleteLocalAdmin(ctx, "standby"); !errors.Is(err, ErrLastLocalAdmin) {
		t.Fatalf("got %v, want ErrLastLocalAdmin", err)
	}
	if !alive("other-1") {
		t.Error("a refused removal still ended the account's session")
	}
}

// TestPruneEvents: only old events of the named kind go; the record of what
// happened to links is never touched.
func TestPruneEvents(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	old := now.Add(-100 * 24 * time.Hour)

	for _, e := range []struct {
		at     time.Time
		action string
	}{
		{old, "login_denied"},
		{old, "login_denied"},
		{now, "login_denied"},
		{old, "update"},
	} {
		if err := s.AddEvent(ctx, e.at, "someone", e.action, "", ""); err != nil {
			t.Fatal(err)
		}
	}

	n, err := s.PruneEvents(ctx, "login_denied", now.Add(-90*24*time.Hour))
	if err != nil || n != 2 {
		t.Fatalf("PruneEvents removed %d (%v), want 2", n, err)
	}

	var left int
	if err := s.rw.QueryRow(`SELECT count(*) FROM events`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 2 {
		t.Errorf("%d events left, want the recent refusal and the old update", left)
	}
}

// TestRevokeSessions: one account's sessions, whatever backend started them,
// or everybody's.
func TestRevokeSessions(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()

	for token, name := range map[string]string{"a1": "alice", "a2": "alice", "b1": "bob"} {
		if err := s.CreateSession(ctx, token, model.User{Username: name}, now, now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}

	if n, err := s.RevokeSessions(ctx, "alice"); err != nil || n != 2 {
		t.Fatalf("RevokeSessions(alice) = %d, %v; want 2", n, err)
	}
	if _, err := s.LookupSession(ctx, "b1", now); err != nil {
		t.Error("revoking alice ended bob's session")
	}
	if n, err := s.RevokeAllSessions(ctx); err != nil || n != 1 {
		t.Fatalf("RevokeAllSessions = %d, %v; want 1", n, err)
	}
}

// TestSlugsInUse: only names that belong to an existing link come back, and a
// withdrawn link still counts — its 410 is part of what a slug promises.
func TestSlugsInUse(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	for _, slug := range []string{"docs", "help", "jobs"} {
		if err := s.CreateLink(ctx, testLink(slug, "https://example.org/"+slug)); err != nil {
			t.Fatal(err)
		}
	}
	help, err := s.BySlug(ctx, "help")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetDisabled(ctx, help, true, "alice"); err != nil {
		t.Fatal(err)
	}

	got, err := s.SlugsInUse(ctx, []string{"help", "docs", "admin", "status"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"docs", "help"}; !slices.Equal(got, want) {
		t.Errorf("SlugsInUse = %v, want %v", got, want)
	}

	if got, err := s.SlugsInUse(ctx, nil); err != nil || got != nil {
		t.Errorf("SlugsInUse(nil) = %v, %v; want nothing", got, err)
	}
}
