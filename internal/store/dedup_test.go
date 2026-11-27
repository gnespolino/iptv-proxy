package store_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/store"
)

func openDedupStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "dedup.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func seedTwoListsStreams(t *testing.T, st *store.Store) (l1, l2 catalog.ListID, byName map[string]int64) {
	t.Helper()
	ctx := context.Background()
	var err error
	l1, err = st.CreateList(ctx, catalog.List{
		Name: "ListA", BaseURL: "http://a.invalid", Username: "u", Password: "p", Enabled: true,
	})
	if err != nil {
		t.Fatalf("create list A: %v", err)
	}
	l2, err = st.CreateList(ctx, catalog.List{
		Name: "ListB", Kind: catalog.ListM3U, PlaylistURL: "http://b.invalid/list.m3u", MaxConns: 1, Enabled: true,
	})
	if err != nil {
		t.Fatalf("create list B: %v", err)
	}
	if _, err := st.ApplySnapshot(ctx, l1, catalog.Snapshot{
		Streams: []catalog.SnapStream{
			{Kind: catalog.KindLive, UpstreamID: "10", Name: "IT | Sky Sport F1 FHD"},
			{Kind: catalog.KindLive, UpstreamID: "11", Name: "IT | Sky Sport F1 HD"},
			{Kind: catalog.KindLive, UpstreamID: "12", Name: "Rai 1 HD"},
			{Kind: catalog.KindMovie, UpstreamID: "99", Name: "Film Test", ContainerExt: "mp4"},
		},
	}); err != nil {
		t.Fatalf("apply snapshot A: %v", err)
	}
	if _, err := st.ApplySnapshot(ctx, l2, catalog.Snapshot{
		Streams: []catalog.SnapStream{
			{Kind: catalog.KindLive, UpstreamID: "20", Name: "Sky Sport F1 4K", SourceURL: "http://b.invalid/20.ts"},
			{Kind: catalog.KindLive, UpstreamID: "21", Name: "Rai 1 FHD", SourceURL: "http://b.invalid/21.ts"},
		},
	}); err != nil {
		t.Fatalf("apply snapshot B: %v", err)
	}
	streams, err := st.Streams(ctx, store.StreamFilter{IncludeHidden: true})
	if err != nil {
		t.Fatalf("list streams: %v", err)
	}
	byName = make(map[string]int64, len(streams))
	for _, s := range streams {
		byName[s.Name] = s.ID
	}
	return l1, l2, byName
}

func TestDedupSettingsForcePrefer4KOffWhenMergeDisabled(t *testing.T) {
	ctx := context.Background()
	st := openDedupStore(t)

	def, err := st.GetDedupSettings(ctx)
	if err != nil {
		t.Fatalf("GetDedupSettings default: %v", err)
	}
	if def.Enabled || !def.MergeQualities || def.Prefer4K {
		t.Fatalf("unexpected default settings: %+v", def)
	}

	if err := st.SetDedupSettings(ctx, catalog.DedupSettings{
		Enabled: true, MergeQualities: true, Prefer4K: true,
	}); err != nil {
		t.Fatalf("SetDedupSettings: %v", err)
	}
	got, err := st.GetDedupSettings(ctx)
	if err != nil {
		t.Fatalf("GetDedupSettings: %v", err)
	}
	if !got.Enabled || !got.MergeQualities || !got.Prefer4K {
		t.Fatalf("unexpected settings: %+v", got)
	}

	// Disabling MergeQualities must force Prefer4K = false.
	if err := st.SetDedupSettings(ctx, catalog.DedupSettings{
		Enabled: true, MergeQualities: false, Prefer4K: true,
	}); err != nil {
		t.Fatalf("SetDedupSettings merge=false: %v", err)
	}
	got, err = st.GetDedupSettings(ctx)
	if err != nil {
		t.Fatalf("GetDedupSettings after merge=false: %v", err)
	}
	if !got.Enabled || got.MergeQualities || got.Prefer4K {
		t.Fatalf("expected Prefer4K=false when MergeQualities=false, got %+v", got)
	}
}

