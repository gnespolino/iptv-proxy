package epg

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/store"
	"github.com/gnespolino/iptv-proxy/internal/upstream"
	"github.com/gnespolino/iptv-proxy/internal/upstream/fake"
)

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func createTestList(t *testing.T, st *store.Store, name string) catalog.ListID {
	t.Helper()
	id, err := st.CreateList(context.Background(), catalog.List{
		Name:     name,
		BaseURL:  "http://provider.example",
		Username: "user",
		Password: "secretpassword",
		Enabled:  true,
		SyncedAt: time.Date(2026, 11, 26, 18, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("create list %s: %v", name, err)
	}
	return id
}

func romeLoc(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Europe/Rome")
	if err != nil {
		return time.FixedZone("CET", 3600)
	}
	return loc
}

func TestImportFixture(t *testing.T) {
	st := openTestStore(t)
	listID := createTestList(t, st, "A")

	fixedNow := time.Date(2026, 11, 26, 19, 15, 0, 0, time.UTC) // 20:15 +0100
	ref := New(Options{
		Store:    st,
		Location: romeLoc(t),
		Now:      func() time.Time { return fixedNow },
	})

	f, err := os.Open("testdata/sample.xml")
	if err != nil {
		t.Fatalf("open fixture: %v", err)
	}
	defer f.Close()

	channels, programmes, err := ref.Import(context.Background(), listID, f)
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if channels != 2 {
		t.Errorf("channels = %d, want 2", channels)
	}
	// 6 programmes in fixture: 4 inside [now-24h, now+7d], 2 outside (too old / too future).
	if programmes != 4 {
		t.Errorf("programmes = %d, want 4", programmes)
	}

	// Verify UTC timestamps and accented UTF-8 text in SQLite.
	var startSec, stopSec int64
	var title, subTitle, desc, lang string
	err = st.DB().QueryRow(
		`SELECT start, stop, title, sub_title, description, lang FROM epg_programme WHERE list_id = ? AND channel_id = ? ORDER BY start ASC LIMIT 1`,
		listID, "Rai1.it",
	).Scan(&startSec, &stopSec, &title, &subTitle, &desc, &lang)
	if err != nil {
		t.Fatalf("query first programme: %v", err)
	}
	wantStart := time.Date(2026, 11, 26, 19, 0, 0, 0, time.UTC).Unix() // 20:00 +0100 -> 19:00 UTC
	wantStop := time.Date(2026, 11, 26, 19, 30, 0, 0, time.UTC).Unix() // 20:30 +0100 -> 19:30 UTC
	if startSec != wantStart || stopSec != wantStop {
		t.Errorf("UTC start/stop = (%d, %d), want (%d, %d)", startSec, stopSec, wantStart, wantStop)
	}
	if title != "Tg1 Notizie" || subTitle != "Edizione della sera" || lang != "it" {
		t.Errorf("got (%q, %q, %q), want (Tg1 Notizie, Edizione della sera, it)", title, subTitle, lang)
	}
	if !strings.Contains(desc, "società e città") {
		t.Errorf("description lost accents: %q", desc)
	}

	// Verify Status() reflects the import.
	statuses := ref.Status()
	if len(statuses) != 1 {
		t.Fatalf("status len = %d, want 1", len(statuses))
	}
	if statuses[0].ListID != listID || statuses[0].Channels != 2 || statuses[0].Programmes != 4 || statuses[0].LastError != "" || !statuses[0].UpdatedAt.Equal(fixedNow) {
		t.Errorf("unexpected status: %+v", statuses[0])
	}
}

func TestImportWindowFiltering(t *testing.T) {
	st := openTestStore(t)
	listID := createTestList(t, st, "A")

	fixedNow := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	ref := New(Options{
		Store: st,
		Now:   func() time.Time { return fixedNow },
	})

	fmtTime := func(tm time.Time) string {
		return tm.UTC().Format("20060102150405 +0000")
	}

	// Build XMLTV with boundary cases:
	// 1. Ends 1s before now-24h -> excluded
	// 2. Starts before now-24h, ends after now-24h -> included (overlaps window)
	// 3. Starts at now+7d exactly -> included
	// 4. Starts 1s after now+7d -> excluded
	xmlDoc := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<tv>
  <channel id="ch1"><display-name>Ch 1</display-name></channel>
  <programme start="%s" stop="%s" channel="ch1"><title>TooOld</title></programme>
  <programme start="%s" stop="%s" channel="ch1"><title>OverlapPast</title></programme>
  <programme start="%s" stop="%s" channel="ch1"><title>EdgeFuture</title></programme>
  <programme start="%s" stop="%s" channel="ch1"><title>TooFuture</title></programme>
</tv>`,
		fmtTime(fixedNow.Add(-25*time.Hour)), fmtTime(fixedNow.Add(-24*time.Hour-time.Second)),
		fmtTime(fixedNow.Add(-24*time.Hour-30*time.Minute)), fmtTime(fixedNow.Add(-24*time.Hour+30*time.Minute)),
		fmtTime(fixedNow.Add(7*24*time.Hour)), fmtTime(fixedNow.Add(7*24*time.Hour+time.Hour)),
		fmtTime(fixedNow.Add(7*24*time.Hour+time.Second)), fmtTime(fixedNow.Add(7*24*time.Hour+time.Hour)),
	)

	_, programmes, err := ref.Import(context.Background(), listID, strings.NewReader(xmlDoc))
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if programmes != 2 {
		t.Fatalf("programmes = %d, want 2", programmes)
	}

	rows, err := st.DB().Query(`SELECT title FROM epg_programme WHERE list_id = ? ORDER BY start`, listID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var titles []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		titles = append(titles, s)
	}
	if got := strings.Join(titles, ","); got != "OverlapPast,EdgeFuture" {
		t.Errorf("kept titles = %q, want OverlapPast,EdgeFuture", got)
	}
}

func TestImportRollbackOnInvalidXML(t *testing.T) {
	st := openTestStore(t)
	listID := createTestList(t, st, "A")

	fixedNow := time.Date(2026, 11, 26, 19, 15, 0, 0, time.UTC)
	ref := New(Options{
		Store: st,
		Now:   func() time.Time { return fixedNow },
	})

	f, err := os.Open("testdata/sample.xml")
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = ref.Import(context.Background(), listID, f)
	f.Close()
	if err != nil {
		t.Fatalf("initial import: %v", err)
	}

	// Broken XML must fail and roll back, leaving previous data intact.
	_, _, err = ref.Import(context.Background(), listID, strings.NewReader(`<tv><channel id="X"><display-name>Broken`))
	if err == nil {
		t.Fatal("expected error for truncated XML")
	}

	var count int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM epg_programme WHERE list_id = ?`, listID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 4 {
		t.Errorf("programmes after failed import = %d, want 4 (rolled back)", count)
	}
}

func TestImportStreaming200MB(t *testing.T) {
	st := openTestStore(t)
	listID := createTestList(t, st, "Big")

	fixedNow := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	ref := New(Options{
		Store: st,
		Now:   func() time.Time { return fixedNow },
	})

	const targetBytes = 200 << 20 // 200 MB
	pr, pw := io.Pipe()

	var written int64
	go func() {
		bw := bufio.NewWriterSize(pw, 64<<10)
		write := func(s string) bool {
			n, err := bw.WriteString(s)
			written += int64(n)
			if err != nil {
				_ = pw.CloseWithError(err)
				return false
			}
			return true
		}

		if !write(`<?xml version="1.0" encoding="UTF-8"?><tv>`) {
			return
		}
		for i := range 20 {
			if !write(fmt.Sprintf(`<channel id="ch%d"><display-name>Channel %d</display-name></channel>`, i, i)) {
				return
			}
		}

		// ~4 KB description per programme -> ~50k programmes = 200 MB.
		padding := strings.Repeat("Descrizione programma di esempio con testo lungo. ", 80)
		inStart := fixedNow.Format("20060102150405 +0000")
		inStop := fixedNow.Add(time.Hour).Format("20060102150405 +0000")
		oldStart := fixedNow.Add(-48 * time.Hour).Format("20060102150405 +0000")
		oldStop := fixedNow.Add(-47 * time.Hour).Format("20060102150405 +0000")

		for i := 0; written < targetBytes; i++ {
			stStr, spStr := oldStart, oldStop
			if i%5 == 0 { // 20% inside window -> ~10k SQLite inserts
				stStr, spStr = inStart, inStop
			}
			entry := fmt.Sprintf(
				`<programme start="%s" stop="%s" channel="ch%d"><title lang="it">Show %d</title><desc lang="it">%s</desc></programme>`,
				stStr, spStr, i%20, i, padding,
			)
			if !write(entry) {
				return
			}
		}
		if !write(`</tv>`) {
			return
		}
		if err := bw.Flush(); err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		_ = pw.Close()
	}()

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	channels, programmes, err := ref.Import(context.Background(), listID, pr)
	if err != nil {
		t.Fatalf("Import 200MB: %v", err)
	}

	runtime.ReadMemStats(&after)

	if written < targetBytes {
		t.Fatalf("streamed only %d bytes, want >= %d", written, targetBytes)
	}
	if channels != 20 {
		t.Errorf("channels = %d, want 20", channels)
	}
	if programmes == 0 {
		t.Error("expected non-zero imported programmes")
	}

	const maxHeap = 100 << 20 // 100 MB
	t.Logf("streamed %d MB, channels=%d, programmes=%d, HeapAlloc before=%d MB after=%d MB, HeapInuse=%d MB",
		written>>20, channels, programmes, before.HeapAlloc>>20, after.HeapAlloc>>20, after.HeapInuse>>20)
	if after.HeapAlloc > maxHeap || after.HeapInuse > maxHeap {
		t.Errorf("heap exceeded 100 MB threshold: HeapAlloc=%d MB, HeapInuse=%d MB",
			after.HeapAlloc>>20, after.HeapInuse>>20)
	}
}

func TestWriteXMLTVFilteringAndConflictResolution(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	list1 := createTestList(t, st, "A")
	list2 := createTestList(t, st, "B")
	list3 := createTestList(t, st, "C")

	// Populate streams in store:
	// list1: Rai1.it (visible), Hidden.it (hidden)
	// list2: Rai1.it (visible, conflicts with list1), Canale5.it (visible)
	// list3: La7.it (visible, not requested in WriteXMLTV)
	if _, err := st.ApplySnapshot(ctx, list1, catalog.Snapshot{
		Streams: []catalog.SnapStream{
			{Kind: catalog.KindLive, UpstreamID: "1", Name: "Rai 1", EPGChannelID: "Rai1.it"},
			{Kind: catalog.KindLive, UpstreamID: "2", Name: "Hidden Ch", EPGChannelID: "Hidden.it"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	hiddenStreams, err := st.StreamByEPGChannel(ctx, []catalog.ListID{list1}, "Hidden.it")
	if err != nil || len(hiddenStreams) != 1 {
		t.Fatalf("find hidden stream: %v, len=%d", err, len(hiddenStreams))
	}
	hide := true
	if err := st.PatchStream(ctx, hiddenStreams[0].ID, store.Patch{Hidden: &hide}); err != nil {
		t.Fatal(err)
	}

	if _, err := st.ApplySnapshot(ctx, list2, catalog.Snapshot{
		Streams: []catalog.SnapStream{
			{Kind: catalog.KindLive, UpstreamID: "10", Name: "Rai 1 B", EPGChannelID: "Rai1.it"},
			{Kind: catalog.KindLive, UpstreamID: "11", Name: "Canale 5", EPGChannelID: "Canale5.it"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApplySnapshot(ctx, list3, catalog.Snapshot{
		Streams: []catalog.SnapStream{
			{Kind: catalog.KindLive, UpstreamID: "20", Name: "La7", EPGChannelID: "La7.it"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	fixedNow := time.Date(2026, 11, 26, 19, 0, 0, 0, time.UTC)
	ref := New(Options{
		Store: st,
		Now:   func() time.Time { return fixedNow },
	})

	xml1 := `<?xml version="1.0" encoding="UTF-8"?><tv>
		<channel id="Rai1.it"><display-name>Rai 1 List1</display-name><icon src="http://l1/rai1.png"/></channel>
		<channel id="Hidden.it"><display-name>Hidden</display-name></channel>
		<channel id="Unused.it"><display-name>Unused</display-name></channel>
		<programme start="20261126200000 +0100" stop="20261126210000 +0100" channel="Rai1.it"><title lang="it">From List 1</title></programme>
		<programme start="20261126200000 +0100" stop="20261126210000 +0100" channel="Hidden.it"><title>Hidden Show</title></programme>
		<programme start="20261126200000 +0100" stop="20261126210000 +0100" channel="Unused.it"><title>Unused Show</title></programme>
	</tv>`
	xml2 := `<?xml version="1.0" encoding="UTF-8"?><tv>
		<channel id="Rai1.it"><display-name>Rai 1 List2</display-name></channel>
		<channel id="Canale5.it"><display-name>Canale 5 List2</display-name></channel>
		<programme start="20261126200000 +0100" stop="20261126210000 +0100" channel="Rai1.it"><title lang="it">From List 2</title></programme>
		<programme start="20261126200000 +0100" stop="20261126210000 +0100" channel="Canale5.it"><title lang="it">Canale 5 Show</title></programme>
	</tv>`
	xml3 := `<?xml version="1.0" encoding="UTF-8"?><tv>
		<channel id="La7.it"><display-name>La7 List3</display-name></channel>
		<programme start="20261126200000 +0100" stop="20261126210000 +0100" channel="La7.it"><title>La7 Show</title></programme>
	</tv>`

	if _, _, err := ref.Import(ctx, list1, strings.NewReader(xml1)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ref.Import(ctx, list2, strings.NewReader(xml2)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ref.Import(ctx, list3, strings.NewReader(xml3)); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if err := ref.WriteXMLTV(ctx, &buf, []catalog.ListID{list2, list1}); err != nil {
		t.Fatalf("WriteXMLTV: %v", err)
	}

	var parsed struct {
		XMLName    xml.Name       `xml:"tv"`
		Channels   []xmlChannel   `xml:"channel"`
		Programmes []xmlProgramme `xml:"programme"`
	}
	if err := xml.Unmarshal(buf.Bytes(), &parsed); err != nil {
		t.Fatalf("re-parse WriteXMLTV output: %v\n%s", err, buf.String())
	}

	if len(parsed.Channels) != 2 {
		t.Fatalf("channels = %d, want 2 (Canale5.it, Rai1.it); got %+v", len(parsed.Channels), parsed.Channels)
	}
	chByID := map[string]xmlChannel{}
	for _, c := range parsed.Channels {
		chByID[c.ID] = c
	}
	if c, ok := chByID["Rai1.it"]; !ok || len(c.DisplayNames) == 0 || c.DisplayNames[0].Value != "Rai 1 List1" {
		t.Errorf("Rai1.it conflict not resolved to lower ListID: %+v", c)
	}
	if _, ok := chByID["Canale5.it"]; !ok {
		t.Errorf("missing Canale5.it")
	}

	if len(parsed.Programmes) != 2 {
		t.Fatalf("programmes = %d, want 2; got %+v", len(parsed.Programmes), parsed.Programmes)
	}
	for _, p := range parsed.Programmes {
		if p.Channel == "Rai1.it" && p.Titles[0].Value != "From List 1" {
			t.Errorf("Rai1.it programme = %q, want From List 1", p.Titles[0].Value)
		}
		if p.Channel == "Hidden.it" || p.Channel == "Unused.it" || p.Channel == "La7.it" {
			t.Errorf("unexpected channel in output: %q", p.Channel)
		}
	}

	// Empty listIDs -> valid empty <tv>.
	var emptyBuf bytes.Buffer
	if err := ref.WriteXMLTV(ctx, &emptyBuf, nil); err != nil {
		t.Fatalf("WriteXMLTV empty: %v", err)
	}
	if err := xml.Unmarshal(emptyBuf.Bytes(), new(struct{ XMLName xml.Name })); err != nil {
		t.Fatalf("empty XMLTV invalid: %v", err)
	}
}

func TestShortEPGAndSimpleDataTable(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	listID := createTestList(t, st, "A")

	loc := romeLoc(t)
	fixedNow := time.Date(2026, 11, 26, 19, 15, 0, 0, time.UTC) // 20:15 Europe/Rome
	ref := New(Options{
		Store:    st,
		Location: loc,
		Now:      func() time.Time { return fixedNow },
	})

	f, err := os.Open("testdata/sample.xml")
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = ref.Import(ctx, listID, f)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}

	// ShortEPG with limit=2 on Rai1.it (3 programmes upcoming/current in fixture).
	stream := catalog.Stream{ID: 42, ListID: listID, Kind: catalog.KindLive, EPGChannelID: "Rai1.it"}
	raw, err := ref.ShortEPG(ctx, stream, 2)
	if err != nil {
		t.Fatalf("ShortEPG: %v", err)
	}
	var resp epgResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("unmarshal ShortEPG: %v\n%s", err, raw)
	}
	if len(resp.EPGListings) != 2 {
		t.Fatalf("listings = %d, want 2", len(resp.EPGListings))
	}

	first := resp.EPGListings[0]
	titleBytes, err := base64.StdEncoding.DecodeString(first.Title)
	if err != nil {
		t.Fatalf("decode title base64: %v", err)
	}
	if string(titleBytes) != "Tg1 Notizie" {
		t.Errorf("decoded title = %q, want Tg1 Notizie", string(titleBytes))
	}
	descBytes, err := base64.StdEncoding.DecodeString(first.Description)
	if err != nil {
		t.Fatalf("decode desc base64: %v", err)
	}
	if !strings.Contains(string(descBytes), "società e città") {
		t.Errorf("decoded desc = %q", string(descBytes))
	}
	if first.Start != "2026-11-26 20:00:00" || first.End != "2026-11-26 20:30:00" {
		t.Errorf("start/end in Europe/Rome = (%q, %q), want (2026-11-26 20:00:00, 2026-11-26 20:30:00)", first.Start, first.End)
	}
	wantStartTS := fmt.Sprintf("%d", time.Date(2026, 11, 26, 19, 0, 0, 0, time.UTC).Unix())
	wantStopTS := fmt.Sprintf("%d", time.Date(2026, 11, 26, 19, 30, 0, 0, time.UTC).Unix())
	if first.StartTimestamp != wantStartTS || first.StopTimestamp != wantStopTS {
		t.Errorf("timestamps = (%s, %s), want (%s, %s)", first.StartTimestamp, first.StopTimestamp, wantStartTS, wantStopTS)
	}
	if first.NowPlaying != 1 {
		t.Errorf("first.NowPlaying = %d, want 1", first.NowPlaying)
	}
	if first.ChannelID != "Rai1.it" || first.Lang != "it" {
		t.Errorf("channel/lang = (%q, %q)", first.ChannelID, first.Lang)
	}

	second := resp.EPGListings[1]
	title2, _ := base64.StdEncoding.DecodeString(second.Title)
	if string(title2) != "L'eredità" {
		t.Errorf("second decoded title = %q, want L'eredità", string(title2))
	}
	if second.NowPlaying != 0 {
		t.Errorf("second.NowPlaying = %d, want 0", second.NowPlaying)
	}

	// SimpleDataTable returns all 3 Rai1.it programmes (and Canale5.it returns its past programme).
	rawTable, err := ref.SimpleDataTable(ctx, stream)
	if err != nil {
		t.Fatalf("SimpleDataTable: %v", err)
	}
	var tableResp epgResponse
	if err := json.Unmarshal(rawTable, &tableResp); err != nil {
		t.Fatalf("unmarshal SimpleDataTable: %v", err)
	}
	if len(tableResp.EPGListings) != 3 {
		t.Errorf("SimpleDataTable listings = %d, want 3", len(tableResp.EPGListings))
	}

	// Stream without EPGChannelID -> {"epg_listings":[]}
	rawEmpty, err := ref.ShortEPG(ctx, catalog.Stream{ID: 99, ListID: listID}, 4)
	if err != nil {
		t.Fatalf("ShortEPG empty: %v", err)
	}
	if string(rawEmpty) != `{"epg_listings":[]}` {
		t.Errorf("empty EPGChannelID = %s, want {\"epg_listings\":[]}", rawEmpty)
	}

	// Stream with unknown EPGChannelID -> {"epg_listings":[]}
	rawUnknown, err := ref.ShortEPG(ctx, catalog.Stream{ID: 100, ListID: listID, EPGChannelID: "Unknown.it"}, 4)
	if err != nil {
		t.Fatalf("ShortEPG unknown: %v", err)
	}
	if string(rawUnknown) != `{"epg_listings":[]}` {
		t.Errorf("unknown EPGChannelID = %s, want {\"epg_listings\":[]}", rawUnknown)
	}
}

func TestRateLimitBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st := openTestStore(t)

	// Fake upstream that returns 461 on every xmltv.php request.
	srv := fake.New(fake.DefaultCatalog(), fake.Options{
		Username:            "epguser",
		Password:            "epgsupersecret",
		XMLTVRateLimitEvery: 1,
	})
	base := srv.Start()
	t.Cleanup(srv.Close)

	listID, err := st.CreateList(ctx, catalog.List{
		Name:     "A",
		BaseURL:  base,
		Username: "epguser",
		Password: "epgsupersecret",
		Enabled:  true,
		SyncedAt: time.Date(2026, 11, 26, 18, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	curTime := time.Date(2026, 11, 26, 19, 0, 0, 0, time.UTC)
	var recordedWaits []time.Duration

	ref := New(Options{
		Store:    st,
		Sources:  func(l catalog.List) Source { return upstream.New(l, upstream.Options{}) },
		Interval: 12 * time.Hour,
		Now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return curTime
		},
	})
	// Disable poll clamping so waitFn observes exact backoff durations.
	ref.pollInterval = 24 * time.Hour
	ref.waitFn = func(ctx context.Context, d time.Duration) error {
		mu.Lock()
		recordedWaits = append(recordedWaits, d)
		curTime = curTime.Add(d)
		n := len(recordedWaits)
		mu.Unlock()
		if n >= 5 {
			cancel()
			return context.Canceled
		}
		return nil
	}

	err = ref.Run(ctx)
	if err != context.Canceled {
		t.Fatalf("Run err = %v, want context.Canceled", err)
	}

	wantWaits := []time.Duration{
		1 * time.Minute,
		5 * time.Minute,
		15 * time.Minute,
		1 * time.Hour,
		1 * time.Hour, // stays at 1h
	}
	if len(recordedWaits) != len(wantWaits) {
		t.Fatalf("waits = %v, want %v", recordedWaits, wantWaits)
	}
	for i := range wantWaits {
		if recordedWaits[i] != wantWaits[i] {
			t.Errorf("wait[%d] = %s, want %s", i, recordedWaits[i], wantWaits[i])
		}
	}

	statuses := ref.Status()
	if len(statuses) != 1 || statuses[0].ListID != listID {
		t.Fatalf("unexpected statuses: %+v", statuses)
	}
	if statuses[0].LastError == "" {
		t.Error("expected non-empty LastError after 461 rate limits")
	}
	if strings.Contains(statuses[0].LastError, "epgsupersecret") {
		t.Errorf("LastError leaked password: %q", statuses[0].LastError)
	}
}

func TestStartupWaitsForFirstSyncOrMaxDelay(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st := openTestStore(t)
	srv := fake.New(fake.DefaultCatalog(), fake.Options{
		Username: "u",
		Password: "p",
	})
	base := srv.Start()
	t.Cleanup(srv.Close)

	// List has NOT been synced yet (SyncedAt is zero).
	if _, err := st.CreateList(ctx, catalog.List{
		Name:     "A",
		BaseURL:  base,
		Username: "u",
		Password: "p",
		Enabled:  true,
	}); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	curTime := time.Date(2026, 11, 26, 19, 0, 0, 0, time.UTC)
	var totalWaited time.Duration

	ref := New(Options{
		Store:    st,
		Sources:  func(l catalog.List) Source { return upstream.New(l, upstream.Options{}) },
		Interval: 12 * time.Hour,
		Now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return curTime
		},
	})
	ref.pollInterval = 30 * time.Second
	ref.waitFn = func(ctx context.Context, d time.Duration) error {
		mu.Lock()
		if srv.Requests("/xmltv.php") > 0 {
			mu.Unlock()
			cancel()
			return context.Canceled
		}
		totalWaited += d
		curTime = curTime.Add(d)
		mu.Unlock()
		return nil
	}

	if err := ref.Run(ctx); err != context.Canceled {
		t.Fatalf("Run err = %v, want context.Canceled", err)
	}
	if totalWaited != 2*time.Minute {
		t.Errorf("waited %s before initial EPG fetch, want 2m", totalWaited)
	}
	if srv.Requests("/xmltv.php") != 1 {
		t.Errorf("xmltv requests = %d, want 1", srv.Requests("/xmltv.php"))
	}
}
