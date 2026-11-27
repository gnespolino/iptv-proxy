package store

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
)

// kindEpisode is the identity kind of episodes (not a catalog.Kind).
const kindEpisode = "episode"

type identKey struct {
	kind string
	up   string
}

type rowState struct {
	hash    int64
	removed bool
}

// writeMode tells an entity writer what to do with a snapshot element.
type writeMode int

const (
	modeInsert writeMode = iota // brand new element: insert the row
	modeUpdate                  // known element whose upstream data changed, or that reappeared
)

// entitySpec describes one catalog table for reconcile.
type entitySpec struct {
	identTable  string // e.g. "stream_ids"
	entityTable string // e.g. "streams"
}

var (
	categoriesSpec = entitySpec{identTable: "category_ids", entityTable: "categories"}
	streamsSpec    = entitySpec{identTable: "stream_ids", entityTable: "streams"}
	seriesSpec     = entitySpec{identTable: "series_ids", entityTable: "series"}
)

// ApplySnapshot reconciles the catalog of list id with snap in a single
// transaction:
//   - elements seen for the first time get a new stable ID;
//   - known elements are updated only if their upstream data changed;
//   - elements missing from snap get removed_at (they are never deleted);
//   - elements that reappear get removed_at = NULL and keep their ID.
//
// User settings (custom name, hidden, favorite, sort order) are never written.
// Elements with an empty UpstreamID cannot be addressed and are skipped;
// duplicated upstream IDs keep the first occurrence. An invalid Kind is an
// error. Episodes are not touched (see PutSeriesEpisodes). Stats aggregate
// categories, streams and series.
func (s *Store) ApplySnapshot(ctx context.Context, id catalog.ListID, snap catalog.Snapshot) (catalog.SyncStats, error) {
	start := time.Now()
	if err := validateSnapshot(snap); err != nil {
		return catalog.SyncStats{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return catalog.SyncStats{}, fmt.Errorf("store: apply snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM lists WHERE id = ?`, id).Scan(&n); err != nil {
		return catalog.SyncStats{}, fmt.Errorf("store: apply snapshot: %w", err)
	}
	if n == 0 {
		return catalog.SyncStats{}, fmt.Errorf("store: apply snapshot: list %d: %w", id, ErrNotFound)
	}

	a := &applier{tx: tx, list: id, now: start.UnixNano()}
	catIDs, err := a.categories(ctx, snap.Categories)
	if err != nil {
		return catalog.SyncStats{}, fmt.Errorf("store: apply snapshot: categories: %w", err)
	}
	if err := a.streams(ctx, snap.Streams, catIDs); err != nil {
		return catalog.SyncStats{}, fmt.Errorf("store: apply snapshot: streams: %w", err)
	}
	if err := a.series(ctx, snap.Series, catIDs); err != nil {
		return catalog.SyncStats{}, fmt.Errorf("store: apply snapshot: series: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return catalog.SyncStats{}, fmt.Errorf("store: apply snapshot: commit: %w", err)
	}
	a.stats.Duration = time.Since(start)
	return a.stats, nil
}

func validateSnapshot(snap catalog.Snapshot) error {
	for i, c := range snap.Categories {
		if !c.Kind.Valid() {
			return fmt.Errorf("store: apply snapshot: category %d (%q): invalid kind %q", i, c.UpstreamID, c.Kind)
		}
	}
	for i, st := range snap.Streams {
		if st.Kind != catalog.KindLive && st.Kind != catalog.KindMovie {
			return fmt.Errorf("store: apply snapshot: stream %d (%q): invalid kind %q", i, st.UpstreamID, st.Kind)
		}
	}
	return nil
}

type applier struct {
	tx    *sql.Tx
	list  catalog.ListID
	now   int64
	stats catalog.SyncStats
}

// reconcile runs the identity/state bookkeeping shared by all catalog tables.
// For each of the n snapshot elements it resolves (or assigns) the stable ID
// and calls write when a row must be inserted or updated; finally it marks as
// removed the rows not present in the snapshot. It returns the identity map of
// the list after the run.
func (a *applier) reconcile(ctx context.Context, spec entitySpec, n int,
	keyOf func(i int) identKey, hashOf func(i int) int64,
	write func(i int, id, hash int64, mode writeMode) error,
) (map[identKey]int64, error) {
	idents, err := a.loadIdents(ctx, spec.identTable)
	if err != nil {
		return nil, err
	}
	states, err := a.loadStates(ctx, spec.entityTable)
	if err != nil {
		return nil, err
	}

	newIdent, err := a.tx.PrepareContext(ctx, `INSERT INTO `+spec.identTable+` (list_id, kind, upstream_id) VALUES (?, ?, ?)`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = newIdent.Close() }()

	seen := make(map[int64]struct{}, n)
	for i := 0; i < n; i++ {
		if i%4096 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		key := keyOf(i)
		if key.up == "" {
			continue
		}
		id, known := idents[key]
		if !known {
			res, err := newIdent.ExecContext(ctx, a.list, key.kind, key.up)
			if err != nil {
				return nil, fmt.Errorf("assign id to %s %q: %w", key.kind, key.up, err)
			}
			if id, err = res.LastInsertId(); err != nil {
				return nil, err
			}
			idents[key] = id
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}

		h := hashOf(i)
		st, exists := states[id]
		switch {
		case !exists:
			if err := write(i, id, h, modeInsert); err != nil {
				return nil, err
			}
			a.stats.Added++
		case st.removed:
			if err := write(i, id, h, modeUpdate); err != nil {
				return nil, err
			}
			a.stats.Restored++
		case st.hash != h:
			if err := write(i, id, h, modeUpdate); err != nil {
				return nil, err
			}
			a.stats.Updated++
		}
	}

	markRemoved, err := a.tx.PrepareContext(ctx, `UPDATE `+spec.entityTable+` SET removed_at = ? WHERE id = ?`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = markRemoved.Close() }()
	for id, st := range states {
		if st.removed {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		if _, err := markRemoved.ExecContext(ctx, a.now, id); err != nil {
			return nil, fmt.Errorf("mark %s %d removed: %w", spec.entityTable, id, err)
		}
		a.stats.Removed++
	}
	return idents, nil
}

func (a *applier) loadIdents(ctx context.Context, table string) (map[identKey]int64, error) {
	rows, err := a.tx.QueryContext(ctx, `SELECT kind, upstream_id, id FROM `+table+` WHERE list_id = ?`, a.list)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	m := make(map[identKey]int64)
	for rows.Next() {
		var k identKey
		var id int64
		if err := rows.Scan(&k.kind, &k.up, &id); err != nil {
			return nil, err
		}
		m[k] = id
	}
	return m, rows.Err()
}

func (a *applier) loadStates(ctx context.Context, table string) (map[int64]rowState, error) {
	rows, err := a.tx.QueryContext(ctx, `SELECT id, content_hash, removed_at IS NOT NULL FROM `+table+` WHERE list_id = ?`, a.list)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	m := make(map[int64]rowState)
	for rows.Next() {
		var id int64
		var st rowState
		if err := rows.Scan(&id, &st.hash, &st.removed); err != nil {
			return nil, err
		}
		m[id] = st
	}
	return m, rows.Err()
}

func (a *applier) categories(ctx context.Context, cats []catalog.SnapCategory) (map[identKey]int64, error) {
	ins, err := a.tx.PrepareContext(ctx, `INSERT INTO categories (id, list_id, kind, upstream_id, name, content_hash) VALUES (?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = ins.Close() }()
	upd, err := a.tx.PrepareContext(ctx, `UPDATE categories SET name = ?, content_hash = ?, removed_at = NULL WHERE id = ?`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = upd.Close() }()

	return a.reconcile(ctx, categoriesSpec, len(cats),
		func(i int) identKey { return identKey{kind: string(cats[i].Kind), up: cats[i].UpstreamID} },
		func(i int) int64 {
			var h hasher
			h.str(cats[i].Name)
			return h.sum()
		},
		func(i int, id, hash int64, mode writeMode) error {
			c := cats[i]
			var err error
			if mode == modeInsert {
				_, err = ins.ExecContext(ctx, id, a.list, string(c.Kind), c.UpstreamID, c.Name, hash)
			} else {
				_, err = upd.ExecContext(ctx, c.Name, hash, id)
			}
			return err
		})
}

func (a *applier) streams(ctx context.Context, streams []catalog.SnapStream, catIDs map[identKey]int64) error {
	ins, err := a.tx.PrepareContext(ctx, `INSERT INTO streams
		(id, list_id, kind, upstream_id, category_id, name, logo, epg_channel_id, container_ext, source_url, added_at, extra, content_hash)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer func() { _ = ins.Close() }()
	upd, err := a.tx.PrepareContext(ctx, `UPDATE streams SET
		category_id = ?, name = ?, logo = ?, epg_channel_id = ?, container_ext = ?, source_url = ?, added_at = ?, extra = ?, content_hash = ?, removed_at = NULL
		WHERE id = ?`)
	if err != nil {
		return err
	}
	defer func() { _ = upd.Close() }()

	catOf := func(st *catalog.SnapStream) int64 {
		if st.CategoryUpstreamID == "" {
			return 0
		}
		return catIDs[identKey{kind: string(st.Kind), up: st.CategoryUpstreamID}]
	}
	_, err = a.reconcile(ctx, streamsSpec, len(streams),
		func(i int) identKey { return identKey{kind: string(streams[i].Kind), up: streams[i].UpstreamID} },
		func(i int) int64 {
			st := &streams[i]
			var h hasher
			h.i64(catOf(st))
			h.str(st.Name)
			h.str(st.Logo)
			h.str(st.EPGChannelID)
			h.str(st.ContainerExt)
			h.str(st.SourceURL)
			h.time(st.AddedAt)
			h.bytes(st.Extra)
			return h.sum()
		},
		func(i int, id, hash int64, mode writeMode) error {
			st := &streams[i]
			cat := nullID(catOf(st))
			var err error
			if mode == modeInsert {
				_, err = ins.ExecContext(ctx, id, a.list, string(st.Kind), st.UpstreamID, cat, st.Name, st.Logo,
					st.EPGChannelID, st.ContainerExt, st.SourceURL, nanos(st.AddedAt), extraText(st.Extra), hash)
			} else {
				_, err = upd.ExecContext(ctx, cat, st.Name, st.Logo, st.EPGChannelID, st.ContainerExt, st.SourceURL,
					nanos(st.AddedAt), extraText(st.Extra), hash, id)
			}
			return err
		})
	return err
}

func (a *applier) series(ctx context.Context, series []catalog.SnapSeries, catIDs map[identKey]int64) error {
	ins, err := a.tx.PrepareContext(ctx, `INSERT INTO series
		(id, list_id, upstream_id, category_id, name, cover, extra, content_hash)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer func() { _ = ins.Close() }()
	upd, err := a.tx.PrepareContext(ctx, `UPDATE series SET
		category_id = ?, name = ?, cover = ?, extra = ?, content_hash = ?, removed_at = NULL
		WHERE id = ?`)
	if err != nil {
		return err
	}
	defer func() { _ = upd.Close() }()

	catOf := func(se *catalog.SnapSeries) int64 {
		if se.CategoryUpstreamID == "" {
			return 0
		}
		return catIDs[identKey{kind: string(catalog.KindSeries), up: se.CategoryUpstreamID}]
	}
	_, err = a.reconcile(ctx, seriesSpec, len(series),
		func(i int) identKey { return identKey{kind: string(catalog.KindSeries), up: series[i].UpstreamID} },
		func(i int) int64 {
			se := &series[i]
			var h hasher
			h.i64(catOf(se))
			h.str(se.Name)
			h.str(se.Cover)
			h.bytes(se.Extra)
			return h.sum()
		},
		func(i int, id, hash int64, mode writeMode) error {
			se := &series[i]
			cat := nullID(catOf(se))
			var err error
			if mode == modeInsert {
				_, err = ins.ExecContext(ctx, id, a.list, se.UpstreamID, cat, se.Name, se.Cover, extraText(se.Extra), hash)
			} else {
				_, err = upd.ExecContext(ctx, cat, se.Name, se.Cover, extraText(se.Extra), hash, id)
			}
			return err
		})
	return err
}

// PutSeriesEpisodes replaces the stored episodes of a series with eps,
// assigning stable IDs keyed by (list, upstream episode ID): an episode that
// disappears and later comes back keeps its ID. Episodes with an empty
// UpstreamID are skipped; duplicates keep the first occurrence. It returns the
// stored episodes ordered by season, number and ID.
func (s *Store) PutSeriesEpisodes(ctx context.Context, seriesID int64, eps []catalog.SnapEpisode) ([]catalog.Episode, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("store: put episodes: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var list catalog.ListID
	err = tx.QueryRowContext(ctx, `SELECT list_id FROM series WHERE id = ?`, seriesID).Scan(&list)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("store: put episodes: series %d: %w", seriesID, ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("store: put episodes: %w", err)
	}

	a := &applier{tx: tx, list: list}
	idents, err := a.loadEpisodeIdents(ctx, eps)
	if err != nil {
		return nil, fmt.Errorf("store: put episodes: %w", err)
	}
	newIdent, err := tx.PrepareContext(ctx, `INSERT INTO episode_ids (list_id, kind, upstream_id) VALUES (?, ?, ?)`)
	if err != nil {
		return nil, fmt.Errorf("store: put episodes: %w", err)
	}
	defer func() { _ = newIdent.Close() }()
	// An upstream episode ID belongs to one series; if the provider moved it,
	// the row follows (ON CONFLICT updates series_id).
	upsert, err := tx.PrepareContext(ctx, `INSERT INTO episodes (id, series_id, upstream_id, season, number, title, container_ext, extra)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET series_id = excluded.series_id, season = excluded.season, number = excluded.number,
			title = excluded.title, container_ext = excluded.container_ext, extra = excluded.extra`)
	if err != nil {
		return nil, fmt.Errorf("store: put episodes: %w", err)
	}
	defer func() { _ = upsert.Close() }()

	seen := make(map[int64]struct{}, len(eps))
	for _, e := range eps {
		if e.UpstreamID == "" {
			continue
		}
		id, ok := idents[e.UpstreamID]
		if !ok {
			res, err := newIdent.ExecContext(ctx, list, kindEpisode, e.UpstreamID)
			if err != nil {
				return nil, fmt.Errorf("store: put episodes: assign id: %w", err)
			}
			if id, err = res.LastInsertId(); err != nil {
				return nil, fmt.Errorf("store: put episodes: %w", err)
			}
			idents[e.UpstreamID] = id
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		if _, err := upsert.ExecContext(ctx, id, seriesID, e.UpstreamID, e.Season, e.Number, e.Title, e.ContainerExt, extraText(e.Extra)); err != nil {
			return nil, fmt.Errorf("store: put episodes: %w", err)
		}
	}

	// Drop episodes no longer listed; their identities stay in episode_ids.
	rows, err := tx.QueryContext(ctx, `SELECT id FROM episodes WHERE series_id = ?`, seriesID)
	if err != nil {
		return nil, fmt.Errorf("store: put episodes: %w", err)
	}
	var stale []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("store: put episodes: %w", err)
		}
		if _, ok := seen[id]; !ok {
			stale = append(stale, id)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("store: put episodes: %w", err)
	}
	_ = rows.Close()
	for _, id := range stale {
		if _, err := tx.ExecContext(ctx, `DELETE FROM episodes WHERE id = ?`, id); err != nil {
			return nil, fmt.Errorf("store: put episodes: %w", err)
		}
	}

	out, err := queryEpisodes(ctx, tx, seriesID)
	if err != nil {
		return nil, fmt.Errorf("store: put episodes: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: put episodes: commit: %w", err)
	}
	return out, nil
}

// loadEpisodeIdents loads the identities of the given upstream episode IDs.
// Episodes are looked up one by one: a series has at most a few hundred of
// them, while the list may have hundreds of thousands.
func (a *applier) loadEpisodeIdents(ctx context.Context, eps []catalog.SnapEpisode) (map[string]int64, error) {
	stmt, err := a.tx.PrepareContext(ctx, `SELECT id FROM episode_ids WHERE list_id = ? AND kind = ? AND upstream_id = ?`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = stmt.Close() }()
	m := make(map[string]int64, len(eps))
	for _, e := range eps {
		if e.UpstreamID == "" {
			continue
		}
		if _, ok := m[e.UpstreamID]; ok {
			continue
		}
		var id int64
		err := stmt.QueryRowContext(ctx, a.list, kindEpisode, e.UpstreamID).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		m[e.UpstreamID] = id
	}
	return m, nil
}

// hasher computes the content hash of the upstream-owned columns.
type hasher struct {
	buf []byte
}

func (h *hasher) str(s string) {
	h.buf = binary.AppendUvarint(h.buf, uint64(len(s)))
	h.buf = append(h.buf, s...)
}

func (h *hasher) bytes(b []byte) {
	h.buf = binary.AppendUvarint(h.buf, uint64(len(b)))
	h.buf = append(h.buf, b...)
}

func (h *hasher) i64(v int64) { h.buf = binary.AppendVarint(h.buf, v) }

func (h *hasher) time(t time.Time) {
	if t.IsZero() {
		h.buf = append(h.buf, 0)
		return
	}
	h.buf = append(h.buf, 1)
	h.i64(t.UnixNano())
}

func (h *hasher) sum() int64 {
	f := fnv.New64a()
	_, _ = f.Write(h.buf)
	return int64(f.Sum64()) //nolint:gosec // bit pattern reinterpretation is intended
}

// ActiveCounts returns how many streams per kind (live, movie) and series list id currently has
// (removed_at IS NULL). Kinds with no element are absent from the map.
func (s *Store) ActiveCounts(ctx context.Context, id catalog.ListID) (map[catalog.Kind]int, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT kind, COUNT(*) FROM streams WHERE list_id = ? AND removed_at IS NULL GROUP BY kind
		UNION ALL
		SELECT 'series', COUNT(*) FROM series WHERE list_id = ? AND removed_at IS NULL`, id, id)
	if err != nil {
		return nil, fmt.Errorf("store: active counts: %w", err)
	}
	defer rows.Close()
	out := map[catalog.Kind]int{}
	for rows.Next() {
		var k string
		var n int
		if err := rows.Scan(&k, &n); err != nil {
			return nil, fmt.Errorf("store: active counts: %w", err)
		}
		if n > 0 {
			out[catalog.Kind(k)] = n
		}
	}
	return out, rows.Err()
}
