-- 100_epg: EPG channels and programmes per upstream list.
-- start and stop are INTEGER unix seconds (UTC).

CREATE TABLE epg_channel (
    list_id      INTEGER NOT NULL REFERENCES lists(id) ON DELETE CASCADE,
    channel_id   TEXT    NOT NULL,
    display_name TEXT    NOT NULL DEFAULT '',
    icon         TEXT    NOT NULL DEFAULT '',
    PRIMARY KEY (list_id, channel_id)
) WITHOUT ROWID;

CREATE TABLE epg_programme (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    list_id     INTEGER NOT NULL REFERENCES lists(id) ON DELETE CASCADE,
    channel_id  TEXT    NOT NULL,
    start       INTEGER NOT NULL,
    stop        INTEGER NOT NULL,
    title       TEXT    NOT NULL DEFAULT '',
    sub_title   TEXT    NOT NULL DEFAULT '',
    description TEXT    NOT NULL DEFAULT '',
    lang        TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX epg_programme_channel_start ON epg_programme (channel_id, start);
CREATE INDEX epg_programme_list ON epg_programme (list_id);
