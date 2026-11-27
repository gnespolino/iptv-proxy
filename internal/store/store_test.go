package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
)

func openTestStore(t testing.TB) *Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sub", "test.db")
	st, err := Open(context.Background(), path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return st
}

func createTestList(t testing.TB, st *Store, name string) catalog.ListID {
	t.Helper()
	id, err := st.CreateList(context.Background(), catalog.List{
		Name:     name,
		BaseURL:  "http://fake.invalid:8080",
		Username: "testuser_" + name,
		Password: "testpass_" + name,
		MaxConns: 1,
		Enabled:  true,
	})
	if err != nil {
		t.Fatalf("CreateList(%s): %v", name, err)
	}
	return id
}

func TestOpenPragmasAndMigrations(t *testing.T) {
	ctx := context.Background()
	if _, err := Open(ctx, ""); err == nil {
		t.Fatal("expected error on empty path")
	}

	dbPath := filepath.Join(t.TempDir(), "iptv.db")
	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	var journalMode string
	if err := st.DB().QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&journalMode); err != nil {
		t.Fatalf("PRAGMA journal_mode: %v", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		t.Errorf("journal_mode = %q, want wal", journalMode)
	}

	var fk int
	if err := st.DB().QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk); err != nil {
		t.Fatalf("PRAGMA foreign_keys: %v", err)
	}
	if fk != 1 {
		t.Errorf("foreign_keys = %d, want 1", fk)
	}

	var timeout int
	if err := st.DB().QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&timeout); err != nil {
		t.Fatalf("PRAGMA busy_timeout: %v", err)
	}
	if timeout <= 0 {
		t.Errorf("busy_timeout = %d, want > 0", timeout)
	}

	migs, err := loadMigrations()
	if err != nil {
		t.Fatalf("loadMigrations: %v", err)
	}
	var migCount int
	if err := st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 1`).Scan(&migCount); err != nil {
		t.Fatalf("schema_migrations: %v", err)
	}
	if migCount != 1 {
		t.Errorf("schema_migrations count = %d, want 1", migCount)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopening must be idempotent.
	st2, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("re-Open: %v", err)
	}
	defer func() { _ = st2.Close() }()
	if err := st2.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&migCount); err != nil {
		t.Fatalf("schema_migrations after reopen: %v", err)
	}
	if migCount != len(migs) {
		t.Errorf("schema_migrations after reopen = %d, want %d", migCount, len(migs))
	}
}

func TestListsCRUDAndRedaction(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	id1, err := st.CreateList(ctx, catalog.List{
		Name:     "A",
		BaseURL:  "http://provider.invalid:8080",
		Username: "secretUserA",
		Password: "secretPasswordA",
		MaxConns: 2,
		Enabled:  true,
	})
	if err != nil {
		t.Fatalf("CreateList: %v", err)
	}

	got, err := st.GetList(ctx, id1)
	if err != nil {
		t.Fatalf("GetList: %v", err)
	}
	if got.Name != "A" || got.MaxConns != 2 || !got.Enabled || !got.SyncedAt.IsZero() {
		t.Fatalf("unexpected list: %+v", got)
	}

	syncTime := time.Date(2026, 11, 27, 1, 30, 0, 0, time.UTC)
	if err := st.MarkListSynced(ctx, id1, syncTime, nil); err != nil {
		t.Fatalf("MarkListSynced(nil): %v", err)
	}
	got, _ = st.GetList(ctx, id1)
	if !got.SyncedAt.Equal(syncTime) || got.LastError != "" {
		t.Fatalf("after success sync: SyncedAt=%v LastError=%q", got.SyncedAt, got.LastError)
	}

	rawErr := errors.New("GET http://provider.invalid:8080/player_api.php?username=secretUserA&password=secretPasswordA failed for secretUserA / secretPasswordA")
	if err := st.MarkListSynced(ctx, id1, syncTime.Add(time.Hour), rawErr); err != nil {
		t.Fatalf("MarkListSynced(err): %v", err)
	}
	got, _ = st.GetList(ctx, id1)
	if !got.SyncedAt.Equal(syncTime) {
		t.Errorf("failed sync overwrote SyncedAt: got %v, want %v", got.SyncedAt, syncTime)
	}
	if strings.Contains(got.LastError, "secretUserA") || strings.Contains(got.LastError, "secretPasswordA") {
		t.Errorf("LastError leaked credentials: %q", got.LastError)
	}

	got.Name = "A-updated"
	got.MaxConns = 4
	got.Enabled = false
	if err := st.UpdateList(ctx, got); err != nil {
		t.Fatalf("UpdateList: %v", err)
	}
	afterUpd, _ := st.GetList(ctx, id1)
	if afterUpd.Name != "A-updated" || afterUpd.MaxConns != 4 || afterUpd.Enabled || !afterUpd.SyncedAt.Equal(syncTime) || afterUpd.LastError == "" {
		t.Fatalf("unexpected list after UpdateList: %+v", afterUpd)
	}

	lists, err := st.Lists(ctx)
	if err != nil || len(lists) != 1 {
		t.Fatalf("Lists: len=%d err=%v", len(lists), err)
	}

	if err := st.DeleteList(ctx, id1); err != nil {
		t.Fatalf("DeleteList: %v", err)
	}
	if _, err := st.GetList(ctx, id1); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetList after delete = %v, want ErrNotFound", err)
	}
	if err := st.UpdateList(ctx, got); !errors.Is(err, ErrNotFound) {
		t.Errorf("UpdateList missing = %v, want ErrNotFound", err)
	}
	if err := st.DeleteList(ctx, id1); !errors.Is(err, ErrNotFound) {
		t.Errorf("DeleteList missing = %v, want ErrNotFound", err)
	}
	if err := st.MarkListSynced(ctx, id1, syncTime, nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("MarkListSynced missing = %v, want ErrNotFound", err)
	}

	// Deleted list ID must not be reused.
	id2 := createTestList(t, st, "B")
	if id2 <= id1 {
		t.Errorf("expected new list ID > %d, got %d", id1, id2)
	}
}

func sampleSnapshot() catalog.Snapshot {
	added := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	return catalog.Snapshot{
		Categories: []catalog.SnapCategory{
			{Kind: catalog.KindLive, UpstreamID: "10", Name: "Italia"},
			{Kind: catalog.KindMovie, UpstreamID: "10", Name: "Cinema"},
			{Kind: catalog.KindSeries, UpstreamID: "20", Name: "Serie TV"},
		},
		Streams: []catalog.SnapStream{
			{
				Kind:               catalog.KindLive,
				UpstreamID:         "101",
				CategoryUpstreamID: "10",
				Name:               "Rai 1 HD",
				Logo:               "http://img.invalid/rai1.png",
				EPGChannelID:       "Rai1.it",
				ContainerExt:       "ts",
				AddedAt:            added,
				Extra:              json.RawMessage(`{"stream_id":101,"name":"Rai 1 HD"}`),
			},
			{
				Kind:               catalog.KindMovie,
				UpstreamID:         "501",
				CategoryUpstreamID: "10",
				Name:               "La città incantata",
				Logo:               "http://img.invalid/citta.jpg",
				ContainerExt:       "mkv",
				AddedAt:            added,
				Extra:              json.RawMessage(`{"stream_id":501,"container_extension":"mkv"}`),
			},
		},
		Series: []catalog.SnapSeries{
			{
				UpstreamID:         "901",
				CategoryUpstreamID: "20",
				Name:               "Città di Mare",
				Cover:              "http://img.invalid/mare.jpg",
				Extra:              json.RawMessage(`{"series_id":901}`),
			},
		},
	}
}

func TestApplySnapshotIdempotentAndStableIDs(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	listID := createTestList(t, st, "A")
	snap := sampleSnapshot()

	stats1, err := st.ApplySnapshot(ctx, listID, snap)
	if err != nil {
		t.Fatalf("first ApplySnapshot: %v", err)
	}
	if stats1.Added != 6 || stats1.Updated != 0 || stats1.Removed != 0 || stats1.Restored != 0 {
		t.Fatalf("stats1 = %+v, want Added=6", stats1)
	}

	cats1, err := st.Categories(ctx, CategoryFilter{ListIDs: []catalog.ListID{listID}})
	if err != nil {
		t.Fatalf("Categories: %v", err)
	}
	streams1, err := st.Streams(ctx, StreamFilter{ListIDs: []catalog.ListID{listID}})
	if err != nil {
		t.Fatalf("Streams: %v", err)
	}
	series1, err := st.SeriesList(ctx, SeriesFilter{ListIDs: []catalog.ListID{listID}})
	if err != nil {
		t.Fatalf("SeriesList: %v", err)
	}

	// Second identical ApplySnapshot: Added=0, all IDs unchanged.
	stats2, err := st.ApplySnapshot(ctx, listID, snap)
	if err != nil {
		t.Fatalf("second ApplySnapshot: %v", err)
	}
	if stats2.Added != 0 || stats2.Updated != 0 || stats2.Removed != 0 || stats2.Restored != 0 {
		t.Fatalf("stats2 = %+v, want all zero", stats2)
	}

	cats2, _ := st.Categories(ctx, CategoryFilter{ListIDs: []catalog.ListID{listID}})
	streams2, _ := st.Streams(ctx, StreamFilter{ListIDs: []catalog.ListID{listID}})
	series2, _ := st.SeriesList(ctx, SeriesFilter{ListIDs: []catalog.ListID{listID}})

	if len(cats1) != len(cats2) || len(streams1) != len(streams2) || len(series1) != len(series2) {
		t.Fatalf("counts changed across identical snapshots")
	}
	for i := range cats1 {
		if cats1[i].ID != cats2[i].ID {
			t.Errorf("category %d ID changed: %d -> %d", i, cats1[i].ID, cats2[i].ID)
		}
	}
	for i := range streams1 {
		if streams1[i].ID != streams2[i].ID {
			t.Errorf("stream %d ID changed: %d -> %d", i, streams1[i].ID, streams2[i].ID)
		}
	}
	if streams1[0].CategoryID == streams1[1].CategoryID {
		t.Errorf("live and movie categories with same upstream_id should have distinct IDs")
	}
	for i := range series1 {
		if series1[i].ID != series2[i].ID {
			t.Errorf("series %d ID changed: %d -> %d", i, series1[i].ID, series2[i].ID)
		}
	}
}

func TestApplySnapshotRemovalAndReappearanceKeepsID(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	listID := createTestList(t, st, "A")
	full := sampleSnapshot()

	if _, err := st.ApplySnapshot(ctx, listID, full); err != nil {
		t.Fatalf("initial ApplySnapshot: %v", err)
	}
	initialStreams, _ := st.Streams(ctx, StreamFilter{Kind: catalog.KindMovie})
	if len(initialStreams) != 1 {
		t.Fatalf("expected 1 movie, got %d", len(initialStreams))
	}
	movieID := initialStreams[0].ID

	initialSeries, _ := st.SeriesList(ctx, SeriesFilter{})
	seriesID := initialSeries[0].ID

	// Remove the movie and the series.
	reduced := full
	reduced.Streams = full.Streams[:1]
	reduced.Series = nil
	statsRem, err := st.ApplySnapshot(ctx, listID, reduced)
	if err != nil {
		t.Fatalf("reduced ApplySnapshot: %v", err)
	}
	if statsRem.Removed != 2 {
		t.Fatalf("statsRem = %+v, want Removed=2", statsRem)
	}

	// Excluded by default, visible with IncludeRemoved.
	if visible, _ := st.Streams(ctx, StreamFilter{Kind: catalog.KindMovie}); len(visible) != 0 {
		t.Fatalf("expected removed movie to be excluded, got %d", len(visible))
	}
	withRemoved, _ := st.Streams(ctx, StreamFilter{Kind: catalog.KindMovie, IncludeRemoved: true})
	if len(withRemoved) != 1 || withRemoved[0].ID != movieID || withRemoved[0].RemovedAt == nil {
		t.Fatalf("expected removed movie with RemovedAt != nil, got %+v", withRemoved)
	}

	// Reappear in a later snapshot: same ID, RemovedAt == nil, Restored=2.
	statsRes, err := st.ApplySnapshot(ctx, listID, full)
	if err != nil {
		t.Fatalf("restored ApplySnapshot: %v", err)
	}
	if statsRes.Restored != 2 || statsRes.Added != 0 {
		t.Fatalf("statsRes = %+v, want Restored=2 Added=0", statsRes)
	}

	restoredMovie, err := st.GetStream(ctx, movieID)
	if err != nil {
		t.Fatalf("GetStream: %v", err)
	}
	if restoredMovie.ID != movieID || restoredMovie.RemovedAt != nil {
		t.Fatalf("restored movie = %+v, want ID=%d and RemovedAt=nil", restoredMovie, movieID)
	}
	restoredSeries, err := st.GetSeries(ctx, seriesID)
	if err != nil {
		t.Fatalf("GetSeries: %v", err)
	}
	if restoredSeries.ID != seriesID || restoredSeries.RemovedAt != nil {
		t.Fatalf("restored series = %+v, want ID=%d and RemovedAt=nil", restoredSeries, seriesID)
	}
}

func TestPatchSurvivesApplySnapshot(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	listID := createTestList(t, st, "A")
	snap := sampleSnapshot()

	if _, err := st.ApplySnapshot(ctx, listID, snap); err != nil {
		t.Fatalf("ApplySnapshot: %v", err)
	}

	cats, _ := st.Categories(ctx, CategoryFilter{Kind: catalog.KindLive})
	catID := cats[0].ID
	streams, _ := st.Streams(ctx, StreamFilter{Kind: catalog.KindLive})
	streamID := streams[0].ID
	seriesList, _ := st.SeriesList(ctx, SeriesFilter{})
	seriesID := seriesList[0].ID

	tr := true
	customStream := "X"
	if err := st.PatchStream(ctx, streamID, Patch{Hidden: &tr, CustomName: &customStream, Favorite: &tr}); err != nil {
		t.Fatalf("PatchStream: %v", err)
	}
	order := 5
	customCat := "Canali IT"
	if err := st.PatchCategory(ctx, catID, Patch{CustomName: &customCat, SortOrder: &order}); err != nil {
		t.Fatalf("PatchCategory: %v", err)
	}
	customSeries := "Serie Custom"
	if err := st.PatchSeries(ctx, seriesID, Patch{CustomName: &customSeries, Favorite: &tr}); err != nil {
		t.Fatalf("PatchSeries: %v", err)
	}

	// Re-apply identical snapshot AND then a modified snapshot (forcing SQL UPDATEs).
	if _, err := st.ApplySnapshot(ctx, listID, snap); err != nil {
		t.Fatalf("second ApplySnapshot: %v", err)
	}
	snap.Categories[0].Name = "Italia FHD"
	snap.Streams[0].Logo = "http://img.invalid/rai1_new.png"
	snap.Series[0].Cover = "http://img.invalid/mare_new.jpg"
	stats, err := st.ApplySnapshot(ctx, listID, snap)
	if err != nil {
		t.Fatalf("third ApplySnapshot: %v", err)
	}
	if stats.Updated != 3 {
		t.Fatalf("expected 3 updated items, got %+v", stats)
	}

	// Hidden stream excluded unless IncludeHidden is true.
	if vis, _ := st.Streams(ctx, StreamFilter{Kind: catalog.KindLive}); len(vis) != 0 {
		t.Fatalf("expected hidden stream to be excluded, got %d", len(vis))
	}
	gotStream, err := st.GetStream(ctx, streamID)
	if err != nil {
		t.Fatalf("GetStream: %v", err)
	}
	if !gotStream.Hidden || gotStream.CustomName != "X" || !gotStream.Favorite || gotStream.Logo != "http://img.invalid/rai1_new.png" {
		t.Fatalf("stream customizations lost or upstream not updated: %+v", gotStream)
	}

	gotCats, _ := st.Categories(ctx, CategoryFilter{Kind: catalog.KindLive})
	if gotCats[0].CustomName != "Canali IT" || gotCats[0].SortOrder != 5 || gotCats[0].Name != "Italia FHD" {
		t.Fatalf("category customizations lost: %+v", gotCats[0])
	}

	gotSeries, _ := st.GetSeries(ctx, seriesID)
	if gotSeries.CustomName != "Serie Custom" || !gotSeries.Favorite || gotSeries.Cover != "http://img.invalid/mare_new.jpg" {
		t.Fatalf("series customizations lost: %+v", gotSeries)
	}
}

func TestTwoListsSameUpstreamIDProduceDistinctIDs(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	listA := createTestList(t, st, "A")
	listB := createTestList(t, st, "B")
	snap := sampleSnapshot()

	if _, err := st.ApplySnapshot(ctx, listA, snap); err != nil {
		t.Fatalf("ApplySnapshot A: %v", err)
	}
	if _, err := st.ApplySnapshot(ctx, listB, snap); err != nil {
		t.Fatalf("ApplySnapshot B: %v", err)
	}

	catsA, _ := st.Categories(ctx, CategoryFilter{ListIDs: []catalog.ListID{listA}})
	catsB, _ := st.Categories(ctx, CategoryFilter{ListIDs: []catalog.ListID{listB}})
	for i := range catsA {
		if catsA[i].ID == catsB[i].ID {
			t.Errorf("category %d collided across lists: ID=%d", i, catsA[i].ID)
		}
	}

	streamsA, _ := st.Streams(ctx, StreamFilter{ListIDs: []catalog.ListID{listA}})
	streamsB, _ := st.Streams(ctx, StreamFilter{ListIDs: []catalog.ListID{listB}})
	for i := range streamsA {
		if streamsA[i].ID == streamsB[i].ID {
			t.Errorf("stream %d collided across lists: ID=%d", i, streamsA[i].ID)
		}
	}

	seriesA, _ := st.SeriesList(ctx, SeriesFilter{ListIDs: []catalog.ListID{listA}})
	seriesB, _ := st.SeriesList(ctx, SeriesFilter{ListIDs: []catalog.ListID{listB}})
	if seriesA[0].ID == seriesB[0].ID {
		t.Errorf("series collided across lists: ID=%d", seriesA[0].ID)
	}

	eps := []catalog.SnapEpisode{{UpstreamID: "ep-1", Season: 1, Number: 1, Title: "Pilot", ContainerExt: "mp4"}}
	epA, err := st.PutSeriesEpisodes(ctx, seriesA[0].ID, eps)
	if err != nil {
		t.Fatalf("PutSeriesEpisodes A: %v", err)
	}
	epB, err := st.PutSeriesEpisodes(ctx, seriesB[0].ID, eps)
	if err != nil {
		t.Fatalf("PutSeriesEpisodes B: %v", err)
	}
	if epA[0].ID == epB[0].ID {
		t.Errorf("episode collided across lists: ID=%d", epA[0].ID)
	}
}

func TestSearchFTS5DiacriticsAndFilters(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	listA := createTestList(t, st, "A")
	listB := createTestList(t, st, "B")

	snapA := catalog.Snapshot{
		Streams: []catalog.SnapStream{
			{Kind: catalog.KindLive, UpstreamID: "1", Name: "Rai 1 HD", Logo: "rai1.png", ContainerExt: "ts"},
			{Kind: catalog.KindMovie, UpstreamID: "2", Name: "Città", Logo: "citta.jpg", ContainerExt: "mp4"},
		},
		Series: []catalog.SnapSeries{
			{UpstreamID: "3", Name: "Città Segreta", Cover: "segreta.jpg"},
		},
	}
	snapB := catalog.Snapshot{
		Streams: []catalog.SnapStream{
			{Kind: catalog.KindLive, UpstreamID: "1", Name: "Rai 2 HD", Logo: "rai2.png", ContainerExt: "ts"},
		},
	}
	if _, err := st.ApplySnapshot(ctx, listA, snapA); err != nil {
		t.Fatalf("ApplySnapshot A: %v", err)
	}
	if _, err := st.ApplySnapshot(ctx, listB, snapB); err != nil {
		t.Fatalf("ApplySnapshot B: %v", err)
	}

	// "rai" finds "Rai 1 HD" (and "Rai 2 HD").
	hits, err := st.Search(ctx, "rai", nil, nil, 10)
	if err != nil {
		t.Fatalf("Search(rai): %v", err)
	}
	foundRai1 := false
	for _, h := range hits {
		if h.Name == "Rai 1 HD" && h.Kind == catalog.KindLive {
			foundRai1 = true
		}
	}
	if !foundRai1 || len(hits) != 2 {
		t.Fatalf("Search(rai) = %+v, want Rai 1 HD and Rai 2 HD", hits)
	}

	// "citta" (without accent) finds "Città" and "Città Segreta".
	hits, err = st.Search(ctx, "citta", nil, nil, 10)
	if err != nil {
		t.Fatalf("Search(citta): %v", err)
	}
	foundCitta := false
	for _, h := range hits {
		if h.Name == "Città" && h.Kind == catalog.KindMovie {
			foundCitta = true
		}
	}
	if !foundCitta || len(hits) != 2 {
		t.Fatalf("Search(citta) = %+v, want Città and Città Segreta", hits)
	}

	// Filter by Kind.
	onlySeries, err := st.Search(ctx, "citta", []catalog.Kind{catalog.KindSeries}, nil, 10)
	if err != nil {
		t.Fatalf("Search kind=series: %v", err)
	}
	if len(onlySeries) != 1 || onlySeries[0].Kind != catalog.KindSeries || onlySeries[0].Name != "Città Segreta" || onlySeries[0].Logo != "segreta.jpg" {
		t.Fatalf("Search kind=series = %+v", onlySeries)
	}

	// Filter by ListIDs.
	onlyB, err := st.Search(ctx, "rai", nil, []catalog.ListID{listB}, 10)
	if err != nil {
		t.Fatalf("Search list=B: %v", err)
	}
	if len(onlyB) != 1 || onlyB[0].ListID != listB || onlyB[0].Name != "Rai 2 HD" {
		t.Fatalf("Search list=B = %+v", onlyB)
	}

	// Limit respected.
	limited, err := st.Search(ctx, "rai", nil, nil, 1)
	if err != nil || len(limited) != 1 {
		t.Fatalf("Search limit=1: got %+v, err=%v", limited, err)
	}

	// Special FTS5 syntax characters in query must not error.
	weird, err := st.Search(ctx, `"rai" (1) - NOT *`, nil, nil, 10)
	if err != nil {
		t.Fatalf("Search weird syntax: %v", err)
	}
	if len(weird) != 0 {
		// "not" is treated as a literal token so nothing matches, without error.
		t.Fatalf("expected 0 hits for unmatched token, got %+v", weird)
	}
	if empty, err := st.Search(ctx, "   ???   ", nil, nil, 10); err != nil || len(empty) != 0 {
		t.Fatalf("Search punctuation only: hits=%+v err=%v", empty, err)
	}

	// CustomName is indexed and returned as SearchHit.Name; hidden items are excluded.
	streamsA, _ := st.Streams(ctx, StreamFilter{ListIDs: []catalog.ListID{listA}, Kind: catalog.KindLive})
	alias := "Primo Canale"
	if err := st.PatchStream(ctx, streamsA[0].ID, Patch{CustomName: &alias}); err != nil {
		t.Fatalf("PatchStream alias: %v", err)
	}
	aliasHits, err := st.Search(ctx, "primo", nil, nil, 10)
	if err != nil || len(aliasHits) != 1 || aliasHits[0].Name != "Primo Canale" {
		t.Fatalf("Search by CustomName = %+v, err=%v", aliasHits, err)
	}
	tr := true
	if err := st.PatchStream(ctx, streamsA[0].ID, Patch{Hidden: &tr}); err != nil {
		t.Fatalf("PatchStream hide: %v", err)
	}
	if afterHide, _ := st.Search(ctx, "primo", nil, nil, 10); len(afterHide) != 0 {
		t.Fatalf("expected hidden stream excluded from Search, got %+v", afterHide)
	}
}

func TestEpisodesAndStableIDs(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	listID := createTestList(t, st, "A")
	if _, err := st.ApplySnapshot(ctx, listID, sampleSnapshot()); err != nil {
		t.Fatalf("ApplySnapshot: %v", err)
	}
	seriesList, _ := st.SeriesList(ctx, SeriesFilter{})
	seriesID := seriesList[0].ID

	if _, err := st.PutSeriesEpisodes(ctx, 999999, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("PutSeriesEpisodes missing series = %v, want ErrNotFound", err)
	}

	eps1 := []catalog.SnapEpisode{
		{UpstreamID: "e2", Season: 1, Number: 2, Title: "Ep 2", ContainerExt: "mp4", Extra: json.RawMessage(`{"id":"e2"}`)},
		{UpstreamID: "e1", Season: 1, Number: 1, Title: "Ep 1", ContainerExt: "mp4", Extra: json.RawMessage(`{"id":"e1"}`)},
	}
	stored1, err := st.PutSeriesEpisodes(ctx, seriesID, eps1)
	if err != nil {
		t.Fatalf("PutSeriesEpisodes 1: %v", err)
	}
	if len(stored1) != 2 || stored1[0].UpstreamID != "e1" || stored1[1].UpstreamID != "e2" {
		t.Fatalf("unexpected ordering: %+v", stored1)
	}
	ep1ID := stored1[0].ID

	gotEp, gotSeries, err := st.GetEpisode(ctx, ep1ID)
	if err != nil {
		t.Fatalf("GetEpisode: %v", err)
	}
	if gotEp.Title != "Ep 1" || gotSeries.ID != seriesID {
		t.Fatalf("GetEpisode = (%+v, %+v)", gotEp, gotSeries)
	}

	// Remove e1, then bring it back: must retain ep1ID.
	if _, err := st.PutSeriesEpisodes(ctx, seriesID, eps1[:1]); err != nil {
		t.Fatalf("PutSeriesEpisodes drop e1: %v", err)
	}
	if _, _, err := st.GetEpisode(ctx, ep1ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetEpisode removed = %v, want ErrNotFound", err)
	}
	stored3, err := st.PutSeriesEpisodes(ctx, seriesID, eps1)
	if err != nil {
		t.Fatalf("PutSeriesEpisodes restore e1: %v", err)
	}
	if stored3[0].ID != ep1ID {
		t.Fatalf("restored episode ID = %d, want %d", stored3[0].ID, ep1ID)
	}
}

func TestProfilesAndCredentials(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	l1 := createTestList(t, st, "A")
	l2 := createTestList(t, st, "B")

	pid, err := st.CreateProfile(ctx, catalog.Profile{
		Name:     "Salotto",
		Username: "salotto",
		Password: "correct-horse-battery",
		ListIDs:  []catalog.ListID{l2, l1, l1},
		Enabled:  true,
	})
	if err != nil {
		t.Fatalf("CreateProfile: %v", err)
	}

	profs, err := st.Profiles(ctx)
	if err != nil || len(profs) != 1 {
		t.Fatalf("Profiles: %+v, err=%v", profs, err)
	}
	if len(profs[0].ListIDs) != 2 || profs[0].ListIDs[0] != l1 || profs[0].ListIDs[1] != l2 {
		t.Fatalf("unexpected ListIDs: %+v", profs[0].ListIDs)
	}

	auth, err := st.ProfileByCredentials(ctx, "salotto", "correct-horse-battery")
	if err != nil || auth.ID != pid || len(auth.ListIDs) != 2 {
		t.Fatalf("ProfileByCredentials valid: %+v, err=%v", auth, err)
	}
	if _, err := st.ProfileByCredentials(ctx, "salotto", "wrong"); !errors.Is(err, ErrNotFound) {
		t.Errorf("wrong password = %v, want ErrNotFound", err)
	}
	if _, err := st.ProfileByCredentials(ctx, "unknown", "correct-horse-battery"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown user = %v, want ErrNotFound", err)
	}

	// Disable profile: authentication must fail.
	if err := st.UpdateProfile(ctx, catalog.Profile{
		ID:       pid,
		Name:     "Salotto",
		Username: "salotto",
		Password: "new-password",
		ListIDs:  []catalog.ListID{l1},
		Enabled:  false,
	}); err != nil {
		t.Fatalf("UpdateProfile: %v", err)
	}
	if _, err := st.ProfileByCredentials(ctx, "salotto", "new-password"); !errors.Is(err, ErrNotFound) {
		t.Errorf("disabled profile = %v, want ErrNotFound", err)
	}

	if err := st.DeleteProfile(ctx, pid); err != nil {
		t.Fatalf("DeleteProfile: %v", err)
	}
	if err := st.DeleteProfile(ctx, pid); !errors.Is(err, ErrNotFound) {
		t.Errorf("DeleteProfile twice = %v, want ErrNotFound", err)
	}
}

func TestChannelSettingsEPGAndDeleteCascade(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	listID := createTestList(t, st, "A")
	if _, err := st.ApplySnapshot(ctx, listID, sampleSnapshot()); err != nil {
		t.Fatalf("ApplySnapshot: %v", err)
	}

	epgStreams, err := st.StreamByEPGChannel(ctx, nil, "Rai1.it")
	if err != nil || len(epgStreams) != 1 {
		t.Fatalf("StreamByEPGChannel: %+v, err=%v", epgStreams, err)
	}
	streamID := epgStreams[0].ID

	// Zero value when absent.
	cs, err := st.ChannelSettings(ctx, streamID)
	if err != nil || cs != (catalog.ChannelSettings{}) {
		t.Fatalf("initial ChannelSettings = %+v, err=%v", cs, err)
	}

	delay := 4500 * time.Millisecond
	if err := st.PutChannelSettings(ctx, catalog.ChannelSettings{StreamID: streamID, Delay: &delay}); err != nil {
		t.Fatalf("PutChannelSettings: %v", err)
	}
	cs, err = st.ChannelSettings(ctx, streamID)
	if err != nil || cs.StreamID != streamID || cs.Delay == nil || *cs.Delay != delay {
		t.Fatalf("ChannelSettings after put = %+v, err=%v", cs, err)
	}

	// Clearing with Delay == nil returns to zero value.
	if err := st.PutChannelSettings(ctx, catalog.ChannelSettings{StreamID: streamID, Delay: nil}); err != nil {
		t.Fatalf("PutChannelSettings clear: %v", err)
	}
	cs, err = st.ChannelSettings(ctx, streamID)
	if err != nil || cs != (catalog.ChannelSettings{}) {
		t.Fatalf("ChannelSettings after clear = %+v, err=%v", cs, err)
	}

	if err := st.PutChannelSettings(ctx, catalog.ChannelSettings{StreamID: 999999, Delay: &delay}); !errors.Is(err, ErrNotFound) {
		t.Errorf("PutChannelSettings missing stream = %v, want ErrNotFound", err)
	}

	// Add episodes and a profile linked to listID, then verify DeleteList cascades cleanly.
	seriesList, _ := st.SeriesList(ctx, SeriesFilter{ListIDs: []catalog.ListID{listID}})
	eps, err := st.PutSeriesEpisodes(ctx, seriesList[0].ID, []catalog.SnapEpisode{
		{UpstreamID: "ep-10", Season: 1, Number: 1, Title: "Pilot", ContainerExt: "mp4"},
	})
	if err != nil || len(eps) != 1 {
		t.Fatalf("PutSeriesEpisodes: %+v, err=%v", eps, err)
	}
	if _, err := st.CreateProfile(ctx, catalog.Profile{
		Name: "Test", Username: "u1", Password: "p1", ListIDs: []catalog.ListID{listID}, Enabled: true,
	}); err != nil {
		t.Fatalf("CreateProfile: %v", err)
	}
	delay2 := 2 * time.Second
	if err := st.PutChannelSettings(ctx, catalog.ChannelSettings{StreamID: streamID, Delay: &delay2}); err != nil {
		t.Fatalf("PutChannelSettings: %v", err)
	}

	if err := st.DeleteList(ctx, listID); err != nil {
		t.Fatalf("DeleteList: %v", err)
	}
	hits, err := st.Search(ctx, "rai", nil, nil, 10)
	if err != nil || len(hits) != 0 {
		t.Fatalf("Search after DeleteList = %+v, err=%v", hits, err)
	}
	if _, _, err := st.GetEpisode(ctx, eps[0].ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetEpisode after DeleteList = %v, want ErrNotFound", err)
	}
	if csAfter, err := st.ChannelSettings(ctx, streamID); err != nil || csAfter != (catalog.ChannelSettings{}) {
		t.Errorf("ChannelSettings after DeleteList = %+v, err=%v", csAfter, err)
	}
	profs, _ := st.Profiles(ctx)
	if len(profs) != 1 || len(profs[0].ListIDs) != 0 {
		t.Errorf("Profile ListIDs after DeleteList = %+v, want empty", profs)
	}
}

func TestFiltersPaginationSortingAndValidation(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	listID := createTestList(t, st, "A")

	if _, err := st.ApplySnapshot(ctx, 999999, catalog.Snapshot{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("ApplySnapshot missing list = %v, want ErrNotFound", err)
	}
	if _, err := st.ApplySnapshot(ctx, listID, catalog.Snapshot{
		Categories: []catalog.SnapCategory{{Kind: "invalid", UpstreamID: "1", Name: "Bad"}},
	}); err == nil {
		t.Error("expected error on invalid category kind")
	}
	if _, err := st.ApplySnapshot(ctx, listID, catalog.Snapshot{
		Streams: []catalog.SnapStream{{Kind: catalog.KindSeries, UpstreamID: "1", Name: "Bad"}},
	}); err == nil {
		t.Error("expected error on series kind in streams")
	}

	snap := catalog.Snapshot{
		Categories: []catalog.SnapCategory{
			{Kind: catalog.KindLive, UpstreamID: "c1", Name: "Zeta"},
			{Kind: catalog.KindLive, UpstreamID: "c2", Name: "Alfa"},
			{Kind: catalog.KindLive, UpstreamID: "c3", Name: "Beta"},
		},
		Streams: []catalog.SnapStream{
			{Kind: catalog.KindLive, UpstreamID: "", Name: "Empty Skipped"},
			{Kind: catalog.KindLive, UpstreamID: "s1", CategoryUpstreamID: "c1", Name: "Ch 1"},
			{Kind: catalog.KindLive, UpstreamID: "s1", CategoryUpstreamID: "c1", Name: "Ch 1 Dup"},
			{Kind: catalog.KindLive, UpstreamID: "s2", CategoryUpstreamID: "c2", Name: "Ch 2"},
			{Kind: catalog.KindLive, UpstreamID: "s3", CategoryUpstreamID: "unknown", Name: "Ch 3"},
		},
		Series: []catalog.SnapSeries{
			{UpstreamID: "sr1", Name: "S1"},
			{UpstreamID: "sr2", Name: "S2"},
			{UpstreamID: "sr3", Name: "S3"},
		},
	}
	if _, err := st.ApplySnapshot(ctx, listID, snap); err != nil {
		t.Fatalf("ApplySnapshot: %v", err)
	}

	cats, err := st.Categories(ctx, CategoryFilter{Kind: catalog.KindLive})
	if err != nil || len(cats) != 3 {
		t.Fatalf("Categories: %+v, err=%v", cats, err)
	}
	if cats[0].Name != "Alfa" || cats[1].Name != "Beta" || cats[2].Name != "Zeta" {
		t.Errorf("unexpected default category order: %+v", cats)
	}
	topOrder := -10
	if err := st.PatchCategory(ctx, cats[2].ID, Patch{SortOrder: &topOrder}); err != nil {
		t.Fatalf("PatchCategory SortOrder: %v", err)
	}
	cats, _ = st.Categories(ctx, CategoryFilter{Kind: catalog.KindLive})
	if cats[0].Name != "Zeta" {
		t.Errorf("expected Zeta first after SortOrder=-10, got %+v", cats)
	}

	// Empty patch checks existence.
	if err := st.PatchCategory(ctx, cats[0].ID, Patch{}); err != nil {
		t.Errorf("empty PatchCategory existing = %v", err)
	}
	if err := st.PatchCategory(ctx, 999999, Patch{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("empty PatchCategory missing = %v, want ErrNotFound", err)
	}
	if err := st.PatchStream(ctx, 999999, Patch{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("empty PatchStream missing = %v, want ErrNotFound", err)
	}
	if err := st.PatchSeries(ctx, 999999, Patch{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("empty PatchSeries missing = %v, want ErrNotFound", err)
	}

	// Pagination and FavoritesOnly on Streams and SeriesList.
	allStreams, _ := st.Streams(ctx, StreamFilter{Kind: catalog.KindLive})
	if len(allStreams) != 3 || allStreams[0].Name != "Ch 1" || allStreams[2].CategoryID != 0 {
		t.Fatalf("unexpected streams: %+v", allStreams)
	}
	page, err := st.Streams(ctx, StreamFilter{Kind: catalog.KindLive, Limit: 1, Offset: 1})
	if err != nil || len(page) != 1 || page[0].UpstreamID != "s2" {
		t.Fatalf("Streams Limit=1 Offset=1: %+v, err=%v", page, err)
	}
	tail, err := st.Streams(ctx, StreamFilter{Kind: catalog.KindLive, Offset: 2})
	if err != nil || len(tail) != 1 || tail[0].UpstreamID != "s3" {
		t.Fatalf("Streams Offset=2: %+v, err=%v", tail, err)
	}

	tr := true
	_ = st.PatchStream(ctx, allStreams[1].ID, Patch{Favorite: &tr})
	favStreams, _ := st.Streams(ctx, StreamFilter{FavoritesOnly: true})
	if len(favStreams) != 1 || favStreams[0].ID != allStreams[1].ID {
		t.Fatalf("FavoritesOnly streams: %+v", favStreams)
	}

	seriesPage, err := st.SeriesList(ctx, SeriesFilter{Limit: 2, Offset: 1})
	if err != nil || len(seriesPage) != 2 || seriesPage[0].UpstreamID != "sr2" {
		t.Fatalf("SeriesList Limit=2 Offset=1: %+v, err=%v", seriesPage, err)
	}

	if _, err := st.Search(ctx, "ch", []catalog.Kind{"bogus"}, nil, 10); err == nil {
		t.Error("expected error on invalid Search kind")
	}
}

func TestConcurrentReadsAndWrites(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	listID := createTestList(t, st, "Concurrent")
	snap := sampleSnapshot()
	if _, err := st.ApplySnapshot(ctx, listID, snap); err != nil {
		t.Fatalf("ApplySnapshot: %v", err)
	}

	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				if worker == 0 {
					s := sampleSnapshot()
					s.Streams[0].Logo = fmt.Sprintf("logo-%d.png", i)
					if _, err := st.ApplySnapshot(ctx, listID, s); err != nil {
						t.Errorf("ApplySnapshot: %v", err)
						return
					}
				} else {
					if _, err := st.Streams(ctx, StreamFilter{}); err != nil {
						t.Errorf("Streams: %v", err)
						return
					}
					if _, err := st.Search(ctx, "rai", nil, nil, 5); err != nil {
						t.Errorf("Search: %v", err)
						return
					}
				}
			}
		}(g)
	}
	wg.Wait()
}

func buildSyntheticSnapshot(numLive, numMovies, numSeries int) catalog.Snapshot {
	const (
		liveCats   = 65
		movieCats  = 250
		seriesCats = 185
	)
	cats := make([]catalog.SnapCategory, 0, liveCats+movieCats+seriesCats)
	for i := 0; i < liveCats; i++ {
		id := strconv.Itoa(i + 1)
		cats = append(cats, catalog.SnapCategory{Kind: catalog.KindLive, UpstreamID: id, Name: "Live Cat " + id})
	}
	for i := 0; i < movieCats; i++ {
		id := strconv.Itoa(i + 1)
		cats = append(cats, catalog.SnapCategory{Kind: catalog.KindMovie, UpstreamID: id, Name: "Movie Cat " + id})
	}
	for i := 0; i < seriesCats; i++ {
		id := strconv.Itoa(i + 1)
		cats = append(cats, catalog.SnapCategory{Kind: catalog.KindSeries, UpstreamID: id, Name: "Series Cat " + id})
	}

	added := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	rawLive := json.RawMessage(`{"stream_type":"live","stream_id":1,"name":"Channel","epg_channel_id":"ch.it"}`)
	rawMovie := json.RawMessage(`{"stream_type":"movie","stream_id":1,"name":"Movie","container_extension":"mp4"}`)
	rawSeries := json.RawMessage(`{"series_id":1,"name":"Series","cover":"http://img.invalid/s.jpg"}`)

	streams := make([]catalog.SnapStream, 0, numLive+numMovies)
	for i := 0; i < numLive; i++ {
		id := strconv.Itoa(i + 1)
		catID := strconv.Itoa((i % liveCats) + 1)
		streams = append(streams, catalog.SnapStream{
			Kind:               catalog.KindLive,
			UpstreamID:         id,
			CategoryUpstreamID: catID,
			Name:               "Canale Live " + id + " HD",
			Logo:               "http://img.invalid/live/" + id + ".png",
			EPGChannelID:       "ch" + id + ".it",
			ContainerExt:       "ts",
			AddedAt:            added,
			Extra:              rawLive,
		})
	}
	for i := 0; i < numMovies; i++ {
		id := strconv.Itoa(100000 + i)
		catID := strconv.Itoa((i % movieCats) + 1)
		streams = append(streams, catalog.SnapStream{
			Kind:               catalog.KindMovie,
			UpstreamID:         id,
			CategoryUpstreamID: catID,
			Name:               "Film Titolo " + id,
			Logo:               "http://img.invalid/vod/" + id + ".jpg",
			ContainerExt:       "mp4",
			AddedAt:            added,
			Extra:              rawMovie,
		})
	}

	series := make([]catalog.SnapSeries, 0, numSeries)
	for i := 0; i < numSeries; i++ {
		id := strconv.Itoa(500000 + i)
		catID := strconv.Itoa((i % seriesCats) + 1)
		series = append(series, catalog.SnapSeries{
			UpstreamID:         id,
			CategoryUpstreamID: catID,
			Name:               "Serie Completa " + id,
			Cover:              "http://img.invalid/series/" + id + ".jpg",
			Extra:              rawSeries,
		})
	}

	return catalog.Snapshot{
		Categories: cats,
		Streams:    streams,
		Series:     series,
	}
}

func BenchmarkApplySnapshot(b *testing.B) {
	snap := buildSyntheticSnapshot(6000, 90000, 40000)
	ctx := context.Background()

	b.Run("First", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			b.StopTimer()
			st := openTestStore(b)
			listID := createTestList(b, st, "Bench")
			b.StartTimer()

			if _, err := st.ApplySnapshot(ctx, listID, snap); err != nil {
				b.Fatalf("ApplySnapshot first: %v", err)
			}
		}
	})

	b.Run("Second", func(b *testing.B) {
		st := openTestStore(b)
		listID := createTestList(b, st, "Bench")
		if _, err := st.ApplySnapshot(ctx, listID, snap); err != nil {
			b.Fatalf("setup ApplySnapshot: %v", err)
		}
		b.ResetTimer()

		for i := 0; i < b.N; i++ {
			if _, err := st.ApplySnapshot(ctx, listID, snap); err != nil {
				b.Fatalf("ApplySnapshot second: %v", err)
			}
		}
	})
}

func TestM3UListAndStreamSourceURL(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	// Zero-value Kind defaults to ListXtream.
	xtID := createTestList(t, st, "XtreamDefault")
	xt, err := st.GetList(ctx, xtID)
	if err != nil {
		t.Fatalf("GetList xtream: %v", err)
	}
	if xt.Kind != catalog.ListXtream {
		t.Fatalf("Kind = %q, want %q", xt.Kind, catalog.ListXtream)
	}

	m3uID, err := st.CreateList(ctx, catalog.List{
		Name:        "PlainM3U",
		Kind:        catalog.ListM3U,
		PlaylistURL: "http://playlist.example.invalid/fakeuser/fakepass/list.m3u8",
		MaxConns:    1,
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("CreateList M3U: %v", err)
	}

	got, err := st.GetList(ctx, m3uID)
	if err != nil {
		t.Fatalf("GetList M3U: %v", err)
	}
	if got.Kind != catalog.ListM3U || got.PlaylistURL != "http://playlist.example.invalid/fakeuser/fakepass/list.m3u8" || got.EPGURL != "" {
		t.Fatalf("unexpected M3U list: %+v", got)
	}

	if err := st.SetListEPGURL(ctx, m3uID, "http://playlist.example.invalid/guide.xml.gz"); err != nil {
		t.Fatalf("SetListEPGURL: %v", err)
	}
	if err := st.SetListEPGURL(ctx, 99999, "http://playlist.example.invalid/guide.xml"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetListEPGURL missing = %v, want ErrNotFound", err)
	}
	got, _ = st.GetList(ctx, m3uID)
	if got.EPGURL != "http://playlist.example.invalid/guide.xml.gz" {
		t.Fatalf("EPGURL = %q, want http://playlist.example.invalid/guide.xml.gz", got.EPGURL)
	}

	got.PlaylistURL = "http://playlist.example.invalid/fakeuser/fakepass/list2.m3u8"
	if err := st.UpdateList(ctx, got); err != nil {
		t.Fatalf("UpdateList M3U: %v", err)
	}
	got, _ = st.GetList(ctx, m3uID)
	if got.PlaylistURL != "http://playlist.example.invalid/fakeuser/fakepass/list2.m3u8" || got.EPGURL != "http://playlist.example.invalid/guide.xml.gz" {
		t.Fatalf("after UpdateList M3U: %+v", got)
	}

	// Stream SourceURL persistence and content_hash update detection.
	snap := catalog.Snapshot{
		Categories: []catalog.SnapCategory{{Kind: catalog.KindLive, UpstreamID: "Italia", Name: "Italia"}},
		Streams: []catalog.SnapStream{{
			Kind:               catalog.KindLive,
			UpstreamID:         "0123456789abcdef",
			CategoryUpstreamID: "Italia",
			Name:               "Canale Uno",
			ContainerExt:       "ts",
			SourceURL:          "http://cdn.example.invalid/live/ch1.ts",
		}},
	}
	st1, err := st.ApplySnapshot(ctx, m3uID, snap)
	if err != nil {
		t.Fatalf("ApplySnapshot 1: %v", err)
	}
	if st1.Added != 2 {
		t.Fatalf("stats1 = %+v, want Added=2", st1)
	}

	streams, err := st.Streams(ctx, StreamFilter{ListIDs: []catalog.ListID{m3uID}})
	if err != nil || len(streams) != 1 {
		t.Fatalf("Streams: %v (len=%d)", err, len(streams))
	}
	if streams[0].SourceURL != "http://cdn.example.invalid/live/ch1.ts" {
		t.Fatalf("SourceURL = %q, want http://cdn.example.invalid/live/ch1.ts", streams[0].SourceURL)
	}

	// Re-applying identical snapshot produces 0 updates.
	st2, err := st.ApplySnapshot(ctx, m3uID, snap)
	if err != nil {
		t.Fatalf("ApplySnapshot 2: %v", err)
	}
	if st2.Updated != 0 || st2.Added != 0 {
		t.Fatalf("stats2 = %+v, want zero changes", st2)
	}

	// Changing SourceURL triggers an update while preserving stream ID.
	snap.Streams[0].SourceURL = "HTTP://cdn.example.invalid/live/ch1.ts#alt"
	st3, err := st.ApplySnapshot(ctx, m3uID, snap)
	if err != nil {
		t.Fatalf("ApplySnapshot 3: %v", err)
	}
	if st3.Updated != 1 {
		t.Fatalf("stats3 = %+v, want Updated=1", st3)
	}
	updatedStream, err := st.GetStream(ctx, streams[0].ID)
	if err != nil {
		t.Fatalf("GetStream: %v", err)
	}
	if updatedStream.SourceURL != "HTTP://cdn.example.invalid/live/ch1.ts#alt" {
		t.Fatalf("updated SourceURL = %q", updatedStream.SourceURL)
	}
}
