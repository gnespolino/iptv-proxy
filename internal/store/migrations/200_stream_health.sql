-- 200_stream_health: per-session live stream quality statistics (retained for 90 days).
-- Timestamps are INTEGER UTC unix nanoseconds; durations are INTEGER nanoseconds.

CREATE TABLE stream_health (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    stream_id    INTEGER NOT NULL,
    started_at   INTEGER NOT NULL,
    duration_ns  INTEGER NOT NULL DEFAULT 0,
    bytes        INTEGER NOT NULL DEFAULT 0,
    zero_seconds INTEGER NOT NULL DEFAULT 0,
    max_gap_ns   INTEGER NOT NULL DEFAULT 0,
    reconnects   INTEGER NOT NULL DEFAULT 0,
    overruns     INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX stream_health_started_at ON stream_health (started_at);
CREATE INDEX stream_health_stream_started ON stream_health (stream_id, started_at);
