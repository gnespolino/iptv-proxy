package dedup_test

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/dedup"
	"github.com/gnespolino/iptv-proxy/internal/store"
)

func TestParseChannelNormalizationAndQualities(t *testing.T) {
	cases := []struct {
		name      string
		wantLang  string
		wantCanon string
		wantQual  catalog.QualityTier
	}{
		{"IT | Sky Sport F1", "it", "sky sport f1", catalog.QualityUnknown},
		{"IT | Sky Sport F1 FHD", "it", "sky sport f1", catalog.QualityFHD},
		{"Sky Sport F1 [Backup]", "", "sky sport f1", catalog.QualityUnknown},
		{"IT: Sky Sport F1 (2) HEVC", "it", "sky sport f1", catalog.QualityUnknown},
		{"Sky Sport F1 4K", "", "sky sport f1", catalog.Quality4K},
		{"|IT| Sky Sport F1 FULL HD 50FPS H.265 #2", "it", "sky sport f1", catalog.QualityFHD},
		{"[IT] Sky Sport F1 BKP 2", "it", "sky sport f1", catalog.QualityUnknown},
		{"(IT) Sky Sport F1 BK2 S2", "it", "sky sport f1", catalog.QualityUnknown},
		{"UK | Sky Sports F1 UHD 2160p", "uk", "sky sports f1", catalog.Quality4K},
		{"DE | DAZN 1 720p H.264", "de", "dazn 1", catalog.QualityHD},
		{"Rai 1", "", "rai 1", catalog.QualityUnknown},
		{"Rai 2", "", "rai 2", catalog.QualityUnknown},
		{"Sky Sport 251 HD", "", "sky sport 251", catalog.QualityHD},
		{"Sky Sport 252 HD", "", "sky sport 252", catalog.QualityHD},
		{"Sky Cinema Uno FHD", "", "sky cinema uno", catalog.QualityFHD},
		{"Sky Cinema Uno +1 FHD", "", "sky cinema uno +1", catalog.QualityFHD},
		{"Sky Cinema Uno (+1) FHD", "", "sky cinema uno +1", catalog.QualityFHD},
		{"Sky Cinema Uno+24 SD", "", "sky cinema uno +24", catalog.QualitySD},
		{"[Backup] 20 Mediaset HD", "", "20 mediaset", catalog.QualityHD},
		{"RTL 102.5 FHD", "", "rtl 102.5", catalog.QualityFHD},
		{"Canal+ Sport 4K", "", "canal+ sport", catalog.Quality4K},
		{"----Italia----", "", "", catalog.QualityUnknown},
	}

	for _, tc := range cases {
		got := dedup.ParseChannel(tc.name)
		if got.Lang != tc.wantLang || got.CanonName != tc.wantCanon || got.Quality != tc.wantQual {
			t.Errorf("ParseChannel(%q) = %+v, want {Lang:%q CanonName:%q Quality:%q}",
				tc.name, got, tc.wantLang, tc.wantCanon, tc.wantQual)
		}
	}
}

