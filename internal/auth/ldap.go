package auth

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-ldap/ldap/v3"

	"github.com/tombreit/surl/internal/model"
)

var (
	// ErrInvalidCredentials is returned for a wrong password, an unknown
	// account and an ambiguous match alike, so the login form cannot be used to
	// enumerate accounts.
	ErrInvalidCredentials = errors.New("invalid credentials")

	// ErrNotAuthorised means the password was correct but the account is not in
	// the required group. This is deliberately distinguishable from the above,
	// because "you are not authorised" is actionable and "wrong password" is
	// not.
	ErrNotAuthorised = errors.New("account is not a member of the required group")

	// ErrTooManyAttempts means Reserve refused the account, so the password was
	// never tried.
	ErrTooManyAttempts = errors.New("too many failed sign-in attempts for this account")
)

// Reserve counts one attempt against an account and reports whether it may go
// ahead.
//
// A backend calls it with the account's own name, once that is known and
// before the password is tried. The caller has only the name as it was typed,
// and one directory account answers to several: the account name, the mail
// address, and every spelling Active Directory considers equal, which includes
// accented letters. Counting only what was typed would give each of those a
// fresh set of guesses at the same password.
type Reserve func(account string) bool

// adInChain is Active Directory's LDAP_MATCHING_RULE_IN_CHAIN. It resolves
// nested group membership on the domain controller in a single round trip.
//
// Without it, a user who is in the required group only via a nested group is
// rejected, which produces mystifying "why can't Alice log in" tickets. It is
// AD-specific and has no OpenLDAP equivalent.
const adInChain = "1.2.840.113556.1.4.1941"

// Authenticator verifies a username and password. The context is the
// request's, so a sign-in the browser has given up on is not pursued. reserve
// must not be nil: leaving the limit out has to fail loudly, not silently.
type Authenticator interface {
	Authenticate(ctx context.Context, identifier, password string, reserve Reserve) (model.User, error)
	// Insecure reports whether the backend is running in a mode that must be
	// visible to the user, so the UI can show a warning banner.
	Insecure() string
}

// LDAPConfig authenticates against Active Directory.
//
// Restricting who may reach the backend at all is the reverse proxy's job, not
// this program's; this only answers "are these credentials good, and is this
// person allowed to use the service".
type LDAPConfig struct {
	URIs         []string
	BindDN       string
	BindPassword string

	// UsersDN is the subtree searched for accounts, and it is what decides who
	// counts as an ordinary user: anyone found here who can bind may create
	// short links and manage their own.
	//
	// In Active Directory this is normally the cn=Users CONTAINER, which is not
	// a group. memberOf never matches a container, so a container DN cannot be
	// used as RequireGroup or AdminGroup below.
	UsersDN    string
	UserFilter string

	// RequireGroup optionally narrows access further to a real security group.
	// Empty means every account under UsersDN may sign in.
	RequireGroup string

	// AdminGroup is a real security group whose members may list, edit and
	// delete every link, not only their own.
	AdminGroup string
	CAFile     string
	SkipVerify bool
	Timeout    time.Duration
}

// Validate reports settings that are missing or unusable, so the service
// refuses to start rather than failing at the first sign-in attempt.
func (c LDAPConfig) Validate() error {
	// The commonest way to lock everyone out is to paste the users container in
	// as the required group. memberOf only ever names a group, so that filter
	// matches nobody and every sign-in is refused as "not authorised".
	if c.RequireGroup != "" && strings.EqualFold(c.RequireGroup, c.UsersDN) {
		return fmt.Errorf("AUTH_LDAP_REQUIRE_GROUP is set to %q, which is the same as "+
			"AUTH_LDAP_USERS_DN — that is a container, not a group, so no account would "+
			"ever match it. Leave AUTH_LDAP_REQUIRE_GROUP empty to admit everyone in that "+
			"container, or set it to a real security group", c.RequireGroup)
	}

	switch {
	case len(c.URIs) == 0:
		return errors.New("AUTH_LDAP_SERVER_URI is required to use the directory")
	case c.BindDN == "":
		return errors.New("AUTH_LDAP_BIND_DN is required to use the directory")
	case c.BindPassword == "":
		return errors.New("AUTH_LDAP_BIND_PASSWORD is required to use the directory")
	case c.UsersDN == "":
		return errors.New("AUTH_LDAP_USERS_DN is required to use the directory")
	}

	// Every password this program handles — the service account's and each
	// person's — crosses this connection. The TLS settings below are handed to
	// the dialer, but the library applies them only to ldaps://; a plain ldap://
	// address is dialled in the clear and every sign-in would then put a
	// password on the wire unencrypted. StartTLS is not implemented, so there
	// is exactly one acceptable scheme.
	for _, uri := range c.URIs {
		u, err := url.Parse(uri)
		if err != nil || u.Host == "" {
			return fmt.Errorf("AUTH_LDAP_SERVER_URI %q is not a URL like ldaps://dc1.example.com", uri)
		}
		if !strings.EqualFold(u.Scheme, "ldaps") {
			return fmt.Errorf("AUTH_LDAP_SERVER_URI %q must use ldaps://: plain ldap:// would send "+
				"passwords in cleartext, and StartTLS is not supported", uri)
		}
	}
	return nil
}

