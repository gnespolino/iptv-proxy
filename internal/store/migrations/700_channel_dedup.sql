-- 700_channel_dedup: cross-list live channel deduplication groups, settings, and manual exclusions.

CREATE TABLE dedup_settings (
    id              INTEGER PRIMARY KEY CHECK (id = 1),
    enabled         INTEGER NOT NULL DEFAULT 0,
    merge_qualities INTEGER NOT NULL DEFAULT 1,
    prefer_4k       INTEGER NOT NULL DEFAULT 0
);

INSERT INTO dedup_settings (id, enabled, merge_qualities, prefer_4k) VALUES (1, 0, 1, 0);

CREATE TABLE channel_groups (
    id                INTEGER PRIMARY KEY AUTOINCREMENT,
    canon_key         TEXT    NOT NULL UNIQUE,
    primary_stream_id INTEGER NOT NULL REFERENCES streams(id) ON DELETE CASCADE,
    manual            INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX channel_groups_primary_stream ON channel_groups (primary_stream_id);

CREATE TABLE channel_group_members (
    group_id     INTEGER NOT NULL REFERENCES channel_groups(id) ON DELETE CASCADE,
    stream_id    INTEGER NOT NULL UNIQUE REFERENCES streams(id) ON DELETE CASCADE,
    priority     INTEGER NOT NULL DEFAULT 0,
    quality      TEXT    NOT NULL DEFAULT '',
    manual_order INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (group_id, stream_id)
);
CREATE INDEX channel_group_members_group_priority ON channel_group_members (group_id, priority, stream_id);

CREATE TABLE dedup_exclusions (
    stream_id INTEGER PRIMARY KEY REFERENCES streams(id) ON DELETE CASCADE
);
