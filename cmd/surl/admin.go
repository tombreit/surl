package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/tombreit/surl/internal/auth"
	"github.com/tombreit/surl/internal/config"
	"github.com/tombreit/surl/internal/model"
	"github.com/tombreit/surl/internal/store"
)

const adminUsage = `Manage local administrator accounts.

These sign in without the directory, so they still work when Active Directory
does not — an expired service-account password or a domain controller outage
would otherwise lock out the people who could fix it. Keep at least one, and
keep its password somewhere you can reach without this service.

  surl admin add <username> [--name "Full Name"] [--password-stdin]
  surl admin list
  surl admin passwd <username> [--password-stdin]
  surl admin remove <username>
  surl admin revoke-sessions <username> | --all

Without --password-stdin a strong password is generated and printed once. With
it, the password is read from standard input:

  printf '%s' "$PASSWORD" | surl admin passwd breitner --password-stdin

passwd and remove sign the local account out everywhere. revoke-sessions does
the same for any account, a directory one included — administrator status is
decided at sign-in, so this is how taking somebody out of the group takes effect
at once — or, with --all, for everybody.
`

// runAdmin implements `surl admin`.
func runAdmin(cfg config.Config, args []string) error {
	if len(args) == 0 {
		os.Stdout.WriteString(adminUsage)
		return nil
	}

	st, err := store.Open(cfg.DataDir)
	if err != nil {
		return err
	}
	defer st.Close()

	// A local account is useless against a database that has not been set up
	// yet, and this command is often the very first thing run.
	if err := st.Migrate(); err != nil {
		return err
	}

	ctx := context.Background()

	switch args[0] {
	case "add":
		return adminAdd(ctx, st, args[1:])
	case "list":
		return adminList(ctx, st)
	case "passwd":
		return adminPasswd(ctx, st, args[1:])
	case "remove", "rm", "delete":
		return adminRemove(ctx, st, args[1:])
	case "revoke-sessions":
		return adminRevokeSessions(ctx, st, args[1:])
	case "help", "-h", "--help":
		os.Stdout.WriteString(adminUsage)
		return nil
	default:
		return fmt.Errorf("unknown admin command %q\n\n%s", args[0], adminUsage)
	}
}

func adminAdd(ctx context.Context, st *store.Store, args []string) error {
	fs := flag.NewFlagSet("admin add", flag.ContinueOnError)
	name := fs.String("name", "", "display name shown in the interface")
	fromStdin := fs.Bool("password-stdin", false, "read the password from standard input")

	leading, rest := leadingPositional(args)
	if err := fs.Parse(rest); err != nil {
		return err
	}

	username, err := adminUsername(cmp.Or(leading, fs.Arg(0)))
	if err != nil {
		return err
	}

	password, generated, err := readPassword(*fromStdin)
	if err != nil {
		return err
	}

	hash, err := auth.HashPassword(password)
	if err != nil {
		return err
	}

	err = st.CreateLocalAdmin(ctx, model.LocalAdmin{
		Username:     username,
		DisplayName:  strings.TrimSpace(*name),
		PasswordHash: hash,
		CreatedAt:    time.Now().UTC(),
	})
	if err != nil {
		return err
	}

	if err := st.AddEvent(ctx, time.Now().UTC(), "cli", "admin_add", "",
		"local administrator "+username); err != nil {
		return err
	}

	fmt.Printf("Created local administrator %q.\n", username)
	reportPassword(password, generated)
	return nil
}

func adminList(ctx context.Context, st *store.Store) error {
	admins, err := st.ListLocalAdmins(ctx)
	if err != nil {
		return err
	}
	if len(admins) == 0 {
		fmt.Println("No local administrators.")
		fmt.Println()
		fmt.Println("Nobody can sign in while the directory is unreachable.")
		fmt.Println("Create one with: surl admin add <username>")
		return nil
	}

	fmt.Printf("%-24s %-28s %-22s %s\n", "USERNAME", "NAME", "CREATED", "LAST SIGNED IN")
	for _, a := range admins {
		last := "never"
		if a.LastLoginAt != nil {
			last = a.LastLoginAt.Format("2006-01-02 15:04")
		}
		fmt.Printf("%-24s %-28s %-22s %s\n",
			a.Username, a.DisplayName, a.CreatedAt.Format("2006-01-02 15:04"), last)
	}
	return nil
}

