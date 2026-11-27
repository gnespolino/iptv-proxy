package redact

import (
	"strings"
	"testing"
)

func TestURL(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "query username and password",
			raw:  "http://h:80/player_api.php?username=u1&password=p1&action=get_live_streams",
			want: "http://h:80/player_api.php?username=***&password=***&action=get_live_streams",
		},
		{
			name: "get.php query credentials",
			raw:  "https://provider.invalid/get.php?username=alice&password=s3cr3t&type=m3u_plus&output=ts",
			want: "https://provider.invalid/get.php?username=***&password=***&type=m3u_plus&output=ts",
		},
		{
			name: "short xtream path /u/p/id",
			raw:  "http://h:80/u/p/id",
			want: "http://h:80/***/***/id",
		},
		{
			name: "relative xtream path /u/p/id",
			raw:  "/u/p/id",
			want: "/***/***/id",
		},
		{
			name: "live path /live/u/p/id.ts",
			raw:  "http://h:80/live/u1/p1/289.ts",
			want: "http://h:80/live/***/***/289.ts",
		},
		{
			name: "movie path /movie/u/p/id.mkv",
			raw:  "http://h:80/movie/u1/p1/42.mkv",
			want: "http://h:80/movie/***/***/42.mkv",
		},
		{
			name: "series path /series/u/p/id.mp4",
			raw:  "http://h:80/series/u1/p1/99.mp4",
			want: "http://h:80/series/***/***/99.mp4",
		},
		{
			name: "userinfo user and password",
			raw:  "http://u:p@h/",
			want: "http://***:***@h/",
		},
		{
			name: "userinfo user only",
			raw:  "http://u@h/path",
			want: "http://***@h/path",
		},
		{
			name: "combined userinfo query and path",
			raw:  "http://u0:p0@h:8080/live/u1/p1/100.ts?username=u2&password=p2",
			want: "http://***:***@h:8080/live/***/***/100.ts?username=***&password=***",
		},
		{
			name: "url without credentials root unchanged",
			raw:  "http://example.com/",
			want: "http://example.com/",
		},
		{
			name: "url without credentials healthz unchanged",
			raw:  "http://localhost:8095/healthz",
			want: "http://localhost:8095/healthz",
		},
		{
			name: "url without credentials non-xtream query unchanged",
			raw:  "http://example.com/api/lists?page=2&sort=name",
			want: "http://example.com/api/lists?page=2&sort=name",
		},
		{
			name: "url without credentials four segments non-stream unchanged",
			raw:  "http://example.com/api/v1/lists/active",
			want: "http://example.com/api/v1/lists/active",
		},
		{
			name: "empty string unchanged",
			raw:  "",
			want: "",
		},
		{
			name: "invalid url returned unchanged",
			raw:  "://not-a-url",
			want: "://not-a-url",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := URL(tc.raw)
			if got != tc.want {
				t.Fatalf("URL(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestString(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "go http client error with quoted url",
			in:   `Get "http://u1:p1@h:80/live/u1/p1/289.ts": dial tcp 127.0.0.1:80: connection refused`,
			want: `Get "http://***:***@h:80/live/***/***/289.ts": dial tcp 127.0.0.1:80: connection refused`,
		},
		{
			name: "multiple urls with punctuation",
			in:   "fetch failed (https://h/get.php?username=u1&password=p1), fallback http://h/u2/p2/10.",
			want: "fetch failed (https://h/get.php?username=***&password=***), fallback http://h/***/***/10.",
		},
		{
			name: "no urls unchanged",
			in:   "plain log message without urls",
			want: "plain log message without urls",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := String(tc.in)
			if got != tc.want {
				t.Fatalf("String(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestURLUnparsableNeverLeaksCredentials(t *testing.T) {
	cases := []string{
		"http://h:80/live/secretuser/secretpass/1%zz.ts",
		"http://secretuser:secretpass@h/%zz",
		"http://h/get.php?username=secretuser&password=secretpass&x=%zz#%zz",
	}
	for _, in := range cases {
		got := URL(in)
		if strings.Contains(got, "secretuser") || strings.Contains(got, "secretpass") {
			t.Errorf("URL(%q) = %q, leaks credentials", in, got)
		}
		if !strings.HasPrefix(got, "http://") {
			t.Errorf("URL(%q) = %q, lost the scheme", in, got)
		}
	}
}
