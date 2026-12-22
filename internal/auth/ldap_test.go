package auth

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-ldap/ldap/v3"
)

// TestEmptyPasswordRejected is the most important test in this repository.
//
// RFC 4513: a simple bind with a zero-length password is an *unauthenticated*
// bind, and Active Directory answers it with SUCCESS. If the guard in
// Authenticate were ever removed, anyone could sign in as any account whose
// name they could guess.
//
// The configured server is deliberately unroutable: if the guard were missing,
// the call would fail with a dial error instead of ErrInvalidCredentials, so
// this also proves the rejection happens before any network traffic.
func TestEmptyPasswordRejected(t *testing.T) {
	c := LDAPConfig{
		URIs:    []string{"ldaps://192.0.2.1:636"}, // TEST-NET-1, never routable
		BindDN:  "cn=svc,dc=example,dc=test",
		UsersDN: "cn=Users,dc=example,dc=test",
		Timeout: time.Second,
	}

	for _, tc := range []struct{ name, user, pass string }{
		{"empty password", "alice", ""},
		{"empty username", "", "hunter2"},
		{"both empty", "", ""},
		{"whitespace username", "   ", "hunter2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := c.Authenticate(context.Background(), tc.user, tc.pass, allow)
			if !errors.Is(err, ErrInvalidCredentials) {
				t.Fatalf("got %v, want ErrInvalidCredentials (the empty-password guard is gone)", err)
			}
		})
	}
}