func adminPasswd(ctx context.Context, st *store.Store, args []string) error {
	fs := flag.NewFlagSet("admin passwd", flag.ContinueOnError)
	fromStdin := fs.Bool("password-stdin", false, "read the password from standard input")

	leading, rest := leadingPositional(args)
	if err := fs.Parse(rest); err != nil {
		return err
	}

	username, err := adminUsername(cmp.Or(leading, fs.Arg(0)))
	if err != nil {
		return err
	}

	password, generated, err := readPassword(*fromStdin)
	if err != nil {
		return err
	}

	hash, err := auth.HashPassword(password)
	if err != nil {
		return err
	}

	if err := st.SetLocalAdminPassword(ctx, username, hash); err != nil {
		return err
	}
	if err := st.AddEvent(ctx, time.Now().UTC(), "cli", "admin_passwd", "",
		"local administrator "+username); err != nil {
		return err
	}

	fmt.Printf("Changed the password for %q.\n", username)
	reportPassword(password, generated)
	return nil
}

func adminRemove(ctx context.Context, st *store.Store, args []string) error {
	username, err := adminUsername(firstArg(args))
	if err != nil {
		return err
	}

	if err := st.DeleteLocalAdmin(ctx, username); err != nil {
		// Removing the last one is how a service ends up unreachable during
		// the outage the account was created for. The check is made inside the
		// store's transaction; here it becomes a message.
		if errors.Is(err, store.ErrLastLocalAdmin) {
			return fmt.Errorf("%q is the only local administrator; add another before removing it, "+
				"or the directory becoming unreachable would lock everyone out", username)
		}
		return err
	}
	if err := st.AddEvent(ctx, time.Now().UTC(), "cli", "admin_remove", "",
		"local administrator "+username); err != nil {
		return err
	}

	fmt.Printf("Removed local administrator %q.\n", username)
	return nil
}

func adminRevokeSessions(ctx context.Context, st *store.Store, args []string) error {
	var (
		n      int64
		err    error
		target string
	)
	if firstArg(args) == "--all" {
		target = "every account"
		n, err = st.RevokeAllSessions(ctx)
	} else {
		var username string
		if username, err = adminUsername(firstArg(args)); err != nil {
			return err
		}
		target = username
		n, err = st.RevokeSessions(ctx, username)
	}
	if err != nil {
		return err
	}
	if err := st.AddEvent(ctx, time.Now().UTC(), "cli", "revoke_sessions", "",
		fmt.Sprintf("%s (%d sessions)", target, n)); err != nil {
		return err
	}

	fmt.Printf("Ended %d session(s) for %s.\n", n, target)
	return nil
}

// leadingPositional pulls a username written before the flags out of the way.
//
// Go's flag package stops at the first non-flag argument, so
// `admin add breitner --name "..."` would parse no flags at all and drop the
// name silently. Taking the leading argument first means both orders work.
func leadingPositional(args []string) (positional string, rest []string) {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return args[0], args[1:]
	}
	return "", args
}

func firstArg(args []string) string {
	if len(args) == 0 {
		return ""
	}
	return args[0]
}

func adminUsername(raw string) (string, error) {
	username := strings.ToLower(strings.TrimSpace(raw))
	if username == "" {
		return "", fmt.Errorf("a username is required\n\n%s", adminUsage)
	}
	if strings.ContainsAny(username, " \t\r\n") {
		return "", fmt.Errorf("a username cannot contain spaces")
	}
	return username, nil
}

// readPassword either reads one from standard input or generates a strong one.
//
// There is deliberately no interactive prompt. The runtime image is built FROM
// scratch and has no shell, so this is run as `podman exec surl-app /surl ...`
// where a terminal may not exist; and an invented password for an account used
// once in an emergency years from now tends to be a weak one.
func readPassword(fromStdin bool) (password string, generated bool, err error) {
	if !fromStdin {
		return auth.GeneratePassword(), true, nil
	}

	raw, err := io.ReadAll(os.Stdin)
	if err != nil {
		return "", false, fmt.Errorf("read password from standard input: %w", err)
	}
	password = strings.TrimRight(string(raw), "\r\n")
	if password == "" {
		return "", false, fmt.Errorf("no password on standard input")
	}
	return password, false, nil
}

func reportPassword(password string, generated bool) {
	if !generated {
		return
	}
	fmt.Println()
	fmt.Println("  Password:", password)
	fmt.Println()
	fmt.Println("This is the only time it is shown. Put it in a password manager now,")
	fmt.Println("somewhere you can still reach when this service is down.")
}