func TestBuildAutoGroupsMergeAndSplitQualities(t *testing.T) {
	f1Variants := []catalog.Stream{
		{ID: 1, ListID: 1, Kind: catalog.KindLive, Name: "IT | Sky Sport F1"},
		{ID: 2, ListID: 1, Kind: catalog.KindLive, Name: "IT | Sky Sport F1 FHD"},
		{ID: 3, ListID: 2, Kind: catalog.KindLive, Name: "Sky Sport F1 [Backup]"},
		{ID: 4, ListID: 2, Kind: catalog.KindLive, Name: "IT: Sky Sport F1 (2) HEVC"},
		{ID: 5, ListID: 2, Kind: catalog.KindLive, Name: "Sky Sport F1 4K"},
		// Add a second 4K copy so merge_qualities=false also forms a 4K group separate from FHD/unknown.
		{ID: 6, ListID: 1, Kind: catalog.KindLive, Name: "IT | Sky Sport F1 UHD [Backup]"},
		// Add a second FHD copy so merge_qualities=false forms an FHD group too.
		{ID: 7, ListID: 2, Kind: catalog.KindLive, Name: "Sky Sport F1 1080p"},
	}

	// 1. merge_qualities = true, prefer_4k = false -> single group, FHD first.
	merged := dedup.BuildAutoGroups(f1Variants, nil, catalog.DedupSettings{
		Enabled:        true,
		MergeQualities: true,
		Prefer4K:       false,
	})
	if len(merged) != 1 {
		t.Fatalf("merge_qualities=true groups = %d (%+v), want 1", len(merged), merged)
	}
	if merged[0].CanonKey != "it|sky sport f1" {
		t.Fatalf("CanonKey = %q, want %q", merged[0].CanonKey, "it|sky sport f1")
	}
	if len(merged[0].Members) != len(f1Variants) {
		t.Fatalf("members = %d, want %d", len(merged[0].Members), len(f1Variants))
	}
	// With prefer_4k=false: FHD (stream 2 on List 1, then stream 7 on List 2) comes before 4K (stream 6, 5).
	if merged[0].PrimaryStreamID != 2 || merged[0].Members[0].Quality != catalog.QualityFHD {
		t.Fatalf("prefer_4k=false primary = %d (qual %q), want stream 2 (fhd)",
			merged[0].PrimaryStreamID, merged[0].Members[0].Quality)
	}

	// 2. merge_qualities = true, prefer_4k = true -> single group, 4K first (stream 6 on List 1 before stream 5 on List 2).
	merged4K := dedup.BuildAutoGroups(f1Variants, nil, catalog.DedupSettings{
		Enabled:        true,
		MergeQualities: true,
		Prefer4K:       true,
	})
	if len(merged4K) != 1 || merged4K[0].PrimaryStreamID != 6 || merged4K[0].Members[0].Quality != catalog.Quality4K {
		t.Fatalf("prefer_4k=true got %+v, want primary=6 (4k)", merged4K)
	}

	// 3. merge_qualities = false -> separates 4K ("it|sky sport f1|4k"), FHD ("it|sky sport f1|fhd"), unknown ("it|sky sport f1|").
	byQual := dedup.BuildAutoGroups(f1Variants, nil, catalog.DedupSettings{
		Enabled:        true,
		MergeQualities: false,
		Prefer4K:       true, // ignored when merge_qualities=false
	})
	if len(byQual) != 3 {
		t.Fatalf("merge_qualities=false groups = %d (%+v), want 3", len(byQual), byQual)
	}
	keys := []string{byQual[0].CanonKey, byQual[1].CanonKey, byQual[2].CanonKey}
	wantKeys := []string{"it|sky sport f1|", "it|sky sport f1|4k", "it|sky sport f1|fhd"}
	if !slices.Equal(keys, wantKeys) {
		t.Fatalf("merge_qualities=false keys = %v, want %v", keys, wantKeys)
	}
}

func TestConservativeNeverMergesDistinctChannels(t *testing.T) {
	distinct := []catalog.Stream{
		{ID: 1, ListID: 1, Kind: catalog.KindLive, Name: "Rai 1"},
		{ID: 2, ListID: 1, Kind: catalog.KindLive, Name: "Rai 2"},
		{ID: 3, ListID: 1, Kind: catalog.KindLive, Name: "DAZN 1"},
		{ID: 4, ListID: 1, Kind: catalog.KindLive, Name: "DAZN 2"},
		{ID: 5, ListID: 1, Kind: catalog.KindLive, Name: "Sky Sport 251"},
		{ID: 6, ListID: 1, Kind: catalog.KindLive, Name: "Sky Sport 252"},
		{ID: 7, ListID: 1, Kind: catalog.KindLive, Name: "Sky Cinema Uno"},
		{ID: 8, ListID: 1, Kind: catalog.KindLive, Name: "Sky Cinema Uno +1"},
		{ID: 9, ListID: 1, Kind: catalog.KindLive, Name: "IT | Sky Sport F1"},
		{ID: 10, ListID: 2, Kind: catalog.KindLive, Name: "UK | Sky Sports F1"},
		{ID: 11, ListID: 2, Kind: catalog.KindLive, Name: "UK | Sky Sport F1"},
		{ID: 12, ListID: 1, Kind: catalog.KindLive, Name: "Sky Sport Uno"},
		{ID: 13, ListID: 1, Kind: catalog.KindLive, Name: "Sky Sport 24"},
		{ID: 14, ListID: 1, Kind: catalog.KindLive, Name: "IT | Eurosport 1 HD"},
		{ID: 15, ListID: 2, Kind: catalog.KindLive, Name: "UK | Eurosport 1 HD"},
		{ID: 16, ListID: 2, Kind: catalog.KindLive, Name: "Eurosport 1 HD"}, // ambiguous between IT and UK -> stays separate
	}

	groups := dedup.BuildAutoGroups(distinct, nil, catalog.DedupSettings{
		Enabled:        true,
		MergeQualities: true,
		Prefer4K:       false,
	})
	if len(groups) != 0 {
		t.Fatalf("expected 0 false-positive groups among distinct channels, got %+v", groups)
	}
}

