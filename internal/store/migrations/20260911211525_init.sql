-- init
--
-- Written by hand. The complete schema as of 2026-09-11, taken from schema.sql
-- with its commentary stripped; schema.sql stays the readable, commented document.

CREATE TABLE links (
    id               INTEGER PRIMARY KEY,
    slug             TEXT    NOT NULL,
    slug_display     TEXT    NOT NULL DEFAULT '',
    target_url       TEXT    NOT NULL,
    notes            TEXT    NOT NULL DEFAULT '',
    created_by       TEXT    NOT NULL,
    created_by_name  TEXT    NOT NULL DEFAULT '',
    created_by_mail  TEXT    NOT NULL DEFAULT '',
    created_at       TEXT    NOT NULL,
    updated_at       TEXT    NOT NULL,
    expires_at       TEXT,
    disabled_at      TEXT,
    disabled_by      TEXT,
    hit_count        INTEGER NOT NULL DEFAULT 0,
    last_hit_at      TEXT,

    CHECK (slug <> '' AND length(slug) <= 64),
    CHECK (slug_display = '' OR lower(slug_display) = slug),
    CHECK (target_url LIKE 'http://%' OR target_url LIKE 'https://%'),
    CHECK (length(target_url) <= 4096),
    CHECK (target_url NOT GLOB '*[ 	]*')
) STRICT;

CREATE UNIQUE INDEX links_slug ON links (slug);
CREATE INDEX links_created_by_idx ON links (created_by, id DESC);
CREATE INDEX links_expires_idx ON links (expires_at);

CREATE TABLE slug_history (
    slug        TEXT PRIMARY KEY,
    first_used  TEXT NOT NULL,
    removed_at  TEXT,
    removed_by  TEXT
) STRICT;

CREATE TABLE link_hits_daily (
    link_id  INTEGER NOT NULL REFERENCES links (id) ON DELETE CASCADE,
    day      TEXT    NOT NULL,
    hits     INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (link_id, day)
) STRICT, WITHOUT ROWID;

CREATE TABLE sessions (
    token        TEXT PRIMARY KEY,
    username     TEXT    NOT NULL,
    display_name TEXT    NOT NULL DEFAULT '',
    email        TEXT    NOT NULL DEFAULT '',
    is_admin     INTEGER NOT NULL DEFAULT 0,
    is_local     INTEGER NOT NULL DEFAULT 0,
    created_at   TEXT    NOT NULL,
    expires_at   TEXT    NOT NULL,

    CHECK (is_admin IN (0, 1)),
    CHECK (is_local IN (0, 1))
) STRICT;

CREATE INDEX sessions_expires_idx ON sessions (expires_at);

CREATE TABLE local_admins (
    username      TEXT PRIMARY KEY,
    display_name  TEXT NOT NULL DEFAULT '',
    password_hash TEXT NOT NULL,
    created_at    TEXT NOT NULL,
    last_login_at TEXT,

    CHECK (username <> ''),
    CHECK (password_hash <> '')
) STRICT;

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
