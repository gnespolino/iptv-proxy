-- 001_init: lists, stable identities, catalog, full-text search, profiles, channel settings.
-- Times are INTEGER unix nanoseconds (NULL = unset). Booleans are INTEGER 0/1.

CREATE TABLE lists (
    id         INTEGER PRIMARY KEY AUTOINCREMENT, -- never reused, so identities of a deleted list never resurface
    name       TEXT    NOT NULL,
    base_url   TEXT    NOT NULL,
    username   TEXT    NOT NULL,
    password   TEXT    NOT NULL,
    max_conns  INTEGER NOT NULL DEFAULT 0,
    enabled    INTEGER NOT NULL DEFAULT 1,
    synced_at  INTEGER,
    last_error TEXT    NOT NULL DEFAULT ''
);

-- Identity tables: one per entity type, each with its own AUTOINCREMENT sequence shared by all lists.
-- An ID is assigned the first time (list_id, kind, upstream_id) is seen and is never changed or reused.

CREATE TABLE category_ids (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    list_id     INTEGER NOT NULL REFERENCES lists(id) ON DELETE CASCADE,
    kind        TEXT    NOT NULL CHECK (kind IN ('live', 'movie', 'series')),
    upstream_id TEXT    NOT NULL,
    UNIQUE (list_id, kind, upstream_id)
);

CREATE TABLE stream_ids (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    list_id     INTEGER NOT NULL REFERENCES lists(id) ON DELETE CASCADE,
    kind        TEXT    NOT NULL CHECK (kind IN ('live', 'movie')),
    upstream_id TEXT    NOT NULL,
    UNIQUE (list_id, kind, upstream_id)
);

CREATE TABLE series_ids (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    list_id     INTEGER NOT NULL REFERENCES lists(id) ON DELETE CASCADE,
    kind        TEXT    NOT NULL DEFAULT 'series' CHECK (kind = 'series'),
    upstream_id TEXT    NOT NULL,
    UNIQUE (list_id, kind, upstream_id)
);

CREATE TABLE episode_ids (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    list_id     INTEGER NOT NULL REFERENCES lists(id) ON DELETE CASCADE,
    kind        TEXT    NOT NULL DEFAULT 'episode' CHECK (kind = 'episode'),
    upstream_id TEXT    NOT NULL,
    UNIQUE (list_id, kind, upstream_id)
);

-- Catalog. The id column takes its value from the matching identity table.
-- content_hash covers the upstream-owned columns only, so an unchanged element costs no write on re-sync.
-- custom_name, hidden, favorite and sort_order are user settings: the sync never writes them.

