package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
)

// ErrInvalidGroup is returned when a group operation violates invariants
// (for example fewer than two live streams or mismatched member IDs).
var ErrInvalidGroup = errors.New("invalid channel group")

// AutoGroupMember describes one member of an automatically computed channel group.
type AutoGroupMember struct {
	StreamID int64
	Quality  catalog.QualityTier
	Priority int
}

// AutoGroup describes an automatically computed channel group persisted by SaveAutoGroups.
type AutoGroup struct {
	CanonKey        string
	PrimaryStreamID int64
	Members         []AutoGroupMember
}

// GetDedupSettings returns the global channel deduplication settings.
func (s *Store) GetDedupSettings(ctx context.Context) (catalog.DedupSettings, error) {
	var enabled, mergeQualities, prefer4K int
	err := s.db.QueryRowContext(ctx,
		`SELECT enabled, merge_qualities, prefer_4k FROM dedup_settings WHERE id = 1`,
	).Scan(&enabled, &mergeQualities, &prefer4K)
	if errors.Is(err, sql.ErrNoRows) {
		return catalog.DedupSettings{MergeQualities: true}, nil
	}
	if err != nil {
		return catalog.DedupSettings{}, fmt.Errorf("store: get dedup settings: %w", err)
	}
	ds := catalog.DedupSettings{
		Enabled:        enabled != 0,
		MergeQualities: mergeQualities != 0,
		Prefer4K:       prefer4K != 0,
	}
	if !ds.MergeQualities {
		ds.Prefer4K = false
	}
	return ds, nil
}

