package admin_test

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/admin"
	"github.com/gnespolino/iptv-proxy/internal/app"
	"github.com/gnespolino/iptv-proxy/internal/config"
	"github.com/gnespolino/iptv-proxy/internal/upstream/fake"
)

type fakeOIDCProvider struct {
	t      *testing.T
	srv    *httptest.Server
	issuer string

	mu            sync.Mutex
	key           *rsa.PrivateKey
	kid           string
	signingKey    *rsa.PrivateKey // defaults to key; can be overridden to test bad signature
	signingKid    string          // defaults to kid
	down          atomic.Bool
	expectedSec   string
	nextClaimsMod func(map[string]any)
	authCodes     map[string]fakeAuthCode
}

type fakeAuthCode struct {
	nonce         string
	codeChallenge string
	redirectURI   string
	clientID      string
}

func newFakeOIDCProvider(t *testing.T, clientSecret string) *fakeOIDCProvider {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	p := &fakeOIDCProvider{
		t:           t,
		key:         key,
		kid:         "key-1",
		signingKey:  key,
		signingKid:  "key-1",
		expectedSec: clientSecret,
		authCodes:   make(map[string]fakeAuthCode),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /realms/test/.well-known/openid-configuration", p.handleDiscovery)
	mux.HandleFunc("GET /realms/test/protocol/openid-connect/certs", p.handleJWKS)
	mux.HandleFunc("GET /realms/test/protocol/openid-connect/auth", p.handleAuthorize)
	mux.HandleFunc("POST /realms/test/protocol/openid-connect/token", p.handleToken)
	mux.HandleFunc("GET /realms/test/protocol/openid-connect/logout", p.handleEndSession)

	p.srv = httptest.NewServer(mux)
	p.issuer = p.srv.URL + "/realms/test"
	t.Cleanup(p.srv.Close)
	return p
}

func (p *fakeOIDCProvider) rotateKey(newKid string) {
	p.t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		p.t.Fatalf("rsa.GenerateKey: %v", err)
	}
	p.mu.Lock()
	p.key = key
	p.kid = newKid
	p.signingKey = key
	p.signingKid = newKid
	p.mu.Unlock()
}

func (p *fakeOIDCProvider) handleDiscovery(w http.ResponseWriter, _ *http.Request) {
	if p.down.Load() {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{
		"issuer":                 p.issuer,
		"authorization_endpoint": p.issuer + "/protocol/openid-connect/auth",
		"token_endpoint":         p.issuer + "/protocol/openid-connect/token",
		"jwks_uri":               p.issuer + "/protocol/openid-connect/certs",
		"end_session_endpoint":   p.issuer + "/protocol/openid-connect/logout",
	})
}

func (p *fakeOIDCProvider) handleJWKS(w http.ResponseWriter, _ *http.Request) {
	if p.down.Load() {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	p.mu.Lock()
	pub := p.key.PublicKey
	kid := p.kid
	p.mu.Unlock()

	eBytes := big.NewInt(int64(pub.E)).Bytes()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"keys": []map[string]string{{
			"kty": "RSA",
			"use": "sig",
			"alg": "RS256",
			"kid": kid,
			"n":   base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
			"e":   base64.RawURLEncoding.EncodeToString(eBytes),
		}},
	})
}

func (p *fakeOIDCProvider) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
		http.Error(w, "bad authorize request", http.StatusBadRequest)
		return
	}
	code := "auth-code-" + q.Get("state")
	p.mu.Lock()
	p.authCodes[code] = fakeAuthCode{
		nonce:         q.Get("nonce"),
		codeChallenge: q.Get("code_challenge"),
		redirectURI:   q.Get("redirect_uri"),
		clientID:      q.Get("client_id"),
	}
	p.mu.Unlock()

	cb, err := url.Parse(q.Get("redirect_uri"))
	if err != nil {
		http.Error(w, "bad redirect_uri", http.StatusBadRequest)
		return
	}
	cq := cb.Query()
	cq.Set("code", code)
	cq.Set("state", q.Get("state"))
	cb.RawQuery = cq.Encode()
	http.Redirect(w, r, cb.String(), http.StatusFound)
}

