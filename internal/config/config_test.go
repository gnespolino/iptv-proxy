package config

import (
	"log/slog"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func mapGetenv(env map[string]string) func(string) string {
	return func(key string) string {
		return env[key]
	}
}

func TestLoad(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		want    Config
		wantErr bool
	}{
		{
			name: "defaults with required password",
			env: map[string]string{
				"IPTVP_ADMIN_PASSWORD": "secret",
			},
			want: Config{
				StreamAddr:       ":8095",
				AdminAddr:        "127.0.0.1:8096",
				MetricsAddr:      ":9095",
				DataDir:          "./data",
				DBPath:           filepath.Join("./data", "iptv.db"),
				VODCacheDir:      filepath.Join("./data", "vod"),
				VODCacheMaxGB:    200,
				VODCompleteAfter: 10 * time.Minute,
				VODPrefetchTTL:   72 * time.Hour,
				LiveDelay:        10 * time.Second,
				LiveBuffer:       60 * time.Second,
				LiveLinger:       15 * time.Second,
				SyncInterval:     6 * time.Hour,
				EPGInterval:      12 * time.Hour,
				AdminUser:        "admin",
				AdminPassword:    "secret",
				AdminBasicAuth:   true,
				LogFormat:        "text",
				LogLevel:         slog.LevelInfo,
			},
		},
		{
			name: "all overrides",
			env: map[string]string{
				"IPTVP_STREAM_ADDR":        "0.0.0.0:9095",
				"IPTVP_ADMIN_ADDR":         "127.0.0.1:9096",
				"IPTVP_METRICS_ADDR":       "127.0.0.1:9995",
				"IPTVP_DATA_DIR":           "/var/lib/iptvp",
				"IPTVP_DB":                 "/var/lib/iptvp/custom.db",
				"IPTVP_VOD_CACHE_DIR":      "/mnt/cache/vod",
				"IPTVP_VOD_CACHE_GB":       "500",
				"IPTVP_VOD_COMPLETE_AFTER": "15m",
				"IPTVP_VOD_PREFETCH_TTL":   "48h",
				"IPTVP_LIVE_DELAY":         "15s",
				"IPTVP_LIVE_BUFFER":        "90s",
				"IPTVP_LIVE_LINGER":        "30s",
				"IPTVP_SYNC_INTERVAL":      "3h",
				"IPTVP_EPG_INTERVAL":       "24h",
				"IPTVP_ADMIN_USER":         "operator",
				"IPTVP_ADMIN_PASSWORD":     "s3cr3t",
				"IPTVP_BOOTSTRAP_LIST_URL": "http://provider.invalid:8080/get.php?username=u1&password=p1",
				"IPTVP_BOOTSTRAP_PROFILES": "Salotto:salotto:p1,Camera:camera:p2",
				"IPTVP_LOG_FORMAT":         "JSON",
				"IPTVP_LOG_LEVEL":          "debug",
			},
			want: Config{
				StreamAddr:        "0.0.0.0:9095",
				AdminAddr:         "127.0.0.1:9096",
				MetricsAddr:       "127.0.0.1:9995",
				DataDir:           "/var/lib/iptvp",
				DBPath:            "/var/lib/iptvp/custom.db",
				VODCacheDir:       "/mnt/cache/vod",
				VODCacheMaxGB:     500,
				VODCompleteAfter:  15 * time.Minute,
				VODPrefetchTTL:    48 * time.Hour,
				LiveDelay:         15 * time.Second,
				LiveBuffer:        90 * time.Second,
				LiveLinger:        30 * time.Second,
				SyncInterval:      3 * time.Hour,
				EPGInterval:       24 * time.Hour,
				AdminUser:         "operator",
				AdminPassword:     "s3cr3t",
				AdminBasicAuth:    true,
				BootstrapListURL:  "http://provider.invalid:8080/get.php?username=u1&password=p1",
				BootstrapProfiles: "Salotto:salotto:p1,Camera:camera:p2",
				LogFormat:         "json",
				LogLevel:          slog.LevelDebug,
			},
		},
		{
			name: "derived paths follow data dir",
			env: map[string]string{
				"IPTVP_DATA_DIR":       "/srv/iptv",
				"IPTVP_ADMIN_PASSWORD": "secret",
			},
			want: Config{
				StreamAddr:       ":8095",
				AdminAddr:        "127.0.0.1:8096",
				MetricsAddr:      ":9095",
				DataDir:          "/srv/iptv",
				DBPath:           "/srv/iptv/iptv.db",
				VODCacheDir:      "/srv/iptv/vod",
				VODCacheMaxGB:    200,
				VODCompleteAfter: 10 * time.Minute,
				VODPrefetchTTL:   72 * time.Hour,
				LiveDelay:        10 * time.Second,
				LiveBuffer:       60 * time.Second,
				LiveLinger:       15 * time.Second,
				SyncInterval:     6 * time.Hour,
				EPGInterval:      12 * time.Hour,
				AdminUser:        "admin",
				AdminPassword:    "secret",
				AdminBasicAuth:   true,
				LogFormat:        "text",
				LogLevel:         slog.LevelInfo,
			},
		},
		{
			name:    "missing admin password",
			env:     map[string]string{},
			wantErr: true,
		},
		{
			name: "invalid live delay duration",
			env: map[string]string{
				"IPTVP_ADMIN_PASSWORD": "secret",
				"IPTVP_LIVE_DELAY":     "notaduration",
			},
			wantErr: true,
		},
		{
			name: "invalid sync interval duration",
			env: map[string]string{
				"IPTVP_ADMIN_PASSWORD": "secret",
				"IPTVP_SYNC_INTERVAL":  "abc",
			},
			wantErr: true,
		},
		{
			name: "live buffer equal to live delay",
			env: map[string]string{
				"IPTVP_ADMIN_PASSWORD": "secret",
				"IPTVP_LIVE_DELAY":     "30s",
				"IPTVP_LIVE_BUFFER":    "30s",
			},
			wantErr: true,
		},
		{
			name: "live buffer less than live delay",
			env: map[string]string{
				"IPTVP_ADMIN_PASSWORD": "secret",
				"IPTVP_LIVE_DELAY":     "30s",
				"IPTVP_LIVE_BUFFER":    "20s",
			},
			wantErr: true,
		},
		{
			name: "negative vod cache max gb",
			env: map[string]string{
				"IPTVP_ADMIN_PASSWORD": "secret",
				"IPTVP_VOD_CACHE_GB":   "-1",
			},
			wantErr: true,
		},
		{
			name: "invalid vod cache max gb",
			env: map[string]string{
				"IPTVP_ADMIN_PASSWORD": "secret",
				"IPTVP_VOD_CACHE_GB":   "twohundred",
			},
			wantErr: true,
		},
		{
			name: "invalid log format",
			env: map[string]string{
				"IPTVP_ADMIN_PASSWORD": "secret",
				"IPTVP_LOG_FORMAT":     "xml",
			},
			wantErr: true,
		},
		{
			name: "invalid log level",
			env: map[string]string{
				"IPTVP_ADMIN_PASSWORD": "secret",
				"IPTVP_LOG_LEVEL":      "trace",
			},
			wantErr: true,
		},
		{
			name: "invalid bootstrap list url",
			env: map[string]string{
				"IPTVP_ADMIN_PASSWORD":     "secret",
				"IPTVP_BOOTSTRAP_LIST_URL": "ftp://provider.invalid/list",
			},
			wantErr: true,
		},
		{
			name: "zero vod prefetch ttl and complete after allowed",
			env: map[string]string{
				"IPTVP_ADMIN_PASSWORD":     "secret",
				"IPTVP_VOD_COMPLETE_AFTER": "0s",
				"IPTVP_VOD_PREFETCH_TTL":   "0s",
			},
			want: Config{
				StreamAddr:       ":8095",
				AdminAddr:        "127.0.0.1:8096",
				MetricsAddr:      ":9095",
				DataDir:          "./data",
				DBPath:           filepath.Join("./data", "iptv.db"),
				VODCacheDir:      filepath.Join("./data", "vod"),
				VODCacheMaxGB:    200,
				VODCompleteAfter: 0,
				VODPrefetchTTL:   0,
				LiveDelay:        10 * time.Second,
				LiveBuffer:       60 * time.Second,
				LiveLinger:       15 * time.Second,
				SyncInterval:     6 * time.Hour,
				EPGInterval:      12 * time.Hour,
				AdminUser:        "admin",
				AdminPassword:    "secret",
				AdminBasicAuth:   true,
				LogFormat:        "text",
				LogLevel:         slog.LevelInfo,
			},
		},
		{
			name: "negative vod complete after",
			env: map[string]string{
				"IPTVP_ADMIN_PASSWORD":     "secret",
				"IPTVP_VOD_COMPLETE_AFTER": "-1m",
			},
			wantErr: true,
		},
		{
			name: "invalid vod complete after",
			env: map[string]string{
				"IPTVP_ADMIN_PASSWORD":     "secret",
				"IPTVP_VOD_COMPLETE_AFTER": "soon",
			},
			wantErr: true,
		},
		{
			name: "negative vod prefetch ttl",
			env: map[string]string{
				"IPTVP_ADMIN_PASSWORD":   "secret",
				"IPTVP_VOD_PREFETCH_TTL": "-1h",
			},
			wantErr: true,
		},
		{
			name: "invalid vod prefetch ttl",
			env: map[string]string{
				"IPTVP_ADMIN_PASSWORD":   "secret",
				"IPTVP_VOD_PREFETCH_TTL": "never",
			},
			wantErr: true,
		},
		{
			name: "invalid player url",
			env: map[string]string{
				"IPTVP_ADMIN_PASSWORD": "secret",
				"IPTVP_PLAYER_URL":     "ftp://player.invalid/watch",
			},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Load(mapGetenv(tc.env))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("Load() expected error, got nil (config: %+v)", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load() unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Load() mismatch:\n got: %+v\nwant: %+v", got, tc.want)
			}
		})
	}
}