// SetDedupSettings updates the global channel deduplication settings.
// When MergeQualities is false, Prefer4K is forced to false.
func (s *Store) SetDedupSettings(ctx context.Context, ds catalog.DedupSettings) error {
	if !ds.MergeQualities {
		ds.Prefer4K = false
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO dedup_settings (id, enabled, merge_qualities, prefer_4k)
		VALUES (1, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET
			enabled = excluded.enabled,
			merge_qualities = excluded.merge_qualities,
			prefer_4k = excluded.prefer_4k
	`, boolInt(ds.Enabled), boolInt(ds.MergeQualities), boolInt(ds.Prefer4K))
	if err != nil {
		return fmt.Errorf("store: set dedup settings: %w", err)
	}
	return nil
}

// DedupExclusions returns the set of stream IDs manually excluded from automatic deduplication.
func (s *Store) DedupExclusions(ctx context.Context) (map[int64]bool, error) {
	return loadExclusions(ctx, s.db)
}

func loadExclusions(ctx context.Context, q rowQuerier) (map[int64]bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT stream_id FROM dedup_exclusions`)
	if err != nil {
		return nil, fmt.Errorf("store: dedup exclusions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make(map[int64]bool)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("store: dedup exclusions: %w", err)
		}
		out[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: dedup exclusions: %w", err)
	}
	return out, nil
}

// DeleteDedupExclusion removes streamID from dedup_exclusions, allowing it to be
// grouped automatically again on future rebuilds. Returns ErrNotFound if not excluded.
func (s *Store) DeleteDedupExclusion(ctx context.Context, streamID int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM dedup_exclusions WHERE stream_id = ?`, streamID)
	if err != nil {
		return fmt.Errorf("store: delete dedup exclusion %d: %w", streamID, err)
	}
	return mustAffect(res, "delete dedup exclusion", streamID)
}

// DedupGroups returns all channel groups ordered by ID with their members ordered by priority.
func (s *Store) DedupGroups(ctx context.Context) ([]catalog.ChannelGroup, error) {
	return queryGroups(ctx, s.db, 0)
}

// GroupForStream returns the channel group containing streamID, or (nil, nil) when
// streamID does not belong to any group.
func (s *Store) GroupForStream(ctx context.Context, streamID int64) (*catalog.ChannelGroup, error) {
	var groupID int64
	err := s.db.QueryRowContext(ctx,
		`SELECT group_id FROM channel_group_members WHERE stream_id = ?`, streamID,
	).Scan(&groupID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: group for stream %d: %w", streamID, err)
	}
	groups, err := queryGroups(ctx, s.db, groupID)
	if err != nil {
		return nil, err
	}
	if len(groups) == 0 {
		return nil, nil
	}
	return &groups[0], nil
}

func queryGroups(ctx context.Context, q rowQuerier, onlyGroupID int64) ([]catalog.ChannelGroup, error) {
	var (
		gQuery = `SELECT id, canon_key, primary_stream_id, manual FROM channel_groups`
		gArgs  []any
	)
	if onlyGroupID != 0 {
		gQuery += ` WHERE id = ?`
		gArgs = append(gArgs, onlyGroupID)
	}
	gQuery += ` ORDER BY id`

	gRows, err := q.QueryContext(ctx, gQuery, gArgs...)
	if err != nil {
		return nil, fmt.Errorf("store: query channel groups: %w", err)
	}
	defer func() { _ = gRows.Close() }()

	var out []catalog.ChannelGroup
	idxByID := make(map[int64]int)
	for gRows.Next() {
		var g catalog.ChannelGroup
		var manual int
		if err := gRows.Scan(&g.ID, &g.CanonKey, &g.PrimaryStreamID, &manual); err != nil {
			return nil, fmt.Errorf("store: scan channel group: %w", err)
		}
		g.Manual = manual != 0
		idxByID[g.ID] = len(out)
		out = append(out, g)
	}
	if err := gRows.Err(); err != nil {
		return nil, fmt.Errorf("store: query channel groups: %w", err)
	}
	_ = gRows.Close()

	if len(out) == 0 {
		return nil, nil
	}

	var (
		mQuery = `SELECT
			m.group_id,
			m.stream_id,
			s.list_id,
			COALESCE(NULLIF(s.custom_name, ''), s.name),
			l.name,
			m.quality,
			m.priority,
			m.manual_order
		FROM channel_group_members m
		JOIN streams s ON s.id = m.stream_id
		JOIN lists l ON l.id = s.list_id`
		mArgs []any
	)
	if onlyGroupID != 0 {
		mQuery += ` WHERE m.group_id = ?`
		mArgs = append(mArgs, onlyGroupID)
	}
	mQuery += ` ORDER BY m.group_id, m.priority, m.stream_id`

	mRows, err := q.QueryContext(ctx, mQuery, mArgs...)
	if err != nil {
		return nil, fmt.Errorf("store: query channel group members: %w", err)
	}
	defer func() { _ = mRows.Close() }()

	for mRows.Next() {
		var (
			gid         int64
			mem         catalog.ChannelGroupMember
			quality     string
			manualOrder int
		)
		if err := mRows.Scan(&gid, &mem.StreamID, &mem.ListID, &mem.StreamName, &mem.ListName, &quality, &mem.Priority, &manualOrder); err != nil {
			return nil, fmt.Errorf("store: scan channel group member: %w", err)
		}
		mem.Quality = catalog.QualityTier(quality)
		mem.ManualOrder = manualOrder != 0
		if idx, ok := idxByID[gid]; ok {
			out[idx].Members = append(out[idx].Members, mem)
		}
	}
	if err := mRows.Err(); err != nil {
		return nil, fmt.Errorf("store: query channel group members: %w", err)
	}
	return out, nil
}

type prevAutoMember struct {
	streamID    int64
	priority    int
	quality     catalog.QualityTier
	manualOrder bool
}

type prevAutoGroup struct {
	id              int64
	canonKey        string
	primaryStreamID int64
	members         []prevAutoMember
}

// SaveAutoGroups reconciles all automatic channel groups (manual = 0) in a single
// transaction while preserving manual groups (manual = 1), manual member ordering
// (manual_order = 1), excluded streams (dedup_exclusions), and existing primary_stream_id
// values whenever the previous primary stream is still an active member of the group.
func (s *Store) SaveAutoGroups(ctx context.Context, groups []AutoGroup) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: save auto groups: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	excluded, err := loadExclusions(ctx, tx)
	if err != nil {
		return err
	}

	// Streams owned by manual = 1 groups must never be claimed by automatic groups.
	manualStreams := make(map[int64]bool)
	mRows, err := tx.QueryContext(ctx, `
		SELECT m.stream_id
		FROM channel_group_members m
		JOIN channel_groups g ON g.id = m.group_id
		WHERE g.manual = 1
	`)
	if err != nil {
		return fmt.Errorf("store: save auto groups read manual: %w", err)
	}
	for mRows.Next() {
		var sid int64
		if err := mRows.Scan(&sid); err != nil {
			_ = mRows.Close()
			return fmt.Errorf("store: save auto groups scan manual: %w", err)
		}
		manualStreams[sid] = true
	}
	if err := mRows.Err(); err != nil {
		_ = mRows.Close()
		return fmt.Errorf("store: save auto groups read manual: %w", err)
	}
	_ = mRows.Close()

	// Load existing automatic groups and their members.
	prevByKey := make(map[string]*prevAutoGroup)
	prevByID := make(map[int64]*prevAutoGroup)
	gRows, err := tx.QueryContext(ctx, `SELECT id, canon_key, primary_stream_id FROM channel_groups WHERE manual = 0`)
	if err != nil {
		return fmt.Errorf("store: save auto groups read prev: %w", err)
	}
	for gRows.Next() {
		var pg prevAutoGroup
		if err := gRows.Scan(&pg.id, &pg.canonKey, &pg.primaryStreamID); err != nil {
			_ = gRows.Close()
			return fmt.Errorf("store: save auto groups scan prev: %w", err)
		}
		cp := pg
		prevByKey[cp.canonKey] = &cp
		prevByID[cp.id] = &cp
	}
	if err := gRows.Err(); err != nil {
		_ = gRows.Close()
		return fmt.Errorf("store: save auto groups read prev: %w", err)
	}
	_ = gRows.Close()

	if len(prevByID) > 0 {
		pmRows, err := tx.QueryContext(ctx, `
			SELECT m.group_id, m.stream_id, m.priority, m.quality, m.manual_order
			FROM channel_group_members m
			JOIN channel_groups g ON g.id = m.group_id
			WHERE g.manual = 0
			ORDER BY m.group_id, m.priority, m.stream_id
		`)
		if err != nil {
			return fmt.Errorf("store: save auto groups read prev members: %w", err)
		}
		for pmRows.Next() {
			var (
				gid         int64
				pm          prevAutoMember
				q           string
				manualOrder int
			)
			if err := pmRows.Scan(&gid, &pm.streamID, &pm.priority, &q, &manualOrder); err != nil {
				_ = pmRows.Close()
				return fmt.Errorf("store: save auto groups scan prev members: %w", err)
			}
			pm.quality = catalog.QualityTier(q)
			pm.manualOrder = manualOrder != 0
			if pg := prevByID[gid]; pg != nil {
				pg.members = append(pg.members, pm)
			}
		}
		if err := pmRows.Err(); err != nil {
			_ = pmRows.Close()
			return fmt.Errorf("store: save auto groups read prev members: %w", err)
		}
		_ = pmRows.Close()
	}

	// Filter incoming groups against exclusions, manual groups, and duplicates.
	seenStream := make(map[int64]bool)
	seenKey := make(map[string]bool, len(groups))
	validGroups := make([]AutoGroup, 0, len(groups))
	for _, g := range groups {
		if g.CanonKey == "" || seenKey[g.CanonKey] {
			continue
		}
		var filtered []AutoGroupMember
		for _, m := range g.Members {
			if m.StreamID <= 0 || excluded[m.StreamID] || manualStreams[m.StreamID] || seenStream[m.StreamID] {
				continue
			}
			seenStream[m.StreamID] = true
			filtered = append(filtered, m)
		}
		if len(filtered) < 2 {
			for _, m := range filtered {
				delete(seenStream, m.StreamID)
			}
			continue
		}
		seenKey[g.CanonKey] = true
		validGroups = append(validGroups, AutoGroup{
			CanonKey:        g.CanonKey,
			PrimaryStreamID: g.PrimaryStreamID,
			Members:         filtered,
		})
	}

	// Delete obsolete automatic groups first and clear members of surviving ones
	// so stream_id uniqueness constraints never collide during reassignment.
	var dissolvedPrimaries []int64
	for key, pg := range prevByKey {
		if !seenKey[key] {
			dissolvedPrimaries = append(dissolvedPrimaries, pg.primaryStreamID)
			if _, err := tx.ExecContext(ctx, `DELETE FROM channel_groups WHERE id = ?`, pg.id); err != nil {
				return fmt.Errorf("store: delete stale auto group %d: %w", pg.id, err)
			}
		} else {
			if _, err := tx.ExecContext(ctx, `DELETE FROM channel_group_members WHERE group_id = ?`, pg.id); err != nil {
				return fmt.Errorf("store: clear auto group %d members: %w", pg.id, err)
			}
		}
	}

	insGroup, err := tx.PrepareContext(ctx,
		`INSERT INTO channel_groups (canon_key, primary_stream_id, manual) VALUES (?, ?, 0)`)
	if err != nil {
		return fmt.Errorf("store: prepare insert group: %w", err)
	}
	defer func() { _ = insGroup.Close() }()

	updGroup, err := tx.PrepareContext(ctx,
		`UPDATE channel_groups SET primary_stream_id = ? WHERE id = ?`)
	if err != nil {
		return fmt.Errorf("store: prepare update group: %w", err)
	}
	defer func() { _ = updGroup.Close() }()

	insMember, err := tx.PrepareContext(ctx,
		`INSERT INTO channel_group_members (group_id, stream_id, priority, quality, manual_order) VALUES (?, ?, ?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("store: prepare insert member: %w", err)
	}
	defer func() { _ = insMember.Close() }()

	for _, g := range validGroups {
		pg := prevByKey[g.CanonKey]
		finalMembers, hasManualOrder := reconcileAutoMembers(g.Members, pg)
		primaryID := chooseAutoPrimary(g, pg, finalMembers, hasManualOrder, dissolvedPrimaries)

		var groupID int64
		if pg != nil {
			groupID = pg.id
			if _, err := updGroup.ExecContext(ctx, primaryID, groupID); err != nil {
				return fmt.Errorf("store: update auto group %d: %w", groupID, err)
			}
		} else {
			res, err := insGroup.ExecContext(ctx, g.CanonKey, primaryID)
			if err != nil {
				return fmt.Errorf("store: insert auto group %q: %w", g.CanonKey, err)
			}
			groupID, err = res.LastInsertId()
			if err != nil {
				return fmt.Errorf("store: auto group last insert id: %w", err)
			}
		}

		for i, m := range finalMembers {
			if _, err := insMember.ExecContext(ctx, groupID, m.streamID, i, string(m.quality), boolInt(m.manualOrder)); err != nil {
				return fmt.Errorf("store: insert auto group %d member %d: %w", groupID, m.streamID, err)
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: save auto groups commit: %w", err)
	}
	return nil
}

func reconcileAutoMembers(incoming []AutoGroupMember, pg *prevAutoGroup) ([]prevAutoMember, bool) {
	hasManual := false
	if pg != nil {
		for _, m := range pg.members {
			if m.manualOrder {
				hasManual = true
				break
			}
		}
	}

	byID := make(map[int64]AutoGroupMember, len(incoming))
	for _, m := range incoming {
		byID[m.StreamID] = m
	}

	if !hasManual {
		// Sort incoming by Priority ASC, preserving slice order on ties.
		sorted := slices.Clone(incoming)
		slices.SortStableFunc(sorted, func(a, b AutoGroupMember) int {
			if a.Priority < b.Priority {
				return -1
			}
			if a.Priority > b.Priority {
				return 1
			}
			return 0
		})
		out := make([]prevAutoMember, len(sorted))
		for i, m := range sorted {
			out[i] = prevAutoMember{
				streamID:    m.StreamID,
				priority:    i,
				quality:     m.Quality,
				manualOrder: false,
			}
		}
		return out, false
	}

	// Preserve relative order of surviving members when manual_order = 1,
	// then append any newly discovered members in their auto-priority order.
	var out []prevAutoMember
	placed := make(map[int64]bool, len(incoming))
	for _, pm := range pg.members {
		inc, ok := byID[pm.streamID]
		if !ok {
			continue
		}
		placed[pm.streamID] = true
		out = append(out, prevAutoMember{
			streamID:    pm.streamID,
			quality:     inc.Quality,
			manualOrder: true,
		})
	}
	sortedNew := slices.Clone(incoming)
	slices.SortStableFunc(sortedNew, func(a, b AutoGroupMember) int {
		if a.Priority < b.Priority {
			return -1
		}
		if a.Priority > b.Priority {
			return 1
		}
		return 0
	})
	for _, m := range sortedNew {
		if placed[m.StreamID] {
			continue
		}
		out = append(out, prevAutoMember{
			streamID:    m.StreamID,
			quality:     m.Quality,
			manualOrder: true,
		})
	}
	return out, true
}

func chooseAutoPrimary(g AutoGroup, pg *prevAutoGroup, members []prevAutoMember, hasManualOrder bool, dissolvedPrimaries []int64) int64 {
	inMembers := func(id int64) bool {
		for _, m := range members {
			if m.streamID == id {
				return true
			}
		}
		return false
	}
	if hasManualOrder && len(members) > 0 {
		return members[0].streamID
	}
	if pg != nil && inMembers(pg.primaryStreamID) {
		return pg.primaryStreamID
	}
	// If a group's canon_key gained a country prefix on a subsequent sync,
	// preserve the unambiguous primary stream ID from the dissolved group.
	var matchedDissolved int64
	matches := 0
	for _, pid := range dissolvedPrimaries {
		if inMembers(pid) {
			matchedDissolved = pid
			matches++
		}
	}
	if matches == 1 {
		return matchedDissolved
	}
	if inMembers(g.PrimaryStreamID) {
		return g.PrimaryStreamID
	}
	return members[0].streamID
}

// ReorderGroupMembers sets the explicit priority order of groupID's members,
// marks manual_order = 1 on every member, and updates primary_stream_id to streamIDs[0].
func (s *Store) ReorderGroupMembers(ctx context.Context, groupID int64, streamIDs []int64) error {
	if len(streamIDs) < 2 {
		return fmt.Errorf("store: reorder group %d: %w: need at least 2 stream IDs", groupID, ErrInvalidGroup)
	}
	seen := make(map[int64]bool, len(streamIDs))
	for _, id := range streamIDs {
		if id <= 0 || seen[id] {
			return fmt.Errorf("store: reorder group %d: %w: duplicate or invalid stream ID", groupID, ErrInvalidGroup)
		}
		seen[id] = true
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: reorder group %d: %w", groupID, err)
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM channel_groups WHERE id = ?`, groupID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("store: reorder group %d: %w", groupID, ErrNotFound)
		}
		return fmt.Errorf("store: reorder group %d: %w", groupID, err)
	}

	rows, err := tx.QueryContext(ctx, `SELECT stream_id FROM channel_group_members WHERE group_id = ?`, groupID)
	if err != nil {
		return fmt.Errorf("store: reorder group %d: %w", groupID, err)
	}
	current := make(map[int64]bool)
	for rows.Next() {
		var sid int64
		if err := rows.Scan(&sid); err != nil {
			_ = rows.Close()
			return fmt.Errorf("store: reorder group %d: %w", groupID, err)
		}
		current[sid] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("store: reorder group %d: %w", groupID, err)
	}
	_ = rows.Close()

	if len(current) != len(streamIDs) {
		return fmt.Errorf("store: reorder group %d: %w: stream_ids must match group members", groupID, ErrInvalidGroup)
	}
	for _, sid := range streamIDs {
		if !current[sid] {
			return fmt.Errorf("store: reorder group %d: %w: stream %d is not in group", groupID, ErrInvalidGroup, sid)
		}
	}

	stmt, err := tx.PrepareContext(ctx,
		`UPDATE channel_group_members SET priority = ?, manual_order = 1 WHERE group_id = ? AND stream_id = ?`)
	if err != nil {
		return fmt.Errorf("store: reorder group %d: %w", groupID, err)
	}
	defer func() { _ = stmt.Close() }()

	for i, sid := range streamIDs {
		if _, err := stmt.ExecContext(ctx, i, groupID, sid); err != nil {
			return fmt.Errorf("store: reorder group %d: %w", groupID, err)
		}
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE channel_groups SET primary_stream_id = ? WHERE id = ?`, streamIDs[0], groupID,
	); err != nil {
		return fmt.Errorf("store: reorder group %d: %w", groupID, err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: reorder group %d: %w", groupID, err)
	}
	return nil
}

// SplitGroupMember removes streamID from groupID and adds it to dedup_exclusions.
// If fewer than 2 members remain, the group is dissolved; if streamID was the
// primary stream, the highest-priority remaining member becomes primary_stream_id.
func (s *Store) SplitGroupMember(ctx context.Context, groupID, streamID int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: split group %d member %d: %w", groupID, streamID, err)
	}
	defer func() { _ = tx.Rollback() }()

	var primaryID int64
	if err := tx.QueryRowContext(ctx,
		`SELECT primary_stream_id FROM channel_groups WHERE id = ?`, groupID,
	).Scan(&primaryID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("store: split group %d: %w", groupID, ErrNotFound)
		}
		return fmt.Errorf("store: split group %d: %w", groupID, err)
	}

	res, err := tx.ExecContext(ctx,
		`DELETE FROM channel_group_members WHERE group_id = ? AND stream_id = ?`, groupID, streamID)
	if err != nil {
		return fmt.Errorf("store: split group %d member %d: %w", groupID, streamID, err)
	}
	if err := mustAffect(res, "split group member", streamID); err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT OR IGNORE INTO dedup_exclusions (stream_id) VALUES (?)`, streamID,
	); err != nil {
		return fmt.Errorf("store: split group %d insert exclusion %d: %w", groupID, streamID, err)
	}

	if err := repairOrDissolveGroupTx(ctx, tx, groupID, primaryID); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: split group %d member %d: %w", groupID, streamID, err)
	}
	return nil
}

func repairOrDissolveGroupTx(ctx context.Context, tx *sql.Tx, groupID, currentPrimary int64) error {
	rows, err := tx.QueryContext(ctx,
		`SELECT stream_id FROM channel_group_members WHERE group_id = ? ORDER BY priority, stream_id`, groupID)
	if err != nil {
		return fmt.Errorf("store: inspect group %d members: %w", groupID, err)
	}
	var remaining []int64
	for rows.Next() {
		var sid int64
		if err := rows.Scan(&sid); err != nil {
			_ = rows.Close()
			return fmt.Errorf("store: inspect group %d members: %w", groupID, err)
		}
		remaining = append(remaining, sid)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("store: inspect group %d members: %w", groupID, err)
	}
	_ = rows.Close()

	if len(remaining) < 2 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM channel_groups WHERE id = ?`, groupID); err != nil {
			return fmt.Errorf("store: dissolve group %d: %w", groupID, err)
		}
		return nil
	}

	if !slices.Contains(remaining, currentPrimary) {
		if _, err := tx.ExecContext(ctx,
			`UPDATE channel_groups SET primary_stream_id = ? WHERE id = ?`, remaining[0], groupID,
		); err != nil {
			return fmt.Errorf("store: update primary of group %d: %w", groupID, err)
		}
	}
	for i, sid := range remaining {
		if _, err := tx.ExecContext(ctx,
			`UPDATE channel_group_members SET priority = ? WHERE group_id = ? AND stream_id = ?`, i, groupID, sid,
		); err != nil {
			return fmt.Errorf("store: renumber group %d member %d: %w", groupID, sid, err)
		}
	}
	return nil
}

// MergeStreamsManual creates or updates a manual channel group (manual = 1) with
// primaryStreamID as primary and removes any dedup_exclusions on the specified streams.
func (s *Store) MergeStreamsManual(ctx context.Context, primaryStreamID int64, streamIDs []int64) (int64, error) {
	if primaryStreamID <= 0 {
		return 0, fmt.Errorf("store: merge streams manual: %w: primary_stream_id is required", ErrInvalidGroup)
	}
	ordered := []int64{primaryStreamID}
	seen := map[int64]bool{primaryStreamID: true}
	for _, sid := range streamIDs {
		if sid <= 0 {
			return 0, fmt.Errorf("store: merge streams manual: %w: invalid stream_id", ErrInvalidGroup)
		}
		if !seen[sid] {
			seen[sid] = true
			ordered = append(ordered, sid)
		}
	}
	if len(ordered) < 2 {
		return 0, fmt.Errorf("store: merge streams manual: %w: at least 2 distinct streams are required", ErrInvalidGroup)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("store: merge streams manual: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Validate every stream exists and is a live channel.
	for _, sid := range ordered {
		var kind string
		err := tx.QueryRowContext(ctx, `SELECT kind FROM streams WHERE id = ?`, sid).Scan(&kind)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("store: merge streams manual stream %d: %w", sid, ErrNotFound)
		}
		if err != nil {
			return 0, fmt.Errorf("store: merge streams manual stream %d: %w", sid, err)
		}
		if catalog.Kind(kind) != catalog.KindLive {
			return 0, fmt.Errorf("store: merge streams manual stream %d: %w: stream is not live", sid, ErrInvalidGroup)
		}
	}

	// Preserve known qualities and check existing group memberships.
	knownQuality := make(map[int64]string, len(ordered))
	var targetGroupID int64
	affectedOtherGroups := make(map[int64]int64) // group_id -> primary_stream_id

	for _, sid := range ordered {
		var gid, gPrimary int64
		var gManual int
		var qual string
		err := tx.QueryRowContext(ctx, `
			SELECT g.id, g.primary_stream_id, g.manual, m.quality
			FROM channel_group_members m
			JOIN channel_groups g ON g.id = m.group_id
			WHERE m.stream_id = ?
		`, sid).Scan(&gid, &gPrimary, &gManual, &qual)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("store: merge streams manual inspect %d: %w", sid, err)
		}
		knownQuality[sid] = qual
		if sid == primaryStreamID && gManual != 0 {
			targetGroupID = gid
		} else if targetGroupID == 0 && gManual != 0 {
			targetGroupID = gid
		} else {
			affectedOtherGroups[gid] = gPrimary
		}
	}
	delete(affectedOtherGroups, targetGroupID)

	// If reusing an existing manual group, keep any existing members of that manual group
	// that were not explicitly passed at the end so merging an extra stream extends the group.
	if targetGroupID != 0 {
		rows, err := tx.QueryContext(ctx,
			`SELECT stream_id, quality FROM channel_group_members WHERE group_id = ? ORDER BY priority, stream_id`,
			targetGroupID,
		)
		if err != nil {
			return 0, fmt.Errorf("store: merge streams manual read target %d: %w", targetGroupID, err)
		}
		for rows.Next() {
			var sid int64
			var qual string
			if err := rows.Scan(&sid, &qual); err != nil {
				_ = rows.Close()
				return 0, fmt.Errorf("store: merge streams manual scan target %d: %w", targetGroupID, err)
			}
			if _, ok := knownQuality[sid]; !ok {
				knownQuality[sid] = qual
			}
			if !seen[sid] {
				seen[sid] = true
				ordered = append(ordered, sid)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("store: merge streams manual read target %d: %w", targetGroupID, err)
		}
		_ = rows.Close()
	}

	// Remove exclusions and detach ordered streams from any other groups.
	for _, sid := range ordered {
		if _, err := tx.ExecContext(ctx, `DELETE FROM dedup_exclusions WHERE stream_id = ?`, sid); err != nil {
			return 0, fmt.Errorf("store: merge streams manual delete exclusion %d: %w", sid, err)
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM channel_group_members WHERE stream_id = ? AND group_id != ?`, sid, targetGroupID,
		); err != nil {
			return 0, fmt.Errorf("store: merge streams manual detach %d: %w", sid, err)
		}
	}

	for otherID, otherPrimary := range affectedOtherGroups {
		if err := repairOrDissolveGroupTx(ctx, tx, otherID, otherPrimary); err != nil {
			return 0, err
		}
	}

	if targetGroupID == 0 {
		tmpKey := fmt.Sprintf("manual:tmp:%d", time.Now().UnixNano())
		res, err := tx.ExecContext(ctx,
			`INSERT INTO channel_groups (canon_key, primary_stream_id, manual) VALUES (?, ?, 1)`,
			tmpKey, primaryStreamID,
		)
		if err != nil {
			return 0, fmt.Errorf("store: merge streams manual insert group: %w", err)
		}
		targetGroupID, err = res.LastInsertId()
		if err != nil {
			return 0, fmt.Errorf("store: merge streams manual group id: %w", err)
		}
		canonKey := fmt.Sprintf("manual:%d", targetGroupID)
		if _, err := tx.ExecContext(ctx,
			`UPDATE channel_groups SET canon_key = ? WHERE id = ?`, canonKey, targetGroupID,
		); err != nil {
			return 0, fmt.Errorf("store: merge streams manual set canon_key: %w", err)
		}
	} else {
		if _, err := tx.ExecContext(ctx,
			`UPDATE channel_groups SET primary_stream_id = ?, manual = 1 WHERE id = ?`,
			primaryStreamID, targetGroupID,
		); err != nil {
			return 0, fmt.Errorf("store: merge streams manual update group %d: %w", targetGroupID, err)
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM channel_group_members WHERE group_id = ?`, targetGroupID,
		); err != nil {
			return 0, fmt.Errorf("store: merge streams manual clear target %d: %w", targetGroupID, err)
		}
	}

	insMember, err := tx.PrepareContext(ctx,
		`INSERT INTO channel_group_members (group_id, stream_id, priority, quality, manual_order) VALUES (?, ?, ?, ?, 1)`)
	if err != nil {
		return 0, fmt.Errorf("store: merge streams manual prepare member: %w", err)
	}
	defer func() { _ = insMember.Close() }()

	for i, sid := range ordered {
		if _, err := insMember.ExecContext(ctx, targetGroupID, sid, i, knownQuality[sid]); err != nil {
			return 0, fmt.Errorf("store: merge streams manual insert member %d: %w", sid, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("store: merge streams manual commit: %w", err)
	}
	return targetGroupID, nil
}

// SetGroupMemberQualities updates stored quality tiers on members of groupID.
func (s *Store) SetGroupMemberQualities(ctx context.Context, groupID int64, qualities map[int64]catalog.QualityTier) error {
	if len(qualities) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: set group member qualities: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(ctx,
		`UPDATE channel_group_members SET quality = ? WHERE group_id = ? AND stream_id = ?`)
	if err != nil {
		return fmt.Errorf("store: set group member qualities: %w", err)
	}
	defer func() { _ = stmt.Close() }()
	for sid, q := range qualities {
		if _, err := stmt.ExecContext(ctx, string(q), groupID, sid); err != nil {
			return fmt.Errorf("store: set group member quality %d: %w", sid, err)
		}
	}
	return tx.Commit()
}
