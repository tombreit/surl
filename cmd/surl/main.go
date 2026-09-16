// Command surl is a small, self-hosted URL shortener.
//
// It serves two clearly separated zones:
//
//   - a public zone at the root, holding the redirects themselves plus the QR
//     images and the static assets, which has to be reachable from anywhere;
//     and
//   - a backend zone under /manage/, holding everything administrative, which
//     is authenticated against Active Directory.
//
// Keeping the whole backend under a single prefix is what lets the reverse
// proxy restrict it to institute networks with one <Location> block — that
// restriction lives in the proxy, not here — and what keeps the set of names
// that cannot be used as short links down to a handful.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	// Timezone data is compiled into the binary rather than taken from the
	// image, because the runtime image is FROM scratch and has no
	// /usr/share/zoneinfo. Everything is stored in UTC; this only affects
	// display formatting.
	_ "time/tzdata"

	"github.com/tombreit/surl/internal/backup"
	"github.com/tombreit/surl/internal/config"
	"github.com/tombreit/surl/internal/store"
	"github.com/tombreit/surl/internal/web"
)

// version overrides the version Go records in the binary. Only the container
// build sets it, with -ldflags="-X main.version=...": its build context has no
// .git, so there is nothing for Go to record there.
var version string

// commit is set the same way and for the same reason, with
// -ldflags="-X main.commit=...". It is the full hash, which the footer
// shortens and links to.
var commit string

// buildVersion is what `surl version` prints and the start-up line logs.
//
// A go build inside a checkout records the main module's version by itself:
// the tag when HEAD sits on one, otherwise a pseudo-version made of the commit
// time and hash, with "+dirty" when the tree had uncommitted changes. go run
// records nothing, and then it is "dev".
func buildVersion() string {
	var stamped string
	if info, ok := debug.ReadBuildInfo(); ok {
		stamped = info.Main.Version
	}
	return pickVersion(version, stamped)
}

// pickVersion prefers a version handed to the linker over the one Go stamped,
// and falls back to "dev" when there is neither. "(devel)" is what Go records
// when it had no version control to ask.
func pickVersion(ldflag, stamped string) string {
	switch {
	case ldflag != "":
		return ldflag
	case stamped != "" && stamped != "(devel)":
		return stamped
	}
	return "dev"
}

// revision is the commit the binary was built from, or empty if unknown. A
// plain go build inside a checkout records it without any flag; go run and the
// container build (which never sees .git) do not, hence the linker flag.
func revision() string {
	if commit != "" {
		return commit
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			if s.Key == "vcs.revision" {
				return s.Value
			}
		}
	}
	return ""
}

func main() {
	if err := run(); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run() error {
	// Before anything can create a file: the database, the snapshots and the
	// exports are nobody else's business on this host.
	restrictFileMode()

	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}

	// version and healthcheck deliberately run before configuration is loaded:
	// healthcheck is the container's liveness probe and must not depend on the
	// environment being complete.
	switch cmd {
	case "version":
		fmt.Println(buildVersion())
		return nil
	case "healthcheck":
		return healthcheck()
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	setupLogging(cfg.LogLevel)

	switch cmd {
	case "serve":
		return serve(cfg)
	case "migrate":
		st, err := store.Open(cfg.DataDir)
		if err != nil {
			return err
		}
		defer st.Close()
		return st.Migrate()
	case "export":
		return backup.RunExport(cfg, os.Args[2:])
	case "backup":
		return backup.RunBackup(cfg)
	case "admin":
		return runAdmin(cfg, os.Args[2:])
	default:
		return fmt.Errorf("unknown command %q (want: serve, migrate, admin, export, backup, healthcheck, version)", cmd)
	}
}

func setupLogging(level string) {
	var l slog.Level
	switch strings.ToLower(level) {
	case "debug":
		l = slog.LevelDebug
	case "warn":
		l = slog.LevelWarn
	case "error":
		l = slog.LevelError
	default:
		l = slog.LevelInfo
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: l})))
}

func serve(cfg config.Config) error {
	st, err := store.Open(cfg.DataDir)
	if err != nil {
		return err
	}
	defer st.Close()

	// Migrations run before the listener binds, so a request can never reach a
	// half-migrated database.
	if err := st.Migrate(); err != nil {
		return err
	}

	app, err := web.New(cfg, st, revision())
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Links made before a name was reserved are not caught by validation, so
	// look for them once per start. Logged, never fatal.
	app.CheckReservedSlugs(ctx)

	// Without a directory, local accounts are the only way in. Logged, never
	// fatal: the fix is a command away and needs no restart.
	if !cfg.LDAP.Configured() {
		if admins, err := st.ListLocalAdmins(ctx); err == nil && len(admins) == 0 {
			slog.Warn("nobody can sign in: there is no directory and no local administrator",
				"fix", "surl admin add <username>")
		}
	}

	app.StartBackground(ctx)

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           app.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	// Bound before anything says "listening", so a port that is already taken
	// fails here instead of after a line claiming otherwise.
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}

	// url is where a browser on this host reaches the management pages.
	manageURL := localURL(ln.Addr().String()) + "/manage/"
	slog.Info("listening",
		"url", manageURL,
		"addr", cfg.Listen, "base_url", cfg.BaseURL,
		"ldap", cfg.LDAP.Configured(), "version", buildVersion(), "commit", revision())
	if isTerminal(os.Stdout) {
		printReady(manageURL, cfg.BaseURL)
	}

	errc := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		slog.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		// Stop taking requests and let those in flight finish, then write out
		// the visit counts they produced, and only then let the deferred closes
		// take the database away. In the other order every redirect answered
		// while the server drained would go uncounted.
		err := srv.Shutdown(shutdownCtx)
		app.Close()
		return err
	}
}

// healthcheck is the container's liveness probe. The runtime image is FROM
// scratch and therefore has neither a shell nor curl, so the binary probes
// itself.
func healthcheck() error {
	addr := os.Getenv("SURL_LISTEN")
	if addr == "" {
		addr = ":8080"
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(localURL(addr) + "/healthz")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthz returned %s", resp.Status)
	}
	return nil
}

// localURL turns a listen address into one a browser or probe on this host
// can open. A wildcard address listens everywhere but cannot be dialled, so it
// becomes loopback. Always http: TLS ends at the reverse proxy, not here.
func localURL(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "http://" + addr
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port)
}

// isTerminal reports whether f is a terminal rather than a pipe, a file or
// the journal. Standard library only: a terminal is a character device.
func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// printReady shows the addresses as a block of their own, the way a
// development server does, so the one to click is not buried in the log line.
// Only for a person at a terminal: under systemd or podman the log line above
// already carries the same address, and a block of plain text would only
// clutter the journal.
func printReady(manageURL, baseURL string) {
	fmt.Printf("\n  surl %s is ready\n\n", buildVersion())
	fmt.Printf("  ➜  Manage:      %s\n", manageURL)
	fmt.Printf("  ➜  Short links: %s/\n", baseURL)
	fmt.Printf("  ➜  press Ctrl+C to stop\n\n")
}
