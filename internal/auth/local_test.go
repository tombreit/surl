package auth

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tombreit/surl/internal/model"
	"github.com/tombreit/surl/internal/store"
)

// allow is a Reserve that never refuses, for tests that are not about limits.
func allow(string) bool { return true }

// fakeLocalStore stands in for the database.
type fakeLocalStore struct {
	admins  map[string]*model.LocalAdmin
	touched []string
	fail    error // returned by every lookup when set
}

func (f *fakeLocalStore) LocalAdmin(_ context.Context, username string) (*model.LocalAdmin, error) {
	if f.fail != nil {
		return nil, f.fail
	}
	if a, ok := f.admins[username]; ok {
		return a, nil
	}
	return nil, store.ErrNotFound
}

func (f *fakeLocalStore) TouchLocalAdminLogin(_ context.Context, username string, _ time.Time) error {
	f.touched = append(f.touched, username)
	return nil
}

func withAdmin(t *testing.T, username, password string) *fakeLocalStore {
	t.Helper()
	hash, err := HashPassword(password)
	if err != nil {
		t.Fatal(err)
	}
	return &fakeLocalStore{admins: map[string]*model.LocalAdmin{
		username: {Username: username, PasswordHash: hash, DisplayName: "Break Glass"},
	}}
}

func TestLocalAdminSignsIn(t *testing.T) {
	store := withAdmin(t, "breitner", "correct horse battery staple")
	local := NewLocal(store)

	user, err := local.Authenticate(context.Background(), "breitner", "correct horse battery staple", allow)
	if err != nil {
		t.Fatalf("a correct password was refused: %v", err)
	}
	if !user.IsAdmin {
		t.Error("a local account must be an administrator; there is no other kind")
	}
	if !user.Local {
		t.Error("the session must record that this did not come from the directory")
	}
	if len(store.touched) != 1 {
		t.Error("the sign-in was not recorded, so an unused account cannot be told apart")
	}

	// The name is matched case-insensitively, like the directory backend.
	if _, err := local.Authenticate(context.Background(), "  Breitner  ", "correct horse battery staple", allow); err != nil {
		t.Errorf("a differently-cased username was refused: %v", err)
	}
}

// TestLocalWrongPasswordDoesNotDeferToTheDirectory: if a local account exists,
// it owns that name. Falling through would let an account of the same name in
// Active Directory be used to sign in past a local password.
func TestLocalWrongPasswordDoesNotDeferToTheDirectory(t *testing.T) {
	local := NewLocal(withAdmin(t, "breitner", "correct horse battery staple"))

	_, err := local.Authenticate(context.Background(), "breitner", "wrong", allow)
	if !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("got %v, want ErrInvalidCredentials", err)
	}
	if errors.Is(err, errUnknownAccount) {
		t.Fatal("a wrong password deferred to the next backend")
	}
}

func TestLocalUnknownAccountDefers(t *testing.T) {
	local := NewLocal(&fakeLocalStore{admins: map[string]*model.LocalAdmin{}})

	_, err := local.Authenticate(context.Background(), "someone", "a password long enough", allow)
	if !errors.Is(err, errUnknownAccount) {
		t.Fatalf("got %v, want the sentinel that lets the directory be tried", err)
	}
}

// TestLocalLookupFailureDoesNotDefer: a database that could not be asked might
// hold the name, so the sign-in fails instead of going on to the directory,
// where an account of the same name could get in past the local password.
func TestLocalLookupFailureDoesNotDefer(t *testing.T) {
	reached := false
	chain := Chain{
		NewLocal(&fakeLocalStore{fail: errors.New("database is locked")}),
		stubBackend{user: model.User{Username: "breitner"}, called: &reached},
	}

	_, err := chain.Authenticate(context.Background(), "breitner", "a password long enough", allow)
	if err == nil {
		t.Fatal("the sign-in succeeded while the local accounts could not be read")
	}
	if errors.Is(err, ErrInvalidCredentials) {
		t.Error("an outage was reported as a wrong password")
	}
	if reached {
		t.Error("the directory was asked about a name the local accounts could not rule out")
	}
}

