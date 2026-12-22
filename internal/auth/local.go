package auth

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/tombreit/surl/internal/model"
	"github.com/tombreit/surl/internal/store"
)

// bcryptCost is deliberately above the library default. These accounts are few
// and signing in with one is rare, so a slower hash costs nothing that matters.
const bcryptCost = 12

// decoyHash is a valid bcrypt hash of a password nobody knows.
//
// It is compared against when no account of that name exists, so that a missing
// account takes the same time as a wrong password here. Without it, response
// timing would say which names are local administrators — the accounts most
// worth attacking — even with no directory configured.
//
// With a directory it is only a partial cover: a name that is not local goes on
// to the directory, and that round trip is slower than a refused local password.
// What keeps timing from being a useful way to list local accounts is the
// sign-in rate limit, which counts each such probe as a failure.
const decoyHash = "$2a$12$aCc7QwLzv/wniyzhf5YyDuaic7AIugv.52qLhkY1w63NwfMzLHsBq"

// errUnknownAccount tells Chain that this backend has never heard of the name
// and the next one should be tried. It never reaches a user.
var errUnknownAccount = errors.New("no account of that name in this backend")

// LocalStore is the slice of the database the local backend needs.
type LocalStore interface {
	LocalAdmin(ctx context.Context, username string) (*model.LocalAdmin, error)
	TouchLocalAdminLogin(ctx context.Context, username string, at time.Time) error
}

// LocalAuthenticator signs in accounts held by this service rather than by the
// directory.
//
// It exists so that a directory outage, an expired service-account password or
// a mistake in the LDAP settings cannot lock out the people who would fix it.
// For that to work it must not depend on the directory in any way, so it is
// always tried first and never consults it.
type LocalAuthenticator struct {
	store LocalStore
}

func NewLocal(store LocalStore) *LocalAuthenticator {
	return &LocalAuthenticator{store: store}
}

// Insecure reports nothing: a local account is a deliberate arrangement, not a
// degraded mode.
func (l *LocalAuthenticator) Insecure() string { return "" }

// Authenticate never calls reserve. A local account answers to exactly one
// name, lowercased and trimmed the same way the caller counts it, so the
// caller's own count is already the account's.
func (l *LocalAuthenticator) Authenticate(ctx context.Context, identifier, password string, _ Reserve) (model.User, error) {
	// The same guard as the directory backend. An empty password must never
	// reach a comparison.
	username := strings.ToLower(strings.TrimSpace(identifier))
	if username == "" || password == "" {
		return model.User{}, ErrInvalidCredentials
	}

	// The request's context, with a bound of its own: this is the path that
	// has to work when everything else is broken, and a database that will
	// not answer should fail the sign-in rather than hang it.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	admin, err := l.store.LocalAdmin(ctx, username)
	if errors.Is(err, store.ErrNotFound) {
		// Spend the same time as a real comparison before answering.
		_ = bcrypt.CompareHashAndPassword([]byte(decoyHash), []byte(password))
		return model.User{}, errUnknownAccount
	}
	if err != nil {
		// Only a name this backend knows it does not have may go on to the
		// directory. A database that could not be asked might hold an account
		// of that name, and deferring then would let a directory account of
		// the same name sign in past the local password.
		return model.User{}, fmt.Errorf("look up local administrator: %w", err)
	}

	if err := bcrypt.CompareHashAndPassword([]byte(admin.PasswordHash), []byte(password)); err != nil {
		// The account exists, so this is a refusal rather than a miss: do not
		// fall through to the directory, or an account of the same name there
		// could be used to sign in past a local password.
		slog.Warn("local administrator sign-in refused", "username", username)
		return model.User{}, ErrInvalidCredentials
	}

	if err := l.store.TouchLocalAdminLogin(ctx, username, time.Now().UTC()); err != nil {
		slog.Warn("could not record local administrator sign-in", "username", username, "err", err)
	}

	// Worth a log line every time. Signing in this way bypasses the directory,
	// so it should be visible in the journal rather than only in the database.
	slog.Warn("signed in as a LOCAL administrator, bypassing the directory", "username", username)

	return model.User{
		Username:    admin.Username,
		DisplayName: displayName(admin),
		IsAdmin:     true, // a local account exists to administer; there is no other kind
		Local:       true,
	}, nil
}

func displayName(a *model.LocalAdmin) string {
	if a.DisplayName != "" {
		return a.DisplayName
	}
	return a.Username
}

// HashPassword prepares a password for storage.
func HashPassword(plain string) (string, error) {
	if len(plain) < 12 {
		return "", errors.New("a local administrator password must be at least 12 characters")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(plain), bcryptCost)
	if err != nil {
		return "", fmt.Errorf("hash password: %w", err)
	}
	return string(hash), nil
}

// GeneratePassword returns a strong password for a new account.
//
// Offered because the usual alternative — someone inventing a password for an
// account they will use once in an emergency, years from now — produces weak
// ones that then get written down somewhere worse than a password manager.
func GeneratePassword() string {
	// rand.Text gives 26 base32 characters, a little over 128 bits.
	return rand.Text()
}
