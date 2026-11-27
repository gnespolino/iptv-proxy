package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
)

type rowQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// CategoryFilter selects categories returned by Categories.
type CategoryFilter struct {
	ListIDs        []catalog.ListID // empty = all lists
	Kind           catalog.Kind
	IncludeHidden  bool
	IncludeRemoved bool
}

const categoryColumns = `id, list_id, kind, upstream_id, name, custom_name, hidden, sort_order, removed_at`

func scanCategory(sc interface{ Scan(...any) error }) (catalog.Category, error) {
	var (
		c       catalog.Category
		kind    string
		hidden  int
		removed sql.NullInt64
	)
	if err := sc.Scan(&c.ID, &c.ListID, &kind, &c.UpstreamID, &c.Name, &c.CustomName, &hidden, &c.SortOrder, &removed); err != nil {
		return catalog.Category{}, err
	}
	c.Kind = catalog.Kind(kind)
	c.Hidden = hidden != 0
	c.RemovedAt = fromNanosPtr(removed)
	return c, nil
}

// Categories returns categories matching f ordered by sort order, effective
// name and ID.
func (s *Store) Categories(ctx context.Context, f CategoryFilter) ([]catalog.Category, error) {
	var w whereBuilder
	inList(&w, "list_id", f.ListIDs)
	if f.Kind != "" {
		w.add("kind = ?", string(f.Kind))
	}
	if !f.IncludeHidden {
		w.add("hidden = 0")
	}
	if !f.IncludeRemoved {
		w.add("removed_at IS NULL")
	}
	q := `SELECT ` + categoryColumns + ` FROM categories` + w.sql() +
		` ORDER BY sort_order, COALESCE(NULLIF(custom_name, ''), name), id`
	rows, err := s.db.QueryContext(ctx, q, w.args...)
	if err != nil {
		return nil, fmt.Errorf("store: categories: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []catalog.Category
	for rows.Next() {
		c, err := scanCategory(rows)
		if err != nil {
			return nil, fmt.Errorf("store: categories: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: categories: %w", err)
	}
	return out, nil
}

// StreamFilter selects live channels or movies returned by Streams.
type StreamFilter struct {
	ListIDs        []catalog.ListID
	Kind           catalog.Kind // live|movie
	CategoryID     int64        // 0 = all categories
	FavoritesOnly  bool
	IncludeHidden  bool
	IncludeRemoved bool
	Limit, Offset  int // Limit 0 = no limit
}

const streamColumns = `id, list_id, kind, upstream_id, COALESCE(category_id, 0), name, custom_name, logo, epg_channel_id, container_ext, source_url, added_at, hidden, favorite, removed_at, extra`

func scanStream(sc interface{ Scan(...any) error }) (catalog.Stream, error) {
	var (
		st      catalog.Stream
		kind    string
		added   sql.NullInt64
		hidden  int
		fav     int
		removed sql.NullInt64
		extra   sql.NullString
	)
	if err := sc.Scan(&st.ID, &st.ListID, &kind, &st.UpstreamID, &st.CategoryID, &st.Name, &st.CustomName,
		&st.Logo, &st.EPGChannelID, &st.ContainerExt, &st.SourceURL, &added, &hidden, &fav, &removed, &extra); err != nil {
		return catalog.Stream{}, err
	}
	st.Kind = catalog.Kind(kind)
	st.AddedAt = fromNanos(added)
	st.Hidden = hidden != 0
	st.Favorite = fav != 0
	st.RemovedAt = fromNanosPtr(removed)
	st.Extra = extraRaw(extra)
	return st, nil
}

// Streams returns streams matching f ordered by ID.
func (s *Store) Streams(ctx context.Context, f StreamFilter) ([]catalog.Stream, error) {
	var w whereBuilder
	inList(&w, "list_id", f.ListIDs)
	if f.Kind != "" {
		w.add("kind = ?", string(f.Kind))
	}
	if f.CategoryID != 0 {
		w.add("category_id = ?", f.CategoryID)
	}
	if f.FavoritesOnly {
		w.add("favorite = 1")
	}
	if !f.IncludeHidden {
		w.add("hidden = 0")
	}
	if !f.IncludeRemoved {
		w.add("removed_at IS NULL")
	}
	q := `SELECT ` + streamColumns + ` FROM streams` + w.sql() + ` ORDER BY id` + limitOffset(f.Limit, f.Offset)
	return s.queryStreams(ctx, "streams", q, w.args...)
}

func (s *Store) queryStreams(ctx context.Context, op, q string, args ...any) ([]catalog.Stream, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: %s: %w", op, err)
	}
	defer func() { _ = rows.Close() }()
	var out []catalog.Stream
	for rows.Next() {
		st, err := scanStream(rows)
		if err != nil {
			return nil, fmt.Errorf("store: %s: %w", op, err)
		}
		out = append(out, st)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: %s: %w", op, err)
	}
	return out, nil
}

// GetStream returns one stream by ID or ErrNotFound.
func (s *Store) GetStream(ctx context.Context, id int64) (catalog.Stream, error) {
	st, err := scanStream(s.db.QueryRowContext(ctx, `SELECT `+streamColumns+` FROM streams WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return catalog.Stream{}, fmt.Errorf("store: stream %d: %w", id, ErrNotFound)
	}
	if err != nil {
		return catalog.Stream{}, fmt.Errorf("store: stream %d: %w", id, err)
	}
	return st, nil
}

// StreamByEPGChannel returns visible, non-removed streams whose EPGChannelID
// equals epgID across listIDs (empty = all lists), ordered by list ID and ID.
func (s *Store) StreamByEPGChannel(ctx context.Context, listIDs []catalog.ListID, epgID string) ([]catalog.Stream, error) {
	if epgID == "" {
		return nil, nil
	}
	var w whereBuilder
	w.add("epg_channel_id = ?", epgID)
	inList(&w, "list_id", listIDs)
	w.add("hidden = 0")
	w.add("removed_at IS NULL")
	q := `SELECT ` + streamColumns + ` FROM streams` + w.sql() + ` ORDER BY list_id, id`
	return s.queryStreams(ctx, "stream by epg channel", q, w.args...)
}

// SeriesFilter selects series returned by SeriesList.
type SeriesFilter struct {
	ListIDs        []catalog.ListID
	CategoryID     int64
	FavoritesOnly  bool
	IncludeHidden  bool
	IncludeRemoved bool
	Limit, Offset  int
}

const seriesColumns = `id, list_id, upstream_id, COALESCE(category_id, 0), name, custom_name, cover, hidden, favorite, removed_at, extra`

func scanSeries(sc interface{ Scan(...any) error }) (catalog.Series, error) {
	var (
		se      catalog.Series
		hidden  int
		fav     int
		removed sql.NullInt64
		extra   sql.NullString
	)
	if err := sc.Scan(&se.ID, &se.ListID, &se.UpstreamID, &se.CategoryID, &se.Name, &se.CustomName,
		&se.Cover, &hidden, &fav, &removed, &extra); err != nil {
		return catalog.Series{}, err
	}
	se.Hidden = hidden != 0
	se.Favorite = fav != 0
	se.RemovedAt = fromNanosPtr(removed)
	se.Extra = extraRaw(extra)
	return se, nil
}

// SeriesList returns series matching f ordered by ID.
func (s *Store) SeriesList(ctx context.Context, f SeriesFilter) ([]catalog.Series, error) {
	var w whereBuilder
	inList(&w, "list_id", f.ListIDs)
	if f.CategoryID != 0 {
		w.add("category_id = ?", f.CategoryID)
	}
	if f.FavoritesOnly {
		w.add("favorite = 1")
	}
	if !f.IncludeHidden {
		w.add("hidden = 0")
	}
	if !f.IncludeRemoved {
		w.add("removed_at IS NULL")
	}
	q := `SELECT ` + seriesColumns + ` FROM series` + w.sql() + ` ORDER BY id` + limitOffset(f.Limit, f.Offset)
	rows, err := s.db.QueryContext(ctx, q, w.args...)
	if err != nil {
		return nil, fmt.Errorf("store: series list: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []catalog.Series
	for rows.Next() {
		se, err := scanSeries(rows)
		if err != nil {
			return nil, fmt.Errorf("store: series list: %w", err)
		}
		out = append(out, se)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: series list: %w", err)
	}
	return out, nil
}

// GetSeries returns one series by ID or ErrNotFound.
func (s *Store) GetSeries(ctx context.Context, id int64) (catalog.Series, error) {
	se, err := scanSeries(s.db.QueryRowContext(ctx, `SELECT `+seriesColumns+` FROM series WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return catalog.Series{}, fmt.Errorf("store: series %d: %w", id, ErrNotFound)
	}
	if err != nil {
		return catalog.Series{}, fmt.Errorf("store: series %d: %w", id, err)
	}
	return se, nil
}

const episodeColumns = `id, series_id, upstream_id, season, number, title, container_ext, extra`

func scanEpisode(sc interface{ Scan(...any) error }) (catalog.Episode, error) {
	var (
		ep    catalog.Episode
		extra sql.NullString
	)
	if err := sc.Scan(&ep.ID, &ep.SeriesID, &ep.UpstreamID, &ep.Season, &ep.Number, &ep.Title, &ep.ContainerExt, &extra); err != nil {
		return catalog.Episode{}, err
	}
	ep.Extra = extraRaw(extra)
	return ep, nil
}

// Episodes returns the cached episodes of seriesID ordered by season, episode
// number and ID.
func (s *Store) Episodes(ctx context.Context, seriesID int64) ([]catalog.Episode, error) {
	out, err := queryEpisodes(ctx, s.db, seriesID)
	if err != nil {
		return nil, fmt.Errorf("store: episodes of series %d: %w", seriesID, err)
	}
	return out, nil
}

func queryEpisodes(ctx context.Context, q rowQuerier, seriesID int64) ([]catalog.Episode, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+episodeColumns+` FROM episodes WHERE series_id = ? ORDER BY season, number, id`, seriesID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []catalog.Episode
	for rows.Next() {
		ep, err := scanEpisode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, ep)
	}
	return out, rows.Err()
}

// GetEpisode returns one episode together with its parent series, or ErrNotFound.
func (s *Store) GetEpisode(ctx context.Context, id int64) (catalog.Episode, catalog.Series, error) {
	var (
		ep        catalog.Episode
		epExtra   sql.NullString
		se        catalog.Series
		seHidden  int
		seFav     int
		seRemoved sql.NullInt64
		seExtra   sql.NullString
	)
	err := s.db.QueryRowContext(ctx, `SELECT
		e.id, e.series_id, e.upstream_id, e.season, e.number, e.title, e.container_ext, e.extra,
		s.id, s.list_id, s.upstream_id, COALESCE(s.category_id, 0), s.name, s.custom_name, s.cover, s.hidden, s.favorite, s.removed_at, s.extra
		FROM episodes e
		JOIN series s ON s.id = e.series_id
		WHERE e.id = ?`, id).Scan(
		&ep.ID, &ep.SeriesID, &ep.UpstreamID, &ep.Season, &ep.Number, &ep.Title, &ep.ContainerExt, &epExtra,
		&se.ID, &se.ListID, &se.UpstreamID, &se.CategoryID, &se.Name, &se.CustomName, &se.Cover, &seHidden, &seFav, &seRemoved, &seExtra,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return catalog.Episode{}, catalog.Series{}, fmt.Errorf("store: episode %d: %w", id, ErrNotFound)
	}
	if err != nil {
		return catalog.Episode{}, catalog.Series{}, fmt.Errorf("store: episode %d: %w", id, err)
	}
	ep.Extra = extraRaw(epExtra)
	se.Hidden = seHidden != 0
	se.Favorite = seFav != 0
	se.RemovedAt = fromNanosPtr(seRemoved)
	se.Extra = extraRaw(seExtra)
	return ep, se, nil
}

// Patch describes user customizations on a catalog item. Nil fields are left
// unchanged; customizations are never overwritten by ApplySnapshot.
type Patch struct {
	CustomName *string
	Hidden     *bool
	Favorite   *bool // ignored for categories
	SortOrder  *int  // categories only
}

// PatchCategory updates user customizations on a category.
func (s *Store) PatchCategory(ctx context.Context, id int64, p Patch) error {
	var sets []string
	var args []any
	if p.CustomName != nil {
		sets = append(sets, "custom_name = ?")
		args = append(args, *p.CustomName)
	}
	if p.Hidden != nil {
		sets = append(sets, "hidden = ?")
		args = append(args, boolInt(*p.Hidden))
	}
	if p.SortOrder != nil {
		sets = append(sets, "sort_order = ?")
		args = append(args, *p.SortOrder)
	}
	return s.execPatch(ctx, "categories", "patch category", id, sets, args)
}

// PatchStream updates user customizations on a live channel or movie.
func (s *Store) PatchStream(ctx context.Context, id int64, p Patch) error {
	var sets []string
	var args []any
	if p.CustomName != nil {
		sets = append(sets, "custom_name = ?")
		args = append(args, *p.CustomName)
	}
	if p.Hidden != nil {
		sets = append(sets, "hidden = ?")
		args = append(args, boolInt(*p.Hidden))
	}
	if p.Favorite != nil {
		sets = append(sets, "favorite = ?")
		args = append(args, boolInt(*p.Favorite))
	}
	return s.execPatch(ctx, "streams", "patch stream", id, sets, args)
}

// PatchSeries updates user customizations on a series.
func (s *Store) PatchSeries(ctx context.Context, id int64, p Patch) error {
	var sets []string
	var args []any
	if p.CustomName != nil {
		sets = append(sets, "custom_name = ?")
		args = append(args, *p.CustomName)
	}
	if p.Hidden != nil {
		sets = append(sets, "hidden = ?")
		args = append(args, boolInt(*p.Hidden))
	}
	if p.Favorite != nil {
		sets = append(sets, "favorite = ?")
		args = append(args, boolInt(*p.Favorite))
	}
	return s.execPatch(ctx, "series", "patch series", id, sets, args)
}

func (s *Store) execPatch(ctx context.Context, table, op string, id int64, sets []string, args []any) error {
	if len(sets) == 0 {
		var one int
		err := s.db.QueryRowContext(ctx, `SELECT 1 FROM `+table+` WHERE id = ?`, id).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("store: %s %d: %w", op, id, ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("store: %s %d: %w", op, id, err)
		}
		return nil
	}
	args = append(args, id)
	res, err := s.db.ExecContext(ctx, `UPDATE `+table+` SET `+strings.Join(sets, ", ")+` WHERE id = ?`, args...)
	if err != nil {
		return fmt.Errorf("store: %s %d: %w", op, id, err)
	}
	return mustAffect(res, op, id)
}

// ChannelSettings returns per-channel overrides for streamID, or the zero
// value when none are configured.
func (s *Store) ChannelSettings(ctx context.Context, streamID int64) (catalog.ChannelSettings, error) {
	var delayNS sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT delay_ns FROM channel_settings WHERE stream_id = ?`, streamID).Scan(&delayNS)
	if errors.Is(err, sql.ErrNoRows) || !delayNS.Valid {
		return catalog.ChannelSettings{}, nil
	}
	if err != nil {
		return catalog.ChannelSettings{}, fmt.Errorf("store: channel settings %d: %w", streamID, err)
	}
	d := time.Duration(delayNS.Int64)
	return catalog.ChannelSettings{StreamID: streamID, Delay: &d}, nil
}

// PutChannelSettings saves per-channel overrides for cs.StreamID. A nil Delay
// clears the override back to the default. Returns ErrNotFound if the stream
// does not exist.
func (s *Store) PutChannelSettings(ctx context.Context, cs catalog.ChannelSettings) error {
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM streams WHERE id = ?`, cs.StreamID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("store: put channel settings %d: %w", cs.StreamID, ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("store: put channel settings %d: %w", cs.StreamID, err)
	}
	if cs.Delay == nil {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM channel_settings WHERE stream_id = ?`, cs.StreamID); err != nil {
			return fmt.Errorf("store: put channel settings %d: %w", cs.StreamID, err)
		}
		return nil
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO channel_settings (stream_id, delay_ns) VALUES (?, ?)
		ON CONFLICT (stream_id) DO UPDATE SET delay_ns = excluded.delay_ns`,
		cs.StreamID, cs.Delay.Nanoseconds())
	if err != nil {
		return fmt.Errorf("store: put channel settings %d: %w", cs.StreamID, err)
	}
	return nil
}