func TestRebuilderCrossListStabilityExclusionsAndManualOrder(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "rebuilder.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	l1, err := st.CreateList(ctx, catalog.List{
		Name: "XtreamMain", BaseURL: "http://a.invalid", Username: "u", Password: "p", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	l2, err := st.CreateList(ctx, catalog.List{
		Name: "BackupM3U", Kind: catalog.ListM3U, PlaylistURL: "http://b.invalid/p.m3u", MaxConns: 1, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := st.ApplySnapshot(ctx, l1, catalog.Snapshot{
		Streams: []catalog.SnapStream{
			{Kind: catalog.KindLive, UpstreamID: "100", Name: "IT | Sky Sport F1 HD"},
			{Kind: catalog.KindLive, UpstreamID: "101", Name: "Rai 1 FHD"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApplySnapshot(ctx, l2, catalog.Snapshot{
		Streams: []catalog.SnapStream{
			{Kind: catalog.KindLive, UpstreamID: "200", Name: "Sky Sport F1 [Backup]", SourceURL: "http://b.invalid/200.ts"},
			{Kind: catalog.KindLive, UpstreamID: "201", Name: "IT: Rai 1 (2) HEVC", SourceURL: "http://b.invalid/201.ts"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	rb := dedup.NewRebuilder(st, nil)
	if err := rb.Rebuild(ctx); err != nil {
		t.Fatalf("first Rebuild: %v", err)
	}

	groups, err := st.DedupGroups(ctx)
	if err != nil || len(groups) != 2 {
		t.Fatalf("DedupGroups = %d (%v), want 2", len(groups), err)
	}

	var f1Group catalog.ChannelGroup
	for _, g := range groups {
		if g.CanonKey == "it|sky sport f1" {
			f1Group = g
		}
	}
	if f1Group.ID == 0 || len(f1Group.Members) != 2 {
		t.Fatalf("expected cross-list Sky Sport F1 group with 2 members, got %+v", f1Group)
	}
	origPrimary := f1Group.PrimaryStreamID

	// Add a higher-quality FHD stream on list 2 and rebuild: PrimaryStreamID must stay origPrimary!
	if _, err := st.ApplySnapshot(ctx, l2, catalog.Snapshot{
		Streams: []catalog.SnapStream{
			{Kind: catalog.KindLive, UpstreamID: "200", Name: "Sky Sport F1 [Backup]", SourceURL: "http://b.invalid/200.ts"},
			{Kind: catalog.KindLive, UpstreamID: "201", Name: "IT: Rai 1 (2) HEVC", SourceURL: "http://b.invalid/201.ts"},
			{Kind: catalog.KindLive, UpstreamID: "202", Name: "IT | Sky Sport F1 FHD", SourceURL: "http://b.invalid/202.ts"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := rb.Rebuild(ctx); err != nil {
		t.Fatalf("second Rebuild: %v", err)
	}

	updatedGrp, err := st.GroupForStream(ctx, origPrimary)
	if err != nil || updatedGrp == nil {
		t.Fatalf("GroupForStream(origPrimary): %v", err)
	}
	if updatedGrp.PrimaryStreamID != origPrimary {
		t.Fatalf("PrimaryStreamID changed across rebuild: got %d, want %d", updatedGrp.PrimaryStreamID, origPrimary)
	}
	if len(updatedGrp.Members) != 3 {
		t.Fatalf("members = %d, want 3", len(updatedGrp.Members))
	}

	// Reorder manually, then rebuild -> manual order must be preserved.
	reordered := []int64{updatedGrp.Members[2].StreamID, updatedGrp.Members[0].StreamID, updatedGrp.Members[1].StreamID}
	if err := st.ReorderGroupMembers(ctx, updatedGrp.ID, reordered); err != nil {
		t.Fatalf("ReorderGroupMembers: %v", err)
	}
	if err := rb.Rebuild(ctx); err != nil {
		t.Fatalf("Rebuild after reorder: %v", err)
	}
	afterReorder, _ := st.GroupForStream(ctx, reordered[0])
	if afterReorder == nil || afterReorder.PrimaryStreamID != reordered[0] {
		t.Fatalf("manual primary not preserved: %+v", afterReorder)
	}
	for i, wantID := range reordered {
		if afterReorder.Members[i].StreamID != wantID {
			t.Fatalf("member[%d] = %d, want %d", i, afterReorder.Members[i].StreamID, wantID)
		}
	}

	// SplitGroupMember puts stream in exclusions -> Rebuild must not re-aggregate it.
	splitID := reordered[2]
	if err := st.SplitGroupMember(ctx, afterReorder.ID, splitID); err != nil {
		t.Fatalf("SplitGroupMember: %v", err)
	}
	if err := rb.Rebuild(ctx); err != nil {
		t.Fatalf("Rebuild after split: %v", err)
	}
	if g, _ := st.GroupForStream(ctx, splitID); g != nil {
		t.Fatalf("excluded stream %d was re-aggregated into %+v", splitID, g)
	}
}