func (p *fakeOIDCProvider) handleToken(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	if p.expectedSec != "" && r.FormValue("client_secret") != p.expectedSec {
		http.Error(w, "invalid client_secret", http.StatusUnauthorized)
		return
	}
	code := r.FormValue("code")
	p.mu.Lock()
	ac, ok := p.authCodes[code]
	delete(p.authCodes, code)
	signKey := p.signingKey
	signKid := p.signingKid
	mod := p.nextClaimsMod
	p.nextClaimsMod = nil
	p.mu.Unlock()
	if !ok {
		http.Error(w, "unknown code", http.StatusBadRequest)
		return
	}

	// Verify PKCE S256
	verifier := r.FormValue("code_verifier")
	sum := sha256.Sum256([]byte(verifier))
	gotChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
	if gotChallenge != ac.codeChallenge {
		http.Error(w, "pkce mismatch", http.StatusBadRequest)
		return
	}

	claims := map[string]any{
		"iss":                p.issuer,
		"sub":                "user-sub-1",
		"aud":                ac.clientID,
		"exp":                time.Now().Add(time.Hour).Unix(),
		"iat":                time.Now().Unix(),
		"nonce":              ac.nonce,
		"preferred_username": "alice",
		"email":              "alice@example.invalid",
		"realm_access":       map[string]any{"roles": []string{"iptv-admin"}},
	}
	if mod != nil {
		mod(claims)
	}

	idToken := signRS256JWT(p.t, signKey, signKid, claims)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{
		"access_token": "fake-access-token",
		"token_type":   "Bearer",
		"id_token":     idToken,
	})
}

func (p *fakeOIDCProvider) handleEndSession(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, "logged-out-at-idp")
}

func signRS256JWT(t *testing.T, key *rsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	hdrBytes, err := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": kid})
	if err != nil {
		t.Fatalf("marshal jwt header: %v", err)
	}
	payBytes, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal jwt payload: %v", err)
	}
	signingInput := base64.RawURLEncoding.EncodeToString(hdrBytes) + "." + base64.RawURLEncoding.EncodeToString(payBytes)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatalf("rsa.SignPKCS1v15: %v", err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
}

type oidcTestEnv struct {
	t        *testing.T
	idp      *fakeOIDCProvider
	adminSrv *httptest.Server
	c        *app.Components
}

func newOIDCTestEnv(t *testing.T, oidcMod func(*admin.OIDCConfig), disableBasic bool) *oidcTestEnv {
	t.Helper()
	idp := newFakeOIDCProvider(t, "test-oidc-secret")

	f := fake.New(fake.DefaultCatalog(), fake.Options{
		Username: upUser,
		Password: upPass,
		MaxConns: 1,
	})
	base := f.Start()
	dir := t.TempDir()
	cfg := config.Config{
		DataDir:          dir,
		DBPath:           dir + "/iptv.db",
		VODCacheDir:      dir + "/vod",
		VODCacheMaxGB:    1,
		VODCompleteAfter: time.Minute,
		VODPrefetchTTL:   72 * time.Hour,
		LiveDelay:        200 * time.Millisecond,
		LiveBuffer:       5 * time.Second,
		LiveLinger:       time.Second,
		SyncInterval:     time.Hour,
		EPGInterval:      time.Hour,
		AdminUser:        adminUser,
		AdminPassword:    adminPass,
		AdminBasicAuth:   !disableBasic,
		BootstrapListURL: base + "/get.php?username=" + upUser + "&password=" + upPass + "&type=m3u_plus&output=ts",
	}
	c, err := app.Build(context.Background(), cfg, nil)
	if err != nil {
		f.Close()
		t.Fatalf("app.Build: %v", err)
	}

	var adminSrv *httptest.Server
	var handler http.Handler
	adminSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r)
	}))

	oidcCfg := admin.OIDCConfig{
		Issuer:       idp.issuer,
		ClientID:     "iptv-proxy",
		ClientSecret: "test-oidc-secret",
		RedirectURL:  adminSrv.URL + "/auth/callback",
		AllowedUsers: []string{"alice"},
		HTTPClient:   idp.srv.Client(),
	}
	if oidcMod != nil {
		oidcMod(&oidcCfg)
	}
	handler = admin.Handler(admin.Options{
		C:            c,
		User:         adminUser,
		Password:     adminPass,
		Version:      "test-oidc",
		OIDC:         &oidcCfg,
		DisableBasic: disableBasic,
	})

	t.Cleanup(func() {
		adminSrv.Close()
		_ = c.Close()
		f.Close()
	})

	return &oidcTestEnv{
		t:        t,
		idp:      idp,
		adminSrv: adminSrv,
		c:        c,
	}
}

