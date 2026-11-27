package admin

import (
	"net/http"
	"testing"
)

func TestSanitizeReturnToRejectsOffSiteTargets(t *testing.T) {
	for _, raw := range []string{"", "x", "//evil.example", "/\\evil.example", "/\t/evil.example", "/\n/evil.example", "/\r//evil.example", "https://evil.example"} {
		if got := sanitizeReturnTo(raw); got != "/" {
			t.Errorf("sanitizeReturnTo(%q) = %q, want /", raw, got)
		}
	}
	if got := sanitizeReturnTo("/ui/lists?x=1"); got != "/ui/lists?x=1" {
		t.Errorf("local path rewritten: %q", got)
	}
}

func TestOIDCEmailAllowlistNeedsVerifiedEmail(t *testing.T) {
	o := &oidcAuth{cfg: OIDCConfig{ClientID: "c", AllowedUsers: []string{"boss@example.invalid"}}}
	if o.isAuthorized(idTokenClaims{PreferredUsername: "mallory", Email: "boss@example.invalid"}) {
		t.Fatal("unverified email matched the allowlist")
	}
	if !o.isAuthorized(idTokenClaims{PreferredUsername: "boss", Email: "boss@example.invalid", EmailVerified: true}) {
		t.Fatal("verified email did not match the allowlist")
	}
}

func TestInternalRewriteSendsIssuerCallsToInternalOrigin(t *testing.T) {
	var got *http.Request
	rt, err := newInternalRewrite("https://public.example.invalid:9444/realms/home", "http://kc:8080",
		roundTripFunc(func(r *http.Request) (*http.Response, error) {
			got = r
			return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodGet, "https://public.example.invalid:9444/realms/home/.well-known/openid-configuration", nil)
	if _, err := rt.RoundTrip(req); err != nil {
		t.Fatal(err)
	}
	if got.URL.String() != "http://kc:8080/realms/home/.well-known/openid-configuration" ||
		got.Header.Get("X-Forwarded-Host") != "public.example.invalid:9444" ||
		got.Header.Get("X-Forwarded-Proto") != "https" || got.Header.Get("X-Forwarded-Port") != "9444" {
		t.Fatalf("rewritten request = %s %v", got.URL, got.Header)
	}
	other, _ := http.NewRequest(http.MethodGet, "https://elsewhere.example.invalid/x", nil)
	if _, err := rt.RoundTrip(other); err != nil {
		t.Fatal(err)
	}
	if got.URL.Host != "elsewhere.example.invalid" || got.Header.Get("X-Forwarded-Host") != "" {
		t.Fatalf("foreign request rewritten: %s", got.URL)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