func TestLoadPlayerURL(t *testing.T) {
	cfg, err := Load(mapGetenv(map[string]string{
		"IPTVP_ADMIN_PASSWORD": "secret",
		"IPTVP_PLAYER_URL":     "https://tv.example.invalid/watch/",
	}))
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if cfg.PlayerURL != "https://tv.example.invalid/watch" {
		t.Fatalf("PlayerURL = %q, want trimmed URL", cfg.PlayerURL)
	}

	cfg, err = Load(mapGetenv(map[string]string{
		"IPTVP_ADMIN_PASSWORD": "secret",
		"IPTVP_PLAYER_URL":     "/custom-watch",
	}))
	if err != nil {
		t.Fatalf("Load() unexpected error for relative path: %v", err)
	}
	if cfg.PlayerURL != "/custom-watch" {
		t.Fatalf("PlayerURL = %q, want /custom-watch", cfg.PlayerURL)
	}
}

func TestLoadOIDC(t *testing.T) {
	t.Run("explicit redirect and allowed users", func(t *testing.T) {
		cfg, err := Load(mapGetenv(map[string]string{
			"IPTVP_ADMIN_PASSWORD":     "secret",
			"IPTVP_OIDC_ISSUER":        "https://idp.example.invalid/realms/home/",
			"IPTVP_OIDC_CLIENT_ID":     "iptv-proxy",
			"IPTVP_OIDC_CLIENT_SECRET": "client-secret-demo",
			"IPTVP_OIDC_REDIRECT_URL":  "https://admin.example.invalid:9446/auth/callback",
			"IPTVP_OIDC_ALLOWED_USERS": "alice, bob@example.invalid , ",
		}))
		if err != nil {
			t.Fatalf("Load() unexpected error: %v", err)
		}
		if !cfg.OIDCEnabled() {
			t.Fatal("OIDCEnabled() = false, want true")
		}
		if cfg.OIDCIssuer != "https://idp.example.invalid/realms/home" {
			t.Fatalf("OIDCIssuer = %q, want trimmed URL", cfg.OIDCIssuer)
		}
		if cfg.OIDCRedirectURL != "https://admin.example.invalid:9446/auth/callback" {
			t.Fatalf("OIDCRedirectURL = %q", cfg.OIDCRedirectURL)
		}
		wantUsers := []string{"alice", "bob@example.invalid"}
		if !reflect.DeepEqual(cfg.OIDCAllowedUsers, wantUsers) {
			t.Fatalf("OIDCAllowedUsers = %v, want %v", cfg.OIDCAllowedUsers, wantUsers)
		}
		if !cfg.AdminBasicAuth {
			t.Fatal("AdminBasicAuth = false, want true by default")
		}
	})

	t.Run("derived redirect from public admin url and basic disabled", func(t *testing.T) {
		cfg, err := Load(mapGetenv(map[string]string{
			"IPTVP_ADMIN_BASIC_AUTH":   "false",
			"IPTVP_PUBLIC_ADMIN_URL":   "https://admin.example.invalid:9446/",
			"IPTVP_OIDC_ISSUER":        "https://idp.example.invalid/realms/home",
			"IPTVP_OIDC_CLIENT_ID":     "iptv-proxy",
			"IPTVP_OIDC_REQUIRED_ROLE": "iptv-admin",
		}))
		if err != nil {
			t.Fatalf("Load() unexpected error: %v", err)
		}
		if cfg.OIDCRedirectURL != "https://admin.example.invalid:9446/auth/callback" {
			t.Fatalf("OIDCRedirectURL = %q, want derived callback URL", cfg.OIDCRedirectURL)
		}
		if cfg.AdminBasicAuth {
			t.Fatal("AdminBasicAuth = true, want false")
		}
		if cfg.OIDCRequiredRole != "iptv-admin" {
			t.Fatalf("OIDCRequiredRole = %q, want iptv-admin", cfg.OIDCRequiredRole)
		}
	})

	t.Run("missing redirect and public admin url fails", func(t *testing.T) {
		_, err := Load(mapGetenv(map[string]string{
			"IPTVP_ADMIN_PASSWORD":     "secret",
			"IPTVP_OIDC_ISSUER":        "https://idp.example.invalid/realms/home",
			"IPTVP_OIDC_CLIENT_ID":     "iptv-proxy",
			"IPTVP_OIDC_ALLOWED_USERS": "alice",
		}))
		if err == nil {
			t.Fatal("expected error when redirect URL and public admin URL are both missing")
		}
	})

	t.Run("missing allowed users and required role fails", func(t *testing.T) {
		_, err := Load(mapGetenv(map[string]string{
			"IPTVP_ADMIN_PASSWORD":    "secret",
			"IPTVP_OIDC_ISSUER":       "https://idp.example.invalid/realms/home",
			"IPTVP_OIDC_CLIENT_ID":    "iptv-proxy",
			"IPTVP_OIDC_REDIRECT_URL": "https://admin.example.invalid/auth/callback",
		}))
		if err == nil {
			t.Fatal("expected error when neither allowed users nor required role is set")
		}
	})

	t.Run("basic auth false without oidc fails", func(t *testing.T) {
		_, err := Load(mapGetenv(map[string]string{
			"IPTVP_ADMIN_PASSWORD":   "secret",
			"IPTVP_ADMIN_BASIC_AUTH": "false",
		}))
		if err == nil {
			t.Fatal("expected error when disabling basic auth without OIDC")
		}
	})

	t.Run("invalid oidc issuer fails", func(t *testing.T) {
		_, err := Load(mapGetenv(map[string]string{
			"IPTVP_ADMIN_PASSWORD": "secret",
			"IPTVP_OIDC_ISSUER":    "ftp://idp.example.invalid/realms/home",
		}))
		if err == nil {
			t.Fatal("expected error for non-http OIDC issuer")
		}
	})
}
