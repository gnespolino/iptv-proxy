package admin

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/store"
)

const (
	adminSessionCookie = "iptvp_admin_session"
	oidcTxCookie       = "iptvp_admin_oidc_tx"
	adminSessionTTL    = 12 * time.Hour
	oidcTxTTL          = 10 * time.Minute
	oidcMaxPendingTxs  = 256 // login attempts in flight; beyond this /auth/login answers 503
	discoveryCacheTTL  = time.Hour
	jwksCacheTTL       = time.Hour
	oidcPurgeInterval  = time.Hour
	oidcHTTPTimeout    = 10 * time.Second
)

// OIDCConfig configures OpenID Connect authentication for the admin panel.
type OIDCConfig struct {
	Issuer       string
	ClientID     string
	ClientSecret string
	RedirectURL  string
	AllowedUsers []string
	RequiredRole string
	// InternalURL, when set (e.g. http://keycloak:8080), is used instead of the issuer's scheme://host for
	// the server-to-server calls (discovery, JWKS, token), passing the public host in X-Forwarded-* so the
	// provider keeps issuing tokens for the public issuer. Useful when the public address is not reachable
	// from inside the container (e.g. Tailscale Serve).
	InternalURL string
	HTTPClient  *http.Client     // optional; defaults to a client with oidcHTTPTimeout
	Now         func() time.Time // optional; defaults to time.Now
}

// LogValue redacts ClientSecret when OIDCConfig is logged via slog.
func (c OIDCConfig) LogValue() slog.Value {
	secret := ""
	if c.ClientSecret != "" {
		secret = "***"
	}
	return slog.GroupValue(
		slog.String("issuer", c.Issuer),
		slog.String("client_id", c.ClientID),
		slog.String("client_secret", secret),
		slog.String("redirect_url", c.RedirectURL),
		slog.String("required_role", c.RequiredRole),
		slog.Int("allowed_users_count", len(c.AllowedUsers)),
	)
}

type oidcUserCtxKey struct{}

func withOIDCUser(ctx context.Context, username string) context.Context {
	return context.WithValue(ctx, oidcUserCtxKey{}, username)
}

func oidcUserFromContext(ctx context.Context) string {
	v, _ := ctx.Value(oidcUserCtxKey{}).(string)
	return v
}

type oidcDiscovery struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	JWKSURI               string `json:"jwks_uri"`
	EndSessionEndpoint    string `json:"end_session_endpoint"`
}

type jwksDoc struct {
	Keys []jwkKey `json:"keys"`
}

