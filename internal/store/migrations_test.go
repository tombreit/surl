package store

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// migrationName is the shape every file in migrations/ must have: a UTC
// timestamp, so that lexical order is chronological order, then a short name.
var migrationName = regexp.MustCompile(`^[0-9]{14}_[a-z0-9_]+\.sql$`)

// TestShippedMigrationsAreFrozen guards the one invariant the runner cannot
// check for itself.
//
// Migrate numbers versions by position in the sorted file list, and a deployed
// database remembers only that number. Editing, renaming, reordering or
// deleting a migration that has already shipped therefore changes what every
// existing installation is silently assumed to contain. migrations/SUMS records
// the SHA-256 of each file in sha256sum's format; a mismatch here is the signal
// that a shipped file was touched, and an unlisted file that a new one has not
// been recorded yet:
//
//	make migration-sums
func TestShippedMigrationsAreFrozen(t *testing.T) {
	recorded, err := readSums("migrations/SUMS")
	if err != nil {
		t.Fatal(err)
	}

	files, err := fs.Glob(migrationsFS, "migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}

	present := map[string]bool{}
	for _, f := range files {
		name := path.Base(f)
		present[name] = true

		if !migrationName.MatchString(name) {
			t.Errorf("%s: migration files are named <UTC timestamp>_<name>.sql, e.g. 20260101120000_add_notes.sql", name)
		}

		body, err := fs.ReadFile(migrationsFS, f)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(body)
		got := hex.EncodeToString(sum[:])

		want, listed := recorded[name]
		switch {
		case !listed:
			t.Errorf("%s is not recorded in migrations/SUMS: run 'make migration-sums' once the migration is final", name)
		case want != got:
			t.Errorf("%s has changed since it was recorded in migrations/SUMS; a shipped migration must never be edited "+
				"(write a new one instead, or if it truly has not shipped yet, run 'make migration-sums')", name)
		}
	}

	for name := range recorded {
		if !present[name] {
			t.Errorf("%s is recorded in migrations/SUMS but the file is gone; a shipped migration must never be removed", name)
		}
	}

	if err := checkOrdering(recorded, present); err != nil {
		t.Error(err)
	}
}

// checkOrdering refuses a new migration that would sort before one that has
// shipped.
//
// The runner numbers versions by position in the sorted list, and a deployed
// database remembers only that number. A file written on a branch last week and
// merged after this week's has an earlier timestamp, so it sorts in between
// the shipped ones: every installation would then take the wrong file for the
// version it is at and skip the new one for good. The checksums cannot see
// that, because no recorded file changed. recorded and present are the names
// in SUMS and on disk.
func checkOrdering(recorded map[string]string, present map[string]bool) error {
	var last string
	for name := range recorded {
		if name > last {
			last = name
		}
	}
	var wrong []string
	for name := range present {
		if _, shipped := recorded[name]; !shipped && name < last {
			wrong = append(wrong, name)
		}
	}
	if len(wrong) == 0 {
		return nil
	}
	sort.Strings(wrong)
	return fmt.Errorf("%s sorts before the last shipped migration %s; a new migration must sort after "+
		"every shipped one, because the runner numbers versions by position — rename it with a "+
		"current timestamp", strings.Join(wrong, ", "), last)
}

func TestCheckOrdering(t *testing.T) {
	shipped := map[string]string{
		"20260901000000_a.sql": "x",
		"20260905000000_b.sql": "x",
	}
	for _, tc := range []struct {
		name    string
		present []string
		ok      bool
	}{
		{"nothing new", []string{"20260901000000_a.sql", "20260905000000_b.sql"}, true},
		{"new one sorts last", []string{"20260901000000_a.sql", "20260905000000_b.sql", "20260910000000_c.sql"}, true},
		{"new one from an old branch", []string{"20260901000000_a.sql", "20260905000000_b.sql", "20260903000000_c.sql"}, false},
		{"new one before everything", []string{"20260901000000_a.sql", "20260905000000_b.sql", "20250101000000_c.sql"}, false},
		{"first migration ever", []string{"20260901000000_a.sql"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			present := map[string]bool{}
			for _, p := range tc.present {
				present[p] = true
			}
			rec := shipped
			if tc.name == "first migration ever" {
				rec = map[string]string{}
			}
			err := checkOrdering(rec, present)
			if tc.ok && err != nil {
				t.Fatalf("unexpected: %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("an out-of-order migration was accepted")
			}
		})
	}
}

// readSums parses the `<hex>  <file>` lines that sha256sum writes and checks.
func readSums(file string) (map[string]string, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, fmt.Errorf("open %s (regenerate with 'make migration-sums'): %w", file, err)
	}
	defer f.Close()

	sums := map[string]string{}
	sc := bufio.NewScanner(f)
	for line := 1; sc.Scan(); line++ {
		text := strings.TrimSpace(sc.Text())
		if text == "" {
			continue
		}
		hash, name, ok := strings.Cut(text, "  ")
		if !ok || len(hash) != sha256.Size*2 {
			return nil, fmt.Errorf("%s:%d: not a sha256sum line: %q", file, line, text)
		}
		sums[name] = hash
	}
	return sums, sc.Err()
}
