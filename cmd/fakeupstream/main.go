// Command fakeupstream runs a standalone fake Xtream Codes server for manual testing.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/upstream/fake"
)

func main() {
	addr := flag.String("addr", ":9999", "HTTP listen address")
	user := flag.String("user", "demo", "Xtream username")
	pass := flag.String("pass", "demo", "Xtream password")
	maxConns := flag.Int("max-conns", 1, "maximum concurrent stream connections")
	steal := flag.Bool("steal", true, "steal oldest stream connection when max-conns is reached")
	tokenTTL := flag.Duration("token-ttl", 30*time.Second, "redirect edge token TTL")
	vodRate := flag.Int64("vod-rate", 0, "VOD throughput limit in bytes/sec (0 = unlimited)")
	xmltvLimit := flag.Int("xmltv-rate-limit", 0, "return 461 every Nth xmltv.php request (0 = never)")
	flag.Parse()

	srv := fake.New(fake.DefaultCatalog(), fake.Options{
		Username:            *user,
		Password:            *pass,
		MaxConns:            *maxConns,
		RejectNew:           !*steal,
		TokenTTL:            *tokenTTL,
		VODRate:             *vodRate,
		XMLTVRateLimitEvery: *xmltvLimit,
	})
	defer srv.Close()

	httpSrv := &http.Server{
		Addr:              *addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		fmt.Printf("fakeupstream listening on %s (user=%s max_conns=%d steal=%v)\n",
			*addr, *user, *maxConns, *steal)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Close()
		_ = httpSrv.Shutdown(shutdownCtx)
	case err := <-errCh:
		if err != nil {
			fmt.Fprintf(os.Stderr, "fakeupstream: %v\n", err)
			os.Exit(1)
		}
	}
}
