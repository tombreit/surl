package store

import (
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	_ "modernc.org/sqlite"
)

// migrationsFS holds the hand-written migration files. schema.sql describes
// where they must end up, and TestMigrationsMatchSchema holds them to it; see
// the Makefile's "migration" target.
//
//go:embed migrations/*.sql
var migrationsFS embed.FS

// Open opens the database in dir, creating the directory and the file if they
// do not exist yet, and returns a Store over it. Migrate brings the schema up
// to date; Close releases it.
func Open(dir string) (*Store, error) {
	rw, ro, err := openDB(dir)
	if err != nil {
		return nil, err
	}
	return &Store{rw: rw, ro: ro}, nil
}

// Close closes both connection pools.
func (s *Store) Close() error {
	return errors.Join(s.rw.Close(), s.ro.Close())
}

// Migrate applies any migration files the database has not seen yet.
func (s *Store) Migrate() error {
	return migrateFS(s.rw, migrationsFS)
}

// openDB returns two connection pools over the same SQLite file.
//
// The writer is capped at a single connection. That is the whole of the
// "single writer" discipline: with one connection, SQLITE_BUSY on write is
// structurally impossible and no statement in store.go needs retry logic.
//
// WAL mode lets any number of readers proceed concurrently with that writer, so
// redirects — which are pure reads and the only hot path — are never delayed by
// a slow write. A single shared pool would serialise them for no benefit.
func openDB(dir string) (rw, ro *sql.DB, err error) {
	// Create the directory here rather than in the server: `surl admin add` is
	// often the very first command run on a new machine, and it should not fail
	// with "unable to open database file" because nothing has made the
	// directory yet.
	//
	// It is private to the account surl runs as: the database holds password
	// hashes and the name and address of everyone who ever made a link.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, fmt.Errorf("create data directory %s: %w", dir, err)
	}

	path := filepath.Join(dir, "surl.db")

	// A new database is created private anyway (see restrictFileMode in
	// cmd/surl); this tightens one made before that was so. SQLite gives the
	// -wal and -shm files the database file's own mode.
	if err := os.Chmod(path, 0o600); err != nil && !os.IsNotExist(err) {
		slog.Warn("could not make the database private to this account", "path", path, "err", err)
	}

	const common = "_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)" +
		"&_pragma=temp_store(MEMORY)&_pragma=synchronous(NORMAL)"

	// journal_mode is persisted in the database header, so only the writer sets
	// it; a mode=ro connection is not allowed to change it.
	rw, err = sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&"+common)
	if err != nil {
		return nil, nil, fmt.Errorf("open writer: %w", err)
	}
	rw.SetMaxOpenConns(1)
	rw.SetMaxIdleConns(1)
	rw.SetConnMaxLifetime(0)

	if err := rw.Ping(); err != nil {
		rw.Close()
		return nil, nil, fmt.Errorf("open writer: %w", err)
	}

	ro, err = sql.Open("sqlite", "file:"+path+"?mode=ro&"+common)
	if err != nil {
		rw.Close()
		return nil, nil, fmt.Errorf("open reader: %w", err)
	}
	readers := runtime.NumCPU()
	if readers < 4 {
		readers = 4
	}
	ro.SetMaxOpenConns(readers)
	ro.SetMaxIdleConns(readers)

	return rw, ro, nil
}

// migrateFS applies migrations from any filesystem, so tests can exercise
// migration shapes that are not in the shipped set yet.
//
// Versioning uses SQLite's own PRAGMA user_version, a 32-bit integer in the
// file header, rather than a bookkeeping table. The bump happens inside the
// same transaction as the DDL — and SQLite DDL is transactional — so a
// half-applied migration cannot exist.
//
// Files carry a leading UTC timestamp, so lexical order is chronological order,
// and migrations/SUMS together with TestShippedMigrationsAreFrozen is what
// guarantees the directory is never reordered or edited underneath this
// index-based scheme.
func migrateFS(db *sql.DB, fsys fs.FS) error {
	files, err := fs.Glob(fsys, "migrations/*.sql")
	if err != nil {
		return err
	}
	slices.Sort(files)

	var current int
	if err := db.QueryRow("PRAGMA user_version").Scan(&current); err != nil {
		return fmt.Errorf("read user_version: %w", err)
	}

	if current == len(files) {
		return nil // nothing to do; leave foreign keys alone
	}
	if current > len(files) {
		return fmt.Errorf("database is at schema version %d but this binary only ships %d migrations; "+
			"it was written by a newer surl and downgrading would corrupt it", current, len(files))
	}

	// SQLite cannot change foreign_keys inside a transaction, so a
	// "PRAGMA foreign_keys = off" written into a migration file is a silent
	// no-op there. That matters: anything ALTER TABLE cannot express is done
	// as a table rebuild — create new, copy, DROP the old, rename — and
	// dropping a table that another references with ON DELETE CASCADE while
	// enforcement is on would quietly delete the referencing rows.
	// link_hits_daily references links exactly that way.
	//
	// So enforcement is disabled here, outside any transaction, and integrity
	// is checked explicitly before each commit instead.
	if _, err := db.Exec("PRAGMA foreign_keys = OFF"); err != nil {
		return fmt.Errorf("disable foreign keys for migration: %w", err)
	}
	defer func() {
		if _, err := db.Exec("PRAGMA foreign_keys = ON"); err != nil {
			slog.Error("could not re-enable foreign key enforcement after migrating", "err", err)
		}
	}()

	for i, f := range files {
		version := i + 1
		if version <= current {
			continue
		}

		body, err := fs.ReadFile(fsys, f)
		if err != nil {
			return err
		}

		tx, err := db.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(string(body)); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %s: %w", f, err)
		}
		// PRAGMA does not accept a bind parameter, hence the Sprintf. version
		// is a loop index, never user input.
		if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", version)); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %s: set user_version: %w", f, err)
		}
		// With enforcement off, a mistake in a migration would leave
		// orphaned rows behind rather than failing. Check before committing so
		// a bad migration is a startup error, not silent corruption.
		if err := checkForeignKeys(tx); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %s: %w", f, err)
		}

		if err := tx.Commit(); err != nil {
			return fmt.Errorf("migration %s: commit: %w", f, err)
		}
		slog.Info("migration applied", "file", filepath.Base(f), "version", version)
	}

	return nil
}

// checkForeignKeys reports any row left pointing at a parent that no longer
// exists.
func checkForeignKeys(tx *sql.Tx) error {
	rows, err := tx.Query("PRAGMA foreign_key_check")
	if err != nil {
		return fmt.Errorf("foreign_key_check: %w", err)
	}
	defer rows.Close()

	var violations []string
	for rows.Next() {
		var table, parent sql.NullString
		var rowid, fkid sql.NullInt64
		if err := rows.Scan(&table, &rowid, &parent, &fkid); err != nil {
			return fmt.Errorf("foreign_key_check: %w", err)
		}
		violations = append(violations,
			fmt.Sprintf("%s row %d references missing %s", table.String, rowid.Int64, parent.String))
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(violations) > 0 {
		return fmt.Errorf("migration left %d broken foreign key reference(s): %s",
			len(violations), strings.Join(violations, "; "))
	}
	return nil
}
