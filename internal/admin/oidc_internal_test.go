package admin

import "testing"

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
