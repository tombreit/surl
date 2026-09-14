// Package config turns the process environment into typed configuration, and
// refuses to start rather than run half-configured.
package config

import (
	"fmt"
	"log/slog"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/tombreit/surl/internal/auth"
)

// Config is the complete runtime configuration, read from the environment.
type Config struct {
	Listen        string
	BaseURL       string // public short-link origin, e.g. https://s.example.org
	AdminBaseURL  string // optional separate origin for /manage/
	DataDir       string
	SecureCookies bool
	LogLevel      string

	// Brand is the name and mark this installation shows.
	Brand Brand

	// LDAP is the directory, asked about any name the local administrator
	// accounts do not know. Left unconfigured, only local accounts sign in.
	LDAP auth.LDAPConfig

	// TrustedProxies are the addresses whose X-Forwarded-For entries are
	// believed when working out where a sign-in attempt came from.
	TrustedProxies []netip.Prefix

	SlugLength int
	BackupKeep int
}

func Load() (Config, error) {
	// Read the file first, so everything below sees it — but never let it
	// overwrite a variable the environment already set.
	if err := loadEnvFileIfPresent(); err != nil {
		return Config{}, err
	}

	cfg := Config{
		Listen:        env("SURL_LISTEN", ":8080"),
		BaseURL:       strings.TrimRight(env("SURL_BASE_URL", "http://127.0.0.1:8080"), "/"),
		AdminBaseURL:  strings.TrimRight(env("SURL_ADMIN_BASE_URL", ""), "/"),
		DataDir:       env("SURL_DATA_DIR", "./data"),
		SecureCookies: envBool("SURL_SECURE_COOKIES", true),
		LogLevel:      env("SURL_LOG_LEVEL", "info"),
		SlugLength:    envInt("SURL_SLUG_LENGTH", 7),
		BackupKeep:    envInt("SURL_BACKUP_KEEP", 14),
	}

	brand, err := loadBrand()
	if err != nil {
		return cfg, err
	}
	cfg.Brand = brand

	u, parseErr := url.Parse(cfg.BaseURL)
	if parseErr != nil || u.Scheme == "" || u.Host == "" {
		return cfg, fmt.Errorf("SURL_BASE_URL must be an absolute URL like https://s.example.org, got %q", cfg.BaseURL)
	}

	if cfg.SlugLength < 4 || cfg.SlugLength > 32 {
		return cfg, fmt.Errorf("SURL_SLUG_LENGTH must be between 4 and 32, got %d", cfg.SlugLength)
	}

	cfg.TrustedProxies, err = parseTrustedProxies(env("SURL_TRUSTED_PROXIES", DefaultTrustedProxies))
	if err != nil {
		return cfg, err
	}

	cfg.LDAP, err = loadLDAPConfig()
	if err != nil {
		return cfg, err
	}

	// It used to choose between the directory and a development stand-in. Now
	// local accounts and then the directory are always tried, in that order.
	if _, ok := os.LookupEnv("SURL_AUTH_BACKEND"); ok {
		slog.Warn("SURL_AUTH_BACKEND is no longer used and can be removed: local " +
			"accounts are tried first, then the directory if AUTH_LDAP_* is set")
	}

	return cfg, nil
}

// DefaultTrustedProxies is loopback only: a reverse proxy on the same host.
//
// It used to include the private ranges, which is wrong for exactly the
// installation surl is built for. The people signing in to an institute's
// backend come from private addresses themselves, so a trusted 10.0.0.0/8 let
// any of them put a made-up address in X-Forwarded-For and have every failed
// sign-in counted against somebody else. A proxy anywhere but loopback — a
// container network, another host — has to be named in SURL_TRUSTED_PROXIES,
// and a range that holds clients must never be.
const DefaultTrustedProxies = "127.0.0.0/8, ::1/128"