// TestLocalEmptyPasswordRejected mirrors the guard on the directory backend.
func TestLocalEmptyPasswordRejected(t *testing.T) {
	local := NewLocal(withAdmin(t, "breitner", "correct horse battery staple"))

	for _, tc := range []struct{ name, user, pass string }{
		{"empty password", "breitner", ""},
		{"empty username", "", "something"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := local.Authenticate(context.Background(), tc.user, tc.pass, allow); !errors.Is(err, ErrInvalidCredentials) {
				t.Fatalf("got %v, want ErrInvalidCredentials", err)
			}
		})
	}
}

func TestHashPasswordRejectsShortOnes(t *testing.T) {
	if _, err := HashPassword("short"); err == nil {
		t.Error("a trivially short password was accepted")
	}
	if _, err := HashPassword(GeneratePassword()); err != nil {
		t.Errorf("a generated password was rejected: %v", err)
	}
}

// stubBackend stands in for the directory in chain tests.
type stubBackend struct {
	user   model.User
	err    error
	called *bool
}

func (s stubBackend) Insecure() string { return "" }
func (s stubBackend) Authenticate(context.Context, string, string, Reserve) (model.User, error) {
	*s.called = true
	return s.user, s.err
}

func TestChainPrefersLocalAndFallsThrough(t *testing.T) {
	t.Run("a local account is answered without touching the directory", func(t *testing.T) {
		reached := false
		chain := Chain{
			NewLocal(withAdmin(t, "breitner", "correct horse battery staple")),
			stubBackend{user: model.User{Username: "breitner"}, called: &reached},
		}

		user, err := chain.Authenticate(context.Background(), "breitner", "correct horse battery staple", allow)
		if err != nil {
			t.Fatal(err)
		}
		if !user.Local {
			t.Error("the directory answered for a name held locally")
		}
		if reached {
			t.Error("the directory was contacted; a local account must work while it is down")
		}
	})

	t.Run("an unknown name falls through to the directory", func(t *testing.T) {
		reached := false
		chain := Chain{
			NewLocal(&fakeLocalStore{admins: map[string]*model.LocalAdmin{}}),
			stubBackend{user: model.User{Username: "alice"}, called: &reached},
		}

		user, err := chain.Authenticate(context.Background(), "alice", "a password long enough", allow)
		if err != nil {
			t.Fatal(err)
		}
		if !reached {
			t.Fatal("the directory was never tried")
		}
		if user.Local {
			t.Error("a directory account was marked local")
		}
	})

	t.Run("nobody knows the name", func(t *testing.T) {
		reached := false
		chain := Chain{
			NewLocal(&fakeLocalStore{admins: map[string]*model.LocalAdmin{}}),
			stubBackend{err: errUnknownAccount, called: &reached},
		}
		if _, err := chain.Authenticate(context.Background(), "nobody", "a password long enough", allow); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("got %v, want ErrInvalidCredentials", err)
		}
	})
}

// TestValidateCatchesTheContainerMistake: pasting the users container in as the
// required group matches nobody, because memberOf only ever names a group. It
// refuses every sign-in with "not authorised", which is a confusing way to
// discover a typo.
func TestValidateCatchesTheContainerMistake(t *testing.T) {
	c := LDAPConfig{
		URIs:         []string{"ldaps://dc.example.test"},
		BindDN:       "cn=svc,dc=example,dc=test",
		BindPassword: "x",
		UsersDN:      "cn=Users,dc=example,dc=test",
		RequireGroup: "cn=Users,dc=example,dc=test",
	}
	err := c.Validate()
	if err == nil {
		t.Fatal("the container-as-group mistake was accepted")
	}
	if !strings.Contains(err.Error(), "container") {
		t.Errorf("the error does not explain the problem: %v", err)
	}

	// The same settings without the mistake must be fine.
	c.RequireGroup = ""
	if err := c.Validate(); err != nil {
		t.Errorf("a valid configuration was refused: %v", err)
	}
}

// TestConfiguredCatchesAHalfFinishedDirectory: with no directory settings at
// all only local accounts sign in, which is fine. With some of them the
// directory is clearly meant to be used, so it must be complete or the service
// refuses to start.
func TestConfiguredCatchesAHalfFinishedDirectory(t *testing.T) {
	if (LDAPConfig{}).Configured() {
		t.Error("an empty configuration was taken for a directory")
	}
	half := LDAPConfig{BindDN: "cn=svc,dc=example,dc=test"}
	if !half.Configured() {
		t.Fatal("a half-finished directory setup would be silently ignored")
	}
	if err := half.Validate(); err == nil {
		t.Error("a half-finished directory setup was accepted")
	}
}
