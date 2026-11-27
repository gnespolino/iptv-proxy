package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/admin"
	"github.com/gnespolino/iptv-proxy/internal/app"
	"github.com/gnespolino/iptv-proxy/internal/config"
	"github.com/gnespolino/iptv-proxy/internal/upstream/fake"
)

func TestMetricsContainAllRequiredAfterFakeSession(t *testing.T) {
	e := newEnv(t, fake.Options{})

	// Also refresh EPG so iptvp_epg_last_success_timestamp is populated.
	if err := e.c.EPGRefresher.RefreshNow(e.ctx, 1); err != nil {
		t.Fatalf("epg refresh: %v", err)
	}

	// Play a live channel to generate session, bytes, and observer metrics.
	lives := decode[[]item](t, e.api("salotto", "s1", "get_live_streams"))
	var liveID string
	for _, s := range lives {
		if !strings.HasPrefix(s.s("name"), "----") {
			liveID = s.s("stream_id")
			break
		}
	}
	resp, b := e.readSome("/live/salotto/s1/"+liveID+".ts", 188*50, nil)
	if resp.StatusCode != http.StatusOK || len(b) < 188*50 {
		t.Fatalf("live stream: status %d, %d bytes", resp.StatusCode, len(b))
	}

	// Wait for the live session to linger-close and release the single upstream slot.
	eventually(t, 5*time.Second, func() bool { return e.fake.ActiveConns() == 0 }, "live upstream still open")

	// Play a VOD movie to exercise VOD upstream bytes metric.
	movies := decode[[]item](t, e.api("salotto", "s1", "get_vod_streams"))
	if len(movies) == 0 {
		t.Fatal("no movies in fake catalog")
	}
	m := movies[0]
	resp, _ = e.readSome(fmt.Sprintf("/movie/salotto/s1/%s.%s", m.s("stream_id"), m.s("container_extension")), 100,
		map[string]string{"Range": "bytes=0-99"})
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("movie range: status %d, want 206", resp.StatusCode)
	}

	// Scrape /metrics from MetricsHandler.
	metricsSrv := httptest.NewServer(e.c.MetricsHandler())
	defer metricsSrv.Close()

	mResp, err := http.Get(metricsSrv.URL + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	body, _ := io.ReadAll(mResp.Body)
	_ = mResp.Body.Close()
	if mResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /metrics status = %d, want 200", mResp.StatusCode)
	}

	text := string(body)
	requiredMetrics := []string{
		"iptvp_live_sessions",
		"iptvp_live_subscribers",
		"iptvp_upstream_bytes_total",
		"iptvp_live_reconnects_total",
		"iptvp_live_failovers_total",
		"iptvp_live_zero_seconds_total",
		"iptvp_slots_capacity",
		"iptvp_slots_in_use",
		"iptvp_provider_active_conns",
		"iptvp_vod_cache_bytes",
		"iptvp_vod_cache_max_bytes",
		"iptvp_vod_hits_total",
		"iptvp_vod_upstream_bytes_total",
		"iptvp_sync_last_success_timestamp",
		"iptvp_epg_last_success_timestamp",
	}
	for _, metric := range requiredMetrics {
		if !strings.Contains(text, metric) {
			t.Errorf("/metrics missing required metric %q", metric)
		}
	}
	if strings.Contains(text, "stream_id=") {
		t.Errorf("/metrics must not contain high-cardinality stream_id label")
	}
}

type syncBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestMetricsOnlyOnMetricsListener(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dir := t.TempDir()
	cfg := config.Config{
		StreamAddr:    "127.0.0.1:0",
		AdminAddr:     "127.0.0.1:0",
		MetricsAddr:   "127.0.0.1:0",
		DataDir:       dir,
		DBPath:        dir + "/iptv.db",
		VODCacheDir:   dir + "/vod",
		VODCacheMaxGB: 1,
		LiveDelay:     time.Second,
		LiveBuffer:    10 * time.Second,
		LiveLinger:    time.Second,
		SyncInterval:  time.Hour,
		EPGInterval:   time.Hour,
		AdminUser:     "admin",
		AdminPassword: "secret-test-password",
	}

	var logBuf syncBuf
	lg := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	done := make(chan error, 1)
	go func() {
		done <- app.Run(ctx, cfg, lg, func(c *app.Components) http.Handler {
			return admin.Handler(admin.Options{
				C:        c,
				User:     cfg.AdminUser,
				Password: cfg.AdminPassword,
				Version:  "test",
				Logger:   lg,
			})
		})
	}()

	var streamAddr, adminAddr, metricsAddr string
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		for _, line := range strings.Split(logBuf.String(), "\n") {
			if line == "" {
				continue
			}
			var rec map[string]any
			if json.Unmarshal([]byte(line), &rec) == nil && rec["msg"] == "servers started" {
				streamAddr, _ = rec["stream_addr"].(string)
				adminAddr, _ = rec["admin_addr"].(string)
				metricsAddr, _ = rec["metrics_addr"].(string)
			}
		}
		if streamAddr != "" && adminAddr != "" && metricsAddr != "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if streamAddr == "" || adminAddr == "" || metricsAddr == "" {
		cancel()
		t.Fatalf("listeners did not start in time; logs:\n%s", logBuf.String())
	}

	// 1. Metrics listener serves /metrics with 200 and no auth.
	resp, err := http.Get("http://" + metricsAddr + "/metrics")
	if err != nil {
		cancel()
		t.Fatalf("GET metrics listener /metrics: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "iptvp_live_sessions") {
		cancel()
		t.Fatalf("metrics listener /metrics = %d, want 200 with iptvp_live_sessions", resp.StatusCode)
	}

	// 2. Stream listener returns 404 on /metrics.
	resp, err = http.Get("http://" + streamAddr + "/metrics")
	if err != nil {
		cancel()
		t.Fatalf("GET stream listener /metrics: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		cancel()
		t.Fatalf("stream listener /metrics = %d, want 404", resp.StatusCode)
	}

	// 3. Admin listener (with valid Basic Auth) returns 404 on /metrics.
	req, _ := http.NewRequest(http.MethodGet, "http://"+adminAddr+"/metrics", nil)
	req.SetBasicAuth(cfg.AdminUser, cfg.AdminPassword)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatalf("GET admin listener /metrics: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		cancel()
		t.Fatalf("admin listener /metrics = %d, want 404", resp.StatusCode)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("app.Run returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("app.Run did not shut down within 5s")
	}
}
