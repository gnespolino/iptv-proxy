package catalogsync

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/upstream"
)

type seriesInfoResult struct {
	episodes []catalog.Episode
	raw      json.RawMessage
}

type cachedInfo struct {
	fetchedAt time.Time
	raw       json.RawMessage
}

// SeriesInfo returns the episodes and raw get_series_info JSON for seriesID.
// Fresh cached entries (younger than InfoTTL) are returned without contacting
// the upstream provider. Concurrent misses for the same seriesID share a single
// upstream request. If the upstream fails and an expired cache entry exists,
// the stale entry is returned.
func (s *Syncer) SeriesInfo(ctx context.Context, seriesID int64) ([]catalog.Episode, json.RawMessage, error) {
	cached, found, err := s.getInfoCache(ctx, string(catalog.KindSeries), seriesID)
	if err != nil {
		return nil, nil, fmt.Errorf("catalogsync: read series info cache %d: %w", seriesID, err)
	}
	if found && s.now().Sub(cached.fetchedAt) < s.opt.InfoTTL {
		eps, err := s.opt.Store.Episodes(ctx, seriesID)
		if err != nil {
			return nil, nil, fmt.Errorf("catalogsync: load cached episodes %d: %w", seriesID, err)
		}
		return eps, cached.raw, nil
	}

	res, err := s.seriesFlight.do(ctx, seriesID, func(ctx context.Context) (seriesInfoResult, error) {
		// Re-check cache in case another flight just populated it.
		cached, found, err := s.getInfoCache(ctx, string(catalog.KindSeries), seriesID)
		if err != nil {
			return seriesInfoResult{}, fmt.Errorf("catalogsync: read series info cache %d: %w", seriesID, err)
		}
		if found && s.now().Sub(cached.fetchedAt) < s.opt.InfoTTL {
			eps, err := s.opt.Store.Episodes(ctx, seriesID)
			if err != nil {
				return seriesInfoResult{}, fmt.Errorf("catalogsync: load cached episodes %d: %w", seriesID, err)
			}
			return seriesInfoResult{episodes: eps, raw: cached.raw}, nil
		}

		se, err := s.opt.Store.GetSeries(ctx, seriesID)
		if err != nil {
			return seriesInfoResult{}, fmt.Errorf("catalogsync: get series %d: %w", seriesID, err)
		}
		l, err := s.opt.Store.GetList(ctx, se.ListID)
		if err != nil {
			return seriesInfoResult{}, fmt.Errorf("catalogsync: get list %d for series %d: %w", se.ListID, seriesID, err)
		}

		up := s.opt.Factory(l)
		snapEps, raw, upErr := up.SeriesInfo(ctx, se.UpstreamID)
		if upErr != nil {
			if found && !errors.Is(upErr, upstream.ErrNotSupported) {
				s.opt.Logger.Warn("upstream series info failed, serving stale cache",
					slog.Int64("series_id", seriesID),
					slog.Int64("list_id", int64(l.ID)),
					slog.String("error", redactListError(upErr, l)),
				)
				eps, err := s.opt.Store.Episodes(ctx, seriesID)
				if err != nil {
					return seriesInfoResult{}, fmt.Errorf("catalogsync: load stale episodes %d: %w", seriesID, err)
				}
				return seriesInfoResult{episodes: eps, raw: cached.raw}, nil
			}
			return seriesInfoResult{}, fmt.Errorf("catalogsync: upstream series info %d: %w", seriesID, sanitizeErr(upErr, l))
		}

		eps, err := s.opt.Store.PutSeriesEpisodes(ctx, seriesID, snapEps)
		if err != nil {
			return seriesInfoResult{}, fmt.Errorf("catalogsync: save episodes %d: %w", seriesID, err)
		}
		if err := s.putInfoCache(ctx, string(catalog.KindSeries), seriesID, raw); err != nil {
			return seriesInfoResult{}, fmt.Errorf("catalogsync: write series info cache %d: %w", seriesID, err)
		}
		return seriesInfoResult{episodes: eps, raw: raw}, nil
	})
	if err != nil {
		return nil, nil, err
	}
	return res.episodes, res.raw, nil
}

// VODInfo returns the raw get_vod_info JSON for streamID, using the same
// TTL cache, singleflight deduplication, and stale-while-error policy as
// SeriesInfo.
func (s *Syncer) VODInfo(ctx context.Context, streamID int64) (json.RawMessage, error) {
	cached, found, err := s.getInfoCache(ctx, string(catalog.KindMovie), streamID)
	if err != nil {
		return nil, fmt.Errorf("catalogsync: read vod info cache %d: %w", streamID, err)
	}
	if found && s.now().Sub(cached.fetchedAt) < s.opt.InfoTTL {
		return cached.raw, nil
	}

	return s.vodFlight.do(ctx, streamID, func(ctx context.Context) (json.RawMessage, error) {
		cached, found, err := s.getInfoCache(ctx, string(catalog.KindMovie), streamID)
		if err != nil {
			return nil, fmt.Errorf("catalogsync: read vod info cache %d: %w", streamID, err)
		}
		if found && s.now().Sub(cached.fetchedAt) < s.opt.InfoTTL {
			return cached.raw, nil
		}

		st, err := s.opt.Store.GetStream(ctx, streamID)
		if err != nil {
			return nil, fmt.Errorf("catalogsync: get stream %d: %w", streamID, err)
		}
		l, err := s.opt.Store.GetList(ctx, st.ListID)
		if err != nil {
			return nil, fmt.Errorf("catalogsync: get list %d for stream %d: %w", st.ListID, streamID, err)
		}

		up := s.opt.Factory(l)
		raw, upErr := up.VODInfo(ctx, st.UpstreamID)
		if upErr != nil {
			if found && !errors.Is(upErr, upstream.ErrNotSupported) {
				s.opt.Logger.Warn("upstream vod info failed, serving stale cache",
					slog.Int64("stream_id", streamID),
					slog.Int64("list_id", int64(l.ID)),
					slog.String("error", redactListError(upErr, l)),
				)
				return cached.raw, nil
			}
			return nil, fmt.Errorf("catalogsync: upstream vod info %d: %w", streamID, sanitizeErr(upErr, l))
		}

		if err := s.putInfoCache(ctx, string(catalog.KindMovie), streamID, raw); err != nil {
			return nil, fmt.Errorf("catalogsync: write vod info cache %d: %w", streamID, err)
		}
		return raw, nil
	})
}

func (s *Syncer) getInfoCache(ctx context.Context, kind string, itemID int64) (cachedInfo, bool, error) {
	var (
		fetchedNS int64
		raw       string
	)
	err := s.opt.Store.DB().QueryRowContext(ctx,
		`SELECT fetched_at, raw FROM info_cache WHERE kind = ? AND item_id = ?`,
		kind, itemID,
	).Scan(&fetchedNS, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return cachedInfo{}, false, nil
	}
	if err != nil {
		return cachedInfo{}, false, err
	}
	return cachedInfo{
		fetchedAt: time.Unix(0, fetchedNS).UTC(),
		raw:       json.RawMessage(raw),
	}, true, nil
}

func (s *Syncer) putInfoCache(ctx context.Context, kind string, itemID int64, raw json.RawMessage) error {
	_, err := s.opt.Store.DB().ExecContext(ctx,
		`INSERT INTO info_cache (kind, item_id, fetched_at, raw) VALUES (?, ?, ?, ?)
		 ON CONFLICT (kind, item_id) DO UPDATE SET fetched_at = excluded.fetched_at, raw = excluded.raw`,
		kind, itemID, s.now().UnixNano(), string(raw),
	)
	return err
}
