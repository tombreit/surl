package backup

import (
	"bytes"
	"encoding/csv"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/tombreit/surl/internal/model"
)

func link(slug, target string) *model.Link {
	now := time.Now().UTC()
	return &model.Link{
		Slug: slug, TargetURL: target, CreatedBy: "alice",
		CreatedAt: now, UpdatedAt: now,
	}
}

// TestExportCSVRoundTrips checks the migration path to a successor system.
func TestExportCSVRoundTrips(t *testing.T) {
	expires := time.Now().UTC().Add(24 * time.Hour)
	l := link("notes", "https://example.org/x")
	l.Notes = "a note, with a comma,\nspanning lines"
	l.ExpiresAt = &expires
	l.HitCount = 42

	var buf bytes.Buffer
	if err := ExportCSV(&buf, []*model.Link{l}); err != nil {
		t.Fatal(err)
	}

	rows, err := csv.NewReader(&buf).ReadAll()
	if err != nil {
		t.Fatalf("the CSV does not parse: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want a header and one link", len(rows))
	}

	header, row := rows[0], rows[1]
	field := func(name string) string {
		for i, h := range header {
			if h == name {
				return row[i]
			}
		}
		t.Fatalf("no %q column", name)
		return ""
	}

	// Commas and newlines in user text must survive quoting.
	if field("notes") != l.Notes {
		t.Errorf("notes = %q, want %q", field("notes"), l.Notes)
	}
	if field("hit_count") != "42" {
		t.Errorf("hit_count = %q, want 42", field("hit_count"))
	}
	if field("expires_at") == "" {
		t.Error("expires_at was dropped")
	}
}

// TestExportCSVIncludesWithdrawnAndExpired: the export is the record that
// outlives the service, so it must carry links that no longer resolve. A
// withdrawn name is still reserved forever, and a successor system needs to
// know that or it could reissue one.
func TestExportCSVIncludesWithdrawnAndExpired(t *testing.T) {
	now := time.Now().UTC()
	past := now.Add(-time.Hour)

	live := link("live", "https://example.org/live")

	withdrawn := link("withdrawn", "https://example.org/old")
	withdrawn.DisabledAt = &past
	withdrawn.DisabledBy = "admin"

	expired := link("expired", "https://example.org/event")
	expired.ExpiresAt = &past

	var buf bytes.Buffer
	if err := ExportCSV(&buf, []*model.Link{live, withdrawn, expired}); err != nil {
		t.Fatal(err)
	}

	rows, err := csv.NewReader(&buf).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 4 {
		t.Fatalf("got %d rows, want a header and three links", len(rows))
	}

	slugs := map[string]bool{}
	for _, row := range rows[1:] {
		slugs[row[0]] = true
	}
	for _, want := range []string{"live", "withdrawn", "expired"} {
		if !slugs[want] {
			t.Errorf("%q is missing from the export", want)
		}
	}
}

// TestExportCSVNeutralisesFormulaInjection: user text beginning with =, +, -
// or @ is executed as a formula when the export is opened in a spreadsheet, so
// it must be written inert. Plain cells must be left alone.
func TestExportCSVNeutralisesFormulaInjection(t *testing.T) {
	for raw, want := range map[string]string{
		"=cmd":           "'=cmd",
		"+SUM(A1)":       "'+SUM(A1)",
		"-1+1":           "'-1+1",
		"@SUM(A1)":       "'@SUM(A1)",
		"\t=cmd":         "'\t=cmd",
		"\r=cmd":         "'\r=cmd",
		"https://x.test": "https://x.test",
		"":               "",
	} {
		if got := csvCell(raw); got != want {
			t.Errorf("csvCell(%q) = %q, want %q", raw, got, want)
		}
	}

	l := link("formula", "https://example.org/x")
	l.Notes = `=HYPERLINK("https://evil.example")`
	var buf bytes.Buffer
	if err := ExportCSV(&buf, []*model.Link{l}); err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(&buf).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if want := "'" + l.Notes; rows[1][3] != want {
		t.Errorf("notes written as %q, want the apostrophe prefix %q", rows[1][3], want)
	}
}

// TestExportCSVHeaderCoversEveryColumn guards against a column being added to
// the schema and quietly left out of the export.
func TestExportCSVHeaderCoversEveryColumn(t *testing.T) {
	var buf bytes.Buffer
	if err := ExportCSV(&buf, nil); err != nil {
		t.Fatal(err)
	}

	rows, err := csv.NewReader(&buf).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("an empty export produced %d rows, want just the header", len(rows))
	}

	for _, want := range []string{
		"slug", "target_url", "notes", "created_by", "created_at",
		"expires_at", "disabled_at", "hit_count",
	} {
		if !slices.Contains(rows[0], want) {
			t.Errorf("the export has no %q column", want)
		}
	}
}

// TestPruneSnapshotsKeepsTheNewest: the names embed a fixed-width UTC stamp,
// so lexical order is age order, and only the newest keep survive. Files that
// are not snapshots — the CSV beside them — are never touched.
func TestPruneSnapshotsKeepsTheNewest(t *testing.T) {
	dir := t.TempDir()
	names := []string{
		"surl-20260901T030000Z.db", "surl-20260902T030000Z.db", "surl-20260903T030000Z.db",
		"surl-20260904T030000Z.db", "surl-20260905T030000Z.db",
	}
	for _, n := range append(names, "links.csv") {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := pruneSnapshots(dir, 2); err != nil {
		t.Fatal(err)
	}
	left, _ := filepath.Glob(filepath.Join(dir, "*"))
	var got []string
	for _, p := range left {
		got = append(got, filepath.Base(p))
	}
	slices.Sort(got)
	want := []string{"links.csv", "surl-20260904T030000Z.db", "surl-20260905T030000Z.db"}
	if !slices.Equal(got, want) {
		t.Fatalf("after pruning to 2: %v, want %v", got, want)
	}

	// keep <= 0 means never prune, and fewer files than keep is a no-op.
	if err := pruneSnapshots(dir, 0); err != nil {
		t.Fatal(err)
	}
	if err := pruneSnapshots(dir, 10); err != nil {
		t.Fatal(err)
	}
	left, _ = filepath.Glob(filepath.Join(dir, "surl-*.db"))
	if len(left) != 2 {
		t.Fatalf("a no-op prune removed files: %d left", len(left))
	}
}