type jwkKey struct {
	Kty string `json:"kty"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	Kid string `json:"kid"`
	N   string `json:"n"`
	E   string `json:"e"`
}

type oidcTransaction struct {
	nonce        string
	codeVerifier string
	returnTo     string
	expiresAt    time.Time
}

type oidcAuth struct {
	cfg   OIDCConfig
	st    *store.Store
	log   *slog.Logger
	cl    *http.Client
	nowFn func() time.Time

	discMu        sync.Mutex
	disc          *oidcDiscovery
	discFetchedAt time.Time

	jwksMu        sync.Mutex
	jwksByKid     map[string]*rsa.PublicKey
	jwksAll       []*rsa.PublicKey
	jwksFetchedAt time.Time

	txMu sync.Mutex
	txs  map[string]oidcTransaction

	purgeMu   sync.Mutex
	lastPurge time.Time
}

func newOIDCAuth(cfg OIDCConfig, st *store.Store, lg *slog.Logger) *oidcAuth {
	if lg == nil {
		lg = slog.New(slog.DiscardHandler)
	}
	cl := cfg.HTTPClient
	if cl == nil {
		cl = &http.Client{Timeout: oidcHTTPTimeout}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	cfg.Issuer = strings.TrimRight(strings.TrimSpace(cfg.Issuer), "/")
	if cfg.InternalURL != "" {
		if rt, err := newInternalRewrite(cfg.Issuer, cfg.InternalURL, cl.Transport); err != nil {
			lg.Warn("ignoring invalid OIDC internal URL", "err", err)
		} else {
			c := *cl
			c.Transport = rt
			cl = &c
		}
	}
	return &oidcAuth{
		cfg:       cfg,
		st:        st,
		log:       lg,
		cl:        cl,
		nowFn:     nowFn,
		jwksByKid: make(map[string]*rsa.PublicKey),
		txs:       make(map[string]oidcTransaction),
	}
}

func (o *oidcAuth) now() time.Time {
	return o.nowFn().UTC()
}

func (o *oidcAuth) registerRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /auth/login", o.handleLogin)
	mux.HandleFunc("GET /auth/callback", o.handleCallback)
	mux.HandleFunc("POST /auth/logout", o.handleLogout)
}

func (o *oidcAuth) isAuthRoute(path string) bool {
	return path == "/auth/login" || path == "/auth/callback" || path == "/auth/logout"
}

func (o *oidcAuth) lookupSession(w http.ResponseWriter, r *http.Request) (string, bool) {
	if o.st == nil {
		return "", false
	}
	c, err := r.Cookie(adminSessionCookie)
	if err != nil || c.Value == "" {
		return "", false
	}
	now := o.now()
	o.maybePurge(r.Context(), now)

	sess, err := o.st.LookupAdminSession(r.Context(), hashAdminToken(c.Value), now, adminSessionTTL)
	if err != nil {
		return "", false
	}
	if sess.LastUsedAt.Equal(now) {
		o.setSessionCookie(w, r, c.Value)
	}
	return sess.Username, true
}

func (o *oidcAuth) maybePurge(ctx context.Context, now time.Time) {
	o.purgeMu.Lock()
	if now.Sub(o.lastPurge) < oidcPurgeInterval {
		o.purgeMu.Unlock()
		return
	}
	o.lastPurge = now
	o.purgeMu.Unlock()
	_ = o.st.PurgeExpiredAdminSessions(ctx, now)
}

func (o *oidcAuth) handleLogin(w http.ResponseWriter, r *http.Request) {
	disc, err := o.ensureDiscovery(r.Context())
	if err != nil {
		o.log.Warn("oidc discovery unavailable", "issuer", o.cfg.Issuer, "err", err)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		http.Error(w, "Provider OIDC non raggiungibile, riprova tra poco.", http.StatusServiceUnavailable)
		return
	}

	state, err := randomURLToken(32)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	nonce, err := randomURLToken(32)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	verifier, err := randomURLToken(32)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	challengeSum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(challengeSum[:])
	returnTo := sanitizeReturnTo(r.URL.Query().Get("next"))

	now := o.now()
	o.txMu.Lock()
	for k, tx := range o.txs {
		if !tx.expiresAt.After(now) {
			delete(o.txs, k)
		}
	}
	if len(o.txs) >= oidcMaxPendingTxs {
		o.txMu.Unlock()
		http.Error(w, "Troppi accessi in corso, riprova tra qualche minuto.", http.StatusServiceUnavailable)
		return
	}
	o.txs[state] = oidcTransaction{
		nonce:        nonce,
		codeVerifier: verifier,
		returnTo:     returnTo,
		expiresAt:    now.Add(oidcTxTTL),
	}
	o.txMu.Unlock()

	http.SetCookie(w, &http.Cookie{
		Name:     oidcTxCookie,
		Value:    state,
		Path:     "/auth",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isHTTPS(r),
		MaxAge:   int(oidcTxTTL.Seconds()),
	})

	authURL, err := url.Parse(disc.AuthorizationEndpoint)
	if err != nil {
		http.Error(w, "invalid authorization endpoint", http.StatusServiceUnavailable)
		return
	}
	q := authURL.Query()
	q.Set("response_type", "code")
	q.Set("client_id", o.cfg.ClientID)
	q.Set("redirect_uri", o.cfg.RedirectURL)
	q.Set("scope", "openid profile email")
	q.Set("state", state)
	q.Set("nonce", nonce)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	authURL.RawQuery = q.Encode()

	http.Redirect(w, r, authURL.String(), http.StatusFound)
}

func (o *oidcAuth) handleCallback(w http.ResponseWriter, r *http.Request) {
	o.clearTxCookie(w, r)

	if idpErr := strings.TrimSpace(r.URL.Query().Get("error")); idpErr != "" {
		o.log.Warn("oidc callback error from provider", "error", idpErr)
		http.Error(w, "Autenticazione rifiutata dal provider OIDC.", http.StatusUnauthorized)
		return
	}

	code := strings.TrimSpace(r.URL.Query().Get("code"))
	state := strings.TrimSpace(r.URL.Query().Get("state"))
	if code == "" || state == "" {
		http.Error(w, "Parametri OIDC mancanti.", http.StatusBadRequest)
		return
	}

	txCookie, err := r.Cookie(oidcTxCookie)
	if err != nil || subtle.ConstantTimeCompare([]byte(txCookie.Value), []byte(state)) != 1 {
		http.Error(w, "Stato OIDC non valido o scaduto.", http.StatusBadRequest)
		return
	}

	now := o.now()
	o.txMu.Lock()
	tx, ok := o.txs[state]
	delete(o.txs, state)
	o.txMu.Unlock()
	if !ok || !tx.expiresAt.After(now) {
		http.Error(w, "Stato OIDC non valido o scaduto.", http.StatusBadRequest)
		return
	}

	disc, err := o.ensureDiscovery(r.Context())
	if err != nil {
		o.log.Warn("oidc discovery unavailable during callback", "issuer", o.cfg.Issuer, "err", err)
		http.Error(w, "Provider OIDC non raggiungibile.", http.StatusServiceUnavailable)
		return
	}

	idToken, err := o.exchangeCode(r.Context(), disc.TokenEndpoint, code, tx.codeVerifier)
	if err != nil {
		o.log.Warn("oidc token exchange failed", "err", err)
		http.Error(w, "Scambio del codice OIDC fallito.", http.StatusUnauthorized)
		return
	}

	claims, err := o.verifyIDToken(r.Context(), disc, idToken, tx.nonce)
	if err != nil {
		o.log.Warn("oidc id_token verification failed", "err", err)
		http.Error(w, "Token OIDC non valido.", http.StatusUnauthorized)
		return
	}

	if !o.isAuthorized(claims) {
		user := pickOIDCUsername(claims)
		o.log.Warn("oidc user not authorized", "user", user)
		o.writeForbiddenPage(w, user)
		return
	}

	if o.st == nil {
		http.Error(w, "store unavailable", http.StatusInternalServerError)
		return
	}
	rawToken, err := randomURLToken(32)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	username := pickOIDCUsername(claims)
	if err := o.st.CreateAdminSession(r.Context(), hashAdminToken(rawToken), username, idToken, now, adminSessionTTL); err != nil {
		o.log.Error("create admin session failed", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	o.setSessionCookie(w, r, rawToken)
	http.Redirect(w, r, tx.returnTo, http.StatusSeeOther)
}

func (o *oidcAuth) handleLogout(w http.ResponseWriter, r *http.Request) {
	var idToken string
	if o.st != nil {
		if c, err := r.Cookie(adminSessionCookie); err == nil && c.Value != "" {
			hash := hashAdminToken(c.Value)
			if sess, err := o.st.LookupAdminSession(r.Context(), hash, o.now(), 0); err == nil {
				idToken = sess.IDToken
			}
			_ = o.st.DeleteAdminSession(r.Context(), hash)
		}
	}
	o.clearSessionCookie(w, r)

	disc := o.cachedDiscovery()
	if disc == nil {
		dctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		disc, _ = o.ensureDiscovery(dctx)
		cancel()
	}
	if disc != nil && disc.EndSessionEndpoint != "" {
		if u, err := url.Parse(disc.EndSessionEndpoint); err == nil {
			q := u.Query()
			if idToken != "" {
				q.Set("id_token_hint", idToken)
			} else if o.cfg.ClientID != "" {
				q.Set("client_id", o.cfg.ClientID)
			}
			if postLogout := postLogoutURL(o.cfg.RedirectURL); postLogout != "" {
				q.Set("post_logout_redirect_uri", postLogout)
			}
			u.RawQuery = q.Encode()
			http.Redirect(w, r, u.String(), http.StatusSeeOther)
			return
		}
	}
	http.Redirect(w, r, "/auth/login", http.StatusSeeOther)
}

func (o *oidcAuth) setSessionCookie(w http.ResponseWriter, r *http.Request, rawToken string) {
	http.SetCookie(w, &http.Cookie{
		Name:     adminSessionCookie,
		Value:    rawToken,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isHTTPS(r),
		MaxAge:   int(adminSessionTTL.Seconds()),
	})
}

func (o *oidcAuth) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     adminSessionCookie,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isHTTPS(r),
		MaxAge:   -1,
	})
}

func (o *oidcAuth) clearTxCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     oidcTxCookie,
		Value:    "",
		Path:     "/auth",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isHTTPS(r),
		MaxAge:   -1,
	})
}

func (o *oidcAuth) cachedDiscovery() *oidcDiscovery {
	o.discMu.Lock()
	defer o.discMu.Unlock()
	return o.disc
}

func (o *oidcAuth) ensureDiscovery(ctx context.Context) (*oidcDiscovery, error) {
	now := o.now()
	o.discMu.Lock()
	if o.disc != nil && now.Sub(o.discFetchedAt) < discoveryCacheTTL {
		d := o.disc
		o.discMu.Unlock()
		return d, nil
	}
	o.discMu.Unlock()

	wellKnown := o.cfg.Issuer + "/.well-known/openid-configuration"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, wellKnown, nil)
	if err != nil {
		return nil, err
	}
	resp, err := o.cl.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("discovery status %d", resp.StatusCode)
	}
	var doc oidcDiscovery
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&doc); err != nil {
		return nil, fmt.Errorf("decode discovery: %w", err)
	}
	if doc.AuthorizationEndpoint == "" || doc.TokenEndpoint == "" || doc.JWKSURI == "" {
		return nil, errors.New("discovery document missing required endpoints")
	}

	o.discMu.Lock()
	o.disc = &doc
	o.discFetchedAt = now
	o.discMu.Unlock()
	return &doc, nil
}

func (o *oidcAuth) exchangeCode(ctx context.Context, tokenEndpoint, code, verifier string) (string, error) {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", o.cfg.RedirectURL)
	form.Set("client_id", o.cfg.ClientID)
	if o.cfg.ClientSecret != "" {
		form.Set("client_secret", o.cfg.ClientSecret)
	}
	form.Set("code_verifier", verifier)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := o.cl.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("token endpoint status %d", resp.StatusCode)
	}
	var tok struct {
		IDToken string `json:"id_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tok); err != nil {
		return "", fmt.Errorf("decode token response: %w", err)
	}
	if tok.IDToken == "" {
		return "", errors.New("token response missing id_token")
	}
	return tok.IDToken, nil
}