// Configured reports whether a directory has been set up at all. Without one,
// only local administrator accounts can sign in. Any one setting counts, so a
// half-finished setup is refused by Validate rather than quietly left out.
func (c LDAPConfig) Configured() bool {
	return len(c.URIs) > 0 || c.BindDN != "" || c.BindPassword != "" ||
		c.UsersDN != "" || c.RequireGroup != "" || c.AdminGroup != ""
}

func (c LDAPConfig) Insecure() string {
	if c.SkipVerify {
		return "LDAPS certificate verification is disabled (SURL_LDAP_INSECURE_SKIP_VERIFY=1). " +
			"Directory traffic is not protected against interception."
	}
	return ""
}

// tlsConfig builds the TLS settings for one domain controller.
//
// It starts from the system pool and appends the configured CA, so a domain
// controller certificate that already chains to a trusted root works with or
// without SURL_LDAP_CA_FILE being set.
func (c LDAPConfig) tlsConfig(host string) (*tls.Config, error) {
	t := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}

	if c.SkipVerify {
		t.InsecureSkipVerify = true
		return t, nil
	}

	if c.CAFile != "" {
		pem, err := os.ReadFile(c.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read SURL_LDAP_CA_FILE: %w", err)
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("SURL_LDAP_CA_FILE %q contains no usable certificate", c.CAFile)
		}
		t.RootCAs = pool
	}

	return t, nil
}

// dial connects to the first domain controller that answers.
//
// go-ldap dials without a context, so the request's is honoured between
// attempts: a sign-in the browser has abandoned does not go on to try the
// fallback server. Each attempt is bounded by the configured timeout.
func (c LDAPConfig) dial(ctx context.Context) (*ldap.Conn, error) {
	var lastErr error
	for _, uri := range c.URIs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// The TLS ServerName must match the certificate the domain controller
		// presents, so take it from the URI rather than assuming.
		u, err := url.Parse(uri)
		if err != nil {
			lastErr = fmt.Errorf("parse %q: %w", uri, err)
			continue
		}
		tc, err := c.tlsConfig(u.Hostname())
		if err != nil {
			// A configuration error will not improve on the next host.
			return nil, err
		}
		// The dialer timeout is separate from SetTimeout below, which only
		// bounds operations once a connection exists. Without it an unreachable
		// domain controller stalls the sign-in until the operating system gives
		// up — around a minute per server, with the person watching a blank
		// page and the request eventually timing out.
		conn, err := ldap.DialURL(uri,
			ldap.DialWithDialer(&net.Dialer{Timeout: c.Timeout}),
			ldap.DialWithTLSConfig(tc))
		if err != nil {
			slog.Warn("ldap dial failed, trying next server", "uri", uri, "err", err)
			lastErr = err
			continue
		}
		conn.SetTimeout(c.Timeout)
		return conn, nil
	}
	return nil, fmt.Errorf("no LDAP server reachable: %w", lastErr)
}

