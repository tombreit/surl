package store

import (
	"database/sql"
	_ "embed"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// schemaSQL is the desired schema, the one file a developer edits by hand.
//
//go:embed schema.sql
var schemaSQL string

// TestMigrationsMatchSchema is the makemigrations --check of this project.
//
// schema.sql describes the schema as it should be; migrations/ is the
// hand-written path that takes a deployed database there. Nothing generates one
// from the other, so this test replays the migrations into one database, loads
// schema.sql into another, and demands that the two look the same. When they do
// not, the failure lists every difference in a form that says what the missing
// migration has to do.
//
// The comparison is structural (pragmas), not textual: the migration files and
// schema.sql spell the same schema differently — quoting, case, column order.
func TestMigrationsMatchSchema(t *testing.T) {
	migratedStore, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer migratedStore.Close()
	if err := migratedStore.Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	migrated := migratedStore.rw

	desiredStore, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer desiredStore.Close()
	desired := desiredStore.rw
	if _, err := desired.Exec(schemaSQL); err != nil {
		t.Fatalf("schema.sql does not load: %v", err)
	}

	want, err := describeSchema(desired)
	if err != nil {
		t.Fatalf("describe schema.sql: %v", err)
	}
	got, err := describeSchema(migrated)
	if err != nil {
		t.Fatalf("describe migrated database: %v", err)
	}

	missing := difference(want, got)
	extra := difference(got, want)
	if len(missing) == 0 && len(extra) == 0 {
		return
	}

	var b strings.Builder
	b.WriteString("migrations/ and schema.sql have drifted; write a migration that does the following\n")
	b.WriteString("(make migration name=...)\n")
	if len(missing) > 0 {
		b.WriteString("\n  in schema.sql but not produced by the migrations:\n")
		for _, l := range missing {
			fmt.Fprintf(&b, "    + %s\n", l)
		}
	}
	if len(extra) > 0 {
		b.WriteString("\n  produced by the migrations but no longer in schema.sql:\n")
		for _, l := range extra {
			fmt.Fprintf(&b, "    - %s\n", l)
		}
	}
	t.Fatal(b.String())
}

// describeSchema renders everything that matters about a database's schema as
// one sorted line per fact, so two databases can be compared as sets and a
// difference is a readable line rather than a diff of CREATE statements.
func describeSchema(db *sql.DB) ([]string, error) {
	var lines []string

	tables, err := listTables(db)
	if err != nil {
		return nil, err
	}
	for _, tbl := range tables {
		lines = append(lines, tbl.line())

		cols, err := describeColumns(db, tbl.name)
		if err != nil {
			return nil, err
		}
		lines = append(lines, cols...)

		idx, err := describeIndexes(db, tbl.name)
		if err != nil {
			return nil, err
		}
		lines = append(lines, idx...)

		fks, err := describeForeignKeys(db, tbl.name)
		if err != nil {
			return nil, err
		}
		lines = append(lines, fks...)

		for _, c := range extractChecks(tbl.sql) {
			lines = append(lines, fmt.Sprintf("table %s: CHECK (%s)", tbl.name, c))
		}
	}

	// Views and triggers: none today, but a new one must not slip past.
	others, err := describeOtherObjects(db)
	if err != nil {
		return nil, err
	}
	lines = append(lines, others...)

	sort.Strings(lines)
	return lines, nil
}

type tableInfo struct {
	name   string
	sql    string
	strict bool
	// wr is SQLite's own name for WITHOUT ROWID in PRAGMA table_list.
	wr bool
}

func (t tableInfo) line() string {
	var opts []string
	if t.strict {
		opts = append(opts, "STRICT")
	}
	if t.wr {
		opts = append(opts, "WITHOUT ROWID")
	}
	return fmt.Sprintf("table %s: %s", t.name, strings.Join(opts, ", "))
}

func listTables(db *sql.DB) ([]tableInfo, error) {
	rows, err := db.Query(`
		SELECT l.name, m.sql, l.strict, l.wr
		  FROM pragma_table_list AS l
		  JOIN sqlite_master AS m ON m.name = l.name AND m.type = 'table'
		 WHERE l.schema = 'main' AND l.type = 'table' AND l.name NOT LIKE 'sqlite_%'
		 ORDER BY l.name`)
	if err != nil {
		return nil, fmt.Errorf("table_list: %w", err)
	}
	defer rows.Close()

	var tables []tableInfo
	for rows.Next() {
		var t tableInfo
		if err := rows.Scan(&t.name, &t.sql, &t.strict, &t.wr); err != nil {
			return nil, err
		}
		tables = append(tables, t)
	}
	return tables, rows.Err()
}

// describeColumns lists each column by name. The position (cid) is left out on
// purpose: a hand-written ADD COLUMN lands at the end of the table, and forcing
// a rebuild to match the order in schema.sql would be ceremony.
func describeColumns(db *sql.DB, table string) ([]string, error) {
	rows, err := db.Query(`SELECT name, type, "notnull", dflt_value, pk FROM pragma_table_xinfo(?) WHERE hidden = 0`, table)
	if err != nil {
		return nil, fmt.Errorf("table_xinfo(%s): %w", table, err)
	}
	defer rows.Close()

	var lines []string
	for rows.Next() {
		var name, typ string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&name, &typ, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		l := fmt.Sprintf("table %s: column %s %s", table, name, strings.ToUpper(typ))
		if notnull == 1 {
			l += " NOT NULL"
		}
		if dflt.Valid {
			l += " DEFAULT " + dflt.String
		}
		if pk > 0 {
			l += " PRIMARY KEY"
		}
		lines = append(lines, l)
	}
	return lines, rows.Err()
}

// describeIndexes lists indexes by shape. The name counts only for an explicit
// CREATE INDEX (origin "c"); the automatic indexes behind PRIMARY KEY and
// UNIQUE are numbered by SQLite and compared by what they cover.
func describeIndexes(db *sql.DB, table string) ([]string, error) {
	rows, err := db.Query(`SELECT name, "unique", origin, partial FROM pragma_index_list(?)`, table)
	if err != nil {
		return nil, fmt.Errorf("index_list(%s): %w", table, err)
	}
	defer rows.Close()

	type index struct {
		name, origin    string
		unique, partial int
	}
	var indexes []index
	for rows.Next() {
		var ix index
		if err := rows.Scan(&ix.name, &ix.unique, &ix.origin, &ix.partial); err != nil {
			return nil, err
		}
		indexes = append(indexes, ix)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var lines []string
	for _, ix := range indexes {
		cols, err := indexColumns(db, ix.name)
		if err != nil {
			return nil, err
		}
		var kind string
		switch {
		case ix.origin == "pk":
			kind = "primary key"
		case ix.unique == 1:
			kind = "unique index"
		default:
			kind = "index"
		}
		l := fmt.Sprintf("table %s: %s", table, kind)
		if ix.origin == "c" {
			l += " " + ix.name
		}
		l += " (" + strings.Join(cols, ", ") + ")"
		if ix.partial == 1 {
			l += " " + indexWhere(db, ix.name)
		}
		lines = append(lines, l)
	}
	return lines, nil
}

func indexColumns(db *sql.DB, index string) ([]string, error) {
	rows, err := db.Query(`SELECT name, "desc", coll FROM pragma_index_xinfo(?) WHERE key = 1 ORDER BY seqno`, index)
	if err != nil {
		return nil, fmt.Errorf("index_xinfo(%s): %w", index, err)
	}
	defer rows.Close()

	var cols []string
	for rows.Next() {
		var name sql.NullString
		var desc int
		var coll string
		if err := rows.Scan(&name, &desc, &coll); err != nil {
			return nil, err
		}
		c := name.String
		if !name.Valid {
			c = "<expression>"
		}
		if desc == 1 {
			c += " DESC"
		}
		if !strings.EqualFold(coll, "BINARY") {
			c += " COLLATE " + coll
		}
		cols = append(cols, c)
	}
	return cols, rows.Err()
}

// indexWhere returns the WHERE clause of a partial index, taken from its CREATE
// statement since no pragma exposes it.
func indexWhere(db *sql.DB, index string) string {
	var stmt sql.NullString
	if err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'index' AND name = ?`, index).Scan(&stmt); err != nil {
		return "WHERE ?"
	}
	s := normalizeSQL(stmt.String)
	if i := strings.Index(strings.ToUpper(s), " WHERE "); i >= 0 {
		return s[i+1:]
	}
	return "WHERE ?"
}

func describeForeignKeys(db *sql.DB, table string) ([]string, error) {
	rows, err := db.Query(`SELECT id, seq, "table", "from", "to", on_update, on_delete FROM pragma_foreign_key_list(?) ORDER BY id, seq`, table)
	if err != nil {
		return nil, fmt.Errorf("foreign_key_list(%s): %w", table, err)
	}
	defer rows.Close()

	type fk struct {
		parent, onUpdate, onDelete string
		from, to                   []string
	}
	byID := map[int]*fk{}
	var order []int
	for rows.Next() {
		var id, seq int
		var parent, from, onUpdate, onDelete string
		var to sql.NullString
		if err := rows.Scan(&id, &seq, &parent, &from, &to, &onUpdate, &onDelete); err != nil {
			return nil, err
		}
		f, ok := byID[id]
		if !ok {
			f = &fk{parent: parent, onUpdate: onUpdate, onDelete: onDelete}
			byID[id] = f
			order = append(order, id)
		}
		f.from = append(f.from, from)
		f.to = append(f.to, to.String)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var lines []string
	for _, id := range order {
		f := byID[id]
		lines = append(lines, fmt.Sprintf("table %s: foreign key (%s) REFERENCES %s (%s) ON UPDATE %s ON DELETE %s",
			table, strings.Join(f.from, ", "), f.parent, strings.Join(f.to, ", "), f.onUpdate, f.onDelete))
	}
	return lines, nil
}

func describeOtherObjects(db *sql.DB) ([]string, error) {
	rows, err := db.Query(`SELECT type, name, sql FROM sqlite_master WHERE type IN ('view', 'trigger') ORDER BY type, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var lines []string
	for rows.Next() {
		var typ, name string
		var stmt sql.NullString
		if err := rows.Scan(&typ, &name, &stmt); err != nil {
			return nil, err
		}
		lines = append(lines, fmt.Sprintf("%s %s: %s", typ, name, normalizeSQL(stmt.String)))
	}
	return lines, rows.Err()
}

var checkKeyword = regexp.MustCompile(`(?i)\bCHECK\s*\(`)

// extractChecks pulls every CHECK (...) expression out of a CREATE TABLE
// statement. No pragma reports them, so this is the one place the SQL text
// itself is read. The expressions come back normalized, so the same constraint
// written with different quoting or spacing compares equal.
func extractChecks(createSQL string) []string {
	var checks []string
	s := createSQL
	for {
		loc := checkKeyword.FindStringIndex(s)
		if loc == nil {
			return checks
		}
		start := loc[1] // just past the opening parenthesis
		depth := 1
		var quote rune
		end := -1
		for i, r := range s[start:] {
			switch {
			case quote != 0:
				if r == quote {
					quote = 0
				}
			case r == '\'' || r == '"' || r == '`':
				quote = r
			case r == '(':
				depth++
			case r == ')':
				depth--
				if depth == 0 {
					end = start + i
				}
			}
			if end >= 0 {
				break
			}
		}
		if end < 0 {
			return checks
		}
		checks = append(checks, normalizeSQL(s[start:end]))
		s = s[end+1:]
	}
}

var whitespace = regexp.MustCompile(`\s+`)

// normalizeSQL strips identifier quoting and collapses whitespace. It is
// applied to both sides of every comparison, so the only thing it can hide is
// a whitespace-only difference inside a string literal.
func normalizeSQL(s string) string {
	s = strings.NewReplacer("`", "", `"`, "").Replace(s)
	return strings.TrimSpace(whitespace.ReplaceAllString(s, " "))
}

// difference returns the lines of a that are not in b, in order.
func difference(a, b []string) []string {
	in := make(map[string]bool, len(b))
	for _, l := range b {
		in[l] = true
	}
	var out []string
	for _, l := range a {
		if !in[l] {
			out = append(out, l)
		}
	}
	return out
}