type jwtHeader struct {
	Alg string `json:"alg"`
	Kid string `json:"kid"`
}

type audienceList []string

func (a *audienceList) UnmarshalJSON(data []byte) error {
	var single string
	if err := json.Unmarshal(data, &single); err == nil {
		*a = audienceList{single}
		return nil
	}
	var multi []string
	if err := json.Unmarshal(data, &multi); err == nil {
		*a = audienceList(multi)
		return nil
	}
	return errors.New("invalid aud claim")
}

type idTokenClaims struct {
	Iss               string       `json:"iss"`
	Sub               string       `json:"sub"`
	Aud               audienceList `json:"aud"`
	Azp               string       `json:"azp"`
	Exp               int64        `json:"exp"`
	Nbf               int64        `json:"nbf"`
	Nonce             string       `json:"nonce"`
	PreferredUsername string       `json:"preferred_username"`
	Email             string       `json:"email"`
	EmailVerified     bool         `json:"email_verified"`
	Name              string       `json:"name"`
	RealmAccess       struct {
		Roles []string `json:"roles"`
	} `json:"realm_access"`
	ResourceAccess map[string]struct {
		Roles []string `json:"roles"`
	} `json:"resource_access"`
}

func (o *oidcAuth) verifyIDToken(ctx context.Context, disc *oidcDiscovery, rawToken, expectedNonce string) (idTokenClaims, error) {
	parts := strings.Split(rawToken, ".")
	if len(parts) != 3 {
		return idTokenClaims{}, errors.New("malformed jwt")
	}
	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return idTokenClaims{}, fmt.Errorf("decode jwt header: %w", err)
	}
	var hdr jwtHeader
	if err := json.Unmarshal(headerBytes, &hdr); err != nil {
		return idTokenClaims{}, fmt.Errorf("parse jwt header: %w", err)
	}
	if hdr.Alg != "RS256" {
		return idTokenClaims{}, fmt.Errorf("unsupported jwt alg %q", hdr.Alg)
	}

	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return idTokenClaims{}, fmt.Errorf("decode jwt signature: %w", err)
	}
	signingInput := parts[0] + "." + parts[1]
	digest := sha256.Sum256([]byte(signingInput))

	keys, err := o.lookupVerificationKeys(ctx, disc.JWKSURI, hdr.Kid)
	if err != nil {
		return idTokenClaims{}, err
	}
	verified := false
	for _, pub := range keys {
		if rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], sig) == nil {
			verified = true
			break
		}
	}
	if !verified {
		return idTokenClaims{}, errors.New("invalid jwt signature")
	}

	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return idTokenClaims{}, fmt.Errorf("decode jwt payload: %w", err)
	}
	var claims idTokenClaims
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return idTokenClaims{}, fmt.Errorf("parse jwt payload: %w", err)
	}

	if strings.TrimRight(claims.Iss, "/") != o.cfg.Issuer {
		return idTokenClaims{}, fmt.Errorf("issuer mismatch: got %q", claims.Iss)
	}
	if !containsExact(claims.Aud, o.cfg.ClientID) {
		return idTokenClaims{}, errors.New("audience mismatch")
	}
	if len(claims.Aud) > 1 && claims.Azp != "" && claims.Azp != o.cfg.ClientID {
		return idTokenClaims{}, errors.New("azp mismatch")
	}
	nowUnix := o.now().Unix()
	if claims.Exp <= nowUnix {
		return idTokenClaims{}, errors.New("token expired")
	}
	if claims.Nbf > 0 && nowUnix < claims.Nbf {
		return idTokenClaims{}, errors.New("token not yet valid")
	}
	if subtle.ConstantTimeCompare([]byte(claims.Nonce), []byte(expectedNonce)) != 1 {
		return idTokenClaims{}, errors.New("nonce mismatch")
	}
	return claims, nil
}

