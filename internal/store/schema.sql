-- surl — desired database schema.
--
-- THIS IS THE SCHEMA FILE YOU EDIT FIRST. It is the models.py analogue: a
-- single readable document describing the schema as it should be.
--
-- Files in migrations/ are written by hand and take a deployed database from
-- one version of this file to the next. TestMigrationsMatchSchema replays them
-- and fails, listing every difference, until they produce exactly this schema:
--
--     make migration name=add_something    # scaffold the file, then write it
--     make check-migrations                # what is still missing?
--     make migration-sums                  # freeze it before committing
--
-- A migration that has shipped is never edited again; write another.
--
-- Conventions:
--   * Timestamps are UTC ISO-8601 stored as TEXT.
--   * STRICT tables throughout, so a type error is an error and not a silent
--     coercion.

-- Short links.
CREATE TABLE links (
    id               INTEGER PRIMARY KEY,
    -- The canonical name: always lowercase, and the only thing anything ever
    -- looks a link up by. Keeping the key lowercase is what makes a short link
    -- work whatever case it is typed in, and what stops "AnnualReport" and
    -- "annualreport" from being two different links.
    slug             TEXT    NOT NULL,
    -- The same name as the person chose to write it, capitals and all, which
    -- is what gets printed, copied and encoded into the QR code. Empty means
    -- it is written exactly like the canonical form, which is always the case
    -- for a generated slug.
    slug_display     TEXT    NOT NULL DEFAULT '',
    target_url       TEXT    NOT NULL,
    -- Free-text notes, searchable alongside slug and target_url. The only
    -- description a link carries: a separate title said less than a note.
    notes            TEXT    NOT NULL DEFAULT '',
    -- The creator is denormalised on purpose. AD accounts are deleted when
    -- people leave the institute, but the attribution has to outlive the
    -- account, so a frozen copy is stored on the link itself. There is
    -- deliberately no users table: identity lives in AD.
    created_by       TEXT    NOT NULL,
    created_by_name  TEXT    NOT NULL DEFAULT '',
    created_by_mail  TEXT    NOT NULL DEFAULT '',
    created_at       TEXT    NOT NULL,
    updated_at       TEXT    NOT NULL,
    -- NULL means the link never expires.
    expires_at       TEXT,
    -- Soft delete. Non-NULL means the redirect answers 410 Gone rather than
    -- disappearing, so an old poster gets an explanation instead of a 404.
    disabled_at      TEXT,
    disabled_by      TEXT,
    hit_count        INTEGER NOT NULL DEFAULT 0,
    last_hit_at      TEXT,

    CHECK (slug <> '' AND length(slug) <= 64),
    -- Same name, same length, differing only in case. lower() folds ASCII
    -- A-Z, which is the whole of the character set a slug may use.
    CHECK (slug_display = '' OR lower(slug_display) = slug),
    -- Defence in depth against javascript:, data: and file: targets. The Go
    -- layer validates properly; this makes a bad row impossible even when
    -- someone edits the database with the sqlite3 CLI.
    CHECK (target_url LIKE 'http://%' OR target_url LIKE 'https://%'),
    CHECK (length(target_url) <= 4096),
    -- A raw space is not valid in a URL — RFC 3986 requires it percent-encoded
    -- — and one would break any plain-text handling of the address downstream.
    CHECK (target_url NOT GLOB '*[ 	]*')
) STRICT;

CREATE UNIQUE INDEX links_slug ON links (slug);
CREATE INDEX links_created_by_idx ON links (created_by, id DESC);
CREATE INDEX links_expires_idx ON links (expires_at);

-- Slug tombstones. Every slug ever issued is recorded here and rows are NEVER
-- removed, including when an admin hard-deletes a link. This is what makes
-- hard-delete safe: the link row can go, but the slug can never be handed out
-- again pointing at a different target. Reissuing a retired slug would silently
-- hijack every poster, PDF and e-mail that carries it.
CREATE TABLE slug_history (
    -- The canonical, lowercase form, so retiring "AnnualReport" also retires
    -- "annualreport" — a tombstone that could be walked around by changing
    -- the case would not be a tombstone.
    slug        TEXT PRIMARY KEY,
    first_used  TEXT NOT NULL,
    -- Non-NULL means the link was hard-deleted. The slug stays unavailable.
    removed_at  TEXT,
    removed_by  TEXT
) STRICT;

-- Per-day hit aggregates. Deliberately no per-click rows, no IP addresses and
-- no user agents: a counter per (link, day) answers "is this link still in use"
-- without processing personal data.
CREATE TABLE link_hits_daily (
    link_id  INTEGER NOT NULL REFERENCES links (id) ON DELETE CASCADE,
    day      TEXT    NOT NULL,
    hits     INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (link_id, day)
) STRICT, WITHOUT ROWID;

-- Server-side sessions. An opaque token means there is no signing key to
-- generate, manage or rotate for the lifetime of the service, and logging out
-- actually logs out.
CREATE TABLE sessions (
    token        TEXT PRIMARY KEY,
    username     TEXT    NOT NULL,
    display_name TEXT    NOT NULL DEFAULT '',
    email        TEXT    NOT NULL DEFAULT '',
    is_admin     INTEGER NOT NULL DEFAULT 0,
    -- Whether this session came from a local account rather than the
    -- directory, so the interface can keep saying so on every page.
    is_local     INTEGER NOT NULL DEFAULT 0,
    created_at   TEXT    NOT NULL,
    expires_at   TEXT    NOT NULL,

    CHECK (is_admin IN (0, 1)),
    CHECK (is_local IN (0, 1))
) STRICT;

CREATE INDEX sessions_expires_idx ON sessions (expires_at);

-- Local administrator accounts.
--
-- Authentication normally goes through Active Directory. That leaves the
-- service unreachable exactly when the directory is: an expired service-account
-- password, a firewall change or a domain controller outage locks out everyone,
-- including the people who could fix it. These accounts are the way back in,
-- and they are checked before the directory is contacted at all.
--
-- Created only with `surl admin add`. There is deliberately no way to make one
-- through the web interface.
CREATE TABLE local_admins (
    username      TEXT PRIMARY KEY,
    display_name  TEXT NOT NULL DEFAULT '',
    -- bcrypt, including its cost and salt. Never a password.
    password_hash TEXT NOT NULL,
    created_at    TEXT NOT NULL,
    last_login_at TEXT,

    CHECK (username <> ''),
    CHECK (password_hash <> '')
) STRICT;

-- Append-only audit trail: who changed what, when, and from what to what.
CREATE TABLE events (
    id     INTEGER PRIMARY KEY,
    at     TEXT NOT NULL,
    actor  TEXT NOT NULL,
    action TEXT NOT NULL,
    slug   TEXT,
    detail TEXT NOT NULL DEFAULT ''
) STRICT;

CREATE INDEX events_slug_idx ON events (slug, id DESC);
CREATE INDEX events_at_idx ON events (id DESC);
