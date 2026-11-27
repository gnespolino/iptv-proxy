-- 800_player_sessions: opaque client sessions for the web player and future mobile/TV apps.
-- Times are INTEGER unix nanoseconds.

CREATE TABLE player_sessions (
    token_hash   TEXT    PRIMARY KEY,
    profile_id   INTEGER NOT NULL REFERENCES profiles(id) ON DELETE CASCADE,
    created_at   INTEGER NOT NULL,
    expires_at   INTEGER NOT NULL,
    last_used_at INTEGER NOT NULL
);

CREATE INDEX player_sessions_profile ON player_sessions (profile_id);
CREATE INDEX player_sessions_expires ON player_sessions (expires_at);
