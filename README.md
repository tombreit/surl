# surl

A tiny, self-hostable Short Uniform Resource Locator.

**One binary, a handful of environment variables, one SQLite file.**

That is the whole installation. There is no database server, no cache, no
container stack, and no settings panel to click through. Configuration lives in
the environment, where your unit file already keeps it, and everything surl
knows lives in one database file, which surl snapshots for you every night. A
15 MB container image holding exactly one executable and one certificate bundle
is there if you prefer one, but nothing needs it.

Short links on your own hardware and your own domain, in about 5,000 lines of Go
with four dependencies.

It makes no assumptions about where it runs. How you supervise it, put a proxy
in front of it, or ship it to a host is deliberately not this repository's
business.

**Status: production.** In use at one institution since September 2026. The
shape is settled, schema changes go through checksummed migrations, and names
are never reissued, so a link issued today keeps resolving.

## Contents

- [Features](#features)
  - [What it does](#what-it-does)
  - [Design decisions](#design-decisions)
  - [Who may do what](#who-may-do-what)
  - [URL structure](#url-structure)
  - [Privacy](#privacy)
- [Requirements](#requirements)
  - [To build and run](#to-build-and-run)
  - [Configuration](#configuration)
  - [Dependencies](#dependencies)
- [Running](#running)
  - [Development](#development)
  - [From a built binary](#from-a-built-binary)
  - [Container image](#container-image)
  - [As a service](#as-a-service)
  - [Behind Apache 2.4](#behind-apache-24)
  - [Trusted proxies](#trusted-proxies)
  - [The surl command](#the-surl-command)
  - [Backups and restore](#backups-and-restore)
  - [Smoke test](#smoke-test)
- [Development notes](#development-notes)
  - [Layout](#layout)
  - [Changing the schema](#changing-the-schema)
  - [Checks and tests](#checks-and-tests)
- [License](#license)
- [Inspiration](#inspiration)

## Features

### What it does

- Shortens a URL to a random name: lowercase, and free of characters that look
  alike on paper
- Optionally takes a name you choose instead, capitals and all
- Expires links after a chosen time, or never
- Redirects instantly with a bare 302, never an interstitial page, and forgives
  the trailing slash or sentence punctuation a link picks up from the text
  around it
- Generates a QR code for every link, as SVG, and can point at an external
  generator for a print-ready one
- Keeps free-text notes, internal to whoever issued the link
- Live search across names, destinations and notes
- Sort by newest, most visited, or least used
- Signs in against Active Directory, so every link says who created it
- Mobile-friendly, and follows the operating system's dark mode

### Design decisions

**Short links are forever.** Once one is printed on a poster or in a paper it
can never be taken back, so permanence comes before tidiness:

- Withdrawing a link makes it answer **410 Gone** with an explanation, rather
  than disappearing into a 404.
- A name is **never reissued**, not even after an administrator deletes a link
  outright. `slug_history` keeps a tombstone forever. Reissuing a retired name
  would silently hijack every poster and PDF carrying it.
- Redirects are **always 302**, never 301, and that is not configurable. A
  browser that has seen a permanent redirect may keep using it long after the
  destination changes, and there is no way to call it back. That would destroy
  the one thing this service promises: that the owner can correct where a
  printed link points.
- `surl export` writes a CSV of every link, withdrawn and expired ones
  included, so the record survives this program being retired. Turning it into
  redirect rules for whatever serves the domain next is a short script, and
  deliberately not this program's job.

**A generated name is built to be read off paper; a chosen one is built to be
read.**

- The generated alphabet is 32 characters, digits 2–9 and `a`–`z` without `l`
  and `o`, so `0`/`O` and `1`/`l`/`I` never appear in a name nobody chose, and
  it is lowercase throughout, so there is no case to get wrong when typing it
  back in.
- A name somebody chooses is a word they already know, so capitals are allowed
  and kept exactly as written: `AnnualReport` prints, copies and encodes as
  `AnnualReport`.
- What is stored and looked up is always the lowercase form, so `AnnualReport`
  resolves from `annualreport`, `ANNUALREPORT` or anything in between, and
  claiming one claims them all. Two names that differ only in case can never be
  two different links, and retiring one retires both.

**The built-in QR code is deliberately plain.** A correct QR code and nothing
more: no logo, no colours, no choice of format. An institution that needs a
print-ready mark sets `SURL_QR_GENERATOR_URL` to its own generator, which then
appears under the code on every link's page. Growing a QR studio into a URL
shortener is how a small program stops being one.

**There is no anonymous create mode, and there never should be.** An open
redirector on your domain is a phishing tool and a blocklist risk.

**A query string is not passed on.** `s.example.org/abc?utm_source=newsletter`
goes to the destination exactly as it was saved, without the
`?utm_source=newsletter`.

- Otherwise anyone could hang parameters of their own on a link under your
  domain, `?next=https://evil.example`, and have the destination act on them.
- To tell channels apart, make one link per channel, such as `/report-poster`
  and `/report-mail`, each pointing at its own tagged destination; surl then
  counts them separately as well. Newsletter tools that tag every link
  automatically lose their tags here, so tag the destination instead.

**"Least used" is the retirement view.** Sorting by it puts links nobody has
ever followed first, then the ones unfollowed for longest. Because a name can
never be reissued, deciding what to withdraw has to start from what nobody is
using; this is the question the counting exists to answer.

**There is always a way back in.** Authentication normally goes through the
directory, which leaves the service unreachable exactly when the directory is:
an expired service-account password or a domain controller outage would lock
out the very people who could fix it.

- Local administrator accounts are the answer, and they are checked *before*
  the directory is contacted at all.
- They are always administrators, they cannot be created through the web
  interface, and a session using one is labelled *local account* on every
  page. Signing in this way bypasses Active Directory and nobody should be
  unaware they have done so.
- A local account **shadows a directory account of the same name**: once
  `surl admin add breitner` exists, the directory is never asked about
  `breitner`. Give local accounts a name the directory does not have, such as
  `breitner-local`.
- They are created with `surl admin add`; see [The surl command](#the-surl-command).

**The front end has no build step and no dependencies.**

- One hand-written stylesheet and a handful of ES modules loaded directly by
  the browser: no bundler, no Node, no `node_modules` to keep patched for the
  next decade.
- The JavaScript is progressive enhancement only. With it blocked, the copy
  button stays hidden, names are checked when the form is submitted, and the
  confirmation dialogs are skipped. Nothing becomes unusable.
- Assets are served from `/static/<hash>/…`, where the hash covers the whole
  directory. That is what makes the year-long immutable cache safe, and it is
  why the hash is in the path rather than a `?v=` query: ES modules import each
  other by relative path, and a query string cannot be attached to a static
  import specifier. A versioned directory means every import inherits the right
  cache key for free.

### Who may do what

Two tiers, both decided by the directory:

| | Ordinary user | Administrator |
|---|---|---|
| Who | anyone under `AUTH_LDAP_USERS_DN` who can bind | a member of `SURL_LDAP_ADMIN_GROUP` |
| Create links | yes | yes |
| See, edit and withdraw | their own | anyone's |
| List | their own | everyone's |
| Delete permanently | no | yes |
| Download the CSV export | no | yes |

- `AUTH_LDAP_USERS_DN` is a *container*, not a group. `memberOf` never matches
  a container, so it cannot be used as `AUTH_LDAP_REQUIRE_GROUP`; the service
  refuses to start if you try, because the failure it produces otherwise is
  "nobody is authorised" and that is a miserable thing to debug.
- Nor should you reach for `Domain Users`: in Active Directory that is normally
  the primary group, and primary group membership lives in `primaryGroupID`
  rather than `memberOf`.
- Administrator status is decided at sign-in and kept for the session, at most
  12 hours. `surl admin revoke-sessions <name>` makes a change take effect at
  once; otherwise removing someone from the group takes effect when their session
  ends.

### URL structure

The namespace is split in two, so a reverse proxy can restrict the backend to
trusted networks with a single rule:

| Zone | Paths | Reachable from |
|---|---|---|
| Public | `/{slug}`, `/qr/{slug}` (`.svg` accepted), `/static/`, `/healthz`, `/healthz/ready`, `/robots.txt` | anywhere |
| Backend | `/manage` and `/manage/…` | wherever you choose to allow it |

- **The network restriction is the reverse proxy's job, not this program's.**
  surl authenticates; it does not decide who may reach it. Keeping every
  administrative route under one prefix means whatever sits in front of it
  needs one rule: an Apache `<LocationMatch "^/manage(/|$)">` (see
  [Behind Apache 2.4](#behind-apache-24)), an nginx `location /manage/`, or
  the equivalent wherever you terminate TLS.
- A test asserts that every backend route really is under `/manage`, so that
  restriction cannot quietly stop covering something.
- `/` redirects to `/manage/`; `/manage` redirects to `/manage/`.
- Names the service uses itself (`manage`, `qr`, `static`, `healthz`,
  `robots.txt`, `favicon.ico`) and a list of likely future or alarming ones
  (`admin`, `api`, `login`, `wp-admin`, `server-status`, …) cannot be chosen as
  short links, and a test fails if a route is added without reserving its name.
- The reverse case is checked too: a name reserved *after* a link already took
  it. On every start surl logs any existing link whose name is now reserved, as
  an error when a route already hides it and as a warning when it merely could.
  It never refuses to start over this, and it cannot rename the link, because
  names are forever, so the fix is to move the route or take the word back off
  the list.

### Privacy

What surl stores, about whom, and for how long: the material for a record of
processing activities. This describes the program; it is not legal advice.

- **People who follow a short link.** Nothing that identifies them. A redirect
  adds one to a counter for that link and that day. There are no IP addresses,
  user agents, referrers or per-click rows anywhere in the schema, the public
  pages set no cookies, and the fonts are served by surl itself, so a visit
  contacts no third party. A `HEAD` request, which is what link checkers and
  mail scanners send, is answered but not counted.
- **The one place visitors' addresses do appear is the reverse proxy's access
  log**, which is outside surl. Either log without the address or rotate the
  log away after a few days; see [Behind Apache 2.4](#behind-apache-24).
- **Refused sign-ins are logged with their address**, and with the account if
  the directory knew it, never with the name as typed. This is surl's own log
  (standard output, so usually the journal), and how long it is kept is up to
  the host. Look for `msg="sign-in refused"`: many accounts from one address, or
  one account over days, is somebody guessing.
- **People who sign in.** Every link records who created it: their account
  name, display name and e-mail address, copied from the directory at the time.
  That is kept as long as the link exists, and deliberately outlives the
  directory account: the point is to know whom to ask about a printed link
  years later. A session holds the same three fields for at most 12 hours.
- **The audit trail** records sign-ins and every change to a link, which are
  never pruned, and refused sign-ins, which are deleted after 90 days by the
  nightly maintenance. A refusal for a wrong password or an unknown name does
  not record what was typed, because that is where a password entered into the
  username field would end up; a refusal for an account outside the required
  group records the account. The daily visit counts are never pruned either.
- **Copies.** `backup/` in the data directory holds the last `SURL_BACKUP_KEEP`
  snapshots (14 by default) and a CSV of every link, and both contain all of
  the above. A deleted link leaves the live database at once and the snapshots
  as they age out. Session tokens are stored only as hashes, so a snapshot
  holds nothing that would work as a cookie.
- **Legal pages.** `SURL_PRIVACY_URL` and `SURL_IMPRINT_URL` put your privacy
  notice and imprint in the footer of every page, including the 404 and 410
  pages that strangers see.
- **Short links are not secret.** A generated name is random, but anyone can
  try names: with *N* links, about one guess in 32⁷/*N* finds one. Do not put
  anything behind a short link that a stranger must not find.

## Requirements

### To build and run

- **Go 1.26** to build from source, or any OCI container runtime (podman,
  docker) to use the image, which is built for `linux/amd64`. Nothing else: no
  database server, no Node, no cgo.
- **A TLS-terminating reverse proxy** in front of it. surl speaks plain HTTP
  and must only be reachable through the proxy, on the same host or a private
  network. The proxy has to pass the `Host` header through unchanged (Apache:
  `ProxyPreserveHost On`); the CSRF defence compares it with `Origin`, and
  every form in the backend answers 403 otherwise.
- **A directory** (Active Directory, over `ldaps://`) if colleagues are to
  sign in with their own accounts. Optional: without one, only local
  administrator accounts exist.
- **A persistent directory** for the SQLite database and its snapshots. It is
  created private to the account surl runs as, and every file surl writes is
  `0600`.

### Configuration

Everything is read from the environment:

- A `.env` file in the working directory is read automatically when one is
  there, the arrangement you would expect coming from Django. Copy
  [`.env.example`](.env.example) to `.env` and edit it, or set `SURL_ENV_FILE`
  to use a different path; a file named there must exist.
- Anything already set in the real environment wins over the file. A container
  passing `-e`, or a unit file, has to be able to override a `.env` that
  travelled along with the data directory, not the other way round.
- Values run to the end of the line, so commas, spaces and equals signs need no
  quoting, which is what makes a distinguished name bearable to write. There is
  no interpolation: a `$` is a dollar sign.

#### Core

| Variable | Default | Meaning |
|---|---|---|
| `SURL_ENV_FILE` | `./.env` | Configuration file to read. The default is optional; a path set here must exist |
| `SURL_DATA_DIR` | `./data` | Where the SQLite database and nightly snapshots live |
| `SURL_LISTEN` | `:8080` | Address to listen on. Unprivileged by default, so no capability is needed to bind it |
| `SURL_BASE_URL` | `http://127.0.0.1:8080` | Public origin. **Every short link and every QR code encodes this**, and it is never taken from the `Host` header |
| `SURL_ADMIN_BASE_URL` | — | Only if the backend is served from a different name than the short domain |
| `SURL_SECURE_COOKIES` | `1` | Set to `0` only when serving over plain http |
| `SURL_TRUSTED_PROXIES` | loopback | The address your reverse proxy connects to surl from. Addresses and CIDR ranges, comma-separated, or `none`. See [Trusted proxies](#trusted-proxies) |
| `SURL_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |
| `SURL_SLUG_LENGTH` | `7` | 32⁷ ≈ 3.4 × 10¹⁰ names |
| `SURL_BACKUP_KEEP` | `14` | Snapshots to keep |

#### Branding

Deliberately small: this is a short-link service, not a theming engine. The
layout and typography are the product; the name and the mark are yours.

| Variable | Default | Meaning |
|---|---|---|
| `SURL_BRAND_NAME` | `SURL` | Shown in the header and in page titles |
| `SURL_BRAND_TAGLINE` | *(a short description)* | One line under the name, on every page, saying what this is for |
| `SURL_CONTACT_EMAIL` | — | Who to ask for help, shown in the footer. Left out entirely if unset |
| `SURL_BRAND_LOGO` | — | An SVG, base64-encoded, shown in the name's place; the name then moves in front of the tagline |
| `SURL_BRAND_LOGO_DARK` | — | An optional second mark, also base64-encoded, for readers whose system prefers dark. Most institutional logos are one dark colour and disappear otherwise |
| `SURL_QR_GENERATOR_URL` | — | An external QR-code generator, offered beside the plain SVG on every link's page. A `{url}` in it is replaced with the short link. Left out entirely if unset |
| `SURL_PRIVACY_URL` | — | Your privacy notice, linked in the footer of every page, the public 404 and 410 pages included. Left out entirely if unset |
| `SURL_IMPRINT_URL` | — | Your imprint, likewise. Where one is required (in Germany, §5 DDG), it is required on the pages strangers see too |

- The tagline matters more than it looks: people use a short-link service a
  few times a year and land on its pages from links they were handed. Someone
  reaching a 410 months later should be able to tell what service is telling
  them that.
- The logo is rendered through `<img src="data:…">`, which is what makes
  accepting an arbitrary SVG safe: browsers do not run scripts in an SVG loaded
  as an image, and the Content-Security-Policy allows `data:` for images only.
  It is decoded and checked when the service starts, so a value that is not an
  SVG stops it there rather than showing a broken image on every page. To turn
  a file into the value: `base64 -w0 logo.svg` (on macOS, `base64 -i logo.svg`).

#### Directory

Leave these out and only local administrator accounts can sign in. Set one and
all of the required ones must be set, or the service refuses to start.

| Variable | Meaning |
|---|---|
| `AUTH_LDAP_SERVER_URI` | e.g. `ldaps://dc1.example.com`. **`ldaps://` only**: a plain `ldap://` address is refused at startup, because it would carry every password in cleartext, and StartTLS is not supported |
| `AUTH_LDAP_SERVER_URI_FALLBACK` | Optional second server, tried if the first does not answer |
| `AUTH_LDAP_BIND_DN` | Service account used to search for users |
| `AUTH_LDAP_BIND_PASSWORD` | Its password |
| `AUTH_LDAP_USERS_DN` | Subtree searched for accounts. Being found here is what makes someone an ordinary user |
| `AUTH_LDAP_REQUIRE_GROUP` | Optional. Narrows sign-in to a real security group. See [Who may do what](#who-may-do-what) about containers and primary groups |
| `SURL_LDAP_ADMIN_GROUP` | Security group whose members administer every link |
| `SURL_LDAP_USER_FILTER` | Override the search filter. The default accepts both `sAMAccountName` and `mail` |
| `SURL_LDAP_CA_FILE` | PEM of the directory's certificate authority, if it is not a public one. Appended to the system bundle. Alternatively mount the host's bundle over `/etc/ssl/certs/ca-certificates.crt`; see [Container image](#container-image) |
| `SURL_LDAP_INSECURE_SKIP_VERIFY` | Escape hatch. Logs an error on every sign-in and shows a banner |
| `SURL_LDAP_TIMEOUT` | `10s` by default. Bounds both the connection and each operation |

The variable names deliberately match the `django-auth-ldap` convention, so
values can be copied across from an existing deployment unchanged.

### Dependencies

Four, all direct:

- `modernc.org/sqlite`: SQLite without cgo, which is what makes a static binary
  and a `FROM scratch` image possible
- `github.com/go-ldap/ldap/v3`
- `github.com/piglig/go-qr`
- `golang.org/x/crypto`: bcrypt, for local administrator passwords

Everything else (routing, templating, sessions, CSRF) is the standard library.

## Running

### Development

```bash
SURL_DATA_DIR=./data go run ./cmd/surl admin add dev   # once; prints a password
make run      # http://127.0.0.1:8080, sign in with that account
make check    # gofmt, go vet, tests with coverage
```

Sign-in works the same as in production: local accounts first, then the
directory. Without directory settings only local accounts exist, and those are
always administrators; with a `.env` that points at the directory, `make run`
uses it too.

### From a built binary

`make build` produces `./surl`, which is all you need to copy anywhere. It is a
convenience, not a requirement: in a checkout, `CGO_ENABLED=0 go build -trimpath
./cmd/surl` builds the same thing, and Go records the version and commit in the
binary by itself (`./surl version`, `go version -m ./surl`). `CGO_ENABLED=0` is
what makes it a static binary.

```bash
SURL_DATA_DIR=/var/lib/surl ./surl admin add ops-local --name "Operations"
SURL_DATA_DIR=/var/lib/surl ./surl serve
```

### Container image

The image is plain OCI and has no opinion about what runs it:

```bash
make image                              # or OCI=docker make image
make image-run                          # runs it with the database on a volume
```

It runs as an unprivileged user on an unprivileged port, so it needs no added
capability and no sysctl:

```bash
podman run -d --name surl \
  -p 127.0.0.1:8080:8080 -v surl-data:/data \
  -e SURL_BASE_URL=https://s.example.org \
  --user 65532:65532 --read-only --cap-drop=ALL --tmpfs /tmp \
  surl:latest
```

- The image is built `FROM scratch`: one executable and one certificate bundle,
  no shell, no `curl`. Its `/data` directory is owned by uid 65532, so a fresh
  named volume seeded from it is writable by that user.
- For a health check, the binary probes itself: run `/surl healthcheck` as the
  runtime's health command (it asks `/healthz` on `SURL_LISTEN` and exits
  non-zero if that fails).
- LDAPS needs a trust store; the image carries the usual public bundle. If the
  directory's certificate authority is not in it, either mount the host's own
  bundle over the image's (`-v /etc/ssl/certs/ca-certificates.crt:/etc/ssl/certs/ca-certificates.crt:ro`,
  no setting needed: the app then trusts what the host trusts), or mount the
  CA's PEM anywhere and point `SURL_LDAP_CA_FILE` at it; that one is appended
  to the bundle, not substituted.
- The bundle and Go's certificate checks are fixed when the image is built, so a
  distrusted CA reaches the container only through a rebuild. Rebuild and replace
  the image when one is announced. Mounting the host's bundle, as above, picks up
  the host's roots without a rebuild, but not fixes in Go itself.
- A domain controller certificate issued by an institutional or
  research-network CA (an AD-internal CA, DFN, the GÉANT community CAs) is
  trusted by every workstation on site and still unknown to the image. Test
  against the public roots alone, not against a workstation's store:
  `openssl s_client -connect dc1.example.com:636 -CAfile <Mozilla roots only> -no-CApath`.

### As a service

There is nothing to orchestrate: one process, one directory.

- Point `SURL_DATA_DIR` at persistent storage.
- Put a TLS-terminating reverse proxy in front, restrict `/manage/` there, and
  supervise the process however you normally do.
- Migrations run automatically at startup, before the listener binds, so a
  request can never reach a half-migrated database.
- `/healthz` answers as long as the process runs and never touches the
  database, so it is the liveness probe. `/healthz/ready` also reads the
  database and answers `503` when it cannot, for a monitor that wants to know
  whether redirects would actually work.
- A snapshot and CSV export are written 30 seconds after every start and then
  nightly at 03:00 UTC; see [Backups and restore](#backups-and-restore).
- On `SIGTERM` the process stops accepting connections, finishes the requests in
  flight, writes out the visit counts they produced, and exits, within about
  15 seconds. Give it that long before killing it.

### Behind Apache 2.4

surl speaks plain HTTP and leaves TLS to whatever is in front of it. A minimal
Apache 2.4 virtual host, for surl listening on `127.0.0.1:8080` with
`SURL_BASE_URL=https://s.example.org`:

```apache
# Needs mod_ssl, mod_proxy, mod_proxy_http and mod_headers
# (Debian: a2enmod ssl proxy proxy_http headers).

<VirtualHost *:80>
    ServerName s.example.org
    Redirect permanent / https://s.example.org/
</VirtualHost>

<VirtualHost *:443>
    ServerName s.example.org

    SSLEngine on
    SSLCertificateFile    /etc/ssl/certs/s.example.org.pem
    SSLCertificateKeyFile /etc/ssl/private/s.example.org.key

    Header always set Strict-Transport-Security "max-age=31536000"

    ProxyRequests     Off
    ProxyPreserveHost On
    ProxyPass         / http://127.0.0.1:8080/
    ProxyPassReverse  / http://127.0.0.1:8080/

    # The backend, for trusted networks only.
    <LocationMatch "^/manage(/|$)">
        Require ip 192.0.2.0/24 2001:db8::/32
    </LocationMatch>
</VirtualHost>
```

Why each part is there:

- **`ProxyPreserveHost On` is required.** The CSRF defence compares a form
  submission's `Origin` with its `Host`. Without this line Apache sends
  `Host: 127.0.0.1:8080`, and every form in the backend fails with 403.
- **`<LocationMatch "^/manage(/|$)">`** covers `/manage` and everything beneath
  it, the whole backend, which a test keeps under that one prefix, and nothing
  else. It does not catch a public short link that merely starts with the same
  letters, such as `/managers`.
- **No `X-Forwarded-*` headers to set.** surl never builds a URL from the
  request: every short link and QR code comes from `SURL_BASE_URL`. The one
  header it reads, `X-Forwarded-For`, is appended by `mod_proxy_http` unasked.
  Which connections surl believes it from is up to you; see
  [Trusted proxies](#trusted-proxies).
- **HSTS belongs here**, because only the proxy knows the connection was
  encrypted, and it is what stops a first visit over `http://` from being
  intercepted before the redirect. The `:80` redirect is permanent, but it only
  moves the same path from `http` to `https`, so it takes nothing away from the
  promise that a link's destination can always be changed.
- **A separate backend name** (`SURL_ADMIN_BASE_URL`) gets its own virtual host
  with the same proxy lines. Keep the `LocationMatch` on *both*, or the backend
  stays reachable through the short domain.
- **The access log is where visitors' addresses end up.** surl keeps none, but
  Apache's default formats record every visitor's IP address. Either log
  without it, for example
  `LogFormat "%t \"%r\" %>s %b" surl` with `CustomLog ${APACHE_LOG_DIR}/surl.log surl`,
  or keep the default and rotate it away after a few days. Keeping addresses
  for a few days is also what lets something like fail2ban turn away a client
  walking the name space with bursts of 404s.

### Trusted proxies

surl counts failed sign-ins, to slow down password guessing and to keep it from
locking accounts in the directory: 5 per account and 20 per address within 15
minutes. An account is counted under its own name, whichever way it was typed,
and an IPv6 address by its /64 network. A correct sign-in clears the account's
count but not the address's.

Behind a reverse proxy every connection arrives from the proxy, so surl reads
the visitor's real address from the `X-Forwarded-For` header the proxy adds.
Anyone can send that header, though, so surl believes it only on connections
from the addresses in `SURL_TRUSTED_PROXIES`.

**The rule: put in the address your proxy connects to surl *from*.** Not your
users' addresses, and not the server's public address. Prefer single addresses;
use a range only if nothing but proxies can connect from it, such as a
container network.

| Setup | `SURL_TRUSTED_PROXIES` |
|---|---|
| Apache and surl on the same host, surl listening on `127.0.0.1:8080` (binary, systemd) | leave it unset: the default is loopback |
| surl in a container with its port published on the host, Apache on the host | the container network's gateway, typically `172.17.0.1` (Docker) or `10.88.0.1` (rootful Podman). Rootless Podman varies: find it as below |
| The same in rootless Podman with `--network pasta` | the container's *own* address, not a gateway: pasta passes on connections to the host's loopback from it. Give the container a fixed one (`pasta:-a,…`), or it takes over the host's |
| Apache on another machine, e.g. `192.0.2.10` | `192.0.2.10` |
| Load balancer `192.0.2.5` → Apache `192.0.2.10` → surl | `192.0.2.5, 192.0.2.10` |
| Nothing in front of surl | `none` |

**Finding the address for sure**, in any setup:

1. Start surl with `SURL_TRUSTED_PROXIES` unset.
2. Sign in once through the proxy. A wrong password is fine.
3. The log shows the address the proxy connected from:
   ```
   level=WARN msg="X-Forwarded-For ignored: the peer is not in SURL_TRUSTED_PROXIES, …" peer=10.88.0.1
   ```
4. Set exactly that address, `SURL_TRUSTED_PROXIES=10.88.0.1`, and restart.
5. Sign in once more. The warning no longer appears.

**The two ways to get it wrong:**

- **Too little**, so the proxy is missing: the warning above appears, and every
  failed sign-in counts against the proxy's address. Twenty mistakes by anyone
  lock everyone out for 15 minutes.
- **Too much**, such as `10.0.0.0/8` while your users sign in from `10.x`
  addresses: any of them can put a made-up address in the header and get past
  the limit.

### The surl command

`surl` is one binary. `surl serve` runs the site; the other subcommands
administer it, and they need nothing but the database:

```
serve         run the site (the default)
migrate       apply pending migrations and exit
admin         local administrator accounts: add, list, passwd, remove
export        write every link as CSV to stdout, or to -out <file>
backup        write a snapshot and the CSV export now, and prune old snapshots
healthcheck   ask /healthz on SURL_LISTEN; exit non-zero if it does not answer
version       print the version and exit
```

`SURL_DATA_DIR` is the only variable any of them require: they touch nothing
but the database, so no directory configuration has to be present to run them.
That is deliberate: the recovery commands must work when the directory
configuration is the thing that is broken.

```bash
surl admin add ops-local --name "Operations"   # prints a generated password once
surl admin list
surl admin passwd ops-local --password-stdin
surl admin remove olddeputy                    # refuses to remove the last one
surl admin revoke-sessions jdoe                # sign one account out everywhere
surl admin revoke-sessions --all               # sign everybody out
surl export -out links.csv
surl backup
```

How to invoke that in each context:

- **From a checkout:** `SURL_DATA_DIR=./data go run ./cmd/surl admin list`
- **From a built binary:** `SURL_DATA_DIR=/var/lib/surl ./surl admin list`
- **Inside a container:** `podman exec surl /surl admin list` (or `docker exec`).
  The absolute `/surl` matters, and so does giving it a command: the image has
  no shell and no `PATH`, so anything that would drop you into `sh` cannot work
  against it. `exec` passes the container's environment through, so
  `SURL_DATA_DIR` already points at the volume.

### Backups and restore

Copying a live SQLite file is not crash-consistent: a copy taken mid-write can
be unusable. surl therefore writes its own consistent snapshots, beside the
database, so whatever copies the data directory picks them up without being
told about them separately.

- `<data>/backup/surl-<UTC timestamp>.db` is a `VACUUM INTO` snapshot: a
  complete, consistent database file, written 30 seconds after every start and
  nightly at 03:00 UTC, or on demand with `surl backup`. The newest
  `SURL_BACKUP_KEEP` are kept.
- `<data>/backup/links.csv` is refreshed alongside: every column of every link,
  withdrawn and expired ones included.
- Back up the whole data directory and you have everything. If your backup tool
  copies live files, restore from a snapshot, not from `surl.db`.
- The tables are `STRICT`, so an external tool opening the file (`sqlite3`, a
  database browser) needs SQLite 3.37 or newer.

To restore:

1. Stop the service.
2. Copy the chosen snapshot over `<data>/surl.db`, and delete `surl.db-wal` and
   `surl.db-shm` if they exist.
3. Start the service. An older snapshot is brought up to the current schema by
   the migrations at startup.

### Smoke test

Run from a workstation, not the host, so the proxy and TLS are in the path.
Replace the slugs with real ones.

```bash
BASE=https://s.example.org

curl -sSI $BASE/healthz            # 200
curl -sSI $BASE/healthz/ready      # 200; 503 means the database is unreadable
curl -sSI $BASE/<slug>             # 302, Location: the destination, Cache-Control: no-store
curl -sSI "$BASE/<slug>?x=1"       # the same Location, without ?x=1
curl -sSI $BASE/<withdrawn-slug>   # 410, not 404
curl -sSI $BASE/definitelynotaslug # 404
curl -sSI $BASE/manage             # 301 to /manage/

# There must be no public create path.
curl -sS -o /dev/null -w '%{http_code}\n' -X POST $BASE/manage/links \
     -d 'target_url=https://example.org'                      # 401

# A cross-origin POST must be refused before anything else looks at it.
curl -sS -o /dev/null -w '%{http_code}\n' -X POST $BASE/manage/login \
     -H 'Origin: https://evil.example' -H 'Sec-Fetch-Site: cross-site' \
     -d 'username=x&password=y'                               # 403

# An empty password must not authenticate anyone: 401, and no Set-Cookie.
curl -sSi -X POST $BASE/manage/login -d 'username=<real account>&password=' | grep -i 'HTTP/\|set-cookie'
```

Then sign in with a real account and confirm the display name and address
come from the directory, and that someone outside `AUTH_LDAP_REQUIRE_GROUP` is
told they are not authorised rather than that their password is wrong.

**Scan a QR code with a phone.** The address it opens must begin with
`SURL_BASE_URL`. This is the single best check that the base URL is right, and
a printed QR code cannot be recalled.

## Development notes

### Layout

```
cmd/surl/            entrypoint: CLI subcommands, wiring, graceful shutdown
internal/
  config/            the environment turned into typed configuration
  model/             domain types and their rules: links, users, slugs
  store/             every SQL statement, plus schema.sql and migrations/
  auth/              local administrator accounts, then Active Directory
  web/               routes, handlers, rendering, templates, static assets
  backup/            CSV export and snapshots
```

This follows the `cmd/` + `internal/` convention rather than the full
`golang-standards/project-layout` tree; that repository is not an official Go
standard, and `/pkg`, `/api` and friends would be ceremony for a single binary
this size. `internal/` is enforced by the compiler: nothing here can be imported
from outside the module.

### Changing the schema

You edit `schema.sql` first, then write the migration by hand. No external tool
is involved: a test replays `migrations/` into one throwaway SQLite database,
loads `schema.sql` into another, and fails until the two agree, listing every
difference. That failure output is the to-do list for the migration.

```bash
make migration name=add_something   # scaffolds internal/store/migrations/<utc timestamp>_add_something.sql
make check-migrations               # like makemigrations --check: what is still missing?
make migration-sums                 # freeze the file once it is right; commit both
```

- A migration is a plain SQL file, usually a handful of lines. For anything
  `ALTER TABLE` cannot express (dropping a column, changing a type or a
  constraint) copy the table-rebuild pattern from an existing migration: create
  `new_x`, copy the rows, `DROP` the old table, rename, recreate the indexes.
- A migration that has shipped is never edited again. `migrations/SUMS` records
  each file's checksum in `sha256sum` format and a test refuses any change to a
  recorded file, because the runner numbers versions by position and a deployed
  database remembers only that number.
- For the same reason a new migration must sort after every shipped one. A file
  written on a branch last week and merged after this week's has an earlier
  timestamp and would slip in between; the same test refuses it. Rename it with
  a current timestamp.
- Migrations are applied at startup, before the listener binds, and by
  `surl migrate`.
- One trap worth knowing about, because it is invisible until it bites: a table
  rebuild is bracketed with `PRAGMA foreign_keys = off`, which is a **silent
  no-op inside a transaction**. Since `link_hits_daily` references `links` with
  `ON DELETE CASCADE`, that would quietly delete every visit count in the
  database. The migration runner therefore disables enforcement outside the
  transaction and runs `PRAGMA foreign_key_check` before committing instead.
  `TestTableRebuildKeepsReferencingRows` covers it.

### Checks and tests

```bash
make check             # fmt-check, vet, tidy-check, test: what the commit hook runs
make fmt               # gofmt -w, fixes what fmt-check complains about
make check-migrations  # TestMigrationsMatchSchema and TestShippedMigrationsAreFrozen only
make lint              # staticcheck; optional, not part of the hook
```

Every check uses the Go toolchain alone. `make hooks`, once per clone, installs
a git pre-commit hook that runs them before each commit:

- It creates `.venv/` (gitignored) with [pre-commit](https://pre-commit.com)
  in it; nothing is installed globally. Python 3 is the only extra requirement.
- On every commit: gofmt, `go vet`, `go mod tidy -diff`, the migration tests
  (so a change to `schema.sql` without a migration, or an edit to a shipped
  one, is refused with the difference listed) and the whole test suite, plus
  the framework's own checks for trailing whitespace, merge markers, large
  files and private keys. Expect ten to fifteen seconds.
- To bypass one hook in an emergency, `SKIP=go-test git commit …`; to bypass
  them all, `git commit --no-verify`. Both leave a commit that `make check`
  will fail on.

The web tests run the real handler chain over a real SQLite database with a
stand-in directory, so they exercise the same SQL and the same middleware the
service runs. `TestEmptyPasswordRejected` in `internal/auth` is the most
important test in the repository; the comment above it says why.

### Updating

```bash
make outdated   # newer Go patch release, newer versions of the modules compiled in
make upgrade    # raise both, go mod tidy, then make check and make vulncheck
make vulncheck  # govulncheck: known vulnerabilities that surl's code can reach
```

The Go toolchain's own `go list -m -u`, `go get` and `go mod tidy` do the work;
govulncheck is the Go team's scanner, run like staticcheck without touching
`go.mod`. `make upgrade` moves Go to the newest patch of the release `go.mod`
names and each module to its newest minor or patch version. A new major version
of a module, or a new Go release (1.26 to 1.27, which also changes the tag in the
`Containerfile`), is a change by hand. Nothing reaches a running instance until
its image is rebuilt and replaced.

## License

[EUPL-1.2](LICENSE), the European Union Public Licence.

## Inspiration

- <https://codeberg.org/SinTan1729/chhoto-url>
- <https://github.com/shlinkio/shlink>