func (o *oidcAuth) lookupVerificationKeys(ctx context.Context, jwksURI, kid string) ([]*rsa.PublicKey, error) {
	now := o.now()
	o.jwksMu.Lock()
	fresh := !o.jwksFetchedAt.IsZero() && now.Sub(o.jwksFetchedAt) < jwksCacheTTL
	if fresh {
		if kid != "" {
			if pub, ok := o.jwksByKid[kid]; ok {
				o.jwksMu.Unlock()
				return []*rsa.PublicKey{pub}, nil
			}
		} else if len(o.jwksAll) > 0 {
			keys := append([]*rsa.PublicKey(nil), o.jwksAll...)
			o.jwksMu.Unlock()
			return keys, nil
		}
	}
	o.jwksMu.Unlock()

	// Refresh JWKS (either cache is stale/empty or kid was not found).
	if err := o.refreshJWKS(ctx, jwksURI); err != nil {
		return nil, err
	}

	o.jwksMu.Lock()
	defer o.jwksMu.Unlock()
	if kid != "" {
		if pub, ok := o.jwksByKid[kid]; ok {
			return []*rsa.PublicKey{pub}, nil
		}
		return nil, fmt.Errorf("unknown jwk kid %q", kid)
	}
	if len(o.jwksAll) == 0 {
		return nil, errors.New("no RSA verification keys in jwks")
	}
	return append([]*rsa.PublicKey(nil), o.jwksAll...), nil
}