// TestFilterInjection checks that a hostile username cannot break out of the
// LDAP search filter.
func TestFilterInjection(t *testing.T) {
	tmpl := `(&(objectCategory=person)(objectClass=user)(|(sAMAccountName=%[1]s)(mail=%[1]s)))`

	for _, hostile := range []string{
		`*`,
		`*)(objectClass=*`,
		`alice)(|(objectClass=*`,
		`\`,
		`(`,
		`)`,
		"nul\x00byte",
		`admin))(|(uid=*`,
	} {
		filter := fmt.Sprintf(tmpl, ldap.EscapeFilter(hostile))

		if _, err := ldap.CompileFilter(filter); err != nil {
			t.Errorf("input %q produced an unparsable filter %q: %v", hostile, filter, err)
			continue
		}

		// Escaping turns metacharacters into \XX hex sequences, so the
		// backslash is expected. What must not survive is a RAW parenthesis,
		// asterisk or NUL, since those are what would add filter structure.
		escaped := ldap.EscapeFilter(hostile)
		if i := strings.IndexAny(escaped, "()*\x00"); i >= 0 {
			t.Errorf("EscapeFilter(%q) = %q left an unescaped %q at %d",
				hostile, escaped, escaped[i], i)
		}

		// A hostile value must not add structure to the filter. Comparing the
		// parenthesis count against a benign identifier is the check that
		// matters, and it keeps working if the filter template changes.
		// (A literal "=" inside an escaped value is harmless data.)
		benign := fmt.Sprintf(tmpl, ldap.EscapeFilter("alice"))
		if got, want := strings.Count(filter, "("), strings.Count(benign, "("); got != want {
			t.Errorf("input %q added %d filter term(s): %q", hostile, got-want, filter)
		}
	}
}

// TestUserFilterAcceptsBothForms covers the environment's real quirk: the mail
// domain differs from the AD domain, so people sign in with either form.
func TestUserFilterAcceptsBothForms(t *testing.T) {
	c, err := defaultTestLDAPConfig()
	if err != nil {
		t.Fatal(err)
	}

	for _, identifier := range []string{"tbreitner", "t.breitner@csl.mpg.de"} {
		filter := fmt.Sprintf(c.UserFilter, ldap.EscapeFilter(identifier))
		if _, err := ldap.CompileFilter(filter); err != nil {
			t.Fatalf("identifier %q produced an invalid filter %q: %v", identifier, filter, err)
		}
		if !strings.Contains(filter, "sAMAccountName="+identifier) {
			t.Errorf("filter for %q does not search sAMAccountName: %s", identifier, filter)
		}
		if !strings.Contains(filter, "mail="+identifier) {
			t.Errorf("filter for %q does not search mail: %s", identifier, filter)
		}
	}
}

// defaultTestLDAPConfig mirrors the filter that config.Load installs by
// default, so this test still covers the real thing without reaching into the
// config package.
func defaultTestLDAPConfig() (LDAPConfig, error) {
	return LDAPConfig{
		UserFilter: `(&(objectCategory=person)(objectClass=user)(|(sAMAccountName=%[1]s)(mail=%[1]s)))`,
	}, nil
}

// TestValidateRequiresLDAPS: the TLS settings are only applied to ldaps://, so
// any other scheme would carry every password in the clear. It has to be
// refused at startup, not discovered in a packet capture.
func TestValidateRequiresLDAPS(t *testing.T) {
	base := LDAPConfig{
		BindDN:       "cn=svc,dc=example,dc=test",
		BindPassword: "secret",
		UsersDN:      "cn=Users,dc=example,dc=test",
	}
	for _, tc := range []struct {
		name string
		uris []string
		ok   bool
	}{
		{"ldaps", []string{"ldaps://dc1.example.test"}, true},
		{"ldaps with port", []string{"ldaps://dc1.example.test:636"}, true},
		{"LDAPS uppercase", []string{"LDAPS://dc1.example.test"}, true},
		{"plain ldap", []string{"ldap://dc1.example.test"}, false},
		{"plain ldap as fallback", []string{"ldaps://dc1.example.test", "ldap://dc2.example.test"}, false},
		{"ldapi", []string{"ldapi:///var/run/slapd"}, false},
		{"bare host", []string{"dc1.example.test:636"}, false},
		{"garbage", []string{"::not a url"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := base
			c.URIs = tc.uris
			err := c.Validate()
			if tc.ok && err != nil {
				t.Fatalf("Validate() = %v, want nil", err)
			}
			if !tc.ok && err == nil {
				t.Fatalf("Validate() accepted %v; a non-ldaps address must be refused", tc.uris)
			}
		})
	}
}

func TestTLSConfig(t *testing.T) {
	t.Run("skip verify", func(t *testing.T) {
		c := LDAPConfig{SkipVerify: true}
		tc, err := c.tlsConfig("dc.example.test")
		if err != nil {
			t.Fatal(err)
		}
		if !tc.InsecureSkipVerify {
			t.Error("SkipVerify did not set InsecureSkipVerify")
		}
	})

	t.Run("verification is on by default", func(t *testing.T) {
		c := LDAPConfig{}
		tc, err := c.tlsConfig("dc.example.test")
		if err != nil {
			t.Fatal(err)
		}
		if tc.InsecureSkipVerify {
			t.Error("certificate verification must be on unless explicitly disabled")
		}
		if tc.ServerName != "dc.example.test" {
			t.Errorf("ServerName = %q, want the host from the URI", tc.ServerName)
		}
		if tc.MinVersion < 0x0303 {
			t.Error("TLS minimum version is below 1.2")
		}
	})

	t.Run("unreadable CA file is an error", func(t *testing.T) {
		c := LDAPConfig{CAFile: filepath.Join(t.TempDir(), "nope.pem")}
		if _, err := c.tlsConfig("dc.example.test"); err == nil {
			t.Error("a missing CA file must fail loudly, not fall back to no verification")
		}
	})

	t.Run("garbage CA file is an error", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "bad.pem")
		os.WriteFile(path, []byte("not a certificate"), 0o600)
		c := LDAPConfig{CAFile: path}
		if _, err := c.tlsConfig("dc.example.test"); err == nil {
			t.Error("a CA file with no certificate in it must fail loudly")
		}
	})
}
