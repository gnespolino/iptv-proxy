-- 300_vod_cache: VOD disk cache metadata and persistent prefetch queue.
-- Times are INTEGER unix nanoseconds (NULL = unset). Booleans are INTEGER 0/1.

CREATE TABLE vod_cache (
    key          TEXT    PRIMARY KEY,
    list_id      INTEGER NOT NULL,
    kind         TEXT    NOT NULL CHECK (kind IN ('movie', 'series')),
    upstream_id  TEXT    NOT NULL,
    ext          TEXT    NOT NULL DEFAULT '',
    title        TEXT    NOT NULL DEFAULT '',
    size         INTEGER NOT NULL DEFAULT 0,
    content_type TEXT    NOT NULL DEFAULT '',
    chunks       BLOB,
    downloaded   INTEGER NOT NULL DEFAULT 0,
    complete     INTEGER NOT NULL DEFAULT 0,
    last_access  INTEGER NOT NULL DEFAULT 0,
    pinned       INTEGER NOT NULL DEFAULT 0,
    expires_at   INTEGER,
    prefetched   INTEGER NOT NULL DEFAULT 0,
    watched_ns   INTEGER NOT NULL DEFAULT 0,
    queue_order  INTEGER NOT NULL DEFAULT 0
) WITHOUT ROWID;