func newBrowserClient(t *testing.T, followRedirects bool) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookiejar.New: %v", err)
	}
	cl := &http.Client{Jar: jar, Timeout: 10 * time.Second}
	if !followRedirects {
		cl.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
	}
	return cl
}

func TestOIDCFullLoginUIAndLogout(t *testing.T) {
	env := newOIDCTestEnv(t, nil, false)
	cl := newBrowserClient(t, true)

	// Full login starting from /ui/dashboard (redirects to /auth/login -> IdP -> /auth/callback -> /).
	resp, err := cl.Get(env.adminSrv.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200; body=%s", resp.StatusCode, body)
	}
	htmlBody := string(body)
	if !strings.Contains(htmlBody, "alice") || !strings.Contains(htmlBody, `action="/auth/logout"`) || !strings.Contains(htmlBody, "Esci") {
		t.Fatalf("expected OIDC user and logout button in header, got: %s", htmlBody)
	}

	// Authenticated access to /ui/dashboard with session cookie.
	resp, err = cl.Get(env.adminSrv.URL + "/ui/dashboard")
	if err != nil {
		t.Fatalf("GET /ui/dashboard: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /ui/dashboard status = %d, want 200", resp.StatusCode)
	}

	// Verify cookie flags on a fresh login with X-Forwarded-Proto: https.
	noRedir := newBrowserClient(t, false)
	req, _ := http.NewRequest(http.MethodGet, env.adminSrv.URL+"/auth/login", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	loginResp, err := noRedir.Do(req)
	if err != nil {
		t.Fatalf("GET /auth/login: %v", err)
	}
	_ = loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusFound {
		t.Fatalf("GET /auth/login status = %d, want 302", loginResp.StatusCode)
	}
	idpResp, err := noRedir.Get(loginResp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("GET idp authorize: %v", err)
	}
	_ = idpResp.Body.Close()
	cbReq, _ := http.NewRequest(http.MethodGet, idpResp.Header.Get("Location"), nil)
	cbReq.Header.Set("X-Forwarded-Proto", "https")
	cbResp, err := noRedir.Do(cbReq)
	if err != nil {
		t.Fatalf("GET /auth/callback: %v", err)
	}
	_ = cbResp.Body.Close()
	if cbResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("GET /auth/callback status = %d, want 303", cbResp.StatusCode)
	}
	var sessCookie *http.Cookie
	for _, c := range cbResp.Cookies() {
		if c.Name == "iptvp_admin_session" {
			sessCookie = c
			break
		}
	}
	if sessCookie == nil {
		t.Fatal("missing iptvp_admin_session cookie")
	}
	if !sessCookie.HttpOnly || !sessCookie.Secure || sessCookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("unexpected cookie attributes: HttpOnly=%v Secure=%v SameSite=%v", sessCookie.HttpOnly, sessCookie.Secure, sessCookie.SameSite)
	}

	// Logout clears session and redirects to IdP end_session_endpoint.
	clNoRedir := &http.Client{
		Jar: cl.Jar,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	logoutResp, err := clNoRedir.Post(env.adminSrv.URL+"/auth/logout", "application/x-www-form-urlencoded", nil)
	if err != nil {
		t.Fatalf("POST /auth/logout: %v", err)
	}
	_ = logoutResp.Body.Close()
	if logoutResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST /auth/logout status = %d, want 303", logoutResp.StatusCode)
	}
	loc := logoutResp.Header.Get("Location")
	if !strings.HasPrefix(loc, env.idp.issuer+"/protocol/openid-connect/logout") {
		t.Fatalf("logout redirect = %q, want IdP end_session_endpoint", loc)
	}

	// After logout, /ui/dashboard is no longer accessible with the old cookie.
	afterResp, err := clNoRedir.Get(env.adminSrv.URL + "/ui/dashboard")
	if err != nil {
		t.Fatalf("GET /ui/dashboard after logout: %v", err)
	}
	_ = afterResp.Body.Close()
	if afterResp.StatusCode != http.StatusFound || afterResp.Header.Get("Location") != "/auth/login" {
		t.Fatalf("after logout: status=%d location=%q, want 302 /auth/login", afterResp.StatusCode, afterResp.Header.Get("Location"))
	}
}