CREATE TABLE categories (
    id           INTEGER PRIMARY KEY,
    list_id      INTEGER NOT NULL REFERENCES lists(id) ON DELETE CASCADE,
    kind         TEXT    NOT NULL,
    upstream_id  TEXT    NOT NULL,
    name         TEXT    NOT NULL,
    custom_name  TEXT    NOT NULL DEFAULT '',
    hidden       INTEGER NOT NULL DEFAULT 0,
    sort_order   INTEGER NOT NULL DEFAULT 0,
    removed_at   INTEGER,
    content_hash INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX categories_list_kind ON categories (list_id, kind);

CREATE TABLE streams (
    id             INTEGER PRIMARY KEY,
    list_id        INTEGER NOT NULL REFERENCES lists(id) ON DELETE CASCADE,
    kind           TEXT    NOT NULL,
    upstream_id    TEXT    NOT NULL,
    category_id    INTEGER,
    name           TEXT    NOT NULL,
    custom_name    TEXT    NOT NULL DEFAULT '',
    logo           TEXT    NOT NULL DEFAULT '',
    epg_channel_id TEXT    NOT NULL DEFAULT '',
    container_ext  TEXT    NOT NULL DEFAULT '',
    added_at       INTEGER,
    hidden         INTEGER NOT NULL DEFAULT 0,
    favorite       INTEGER NOT NULL DEFAULT 0,
    removed_at     INTEGER,
    extra          TEXT,
    content_hash   INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX streams_list_kind_category ON streams (list_id, kind, category_id);
CREATE INDEX streams_category ON streams (category_id);
CREATE INDEX streams_epg_channel ON streams (epg_channel_id);

CREATE TABLE series (
    id           INTEGER PRIMARY KEY,
    list_id      INTEGER NOT NULL REFERENCES lists(id) ON DELETE CASCADE,
    upstream_id  TEXT    NOT NULL,
    category_id  INTEGER,
    name         TEXT    NOT NULL,
    custom_name  TEXT    NOT NULL DEFAULT '',
    cover        TEXT    NOT NULL DEFAULT '',
    hidden       INTEGER NOT NULL DEFAULT 0,
    favorite     INTEGER NOT NULL DEFAULT 0,
    removed_at   INTEGER,
    extra        TEXT,
    content_hash INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX series_list_category ON series (list_id, category_id);
CREATE INDEX series_category ON series (category_id);

CREATE TABLE episodes (
    id            INTEGER PRIMARY KEY,
    series_id     INTEGER NOT NULL REFERENCES series(id) ON DELETE CASCADE,
    upstream_id   TEXT    NOT NULL,
    season        INTEGER NOT NULL DEFAULT 0,
    number        INTEGER NOT NULL DEFAULT 0,
    title         TEXT    NOT NULL DEFAULT '',
    container_ext TEXT    NOT NULL DEFAULT '',
    extra         TEXT
);
CREATE INDEX episodes_series ON episodes (series_id, season, number);

-- Full-text search on live channels, movies and series (original and custom name).
-- External-content FTS5 tables kept in sync by triggers.

CREATE VIRTUAL TABLE streams_fts USING fts5(
    name, custom_name,
    content = 'streams', content_rowid = 'id',
    tokenize = 'unicode61 remove_diacritics 2'
);

CREATE TRIGGER streams_fts_ai AFTER INSERT ON streams BEGIN
    INSERT INTO streams_fts (rowid, name, custom_name) VALUES (new.id, new.name, new.custom_name);
END;

CREATE TRIGGER streams_fts_ad AFTER DELETE ON streams BEGIN
    INSERT INTO streams_fts (streams_fts, rowid, name, custom_name) VALUES ('delete', old.id, old.name, old.custom_name);
END;

CREATE TRIGGER streams_fts_au AFTER UPDATE OF name, custom_name ON streams
WHEN old.name IS NOT new.name OR old.custom_name IS NOT new.custom_name BEGIN
    INSERT INTO streams_fts (streams_fts, rowid, name, custom_name) VALUES ('delete', old.id, old.name, old.custom_name);
    INSERT INTO streams_fts (rowid, name, custom_name) VALUES (new.id, new.name, new.custom_name);
END;

CREATE VIRTUAL TABLE series_fts USING fts5(
    name, custom_name,
    content = 'series', content_rowid = 'id',
    tokenize = 'unicode61 remove_diacritics 2'
);

CREATE TRIGGER series_fts_ai AFTER INSERT ON series BEGIN
    INSERT INTO series_fts (rowid, name, custom_name) VALUES (new.id, new.name, new.custom_name);
END;

CREATE TRIGGER series_fts_ad AFTER DELETE ON series BEGIN
    INSERT INTO series_fts (series_fts, rowid, name, custom_name) VALUES ('delete', old.id, old.name, old.custom_name);
END;

CREATE TRIGGER series_fts_au AFTER UPDATE OF name, custom_name ON series
WHEN old.name IS NOT new.name OR old.custom_name IS NOT new.custom_name BEGIN
    INSERT INTO series_fts (series_fts, rowid, name, custom_name) VALUES ('delete', old.id, old.name, old.custom_name);
    INSERT INTO series_fts (rowid, name, custom_name) VALUES (new.id, new.name, new.custom_name);
END;

-- Client profiles (virtual Xtream users) and the lists each one can see.

CREATE TABLE profiles (
    id       INTEGER PRIMARY KEY AUTOINCREMENT,
    name     TEXT    NOT NULL,
    username TEXT    NOT NULL UNIQUE,
    password TEXT    NOT NULL,
    enabled  INTEGER NOT NULL DEFAULT 1
);

CREATE TABLE profile_lists (
    profile_id INTEGER NOT NULL REFERENCES profiles(id) ON DELETE CASCADE,
    list_id    INTEGER NOT NULL REFERENCES lists(id) ON DELETE CASCADE,
    PRIMARY KEY (profile_id, list_id)
) WITHOUT ROWID;
CREATE INDEX profile_lists_list ON profile_lists (list_id);

-- Per-channel settings.

CREATE TABLE channel_settings (
    stream_id INTEGER PRIMARY KEY REFERENCES streams(id) ON DELETE CASCADE,
    delay_ns  INTEGER
);
