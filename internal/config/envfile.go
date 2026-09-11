package config

import (
	"bufio"
	"fmt"
	"os"
	"strings"
)

// loadEnvFile reads KEY=value lines and puts them into the environment.
//
// Variables already set in the real environment always win. That order matters:
// a container passing -e, or a systemd unit with Environment=, must be able to
// override a file that came along with the data directory, rather than the
// other way round.
//
// The format is the familiar one and deliberately no more:
//
//	# a comment
//	SURL_BRAND_NAME=Example Institute
//	export SURL_LISTEN=:8080
//	AUTH_LDAP_BIND_DN=cn=svc,ou=Service Accounts,dc=example,dc=com
//	SURL_BRAND_LOGO="  leading and trailing space kept  "
//
// Values run to the end of the line, so commas, spaces and equals signs need no
// quoting — which matters, because that is exactly what a distinguished name
// looks like. There is no interpolation and no shell: a `$` is a dollar sign.
func loadEnvFile(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	// A base64 logo on one line can be long.
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	for line := 1; scanner.Scan(); line++ {
		key, value, err := parseEnvLine(scanner.Text())
		if err != nil {
			return fmt.Errorf("%s:%d: %w", path, line, err)
		}
		if key == "" {
			continue // blank or comment
		}
		if _, present := os.LookupEnv(key); present {
			continue // the real environment wins
		}
		if err := os.Setenv(key, value); err != nil {
			return fmt.Errorf("%s:%d: %w", path, line, err)
		}
	}
	return scanner.Err()
}

// parseEnvLine returns an empty key for a line that carries no assignment.
func parseEnvLine(raw string) (key, value string, err error) {
	line := strings.TrimSpace(raw)
	if line == "" || strings.HasPrefix(line, "#") {
		return "", "", nil
	}

	line = strings.TrimPrefix(line, "export ")

	name, rest, found := strings.Cut(line, "=")
	if !found {
		return "", "", fmt.Errorf("expected KEY=value, got %q", raw)
	}

	key = strings.TrimSpace(name)
	if key == "" {
		return "", "", fmt.Errorf("missing name before %q", "=")
	}

	// Quotes are optional, and only meaningful when they wrap the whole value:
	// they exist so that deliberate leading or trailing space survives.
	value = strings.TrimRight(rest, "\r")
	trimmed := strings.TrimSpace(value)
	if len(trimmed) >= 2 {
		if q := trimmed[0]; (q == '"' || q == '\'') && trimmed[len(trimmed)-1] == q {
			return key, trimmed[1 : len(trimmed)-1], nil
		}
	}
	return key, trimmed, nil
}