func TestOIDCRejectsInvalidTokensAndState(t *testing.T) {
	wrongKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}

	t.Run("wrong state", func(t *testing.T) {
		env := newOIDCTestEnv(t, nil, false)
		cl := newBrowserClient(t, false)
		loginResp, _ := cl.Get(env.adminSrv.URL + "/auth/login")
		_ = loginResp.Body.Close()
		idpResp, _ := cl.Get(loginResp.Header.Get("Location"))
		_ = idpResp.Body.Close()

		cbURL, _ := url.Parse(idpResp.Header.Get("Location"))
		q := cbURL.Query()
		q.Set("state", "tampered-state")
		cbURL.RawQuery = q.Encode()

		resp, err := cl.Get(cbURL.String())
		if err != nil {
			t.Fatalf("callback: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", resp.StatusCode)
		}
	})

	tokenCases := []struct {
		name  string
		setup func(*fakeOIDCProvider)
	}{
		{
			name: "wrong nonce",
			setup: func(p *fakeOIDCProvider) {
				p.mu.Lock()
				p.nextClaimsMod = func(c map[string]any) { c["nonce"] = "wrong-nonce" }
				p.mu.Unlock()
			},
		},
		{
			name: "wrong signature",
			setup: func(p *fakeOIDCProvider) {
				p.mu.Lock()
				p.signingKey = wrongKey
				p.mu.Unlock()
			},
		},
		{
			name: "wrong audience",
			setup: func(p *fakeOIDCProvider) {
				p.mu.Lock()
				p.nextClaimsMod = func(c map[string]any) { c["aud"] = "other-client" }
				p.mu.Unlock()
			},
		},
		{
			name: "expired token",
			setup: func(p *fakeOIDCProvider) {
				p.mu.Lock()
				p.nextClaimsMod = func(c map[string]any) { c["exp"] = time.Now().Add(-time.Minute).Unix() }
				p.mu.Unlock()
			},
		},
	}

	for _, tc := range tokenCases {
		t.Run(tc.name, func(t *testing.T) {
			env := newOIDCTestEnv(t, nil, false)
			tc.setup(env.idp)

			cl := newBrowserClient(t, true)
			resp, err := cl.Get(env.adminSrv.URL + "/auth/login")
			if err != nil {
				t.Fatalf("login flow: %v", err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("%s: status = %d, want 401", tc.name, resp.StatusCode)
			}
		})
	}
}

