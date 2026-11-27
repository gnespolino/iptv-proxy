package vod_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/upstream/fake"
)

// After a short watch the download pauses; a later far seek must still be served promptly.
func TestSeekFarAfterPause(t *testing.T) {
	const size int64 = 400 << 20
	env := newTestEnv(t, envOpts{
		movies:        []fake.Movie{{ID: "901", CategoryID: "1", Name: "Big", Ext: "mp4", Size: size}},
		vodRate:       40 << 20,
		completeAfter: 10 * time.Minute,
	})
	m := movieItem(91, "901")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { env.cache.Serve(w, r, m, "Salotto") }))
	defer srv.Close()

	ctx1, cancel1 := context.WithCancel(context.Background())
	req1, _ := http.NewRequestWithContext(ctx1, http.MethodGet, srv.URL, nil)
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(resp1.Body, make([]byte, 10<<20)); err != nil {
		t.Fatal(err)
	}
	cancel1()
	_ = resp1.Body.Close()
	eventually(t, 5*time.Second, func() bool {
		e, ok := findEntry(env.cache, m.Key)
		return ok && e.State == "paused"
	}, "not paused")

	for _, off := range []int64{300 << 20, 100 << 20} {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", off, off+(1<<20)-1))
		start := time.Now()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			cancel()
			t.Fatalf("seek %d: %v", off, err)
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		cancel()
		if err != nil || resp.StatusCode != 206 || len(b) != 1<<20 {
			t.Fatalf("seek %d: status %d, %d bytes, err %v after %v", off, resp.StatusCode, len(b), err, time.Since(start))
		}
		verifyBytes(t, off, b)
		t.Logf("seek %d MiB served in %v", off>>20, time.Since(start))
	}
}

// Production sequence: read, close (pause), read again past the cached part, close, then seek far at once.
func TestSeekFarRightAfterSecondReadCloses(t *testing.T) {
	const size int64 = 400 << 20
	env := newTestEnv(t, envOpts{
		movies:        []fake.Movie{{ID: "902", CategoryID: "1", Name: "Big2", Ext: "mp4", Size: size}},
		vodRate:       40 << 20,
		completeAfter: 10 * time.Minute,
	})
	m := movieItem(92, "902")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { env.cache.Serve(w, r, m, "Salotto") }))
	defer srv.Close()
	read := func(n int) {
		ctx, cancel := context.WithCancel(context.Background())
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(resp.Body, make([]byte, n)); err != nil {
			t.Fatal(err)
		}
		cancel()
		_ = resp.Body.Close()
	}
	read(10 << 20)
	eventually(t, 5*time.Second, func() bool { e, ok := findEntry(env.cache, m.Key); return ok && e.State == "paused" }, "not paused")
	read(30 << 20) // past the cached 10 MiB: the downloader runs again
	for i, off := range []int64{300 << 20, 200 << 20, 0} {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", off, off+(1<<20)-1))
		start := time.Now()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			cancel()
			t.Fatalf("seek #%d at %d MiB: %v after %v", i, off>>20, err, time.Since(start))
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		cancel()
		if err != nil || resp.StatusCode != 206 || len(b) != 1<<20 {
			t.Fatalf("seek #%d at %d MiB: status %d, %d bytes, err %v after %v", i, off>>20, resp.StatusCode, len(b), err, time.Since(start))
		}
		t.Logf("seek #%d at %d MiB in %v", i, off>>20, time.Since(start))
	}
}
