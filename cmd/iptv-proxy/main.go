// Command iptv-proxy runs the domestic Xtream Codes proxy and its admin interface.
package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"github.com/gnespolino/iptv-proxy/internal/admin"
	"github.com/gnespolino/iptv-proxy/internal/app"
	"github.com/gnespolino/iptv-proxy/internal/config"
	"github.com/gnespolino/iptv-proxy/internal/redact"
)

var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, os.Getenv, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "iptv-proxy: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, getenv func(string) string, logOut io.Writer, _ io.Writer) error {
	cfg, err := config.Load(getenv)
	if err != nil {
		return err
	}
	logger := newLogger(cfg, logOut)
	slog.SetDefault(logger)
	attrs := []any{"version", version, "data_dir", cfg.DataDir, "log_format", cfg.LogFormat, "log_level", cfg.LogLevel.String()}
	if cfg.BootstrapListURL != "" {
		attrs = append(attrs, "bootstrap_list_url", redact.URL(cfg.BootstrapListURL))
	}
	var oidcCfg *admin.OIDCConfig
	if cfg.OIDCEnabled() {
		oidcCfg = &admin.OIDCConfig{
			Issuer:       cfg.OIDCIssuer,
			ClientID:     cfg.OIDCClientID,
			ClientSecret: cfg.OIDCClientSecret,
			RedirectURL:  cfg.OIDCRedirectURL,
			AllowedUsers: cfg.OIDCAllowedUsers,
			RequiredRole: cfg.OIDCRequiredRole,
			InternalURL:  cfg.OIDCInternalURL,
		}
		attrs = append(attrs, "oidc_issuer", cfg.OIDCIssuer, "oidc_client_id", cfg.OIDCClientID, "admin_basic_auth", cfg.AdminBasicAuth)
	}
	logger.Info("starting iptv-proxy", attrs...)
	return app.Run(ctx, cfg, logger, func(c *app.Components) http.Handler {
		return admin.Handler(admin.Options{
			C:            c,
			User:         cfg.AdminUser,
			Password:     cfg.AdminPassword,
			Version:      version,
			Logger:       logger.With("component", "admin"),
			OIDC:         oidcCfg,
			DisableBasic: !cfg.AdminBasicAuth,
		})
	})
}

func newLogger(cfg config.Config, w io.Writer) *slog.Logger {
	opts := &slog.HandlerOptions{Level: cfg.LogLevel}
	if cfg.LogFormat == "json" {
		return slog.New(slog.NewJSONHandler(w, opts))
	}
	return slog.New(slog.NewTextHandler(w, opts))
}
