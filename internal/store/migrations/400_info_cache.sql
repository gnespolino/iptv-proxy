-- 400_info_cache: cached raw JSON responses for get_series_info and get_vod_info.
-- Times are INTEGER unix nanoseconds, matching 001_init.sql.

CREATE TABLE info_cache (
    kind       TEXT    NOT NULL CHECK (kind IN ('series', 'movie')),
    item_id    INTEGER NOT NULL,
    fetched_at INTEGER NOT NULL,
    raw        TEXT    NOT NULL,
    PRIMARY KEY (kind, item_id)
) WITHOUT ROWID;