func TestSaveAutoGroupsReorderSplitAndManualMerge(t *testing.T) {
	ctx := context.Background()
	st := openDedupStore(t)
	_, _, ids := seedTwoListsStreams(t, st)

	f1FHD := ids["IT | Sky Sport F1 FHD"]
	f1HD := ids["IT | Sky Sport F1 HD"]
	f14K := ids["Sky Sport F1 4K"]
	rai1HD := ids["Rai 1 HD"]
	rai1FHD := ids["Rai 1 FHD"]
	movieID := ids["Film Test"]

	// Ungrouped stream returns (nil, nil).
	grp, err := st.GroupForStream(ctx, f1FHD)
	if err != nil || grp != nil {
		t.Fatalf("GroupForStream before grouping = (%v, %v), want (nil, nil)", grp, err)
	}

	// Save initial auto groups.
	err = st.SaveAutoGroups(ctx, []store.AutoGroup{
		{
			CanonKey:        "it|sky sport f1",
			PrimaryStreamID: f1FHD,
			Members: []store.AutoGroupMember{
				{StreamID: f1FHD, Quality: catalog.QualityFHD, Priority: 0},
				{StreamID: f1HD, Quality: catalog.QualityHD, Priority: 1},
				{StreamID: f14K, Quality: catalog.Quality4K, Priority: 2},
			},
		},
		{
			CanonKey:        "|rai 1",
			PrimaryStreamID: rai1HD,
			Members: []store.AutoGroupMember{
				{StreamID: rai1FHD, Quality: catalog.QualityFHD, Priority: 0},
				{StreamID: rai1HD, Quality: catalog.QualityHD, Priority: 1},
			},
		},
	})
	if err != nil {
		t.Fatalf("SaveAutoGroups: %v", err)
	}

	groups, err := st.DedupGroups(ctx)
	if err != nil || len(groups) != 2 {
		t.Fatalf("DedupGroups = %d (%v), want 2", len(groups), err)
	}

	// Verify primary_stream_id stability on rebuild even if incoming proposes a different PrimaryStreamID.
	err = st.SaveAutoGroups(ctx, []store.AutoGroup{
		{
			CanonKey:        "it|sky sport f1",
			PrimaryStreamID: f14K,
			Members: []store.AutoGroupMember{
				{StreamID: f14K, Quality: catalog.Quality4K, Priority: 0},
				{StreamID: f1FHD, Quality: catalog.QualityFHD, Priority: 1},
				{StreamID: f1HD, Quality: catalog.QualityHD, Priority: 2},
			},
		},
		{
			CanonKey:        "|rai 1",
			PrimaryStreamID: rai1FHD,
			Members: []store.AutoGroupMember{
				{StreamID: rai1FHD, Quality: catalog.QualityFHD, Priority: 0},
				{StreamID: rai1HD, Quality: catalog.QualityHD, Priority: 1},
			},
		},
	})
	if err != nil {
		t.Fatalf("SaveAutoGroups second run: %v", err)
	}

	f1Grp, err := st.GroupForStream(ctx, f1HD)
	if err != nil || f1Grp == nil {
		t.Fatalf("GroupForStream(f1HD): %v %v", f1Grp, err)
	}
	if f1Grp.PrimaryStreamID != f1FHD {
		t.Fatalf("PrimaryStreamID changed across rebuild: got %d, want %d", f1Grp.PrimaryStreamID, f1FHD)
	}
	if f1Grp.Members[0].StreamID != f14K {
		t.Fatalf("auto priority not updated when manual_order=0: first member = %d, want %d", f1Grp.Members[0].StreamID, f14K)
	}

	// ReorderGroupMembers sets manual_order = 1 and updates PrimaryStreamID to first element;
	// subsequent SaveAutoGroups must preserve both manual order and primary.
	if err := st.ReorderGroupMembers(ctx, f1Grp.ID, []int64{f1HD, f1FHD, f14K}); err != nil {
		t.Fatalf("ReorderGroupMembers: %v", err)
	}
	if err := st.SaveAutoGroups(ctx, []store.AutoGroup{
		{
			CanonKey:        "it|sky sport f1",
			PrimaryStreamID: f14K,
			Members: []store.AutoGroupMember{
				{StreamID: f14K, Quality: catalog.Quality4K, Priority: 0},
				{StreamID: f1FHD, Quality: catalog.QualityFHD, Priority: 1},
				{StreamID: f1HD, Quality: catalog.QualityHD, Priority: 2},
			},
		},
	}); err != nil {
		t.Fatalf("SaveAutoGroups after reorder: %v", err)
	}
	f1Grp, err = st.GroupForStream(ctx, f1HD)
	if err != nil || f1Grp == nil {
		t.Fatalf("GroupForStream after reorder: %v", err)
	}
	if f1Grp.PrimaryStreamID != f1HD {
		t.Fatalf("PrimaryStreamID = %d, want %d", f1Grp.PrimaryStreamID, f1HD)
	}
	gotOrder := []int64{f1Grp.Members[0].StreamID, f1Grp.Members[1].StreamID, f1Grp.Members[2].StreamID}
	if gotOrder[0] != f1HD || gotOrder[1] != f1FHD || gotOrder[2] != f14K {
		t.Fatalf("manual order lost after rebuild: got %v, want [%d %d %d]", gotOrder, f1HD, f1FHD, f14K)
	}
	if !f1Grp.Members[0].ManualOrder {
		t.Fatal("expected ManualOrder = true")
	}

	// SplitGroupMember on current primary (f1HD): elects f1FHD as new primary and adds f1HD to exclusions.
	if err := st.SplitGroupMember(ctx, f1Grp.ID, f1HD); err != nil {
		t.Fatalf("SplitGroupMember(f1HD): %v", err)
	}
	excl, err := st.DedupExclusions(ctx)
	if err != nil || !excl[f1HD] {
		t.Fatalf("expected f1HD in dedup_exclusions: %v %v", excl, err)
	}
	f1Grp, err = st.GroupForStream(ctx, f1FHD)
	if err != nil || f1Grp == nil {
		t.Fatalf("GroupForStream(f1FHD) after split: %v", err)
	}
	if f1Grp.PrimaryStreamID != f1FHD || len(f1Grp.Members) != 2 {
		t.Fatalf("after splitting primary: primary=%d len=%d", f1Grp.PrimaryStreamID, len(f1Grp.Members))
	}

	// Rebuild must NOT re-add excluded f1HD.
	if err := st.SaveAutoGroups(ctx, []store.AutoGroup{
		{
			CanonKey:        "it|sky sport f1",
			PrimaryStreamID: f1HD,
			Members: []store.AutoGroupMember{
				{StreamID: f1HD, Quality: catalog.QualityHD, Priority: 0},
				{StreamID: f1FHD, Quality: catalog.QualityFHD, Priority: 1},
				{StreamID: f14K, Quality: catalog.Quality4K, Priority: 2},
			},
		},
	}); err != nil {
		t.Fatalf("SaveAutoGroups with excluded stream: %v", err)
	}
	if g, _ := st.GroupForStream(ctx, f1HD); g != nil {
		t.Fatalf("excluded stream f1HD was re-added to group %+v", g)
	}

	// Splitting a second member leaves < 2 members -> dissolves the group!
	if err := st.SplitGroupMember(ctx, f1Grp.ID, f14K); err != nil {
		t.Fatalf("SplitGroupMember(f14K): %v", err)
	}
	if g, _ := st.GroupForStream(ctx, f1FHD); g != nil {
		t.Fatalf("expected group with <2 members to dissolve, got %+v", g)
	}

	// MergeStreamsManual rejects movies, creates manual:<id> group, clears exclusions, and survives SaveAutoGroups.
	if _, err := st.MergeStreamsManual(ctx, f1FHD, []int64{movieID}); !errors.Is(err, store.ErrInvalidGroup) {
		t.Fatalf("MergeStreamsManual with movie = %v, want ErrInvalidGroup", err)
	}
	manID, err := st.MergeStreamsManual(ctx, rai1FHD, []int64{rai1HD, f1HD})
	if err != nil {
		t.Fatalf("MergeStreamsManual: %v", err)
	}
	excl, _ = st.DedupExclusions(ctx)
	if excl[f1HD] {
		t.Fatal("MergeStreamsManual did not clear exclusion on f1HD")
	}
	manGrp, err := st.GroupForStream(ctx, rai1FHD)
	if err != nil || manGrp == nil || manGrp.ID != manID || !manGrp.Manual {
		t.Fatalf("unexpected manual group: %+v err=%v", manGrp, err)
	}
	if err := st.SaveAutoGroups(ctx, nil); err != nil {
		t.Fatalf("SaveAutoGroups(nil): %v", err)
	}
	manGrp, err = st.GroupForStream(ctx, rai1FHD)
	if err != nil || manGrp == nil || len(manGrp.Members) != 3 {
		t.Fatalf("manual group not preserved by SaveAutoGroups: %+v err=%v", manGrp, err)
	}

	// DeleteDedupExclusion removes remaining exclusion on f14K; second call returns ErrNotFound.
	if err := st.DeleteDedupExclusion(ctx, f14K); err != nil {
		t.Fatalf("DeleteDedupExclusion: %v", err)
	}
	if err := st.DeleteDedupExclusion(ctx, f14K); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("DeleteDedupExclusion twice = %v, want ErrNotFound", err)
	}
}