func (o *oidcAuth) refreshJWKS(ctx context.Context, jwksURI string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, jwksURI, nil)
	if err != nil {
		return err
	}
	resp, err := o.cl.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("jwks status %d", resp.StatusCode)
	}
	var doc jwksDoc
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&doc); err != nil {
		return fmt.Errorf("decode jwks: %w", err)
	}

	byKid := make(map[string]*rsa.PublicKey, len(doc.Keys))
	var all []*rsa.PublicKey
	for _, k := range doc.Keys {
		if k.Kty != "RSA" {
			continue
		}
		if k.Use != "" && k.Use != "sig" {
			continue
		}
		pub, err := parseRSAPublicKey(k.N, k.E)
		if err != nil {
			continue
		}
		all = append(all, pub)
		if k.Kid != "" {
			byKid[k.Kid] = pub
		}
	}

	o.jwksMu.Lock()
	o.jwksByKid = byKid
	o.jwksAll = all
	o.jwksFetchedAt = o.now()
	o.jwksMu.Unlock()
	return nil
}

func parseRSAPublicKey(nB64, eB64 string) (*rsa.PublicKey, error) {
	nBytes, err := base64.RawURLEncoding.DecodeString(nB64)
	if err != nil || len(nBytes) == 0 {
		return nil, errors.New("invalid jwk modulus")
	}
	eBytes, err := base64.RawURLEncoding.DecodeString(eB64)
	if err != nil || len(eBytes) == 0 || len(eBytes) > 8 {
		return nil, errors.New("invalid jwk exponent")
	}
	var e int
	for _, b := range eBytes {
		e = (e << 8) | int(b)
	}
	if e <= 1 {
		return nil, errors.New("invalid jwk exponent value")
	}
	return &rsa.PublicKey{
		N: new(big.Int).SetBytes(nBytes),
		E: e,
	}, nil
}

