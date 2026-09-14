// Package backup writes the nightly database snapshot and the CSV export that
// lets the links outlive this program.
package backup

import (
	"context"
	"encoding/csv"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/tombreit/surl/internal/config"
	"github.com/tombreit/surl/internal/model"
	"github.com/tombreit/surl/internal/store"
)

// ExportCSV writes every column of every link, including withdrawn and expired
// ones.
//
// This is the record that outlives the service. Short links get printed on
// posters and in papers, so if surl is ever retired the addresses have to be
// recoverable without Go, without SQLite and without this repository — a CSV
// is readable by anything, forever.
//
// Turning it into redirect rules for whatever serves the domain next is a few
// lines of whatever scripting language is to hand, and deliberately not this
// program's business: it does not know or care whether the successor is
// Apache, nginx, or something not yet written.
func ExportCSV(w io.Writer, links []*model.Link) error {
	cw := csv.NewWriter(w)
	defer cw.Flush()

	if err := cw.Write([]string{
		"slug", "slug_display", "target_url", "notes", "created_by", "created_by_name",
		"created_by_mail", "created_at", "updated_at", "expires_at",
		"disabled_at", "disabled_by", "hit_count", "last_hit_at",
	}); err != nil {
		return err
	}

	ts := func(t *time.Time) string {
		if t == nil {
			return ""
		}
		return model.FormatTS(*t)
	}

	for _, l := range links {
		if err := cw.Write([]string{
			csvCell(l.Slug), csvCell(l.Display), csvCell(l.TargetURL), csvCell(l.Notes),
			csvCell(l.CreatedBy), csvCell(l.CreatedByName),
			csvCell(l.CreatedByMail), model.FormatTS(l.CreatedAt), model.FormatTS(l.UpdatedAt),
			ts(l.ExpiresAt), ts(l.DisabledAt), csvCell(l.DisabledBy),
			strconv.FormatInt(l.HitCount, 10), ts(l.LastHitAt),
		}); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}

// csvCell neutralises spreadsheet formula injection: a cell beginning with
// =, +, - or @ is executed as a formula when the export is opened in Excel or
// LibreOffice, and \t and \r read as the same. The apostrophe prefix is the
// OWASP mitigation; re-importing the CSV carries it on such cells.
func csvCell(s string) string {
	if s == "" {
		return ""
	}
	switch s[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + s
	}
	return s
}

// RunExport implements `surl export`.
func RunExport(cfg config.Config, args []string) error {
	fs := flag.NewFlagSet("export", flag.ContinueOnError)
	out := fs.String("out", "-", "output file, or - for stdout")
	if err := fs.Parse(args); err != nil {
		return err
	}

	st, err := store.Open(cfg.DataDir)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()

	w := io.Writer(os.Stdout)
	if *out != "-" {
		f, err := os.Create(*out)
		if err != nil {
			return err
		}
		defer f.Close()
		w = f
	}

	links, err := st.AllLinks(ctx)
	if err != nil {
		return err
	}
	return ExportCSV(w, links)
}

// RunBackup implements `surl backup`.
func RunBackup(cfg config.Config) error {
	st, err := store.Open(cfg.DataDir)
	if err != nil {
		return err
	}
	defer st.Close()

	return Run(context.Background(), cfg, st)
}

// LoginDeniedRetention is how long refused sign-ins stay in the audit trail.
// Long enough to look into a run of them after the fact; not so long that the
// trail becomes a record of everybody's mistakes and group changes.
const LoginDeniedRetention = 90 * 24 * time.Hour

// Run writes a consistent snapshot and refreshes the CSV export.
//
// Everything lands under <data>/backup, beside the database, so whatever copies
// the data directory picks the snapshots up without being told about them
// separately — no extra timer, no second thing to configure.
//
// It exists because copying a live SQLite file is not crash-consistent: a
// backup taken mid-write can be unusable. VACUUM INTO is SQLite's own
// consistent-snapshot mechanism and needs no external tooling.
func Run(ctx context.Context, cfg config.Config, st *store.Store) error {
	dir := filepath.Join(cfg.DataDir, "backup")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	stamp := time.Now().UTC().Format("20060102T150405Z")
	snapshot := filepath.Join(dir, "surl-"+stamp+".db")

	if err := st.VacuumInto(ctx, snapshot); err != nil {
		return fmt.Errorf("VACUUM INTO %s: %w", snapshot, err)
	}

	all, err := st.AllLinks(ctx)
	if err != nil {
		return err
	}
	if err := writeFile(filepath.Join(dir, "links.csv"), func(w io.Writer) error {
		return ExportCSV(w, all)
	}); err != nil {
		return err
	}

	if err := pruneSnapshots(dir, cfg.BackupKeep); err != nil {
		return err
	}

	// Counted here rather than queried again: the rows are already in hand.
	now := time.Now().UTC()
	active := 0
	for _, l := range all {
		if l.Active(now) {
			active++
		}
	}

	n, err := st.GCSessions(ctx, time.Now().UTC())
	if err != nil {
		slog.Warn("session gc", "err", err)
	}

	// Refused sign-ins are about people, not links, so they age out.
	pruned, err := st.PruneEvents(ctx, "login_denied", now.Add(-LoginDeniedRetention))
	if err != nil {
		slog.Warn("prune refused sign-ins", "err", err)
	}

	slog.Info("backup written", "snapshot", filepath.Base(snapshot),
		"active_links", active, "total_links", len(all), "sessions_gc", n,
		"login_denied_pruned", pruned)
	return nil
}

// writeFile writes atomically, so a backup that runs while the file is being
// read never yields a half-written export.
func writeFile(path string, fn func(io.Writer) error) error {
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if err := fn(f); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// pruneSnapshots keeps the newest keep snapshots and deletes the rest.
func pruneSnapshots(dir string, keep int) error {
	if keep <= 0 {
		return nil
	}
	entries, err := filepath.Glob(filepath.Join(dir, "surl-*.db"))
	if err != nil {
		return err
	}
	if len(entries) <= keep {
		return nil
	}
	// Names embed a fixed-width UTC timestamp, so lexical order is
	// chronological order.
	slices.Sort(entries)
	for _, old := range entries[:len(entries)-keep] {
		if err := os.Remove(old); err != nil {
			slog.Warn("prune snapshot", "file", old, "err", err)
		}
	}
	return nil
}
