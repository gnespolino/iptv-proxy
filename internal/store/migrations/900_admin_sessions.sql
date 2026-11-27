-- 900_admin_sessions: opaque admin sessions issued after OIDC login.
-- Times are INTEGER unix nanoseconds.

CREATE TABLE admin_sessions (
    token_hash   TEXT    PRIMARY KEY,
    username     TEXT    NOT NULL,
    id_token     TEXT    NOT NULL DEFAULT '',
    created_at   INTEGER NOT NULL,
    expires_at   INTEGER NOT NULL,
    last_used_at INTEGER NOT NULL
);

CREATE INDEX admin_sessions_expires ON admin_sessions (expires_at);