// Authenticate verifies credentials against Active Directory.
//
// The flow is: bind as the service account, search for the user, rebind as that
// user on a second connection to check the password, then verify group
// membership back on the service connection.
func (c LDAPConfig) Authenticate(ctx context.Context, identifier, password string, reserve Reserve) (model.User, error) {
	// ---------------------------------------------------------------------
	// GUARD — DO NOT REMOVE.
	//
	// RFC 4513: a simple bind carrying a zero-length password is an
	// *unauthenticated* bind, and Active Directory answers it with SUCCESS.
	// Reaching the rebind below with an empty password would therefore
	// authenticate as any account whose name can be guessed: a complete
	// authentication bypass. TestEmptyPasswordRejected covers this.
	// ---------------------------------------------------------------------
	identifier = strings.TrimSpace(identifier)
	if identifier == "" || password == "" {
		return model.User{}, ErrInvalidCredentials
	}

	if c.SkipVerify {
		slog.Error("authenticating with LDAPS certificate verification disabled",
			"identifier", identifier)
	}

	svc, err := c.dial(ctx)
	if err != nil {
		return model.User{}, err
	}
	defer svc.Close()

	// 1. Bind as the service account. A misconfigured service account must
	//    surface as a server error, never as "wrong password" — otherwise
	//    every user is told their password is bad when the real fault is ours.
	if err := svc.Bind(c.BindDN, c.BindPassword); err != nil {
		return model.User{}, fmt.Errorf("service bind as %q failed: %w", c.BindDN, err)
	}

	// 2. Find the user. EscapeFilter is mandatory here: the identifier comes
	//    straight from a login form, and something like `*)(objectClass=*`
	//    would otherwise match every object in the directory.
	filter := fmt.Sprintf(c.UserFilter, ldap.EscapeFilter(identifier))
	res, err := svc.Search(ldap.NewSearchRequest(
		c.UsersDN, ldap.ScopeWholeSubtree, ldap.NeverDerefAliases,
		2, int(c.Timeout.Seconds()), false,
		filter,
		[]string{"distinguishedName", "sAMAccountName", "displayName", "cn", "mail", "userAccountControl"},
		nil,
	))
	if err != nil {
		return model.User{}, fmt.Errorf("user search: %w", err)
	}
	if len(res.Entries) != 1 {
		// Zero means no such account; more than one means the identifier is
		// ambiguous, e.g. a mail address that collides with someone's
		// sAMAccountName. Both are refusals, and both look identical from
		// outside so the form cannot be used to enumerate accounts.
		//
		// The identifier is logged only when it matched something. A name that
		// matches nothing is where a password typed into the username field
		// shows up, and the journal is no place to keep one.
		if len(res.Entries) == 0 {
			slog.Info("login rejected: user search matched no entry")
		} else {
			slog.Info("login rejected: user search matched more than one entry",
				"identifier", identifier, "matches", len(res.Entries))
		}
		return model.User{}, ErrInvalidCredentials
	}
	entry := res.Entries[0]
	userDN := entry.DN

	// The account name is the identity every link and session is filed under.
	// An entry without one — possible with a custom SURL_LDAP_USER_FILTER that
	// matches something other than a user — would start a session belonging to
	// nobody in particular, so it is refused before a password is tried.
	username := strings.ToLower(entry.GetAttributeValue("sAMAccountName"))
	if username == "" {
		slog.Warn("login rejected: the directory entry has no sAMAccountName",
			"identifier", identifier, "dn", userDN)
		return model.User{}, ErrInvalidCredentials
	}

	// 2b. UF_ACCOUNTDISABLE. AD refuses the bind for a disabled account anyway;
	//     checking here only makes the log line clearer.
	if uac := entry.GetAttributeValue("userAccountControl"); uac != "" {
		if v, err := strconv.Atoi(uac); err == nil && v&0x2 != 0 {
			slog.Info("login rejected: account is disabled in AD", "identifier", identifier)
			return model.User{}, ErrInvalidCredentials
		}
	}

	// 2c. Count the attempt against the account that was found, whatever name
	//     was typed to find it. This has to come before the bind below: that is
	//     the step Active Directory counts towards locking the account.
	if !reserve(username) {
		return model.User{}, ErrTooManyAttempts
	}

	// 3. Verify the password on a SEPARATE connection. Rebinding svc as the
	//    user and back again would leave a window in which a concurrent request
	//    used the wrong identity; a second connection removes that class of bug
	//    for the cost of one extra TLS handshake per login.
	userConn, err := c.dial(ctx)
	if err != nil {
		return model.User{}, err
	}
	defer userConn.Close()

	if err := userConn.Bind(userDN, password); err != nil {
		var lerr *ldap.Error
		if errors.As(err, &lerr) && lerr.ResultCode == ldap.LDAPResultInvalidCredentials {
			return model.User{}, ErrInvalidCredentials // AD "data 52e" and friends
		}
		return model.User{}, fmt.Errorf("user bind: %w", err)
	}

	// 4. Authorisation, back on the service connection: a base-scoped search on
	//    the user's own DN using the in-chain matching rule, so nested groups
	//    are resolved by the domain controller in one round trip.
	inGroup := func(groupDN string) bool {
		if groupDN == "" {
			return false
		}
		r, err := svc.Search(ldap.NewSearchRequest(
			userDN, ldap.ScopeBaseObject, ldap.NeverDerefAliases,
			1, int(c.Timeout.Seconds()), false,
			fmt.Sprintf("(memberOf:%s:=%s)", adInChain, ldap.EscapeFilter(groupDN)),
			[]string{"cn"}, nil,
		))
		if err != nil {
			slog.Warn("group membership check failed", "group", groupDN, "err", err)
			return false
		}
		return len(r.Entries) == 1
	}

	if c.RequireGroup != "" && !inGroup(c.RequireGroup) {
		slog.Info("login denied: not in required group",
			"identifier", identifier, "group", c.RequireGroup)
		return model.User{}, ErrNotAuthorised
	}

	return model.User{
		Username: username,
		DisplayName: cmp.Or(
			entry.GetAttributeValue("displayName"),
			entry.GetAttributeValue("cn"),
			identifier,
		),
		Email:   entry.GetAttributeValue("mail"),
		IsAdmin: inGroup(c.AdminGroup),
	}, nil
}