func (o *oidcAuth) isAuthorized(claims idTokenClaims) bool {
	if len(o.cfg.AllowedUsers) == 0 && o.cfg.RequiredRole == "" {
		return false
	}
	if len(o.cfg.AllowedUsers) > 0 {
		matched := false
		for _, allowed := range o.cfg.AllowedUsers {
			if (claims.PreferredUsername != "" && strings.EqualFold(claims.PreferredUsername, allowed)) ||
				(claims.Email != "" && claims.EmailVerified && strings.EqualFold(claims.Email, allowed)) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if o.cfg.RequiredRole != "" {
		hasRole := containsExact(claims.RealmAccess.Roles, o.cfg.RequiredRole)
		if !hasRole {
			if res, ok := claims.ResourceAccess[o.cfg.ClientID]; ok {
				hasRole = containsExact(res.Roles, o.cfg.RequiredRole)
			}
		}
		if !hasRole {
			return false
		}
	}
	return true
}

func (o *oidcAuth) writeForbiddenPage(w http.ResponseWriter, user string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusForbidden)
	safeUser := html.EscapeString(user)
	_, _ = fmt.Fprintf(w, `<!DOCTYPE html>
<html lang="it">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>Accesso negato · iptv-proxy</title>
  <style>
    body{font-family:system-ui,-apple-system,sans-serif;background:#f4f6f9;color:#1b2230;display:grid;place-items:center;min-height:100vh;margin:0;padding:16px}
    .card{background:#fff;border:1px solid #e2e6ee;border-radius:10px;padding:28px 32px;max-width:440px;width:100%%;box-shadow:0 2px 8px rgba(27,34,48,.06)}
    h1{margin:0 0 12px;font-size:20px}
    p{margin:0 0 18px;color:#3a4456;line-height:1.5}
    .actions{display:flex;gap:10px;align-items:center}
    button,a{font:inherit;padding:8px 14px;border-radius:6px;text-decoration:none;cursor:pointer}
    button{background:#2563c9;color:#fff;border:none}
    a{color:#2563c9;border:1px solid #cdd3de;background:#fff}
  </style>
</head>
<body>
  <div class="card">
    <h1>Accesso negato</h1>
    <p>L'account <strong>%s</strong> non è autorizzato ad accedere al pannello di amministrazione di iptv-proxy.</p>
    <div class="actions">
      <form method="post" action="/auth/logout"><button type="submit">Esci</button></form>
      <a href="/auth/login">Riprova</a>
    </div>
  </div>
</body>
</html>`, safeUser)
}

func pickOIDCUsername(c idTokenClaims) string {
	for _, s := range []string{c.PreferredUsername, c.Email, c.Name, c.Sub} {
		if s = strings.TrimSpace(s); s != "" {
			return s
		}
	}
	return "oidc-user"
}

func containsExact(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}

func sanitizeReturnTo(raw string) string {
	raw = strings.TrimSpace(raw)
	// Browsers drop tabs and newlines from URLs, so "/\t/evil.example" would become "//evil.example".
	if raw == "" || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || strings.ContainsRune(raw, '\\') ||
		strings.IndexFunc(raw, func(c rune) bool { return c < 0x20 || c == 0x7f }) >= 0 {
		return "/"
	}
	return raw
}

func postLogoutURL(redirectURL string) string {
	u, err := url.Parse(redirectURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host + "/"
}

func isHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	proto := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto"))
	if idx := strings.IndexByte(proto, ','); idx >= 0 {
		proto = strings.TrimSpace(proto[:idx])
	}
	return strings.EqualFold(proto, "https")
}

func randomURLToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func hashAdminToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// internalRewrite sends requests addressed to the issuer's public origin to an internal origin instead,
// telling the provider the public host through X-Forwarded-Host/Proto/Port.
type internalRewrite struct {
	public, internal *url.URL
	next             http.RoundTripper
}

func newInternalRewrite(issuer, internal string, next http.RoundTripper) (*internalRewrite, error) {
	pub, err := url.Parse(issuer)
	if err != nil || pub.Scheme == "" || pub.Host == "" {
		return nil, fmt.Errorf("invalid issuer %q", issuer)
	}
	in, err := url.Parse(internal)
	if err != nil || (in.Scheme != "http" && in.Scheme != "https") || in.Host == "" {
		return nil, fmt.Errorf("invalid internal URL %q", internal)
	}
	if next == nil {
		next = http.DefaultTransport
	}
	return &internalRewrite{public: pub, internal: in, next: next}, nil
}

func (t *internalRewrite) RoundTrip(req *http.Request) (*http.Response, error) {
	if !strings.EqualFold(req.URL.Scheme, t.public.Scheme) || !strings.EqualFold(req.URL.Host, t.public.Host) {
		return t.next.RoundTrip(req)
	}
	r := req.Clone(req.Context())
	r.URL.Scheme = t.internal.Scheme
	r.URL.Host = t.internal.Host
	r.Host = t.internal.Host
	r.Header.Set("X-Forwarded-Host", t.public.Host)
	r.Header.Set("X-Forwarded-Proto", t.public.Scheme)
	port := t.public.Port()
	if port == "" {
		port = map[string]string{"https": "443", "http": "80"}[strings.ToLower(t.public.Scheme)]
	}
	r.Header.Set("X-Forwarded-Port", port)
	return t.next.RoundTrip(r)
}
