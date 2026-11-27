-- 600_m3u_lists: plain M3U playlists and direct stream source URLs.
ALTER TABLE lists ADD COLUMN kind TEXT NOT NULL DEFAULT 'xtream' CHECK (kind IN ('xtream', 'm3u'));
ALTER TABLE lists ADD COLUMN playlist_url TEXT NOT NULL DEFAULT '';
ALTER TABLE lists ADD COLUMN epg_url TEXT NOT NULL DEFAULT '';

ALTER TABLE streams ADD COLUMN source_url TEXT NOT NULL DEFAULT '';

ALTER TABLE vod_cache ADD COLUMN source_url TEXT NOT NULL DEFAULT '';