func TestOIDCAuthorizationForbidden(t *testing.T) {
	t.Run("user not in allowed list", func(t *testing.T) {
		env := newOIDCTestEnv(t, func(c *admin.OIDCConfig) {
			c.AllowedUsers = []string{"bob"}
		}, false)
		cl := newBrowserClient(t, true)
		resp, err := cl.Get(env.adminSrv.URL + "/auth/login")
		if err != nil {
			t.Fatalf("login flow: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", resp.StatusCode)
		}
		if !strings.Contains(string(body), "Accesso negato") || !strings.Contains(string(body), "alice") {
			t.Fatalf("expected clear 403 page, got: %s", body)
		}
	})

	t.Run("user missing required role", func(t *testing.T) {
		env := newOIDCTestEnv(t, func(c *admin.OIDCConfig) {
			c.AllowedUsers = nil
			c.RequiredRole = "super-admin"
		}, false)
		cl := newBrowserClient(t, true)
		resp, err := cl.Get(env.adminSrv.URL + "/auth/login")
		if err != nil {
			t.Fatalf("login flow: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", resp.StatusCode)
		}
		if !strings.Contains(string(body), "Accesso negato") {
			t.Fatalf("expected clear 403 page, got: %s", body)
		}
	})

	t.Run("client role grants access", func(t *testing.T) {
		env := newOIDCTestEnv(t, func(c *admin.OIDCConfig) {
			c.AllowedUsers = nil
			c.RequiredRole = "panel-admin"
		}, false)
		env.idp.mu.Lock()
		env.idp.nextClaimsMod = func(c map[string]any) {
			delete(c, "realm_access")
			c["resource_access"] = map[string]any{
				"iptv-proxy": map[string]any{"roles": []string{"panel-admin"}},
			}
		}
		env.idp.mu.Unlock()

		cl := newBrowserClient(t, true)
		resp, err := cl.Get(env.adminSrv.URL + "/")
		if err != nil {
			t.Fatalf("login flow: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
	})
}

func TestOIDCBasicAuthFallbackAndDisable(t *testing.T) {
	t.Run("basic auth works when enabled", func(t *testing.T) {
		env := newOIDCTestEnv(t, nil, false)
		req, _ := http.NewRequest(http.MethodGet, env.adminSrv.URL+"/api/v1/status", nil)
		req.SetBasicAuth(adminUser, adminPass)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET /api/v1/status: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}

		// UI with Basic auth should NOT show the OIDC logout button.
		uiReq, _ := http.NewRequest(http.MethodGet, env.adminSrv.URL+"/", nil)
		uiReq.SetBasicAuth(adminUser, adminPass)
		uiResp, err := http.DefaultClient.Do(uiReq)
		if err != nil {
			t.Fatalf("GET /: %v", err)
		}
		body, _ := io.ReadAll(uiResp.Body)
		_ = uiResp.Body.Close()
		if uiResp.StatusCode != http.StatusOK {
			t.Fatalf("GET / status = %d, want 200", uiResp.StatusCode)
		}
		if strings.Contains(string(body), `action="/auth/logout"`) {
			t.Fatal("Basic auth session should not render OIDC logout form")
		}
	})

	t.Run("basic auth rejected when disabled", func(t *testing.T) {
		env := newOIDCTestEnv(t, nil, true)
		req, _ := http.NewRequest(http.MethodGet, env.adminSrv.URL+"/api/v1/status", nil)
		req.SetBasicAuth(adminUser, adminPass)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET /api/v1/status: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401 when Basic auth disabled", resp.StatusCode)
		}
	})
}