// parseTrustedProxies reads SURL_TRUSTED_PROXIES: addresses and CIDR ranges
// separated by commas, or "none" to believe no X-Forwarded-For at all — the
// right setting when nothing sits in front of surl, since then any client could
// write one.
//
// A mistake stops the service. Silently dropping an entry would leave the
// proxy it named untrusted, and every sign-in attempt would then be counted
// against the proxy's own address.
func parseTrustedProxies(raw string) ([]netip.Prefix, error) {
	if strings.EqualFold(strings.TrimSpace(raw), "none") {
		return nil, nil
	}
	var out []netip.Prefix
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if strings.Contains(item, "/") {
			p, err := netip.ParsePrefix(item)
			if err != nil {
				return nil, fmt.Errorf("SURL_TRUSTED_PROXIES: %q is not an address or CIDR range: %w", item, err)
			}
			out = append(out, p.Masked())
			continue
		}
		addr, err := netip.ParseAddr(item)
		if err != nil {
			return nil, fmt.Errorf("SURL_TRUSTED_PROXIES: %q is not an address or CIDR range: %w", item, err)
		}
		addr = addr.Unmap()
		out = append(out, netip.PrefixFrom(addr, addr.BitLen()))
	}
	return out, nil
}

// loadLDAPConfig reads the Active Directory settings from the environment.
//
// The variable names deliberately match the contract already used by the
// institute's Django projects, so this service is configured like every other
// one and the values can be copied across unchanged.
func loadLDAPConfig() (auth.LDAPConfig, error) {
	c := auth.LDAPConfig{
		BindDN:       os.Getenv("AUTH_LDAP_BIND_DN"),
		BindPassword: os.Getenv("AUTH_LDAP_BIND_PASSWORD"),
		UsersDN:      os.Getenv("AUTH_LDAP_USERS_DN"),
		RequireGroup: os.Getenv("AUTH_LDAP_REQUIRE_GROUP"),
		AdminGroup:   os.Getenv("SURL_LDAP_ADMIN_GROUP"),
		CAFile:       os.Getenv("SURL_LDAP_CA_FILE"),
		SkipVerify:   envBool("SURL_LDAP_INSECURE_SKIP_VERIFY", false),
		Timeout:      envDuration("SURL_LDAP_TIMEOUT", 10*time.Second),

		// The default filter accepts BOTH sAMAccountName and mail, because the
		// institute's mail domain differs from its AD domain and people type
		// whichever they think of first. objectCategory comes first because it
		// is the indexed attribute in AD, and objectClass=user on its own also
		// matches computer accounts.
		//
		// %[1]s is an indexed verb so one argument fills both slots.
		UserFilter: env("SURL_LDAP_USER_FILTER",
			`(&(objectCategory=person)(objectClass=user)(|(sAMAccountName=%[1]s)(mail=%[1]s)))`),
	}

	for _, key := range []string{"AUTH_LDAP_SERVER_URI", "AUTH_LDAP_SERVER_URI_FALLBACK"} {
		if v := os.Getenv(key); v != "" {
			c.URIs = append(c.URIs, v)
		}
	}

	if c.SkipVerify {
		slog.Error("LDAPS CERTIFICATE VERIFICATION IS DISABLED — " +
			"SURL_LDAP_INSECURE_SKIP_VERIFY is set. Fix the certificate and unset it.")
	}

	return c, nil
}

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

func envBool(key string, def bool) bool {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def
	}
	switch strings.ToLower(v) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	return def
}

func envInt(key string, def int) int {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func envDuration(key string, def time.Duration) time.Duration {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}

// envFileName is the file looked for beside the working directory when
// SURL_ENV_FILE says nothing else.
const envFileName = ".env"

// loadEnvFileIfPresent applies a .env file when there is one.
//
// SURL_ENV_FILE names one explicitly and it is an error if it is missing —
// pointing at a file that is not there should not fail silently. Without it,
// ./.env is used when present and ignored when not, so nothing has to exist.
func loadEnvFileIfPresent() error {
	if path := os.Getenv("SURL_ENV_FILE"); path != "" {
		if err := loadEnvFile(path); err != nil {
			return fmt.Errorf("SURL_ENV_FILE: %w", err)
		}
		slog.Info("configuration file loaded", "path", path)
		return nil
	}

	err := loadEnvFile(envFileName)
	switch {
	case os.IsNotExist(err):
		return nil
	case err != nil:
		return err
	}
	slog.Info("configuration file loaded", "path", envFileName)
	return nil
}
