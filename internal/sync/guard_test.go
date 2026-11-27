package catalogsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/store"
	"github.com/gnespolino/iptv-proxy/internal/upstream"
)

type snapUpstream struct{ snap catalog.Snapshot }

func (u *snapUpstream) AccountInfo(context.Context) (upstream.AccountInfo, error) {
	return upstream.AccountInfo{MaxConnections: 1}, nil
}
func (u *snapUpstream) Snapshot(context.Context) (catalog.Snapshot, error) { return u.snap, nil }
func (u *snapUpstream) SnapshotFromM3U(context.Context) (catalog.Snapshot, error) {
	return u.snap, nil
}
func (u *snapUpstream) SeriesInfo(context.Context, string) ([]catalog.SnapEpisode, json.RawMessage, error) {
	return nil, nil, nil
}
func (u *snapUpstream) VODInfo(context.Context, string) (json.RawMessage, error) { return nil, nil }

func streamsOf(kind catalog.Kind, n int) []catalog.SnapStream {
	out := make([]catalog.SnapStream, n)
	for i := range out {
		out[i] = catalog.SnapStream{Kind: kind, UpstreamID: fmt.Sprintf("%s-%d", kind, i), CategoryUpstreamID: "c", Name: fmt.Sprintf("%s %d", kind, i)}
	}
	return out
}

// A provider glitch that returns an empty live list must not wipe the live catalog; a real partial
// change (fewer channels) and small lists are still applied.
func TestSyncIgnoresSnapshotThatEmptiesAKind(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	listID, err := st.CreateList(ctx, catalog.List{Name: "A", BaseURL: "http://provider.invalid", Username: "u", Password: "p", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	cats := []catalog.SnapCategory{{Kind: catalog.KindLive, UpstreamID: "c", Name: "L"}, {Kind: catalog.KindMovie, UpstreamID: "c", Name: "M"}}
	up := &snapUpstream{snap: catalog.Snapshot{Categories: cats, Streams: append(streamsOf(catalog.KindLive, 20), streamsOf(catalog.KindMovie, 5)...)}}
	s := New(Options{Store: st, Factory: func(catalog.List) Upstream { return up }})
	count := func(kind catalog.Kind) int {
		got, err := st.Streams(ctx, store.StreamFilter{ListIDs: []catalog.ListID{listID}, Kind: kind})
		if err != nil {
			t.Fatal(err)
		}
		return len(got)
	}
	if err := s.SyncNow(ctx, listID); err != nil {
		t.Fatal(err)
	}

	// Empty live list: refused, catalog untouched, error recorded.
	up.snap = catalog.Snapshot{Categories: cats, Streams: streamsOf(catalog.KindMovie, 5)}
	if err := s.SyncNow(ctx, listID); !errors.Is(err, ErrSnapshotEmptied) {
		t.Fatalf("SyncNow err = %v, want ErrSnapshotEmptied", err)
	}
	if n := count(catalog.KindLive); n != 20 {
		t.Fatalf("live after emptied snapshot = %d, want 20", n)
	}

	// Real shrink (20 -> 3 live) and the 5 movies disappearing (below the guard threshold): applied.
	up.snap = catalog.Snapshot{Categories: cats, Streams: streamsOf(catalog.KindLive, 3)}
	if err := s.SyncNow(ctx, listID); err != nil {
		t.Fatalf("SyncNow shrink: %v", err)
	}
	if n, m := count(catalog.KindLive), count(catalog.KindMovie); n != 3 || m != 0 {
		t.Fatalf("after shrink live=%d movies=%d, want 3 and 0", n, m)
	}
}