func TestOIDCUnauthenticatedAPIAndHTMX(t *testing.T) {
	env := newOIDCTestEnv(t, nil, false)
	cl := newBrowserClient(t, false)

	// API without credentials -> 401 JSON
	apiResp, err := cl.Get(env.adminSrv.URL + "/api/v1/status")
	if err != nil {
		t.Fatalf("GET /api/v1/status: %v", err)
	}
	apiBody, _ := io.ReadAll(apiResp.Body)
	_ = apiResp.Body.Close()
	if apiResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("API status = %d, want 401", apiResp.StatusCode)
	}
	if !strings.Contains(apiResp.Header.Get("Content-Type"), "application/json") {
		t.Fatalf("API Content-Type = %q, want application/json", apiResp.Header.Get("Content-Type"))
	}
	var errPayload map[string]string
	if err := json.Unmarshal(apiBody, &errPayload); err != nil || errPayload["error"] == "" {
		t.Fatalf("expected JSON error body, got: %s", apiBody)
	}

	// htmx request without credentials -> HX-Redirect: /auth/login
	hxReq, _ := http.NewRequest(http.MethodGet, env.adminSrv.URL+"/ui/dashboard", nil)
	hxReq.Header.Set("HX-Request", "true")
	hxResp, err := cl.Do(hxReq)
	if err != nil {
		t.Fatalf("GET /ui/dashboard (htmx): %v", err)
	}
	_ = hxResp.Body.Close()
	if got := hxResp.Header.Get("HX-Redirect"); got != "/auth/login" {
		t.Fatalf("HX-Redirect = %q, want /auth/login", got)
	}

	// /healthz remains open
	hzResp, err := cl.Get(env.adminSrv.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	_ = hzResp.Body.Close()
	if hzResp.StatusCode != http.StatusOK {
		t.Fatalf("/healthz status = %d, want 200", hzResp.StatusCode)
	}
}

func TestOIDCProviderDownAtStartupAndJWKSReload(t *testing.T) {
	env := newOIDCTestEnv(t, nil, false)
	env.idp.down.Store(true)

	cl := newBrowserClient(t, false)
	// Server is up and /healthz succeeds even while IdP is down.
	hzResp, err := cl.Get(env.adminSrv.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	_ = hzResp.Body.Close()
	if hzResp.StatusCode != http.StatusOK {
		t.Fatalf("/healthz status = %d, want 200", hzResp.StatusCode)
	}

	// /auth/login returns 503 while discovery fails.
	resp, err := cl.Get(env.adminSrv.URL + "/auth/login")
	if err != nil {
		t.Fatalf("GET /auth/login while down: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("/auth/login while IdP down = %d, want 503", resp.StatusCode)
	}

	// Bring IdP back up -> login succeeds immediately.
	env.idp.down.Store(false)
	fullCl := newBrowserClient(t, true)
	resp, err = fullCl.Get(env.adminSrv.URL + "/")
	if err != nil {
		t.Fatalf("GET / after IdP recovery: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / after IdP recovery = %d, want 200", resp.StatusCode)
	}

	// Rotate JWKS key to a new kid -> unknown kid triggers JWKS reload and succeeds.
	env.idp.rotateKey("key-2")
	freshCl := newBrowserClient(t, true)
	resp, err = freshCl.Get(env.adminSrv.URL + "/")
	if err != nil {
		t.Fatalf("GET / after key rotation: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / after key rotation = %d, want 200", resp.StatusCode)
	}
}

func TestOIDCConfigLogValueRedactsSecret(t *testing.T) {
	var buf strings.Builder
	lg := slog.New(slog.NewTextHandler(&buf, nil))
	lg.Info("oidc", "cfg", admin.OIDCConfig{
		Issuer:       "https://idp.example.invalid/realms/home",
		ClientID:     "iptv-proxy",
		ClientSecret: "super-secret-oidc-value",
		RedirectURL:  "https://admin.example.invalid/auth/callback",
	})
	out := buf.String()
	if strings.Contains(out, "super-secret-oidc-value") {
		t.Fatalf("ClientSecret leaked in log output: %s", out)
	}
	if !strings.Contains(out, "***") {
		t.Fatalf("expected redacted marker in log output: %s", out)
	}
}
