package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"modernc.org/sqlite"

	"github.com/tombreit/surl/internal/model"
)

var (
	// ErrSlugTaken means the slug is in use, or was in use and has been
	// retired. Retired slugs stay unavailable forever.
	ErrSlugTaken = errors.New("that short link is already taken")
	ErrNotFound  = errors.New("not found")

	// ErrLocalAdminExists means an account of that name is already present.
	ErrLocalAdminExists = errors.New("a local administrator with that name already exists")

	// ErrLastLocalAdmin means removing the account would leave none: the
	// service would be unreachable during the outage the account was created
	// for.
	ErrLastLocalAdmin = errors.New("cannot remove the only local administrator")
)

// Store owns every SQL statement in the program. Nothing outside this package
// touches a *sql.DB. Open creates one.
type Store struct {
	rw *sql.DB // single connection; the only writer
	ro *sql.DB // WAL readers, used for redirects and listings
}

// Ping reports whether the database can be read, for the readiness probe.
//
// It reads the schema through the read pool, which is what every redirect
// depends on. sql.DB's own Ping need not touch the file at all.
func (s *Store) Ping(ctx context.Context) error {
	var n int
	return s.ro.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema`).Scan(&n)
}

const linkColumns = `id, slug, slug_display, target_url, notes, created_by,
	created_by_name, created_by_mail, created_at, updated_at, expires_at, disabled_at,
	disabled_by, hit_count, last_hit_at`

func scanLink(row interface{ Scan(...any) error }) (*model.Link, error) {
	var l model.Link
	var createdAt, updatedAt string
	var expires, disabled, lastHit sql.NullString
	var disabledBy sql.NullString

	err := row.Scan(&l.ID, &l.Slug, &l.Display, &l.TargetURL, &l.Notes,
		&l.CreatedBy, &l.CreatedByName, &l.CreatedByMail, &createdAt, &updatedAt,
		&expires, &disabled, &disabledBy, &l.HitCount, &lastHit)
	if err != nil {
		return nil, err
	}

	// The column is empty whenever the name is written exactly like its
	// canonical form, so callers never have to think about which to print.
	if l.Display == "" {
		l.Display = l.Slug
	}

	l.CreatedAt = model.ParseTS(createdAt)
	l.UpdatedAt = model.ParseTS(updatedAt)
	l.ExpiresAt = scanTS(expires)
	l.DisabledAt = scanTS(disabled)
	l.LastHitAt = scanTS(lastHit)
	l.DisabledBy = disabledBy.String
	return &l, nil
}

// scanTS turns a nullable timestamp column into the domain's *time.Time. NULL
// and the empty string both mean "never".
func scanTS(ns sql.NullString) *time.Time {
	if !ns.Valid || ns.String == "" {
		return nil
	}
	t := model.ParseTS(ns.String)
	return &t
}

// SlugAvailable reports whether a slug may be issued. It takes the canonical,
// lowercase form, so a name is not freed up by respelling it in capitals.
//
// It consults slug_history, never links: a slug that was hard-deleted is gone
// from links but must still never be reissued, because an old poster or PDF
// carrying it would silently start pointing somewhere new.
func (s *Store) SlugAvailable(ctx context.Context, slug string) (bool, error) {
	var n int
	err := s.ro.QueryRowContext(ctx, `SELECT count(*) FROM slug_history WHERE slug = ?`, slug).Scan(&n)
	if err != nil {
		return false, err
	}
	return n == 0, nil
}

// CreateLink inserts a link and claims its slug in the same transaction, so two
// concurrent creates cannot both win.
func (s *Store) CreateLink(ctx context.Context, l *model.Link) error {
	tx, err := s.rw.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	now := model.FormatTS(l.CreatedAt)

	// The slug_history insert is the real lock: its primary key rejects a slug
	// that is live OR retired.
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO slug_history (slug, first_used) VALUES (?, ?)`, l.Slug, now); err != nil {
		if isDuplicateErr(err) {
			return ErrSlugTaken
		}
		return err
	}

	res, err := tx.ExecContext(ctx, `
		INSERT INTO links (slug, slug_display, target_url, notes, created_by,
			created_by_name, created_by_mail, created_at, updated_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		l.Slug, model.DisplaySlug(l.Slug, l.Display), l.TargetURL, l.Notes,
		l.CreatedBy, l.CreatedByName, l.CreatedByMail, now, now, model.NullTS(l.ExpiresAt))
	if err != nil {
		if isDuplicateErr(err) {
			return ErrSlugTaken
		}
		return err
	}
	l.ID, _ = res.LastInsertId()

	if err := addEventTx(ctx, tx, l.CreatedAt, l.CreatedBy, "create", l.Slug,
		"target: "+l.TargetURL); err != nil {
		return err
	}
	return tx.Commit()
}

// BySlug loads a link by its canonical name. It uses the read pool, so a slow
// write never delays a redirect.
func (s *Store) BySlug(ctx context.Context, slug string) (*model.Link, error) {
	row := s.ro.QueryRowContext(ctx,
		`SELECT `+linkColumns+` FROM links WHERE slug = ?`, slug)
	l, err := scanLink(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return l, err
}

// RetiredSlug reports whether a slug was hard-deleted, so the redirect handler
// can answer 410 Gone rather than 404 for a link that genuinely existed.
func (s *Store) RetiredSlug(ctx context.Context, slug string) (bool, error) {
	var removed sql.NullString
	err := s.ro.QueryRowContext(ctx,
		`SELECT removed_at FROM slug_history WHERE slug = ?`, slug).Scan(&removed)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return removed.Valid, nil
}

// Order is how a listing is sorted. The values are a closed set: nothing from
// a request ever reaches the ORDER BY clause.
type Order string

const (
	// OrderNewest is what you just made, and the default.
	OrderNewest Order = "newest"
	// OrderVisits is which links people actually use.
	OrderVisits Order = "visits"
	// OrderUnused is the retirement view: never-visited links first, then the
	// ones nobody has followed for longest. This is the question the whole
	// permanence model exists to answer — a name can never be reissued, so
	// deciding what to withdraw needs to start from what nobody is using.
	OrderUnused Order = "unused"
)

// ParseOrder maps a request value to a known ordering, falling back to the
// default rather than refusing: a stale bookmark should still show a list.
func ParseOrder(raw string) Order {
	switch Order(raw) {
	case OrderVisits:
		return OrderVisits
	case OrderUnused:
		return OrderUnused
	default:
		return OrderNewest
	}
}

// clause is the only place an Order becomes SQL.
func (o Order) clause() string {
	switch o {
	case OrderVisits:
		// id DESC breaks ties, so equal counts keep a stable order rather than
		// shuffling between page loads.
		return "hit_count DESC, id DESC"
	case OrderUnused:
		// SQLite sorts NULL smallest, so links that have never been followed
		// come first — which is exactly who you are looking for here.
		return "last_hit_at ASC, id DESC"
	default:
		return "id DESC"
	}
}

// ListOptions selects and orders a listing.
type ListOptions struct {
	// Owner limits the listing to one person's links unless All is set.
	Owner string
	All   bool

	// Query matches across name, destination and notes.
	Query string

	Order Order
	Limit int
}

// ListLinks returns the links matching opts.
//
// The query filters across slug, target URL and notes from one search
// box. At institute scale a scan costs microseconds; if the table ever grew
// past ~100k rows the upgrade would be an FTS5 index and, for the orderings
// above, an index to match.
func (s *Store) ListLinks(ctx context.Context, opts ListOptions) ([]*model.Link, error) {
	var (
		where []string
		args  []any
	)

	if !opts.All {
		where = append(where, "created_by = ?")
		args = append(args, opts.Owner)
	}

	if q := strings.TrimSpace(strings.ToLower(opts.Query)); q != "" {
		pattern := "%" + escapeLike(q) + "%"
		where = append(where, `(slug LIKE ? ESCAPE '\'
			OR lower(target_url) LIKE ? ESCAPE '\'
			OR lower(notes) LIKE ? ESCAPE '\')`)
		args = append(args, pattern, pattern, pattern)
	}

	sqlText := `SELECT ` + linkColumns + ` FROM links`
	if len(where) > 0 {
		sqlText += " WHERE " + strings.Join(where, " AND ")
	}
	sqlText += " ORDER BY " + opts.Order.clause() + " LIMIT ?"
	args = append(args, opts.Limit)

	rows, err := s.ro.QueryContext(ctx, sqlText, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*model.Link
	for rows.Next() {
		l, err := scanLink(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// likeEscaper neutralises the LIKE wildcards so a search for "100%" does not
// match everything. Built once: a Replacer is a small table, and a search is
// typed one keystroke at a time.
var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

func escapeLike(s string) string { return likeEscaper.Replace(s) }

// UpdateLink saves the editable fields of a link.
func (s *Store) UpdateLink(ctx context.Context, l *model.Link, actor, detail string) error {
	tx, err := s.rw.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	now := time.Now().UTC()
	if _, err := tx.ExecContext(ctx, `
		UPDATE links SET target_url = ?, notes = ?, expires_at = ?,
			updated_at = ?
		WHERE id = ?`,
		l.TargetURL, l.Notes, model.NullTS(l.ExpiresAt),
		model.FormatTS(now), l.ID); err != nil {
		return err
	}
	if err := addEventTx(ctx, tx, now, actor, "update", l.Slug, detail); err != nil {
		return err
	}
	return tx.Commit()
}

// SetDisabled retires or restores a link. Disabling is a soft delete: the
// redirect answers 410 Gone with an explanation instead of vanishing.
func (s *Store) SetDisabled(ctx context.Context, l *model.Link, disabled bool, actor string) error {
	tx, err := s.rw.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	now := time.Now().UTC()
	action := "enable"
	var at any
	var by any
	if disabled {
		action = "disable"
		at = model.FormatTS(now)
		by = actor
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE links SET disabled_at = ?, disabled_by = ?, updated_at = ? WHERE id = ?`,
		at, by, model.FormatTS(now), l.ID); err != nil {
		return err
	}
	if err := addEventTx(ctx, tx, now, actor, action, l.Slug, ""); err != nil {
		return err
	}
	return tx.Commit()
}

// HardDelete removes a link row entirely, for an admin retracting a mistake.
//
// The slug_history row is deliberately kept and marked removed, so the slug can
// never be reissued. That is what makes hard delete safe to offer at all.
func (s *Store) HardDelete(ctx context.Context, l *model.Link, actor string) error {
	tx, err := s.rw.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	now := time.Now().UTC()
	if _, err := tx.ExecContext(ctx, `DELETE FROM links WHERE id = ?`, l.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE slug_history SET removed_at = ?, removed_by = ? WHERE slug = ?`,
		model.FormatTS(now), actor, l.Slug); err != nil {
		return err
	}
	if err := addEventTx(ctx, tx, now, actor, "delete", l.Slug,
		"target was: "+l.TargetURL); err != nil {
		return err
	}
	return tx.Commit()
}

// Hit is one buffered redirect, flushed in batches.
type Hit struct {
	LinkID int64
	Day    string
	At     time.Time
}

// RecordHits folds a batch of redirects into the aggregate counters.
//
// Everything is per (link, day) totals: no IP addresses, no user agents and no
// per-click rows, so the service answers "is this link still used" without
// processing personal data.
func (s *Store) RecordHits(ctx context.Context, hits []Hit) error {
	if len(hits) == 0 {
		return nil
	}

	tx, err := s.rw.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	type key struct {
		id  int64
		day string
	}
	counts := make(map[key]int64)
	totals := make(map[int64]int64)
	latest := make(map[int64]time.Time)
	for _, h := range hits {
		counts[key{h.LinkID, h.Day}]++
		totals[h.LinkID]++
		if h.At.After(latest[h.LinkID]) {
			latest[h.LinkID] = h.At
		}
	}

	for k, n := range counts {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO link_hits_daily (link_id, day, hits) VALUES (?, ?, ?)
			ON CONFLICT (link_id, day) DO UPDATE SET hits = hits + excluded.hits`,
			k.id, k.day, n); err != nil {
			return err
		}
	}
	for id, total := range totals {
		if _, err := tx.ExecContext(ctx,
			`UPDATE links SET hit_count = hit_count + ?, last_hit_at = ? WHERE id = ?`,
			total, model.FormatTS(latest[id]), id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DailyHit is one day's total for the sparkline on the link detail page.
type DailyHit struct {
	Day  string
	Hits int64
}

// DailyHits returns the last n days of aggregates, oldest first.
func (s *Store) DailyHits(ctx context.Context, linkID int64, days int) ([]DailyHit, error) {
	rows, err := s.ro.QueryContext(ctx, `
		SELECT day, hits FROM link_hits_daily
		WHERE link_id = ? ORDER BY day DESC LIMIT ?`, linkID, days)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []DailyHit
	for rows.Next() {
		var d DailyHit
		if err := rows.Scan(&d.Day, &d.Hits); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	// Reverse into chronological order for display.
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, rows.Err()
}

// AllLinks returns every link, including withdrawn and expired ones, for the
// CSV export that a successor system would be migrated from.
func (s *Store) AllLinks(ctx context.Context) ([]*model.Link, error) {
	rows, err := s.ro.QueryContext(ctx, `SELECT `+linkColumns+` FROM links ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*model.Link
	for rows.Next() {
		l, err := scanLink(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// SlugsInUse returns which of names are the slug of an existing link, withdrawn
// and expired ones included, in alphabetical order.
//
// It exists for the startup check on reserved names. Validation stops a new
// link from taking a reserved name, but nothing stops a name being reserved
// after a link already has it — and a withdrawn link counts, because the 410
// it answers with is part of the promise too.
func (s *Store) SlugsInUse(ctx context.Context, names []string) ([]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	args := make([]any, len(names))
	for i, n := range names {
		args[i] = n
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(names)), ",")

	rows, err := s.ro.QueryContext(ctx,
		`SELECT slug FROM links WHERE slug IN (`+placeholders+`) ORDER BY slug`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var slug string
		if err := rows.Scan(&slug); err != nil {
			return nil, err
		}
		out = append(out, slug)
	}
	return out, rows.Err()
}

// VacuumInto writes a consistent snapshot of the whole database to path.
//
// VACUUM INTO is SQLite's own snapshot mechanism and is safe while the service
// is running, which a file copy of a live database is not. It reads the source
// and writes the new file, so it runs through the read pool: the single writer
// connection stays free and writes never pause for the backup's duration.
func (s *Store) VacuumInto(ctx context.Context, path string) error {
	// VACUUM INTO takes a literal path, not a bind parameter. The path is the
	// operator's data directory plus a timestamp; no legitimate one contains a
	// quote, so refusing is safer than escaping.
	if strings.ContainsAny(path, "'\x00") {
		return fmt.Errorf("snapshot path %q contains a quote or NUL", path)
	}
	_, err := s.ro.ExecContext(ctx, `VACUUM INTO '`+path+`'`)
	return err
}

// --- local administrators ---------------------------------------------------

// CreateLocalAdmin stores a new local account. The caller supplies an already
// hashed password; this package never sees a plaintext one.
func (s *Store) CreateLocalAdmin(ctx context.Context, a model.LocalAdmin) error {
	_, err := s.rw.ExecContext(ctx, `
		INSERT INTO local_admins (username, display_name, password_hash, created_at)
		VALUES (?, ?, ?, ?)`,
		a.Username, a.DisplayName, a.PasswordHash, model.FormatTS(a.CreatedAt))
	if isDuplicateErr(err) {
		return ErrLocalAdminExists
	}
	return err
}

// LocalAdmin looks up an account by name.
func (s *Store) LocalAdmin(ctx context.Context, username string) (*model.LocalAdmin, error) {
	var a model.LocalAdmin
	var createdAt string
	var lastLogin sql.NullString

	// Read through the writer: sign-in must keep working during the moment a
	// backup holds the read pool busy, and this is one indexed row.
	err := s.rw.QueryRowContext(ctx, `
		SELECT username, display_name, password_hash, created_at, last_login_at
		FROM local_admins WHERE username = ?`, username).
		Scan(&a.Username, &a.DisplayName, &a.PasswordHash, &createdAt, &lastLogin)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	a.CreatedAt = model.ParseTS(createdAt)
	a.LastLoginAt = scanTS(lastLogin)
	return &a, nil
}

// ListLocalAdmins returns every local account, oldest first.
func (s *Store) ListLocalAdmins(ctx context.Context) ([]*model.LocalAdmin, error) {
	rows, err := s.ro.QueryContext(ctx, `
		SELECT username, display_name, password_hash, created_at, last_login_at
		FROM local_admins ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*model.LocalAdmin
	for rows.Next() {
		var a model.LocalAdmin
		var createdAt string
		var lastLogin sql.NullString
		if err := rows.Scan(&a.Username, &a.DisplayName, &a.PasswordHash, &createdAt, &lastLogin); err != nil {
			return nil, err
		}
		a.CreatedAt = model.ParseTS(createdAt)
		a.LastLoginAt = scanTS(lastLogin)
		out = append(out, &a)
	}
	return out, rows.Err()
}

// SetLocalAdminPassword replaces the stored hash and ends the account's
// sessions.
//
// A password is changed because it may be known to somebody else. A session
// started with the old one would otherwise go on working for up to twelve
// hours, which is exactly who the change was meant to lock out.
func (s *Store) SetLocalAdminPassword(ctx context.Context, username, hash string) error {
	tx, err := s.rw.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx,
		`UPDATE local_admins SET password_hash = ? WHERE username = ?`, hash, username)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if err := deleteLocalSessionsTx(ctx, tx, username); err != nil {
		return err
	}
	return tx.Commit()
}

// deleteLocalSessionsTx ends every session a local account started. Only
// those: a directory account cannot share the name, but a session it started
// before the local account existed is not the local account's to end.
func deleteLocalSessionsTx(ctx context.Context, tx *sql.Tx, username string) error {
	_, err := tx.ExecContext(ctx,
		`DELETE FROM sessions WHERE username = ? AND is_local = 1`, username)
	return err
}

// DeleteLocalAdmin removes an account and ends its sessions, so a removed
// account cannot go on being used in a browser that is still signed in.
//
// The last-admin check is part of the DELETE itself rather than a check made
// before it, so two concurrent removals — `surl admin remove` runs in its own
// process — cannot both pass it and delete each other's account. The DELETE is
// also the transaction's first statement, so it takes the write lock straight
// away and waits out a busy server; reading first would make it fail at once
// instead.
func (s *Store) DeleteLocalAdmin(ctx context.Context, username string) error {
	tx, err := s.rw.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx, `
		DELETE FROM local_admins
		WHERE username = ? AND (SELECT count(*) FROM local_admins) > 1`, username)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		if err := deleteLocalSessionsTx(ctx, tx, username); err != nil {
			return err
		}
		return tx.Commit()
	}
	tx.Rollback()

	// Nothing was deleted: either there is no such account, or it is the last.
	if _, err := s.LocalAdmin(ctx, username); err != nil {
		return err
	}
	return ErrLastLocalAdmin
}

// TouchLocalAdminLogin records that an account was used, so an unused
// break-glass account is visible as such in `surl admin list`.
func (s *Store) TouchLocalAdminLogin(ctx context.Context, username string, at time.Time) error {
	_, err := s.rw.ExecContext(ctx,
		`UPDATE local_admins SET last_login_at = ? WHERE username = ?`,
		model.FormatTS(at), username)
	return err
}

// --- sessions ---------------------------------------------------------------

func (s *Store) CreateSession(ctx context.Context, token string, u model.User, now, expires time.Time) error {
	_, err := s.rw.ExecContext(ctx, `
		INSERT INTO sessions (token, username, display_name, email, is_admin, is_local, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		token, u.Username, u.DisplayName, u.Email, u.IsAdmin, u.Local,
		model.FormatTS(now), model.FormatTS(expires))
	return err
}

func (s *Store) LookupSession(ctx context.Context, token string, now time.Time) (model.User, error) {
	var u model.User
	err := s.ro.QueryRowContext(ctx, `
		SELECT username, display_name, email, is_admin, is_local FROM sessions
		WHERE token = ? AND expires_at > ?`, token, model.FormatTS(now)).
		Scan(&u.Username, &u.DisplayName, &u.Email, &u.IsAdmin, &u.Local)
	if errors.Is(err, sql.ErrNoRows) {
		return u, ErrNotFound
	}
	return u, err
}

func (s *Store) DeleteSession(ctx context.Context, token string) error {
	_, err := s.rw.ExecContext(ctx, `DELETE FROM sessions WHERE token = ?`, token)
	return err
}

// RevokeSessions ends every session of one account, local or from the
// directory, and reports how many there were.
//
// Group membership is decided at sign-in and kept for the session, so this is
// how somebody taken out of the administrator group, or whose account may be
// in the wrong hands, loses access now rather than within twelve hours.
func (s *Store) RevokeSessions(ctx context.Context, username string) (int64, error) {
	res, err := s.rw.ExecContext(ctx, `DELETE FROM sessions WHERE username = ?`, username)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// RevokeAllSessions signs everybody out, for when a compromise is suspected
// and nobody can say whose session is affected.
func (s *Store) RevokeAllSessions(ctx context.Context) (int64, error) {
	res, err := s.rw.ExecContext(ctx, `DELETE FROM sessions`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// GCSessions deletes expired sessions. LookupSession filters on expiry anyway,
// so this is hygiene rather than correctness.
func (s *Store) GCSessions(ctx context.Context, now time.Time) (int64, error) {
	res, err := s.rw.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, model.FormatTS(now))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// --- audit ------------------------------------------------------------------

// AddEvent appends to the audit trail outside a transaction.
func (s *Store) AddEvent(ctx context.Context, at time.Time, actor, action, slug, detail string) error {
	_, err := s.rw.ExecContext(ctx, `
		INSERT INTO events (at, actor, action, slug, detail) VALUES (?, ?, ?, ?, ?)`,
		model.FormatTS(at), actor, action, nullIfEmpty(slug), detail)
	return err
}

// PruneEvents deletes events of one kind recorded before the given time, and
// reports how many went.
//
// The trail is append-only for everything that changes a link. This exists for
// the kinds that are about people rather than links, which should not be kept
// for ever.
func (s *Store) PruneEvents(ctx context.Context, action string, before time.Time) (int64, error) {
	res, err := s.rw.ExecContext(ctx,
		`DELETE FROM events WHERE action = ? AND at < ?`, action, model.FormatTS(before))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func addEventTx(ctx context.Context, tx *sql.Tx, at time.Time, actor, action, slug, detail string) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO events (at, actor, action, slug, detail) VALUES (?, ?, ?, ?, ?)`,
		model.FormatTS(at), actor, action, nullIfEmpty(slug), detail)
	return err
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// SQLite's extended result codes for the two ways a duplicate key fails.
// Listed here rather than imported from modernc.org/sqlite/lib, which is the
// whole of SQLite as a Go package.
const (
	sqliteConstraintPrimaryKey = 1555 // SQLITE_CONSTRAINT_PRIMARYKEY
	sqliteConstraintUnique     = 2067 // SQLITE_CONSTRAINT_UNIQUE
)

// isDuplicateErr reports whether err is a primary-key or unique-index
// violation: the row exists already.
//
// Only those two. A CHECK constraint failing is a different thing — a bad
// value, not a duplicate — and reporting it as "already taken" would send
// somebody looking for a name clash that does not exist.
func isDuplicateErr(err error) bool {
	var serr *sqlite.Error
	if !errors.As(err, &serr) {
		return false
	}
	switch serr.Code() {
	case sqliteConstraintPrimaryKey, sqliteConstraintUnique:
		return true
	}
	return false
}
