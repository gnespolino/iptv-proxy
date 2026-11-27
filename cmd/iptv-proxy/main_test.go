package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestRunRequiresAdminPassword(t *testing.T) {
	var out bytes.Buffer
	err := run(context.Background(), func(string) string { return "" }, &out, &out)
	if err == nil {
		t.Fatal("expected error when IPTVP_ADMIN_PASSWORD is missing, got nil")
	}
	if !strings.Contains(err.Error(), "IPTVP_ADMIN_PASSWORD") {
		t.Fatalf("expected error mentioning IPTVP_ADMIN_PASSWORD, got: %v", err)
	}
}

func TestRunHealthzAndGracefulShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var logBuf syncBuffer
	env := map[string]string{
		"IPTVP_ADMIN_PASSWORD":     "test-password",
		"IPTVP_STREAM_ADDR":        "127.0.0.1:0",
		"IPTVP_ADMIN_ADDR":         "127.0.0.1:0",
		"IPTVP_METRICS_ADDR":       "127.0.0.1:0",
		"IPTVP_LOG_FORMAT":         "json",
		"IPTVP_BOOTSTRAP_LIST_URL": "http://provider.invalid:80/get.php?username=u1&password=p1",
		"IPTVP_DATA_DIR":           t.TempDir(),
	}

	done := make(chan error, 1)
	go func() {
		done <- run(ctx, func(k string) string { return env[k] }, &logBuf, io.Discard)
	}()

	var streamAddr, adminAddr string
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
			}
		}
		if streamAddr != "" && adminAddr != "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if streamAddr == "" || adminAddr == "" {
		cancel()
		t.Fatalf("servers did not start in time; logs:\n%s", logBuf.String())
	}

	for _, addr := range []string{streamAddr, adminAddr} {
		resp, err := http.Get("http://" + addr + "/healthz")
		if err != nil {
			cancel()
			t.Fatalf("GET /healthz on %s failed: %v", addr, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			cancel()
			t.Fatalf("GET /healthz on %s status = %d, want 200", addr, resp.StatusCode)
		}
		if strings.TrimSpace(string(body)) != "ok" {
			cancel()
			t.Fatalf("GET /healthz on %s body = %q, want ok", addr, string(body))
		}
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run() returned error on shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run() did not exit within 5s after context cancellation")
	}

	logs := logBuf.String()
	if !strings.Contains(logs, "shutdown complete") {
		t.Fatalf("expected shutdown log, got:\n%s", logs)
	}
	if strings.Contains(logs, "u1") || strings.Contains(logs, "p1") {
		t.Fatalf("credentials leaked in logs:\n%s", logs)
	}
}
