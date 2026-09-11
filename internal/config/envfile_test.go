package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseEnvLine(t *testing.T) {
	for _, tc := range []struct {
		name, line, key, value string
		wantErr                bool
	}{
		{name: "plain", line: "SURL_LISTEN=:8080", key: "SURL_LISTEN", value: ":8080"},
		{name: "export prefix", line: "export SURL_LISTEN=:8080", key: "SURL_LISTEN", value: ":8080"},
		{name: "comment", line: "# a note"},
		{name: "blank"},
		{name: "indented comment", line: "   # a note"},
		{name: "spaces around the name", line: "  SURL_LISTEN = :8080 ", key: "SURL_LISTEN", value: ":8080"},

		// A distinguished name is the reason values run to the end of the line.
		{
			name:  "commas, spaces and equals need no quoting",
			line:  "AUTH_LDAP_BIND_DN=cn=svc,ou=Service Accounts,dc=example,dc=com",
			key:   "AUTH_LDAP_BIND_DN",
			value: "cn=svc,ou=Service Accounts,dc=example,dc=com",
		},
		{
			name:  "a filter full of parentheses and percent signs",
			line:  "SURL_LDAP_USER_FILTER=(&(objectClass=user)(sAMAccountName=%[1]s))",
			key:   "SURL_LDAP_USER_FILTER",
			value: "(&(objectClass=user)(sAMAccountName=%[1]s))",
		},

		// Quotes exist only so that deliberate space survives.
		{name: "double quoted", line: `SURL_BRAND_NAME="  Example  "`, key: "SURL_BRAND_NAME", value: "  Example  "},
		{name: "single quoted", line: `SURL_BRAND_NAME='  Example  '`, key: "SURL_BRAND_NAME", value: "  Example  "},
		{name: "quote inside a value is literal", line: `A=it's fine`, key: "A", value: "it's fine"},

		// A password may contain anything at all.
		{name: "hash is not a comment mid-value", line: "P=a#b#c", key: "P", value: "a#b#c"},
		{name: "no interpolation", line: "P=$HOME/x", key: "P", value: "$HOME/x"},

		// An empty value is a legitimate way to say "unset".
		{name: "empty value", line: "AUTH_LDAP_REQUIRE_GROUP=", key: "AUTH_LDAP_REQUIRE_GROUP", value: ""},

		{name: "no equals sign", line: "SURL_LISTEN :8080", wantErr: true},
		{name: "missing name", line: "=value", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key, value, err := parseEnvLine(tc.line)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseEnvLine(%q) accepted a malformed line", tc.line)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseEnvLine(%q): %v", tc.line, err)
			}
			if key != tc.key || value != tc.value {
				t.Errorf("parseEnvLine(%q) = %q, %q; want %q, %q", tc.line, key, value, tc.key, tc.value)
			}
		})
	}
}

// TestEnvironmentWinsOverFile is the precedence that matters: a container
// passing -e, or a unit file, must override a .env that travelled with the
// data directory.
func TestEnvironmentWinsOverFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	os.WriteFile(path, []byte("SURL_TEST_FROM_FILE=file\nSURL_TEST_BOTH=file\n"), 0o600)

	t.Setenv("SURL_TEST_BOTH", "environment")

	if err := loadEnvFile(path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Unsetenv("SURL_TEST_FROM_FILE") })

	if got := os.Getenv("SURL_TEST_FROM_FILE"); got != "file" {
		t.Errorf("a variable only in the file was not applied: %q", got)
	}
	if got := os.Getenv("SURL_TEST_BOTH"); got != "environment" {
		t.Errorf("the file overrode the real environment: %q", got)
	}
}

func TestMissingEnvFile(t *testing.T) {
	// SURL_ENV_FILE names a file explicitly, so its absence is an error rather
	// than something to shrug at.
	t.Setenv("SURL_ENV_FILE", filepath.Join(t.TempDir(), "nope.env"))
	if err := loadEnvFileIfPresent(); err == nil {
		t.Error("a missing SURL_ENV_FILE was ignored")
	}

	// Without it, no file is required at all.
	os.Unsetenv("SURL_ENV_FILE")
	dir := t.TempDir()
	cwd, _ := os.Getwd()
	os.Chdir(dir)
	t.Cleanup(func() { os.Chdir(cwd) })

	if err := loadEnvFileIfPresent(); err != nil {
		t.Errorf("an absent .env was treated as an error: %v", err)
	}
}
