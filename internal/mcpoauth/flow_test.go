package mcpoauth

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/orangeboyChen/race-mcp/internal/testdb"
	"golang.org/x/oauth2"
)

const (
	publicMCPOrigin = "https://workouts.example"
	chatID          = "https://chatgpt.com/oauth/fixture-app/client.json"
	chatRedirect    = "https://chatgpt.com/connector/oauth/fixture-app"
	providerOrigin  = "https://id.example/realms/owner"
	email           = "owner@example.com"
)

type oauthFixture struct {
	signing                          *ecdsa.PrivateKey
	nonce                            string
	wrongNonce, direct, wrongSubject bool
	t                                *testing.T
	config                           Config
	challenge, owner, metadata       string
	verified                         bool
}

func newOAuthFixture(t *testing.T) *oauthFixture {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	f := &oauthFixture{signing: key, t: t, owner: email, verified: true, metadata: chatID}
	f.config = Config{Issuer: providerOrigin, ClientID: "relay", ClientSecret: "fixture-secret", Email: email, Transport: f}
	return f
}

// Substitute only the two external HTTPS peers. Exercise the actual managed
// Relay mux, PostgreSQL grants and MCP SDK in the same process.
func (f *oauthFixture) RoundTrip(r *http.Request) (*http.Response, error) {
	var body any
	switch r.URL.String() {
	case providerOrigin + "/.well-known/openid-configuration":
		body = map[string]any{"issuer": providerOrigin, "authorization_endpoint": providerOrigin + "/protocol/openid-connect/auth", "token_endpoint": providerOrigin + "/protocol/openid-connect/token", "jwks_uri": providerOrigin + "/certs", "userinfo_endpoint": providerOrigin + "/profile", "id_token_signing_alg_values_supported": []string{"ES256"}}
	case providerOrigin + "/certs":
		body = jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &f.signing.PublicKey, Use: "sig", Algorithm: "ES256"}}}
	case chatID:
		body = map[string]any{
			"client_id": f.metadata, "redirect_uris": []string{chatRedirect},
			"token_endpoint_auth_method": "private_key_jwt", "token_endpoint_auth_methods_supported": []string{"none", "private_key_jwt"},
			"response_types": []string{"code"}, "grant_types": []string{"authorization_code", "refresh_token"},
		}
	case providerOrigin + "/protocol/openid-connect/token":
		user, secret, ok := r.BasicAuth()
		if !ok || user != "relay" || secret != "fixture-secret" || r.FormValue("code") != "provider-code" || r.FormValue("redirect_uri") != publicMCPOrigin+"/.auth/oidc/callback" || oauth2.S256ChallengeFromVerifier(r.FormValue("code_verifier")) != f.challenge {
			f.t.Fatal("invalid OIDC exchange")
		}
		signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: f.signing}, nil)
		if err != nil {
			f.t.Fatal(err)
		}
		claims := map[string]any{"iss": providerOrigin, "aud": f.config.ClientID, "exp": time.Now().Add(time.Minute).Unix(), "sub": "fixture", "nonce": f.nonce}
		if f.wrongNonce {
			claims["nonce"] = "wrong"
		}
		if f.direct {
			claims["email"], claims["email_verified"] = f.owner, f.verified
		}
		data, _ := json.Marshal(claims)
		signed, err := signer.Sign(data)
		if err != nil {
			f.t.Fatal(err)
		}
		id, err := signed.CompactSerialize()
		if err != nil {
			f.t.Fatal(err)
		}
		body = map[string]any{"id_token": id, "access_token": "provider-token", "token_type": "Bearer", "expires_in": 3600}
	case providerOrigin + "/profile":
		if r.Header.Get("Authorization") != "Bearer provider-token" {
			f.t.Fatal("missing OIDC token")
		}
		subject := "fixture"
		if f.wrongSubject {
			subject = "someone-else"
		}
		body = map[string]any{"sub": subject, "email": f.owner, "email_verified": f.verified}
	default:
		f.t.Fatalf("unexpected upstream URL %s", r.URL)
	}
	raw, _ := json.Marshal(body)
	w := httptest.NewRecorder()
	w.Header().Set("Content-Type", "application/json")
	w.Write(raw)
	return w.Result(), nil
}

func (f *oauthFixture) do(h http.Handler, r *http.Request, status int) *httptest.ResponseRecorder {
	f.t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != status {
		f.t.Fatalf("%s %s: got %d want %d: %s", r.Method, r.URL.Path, w.Code, status, w.Body)
	}
	return w
}

func oauthRequest(method, path string) *http.Request {
	r := httptest.NewRequest(method, publicMCPOrigin+path, nil)
	if method == "POST" {
		r.Header.Set("Origin", publicMCPOrigin)
	}
	return r
}

func authParams(verifier string) url.Values {
	return url.Values{"client_id": {chatID}, "response_type": {"code"}, "redirect_uri": {chatRedirect}, "state": {"client-state"},
		"code_challenge_method": {"S256"}, "code_challenge": {oauth2.S256ChallengeFromVerifier(verifier)}, "resource": {publicMCPOrigin + "/mcp"}}
}

func (f *oauthFixture) authorize(h http.Handler, verifier string, status int) string {
	path := "/.idp/auth?" + authParams(verifier).Encode()
	if !strings.Contains(f.do(h, oauthRequest("GET", path), 200).Body.String(), "race information") {
		f.t.Fatal("missing consent")
	}
	res := f.do(h, oauthRequest("POST", path), 303).Result()
	location, err := res.Location()
	if err != nil || location.Scheme+"://"+location.Host+location.Path != providerOrigin+"/protocol/openid-connect/auth" || location.Query().Get("code_challenge_method") != "S256" || location.Query().Get("state") == "" {
		f.t.Fatal("invalid OIDC redirect")
	}
	f.nonce = location.Query().Get("nonce")
	if f.nonce == "" {
		f.t.Fatal("missing nonce")
	}
	f.challenge = location.Query().Get("code_challenge")
	cookie := res.Cookies()[0]
	if !cookie.Secure || !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode {
		f.t.Fatal("insecure login cookie")
	}
	callback := "/.auth/oidc/callback?code=provider-code&state=" + location.Query().Get("state")
	f.do(h, oauthRequest("GET", callback), 400)
	r := oauthRequest("GET", callback)
	r.AddCookie(cookie)
	response := f.do(h, r, status)
	f.do(h, r, 400)
	if status != 302 {
		return ""
	}
	redirect, err := response.Result().Location()
	if err != nil || redirect.Scheme+"://"+redirect.Host+redirect.Path != chatRedirect || redirect.Query().Get("state") != "client-state" || redirect.Query().Get("code") == "" {
		f.t.Fatal("invalid ChatGPT callback")
	}
	return redirect.Query().Get("code")
}

func (f *oauthFixture) exchange(h http.Handler, q url.Values, status int) (string, string) {
	r := httptest.NewRequest("POST", "/.idp/token", strings.NewReader(q.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := f.do(h, r, status)
	if w.Header().Get("Cache-Control") != "no-store" {
		f.t.Fatal("cacheable token response")
	}
	if status != 200 {
		return "", ""
	}
	var result struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
	}
	if json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Access == "" || result.Refresh == "" {
		f.t.Fatal("missing tokens")
	}
	return result.Access, result.Refresh
}

func codeParams(code, verifier string) url.Values {
	return url.Values{"grant_type": {"authorization_code"}, "client_id": {chatID}, "code": {code}, "redirect_uri": {chatRedirect}, "resource": {publicMCPOrigin + "/mcp"}, "code_verifier": {verifier}}
}

func (f *oauthFixture) login(h http.Handler) string {
	verifier := oauth2.GenerateVerifier()
	access, _ := f.exchange(h, codeParams(f.authorize(h, verifier, 302), verifier), 200)
	return access
}

func TestOAuthFlow(t *testing.T) {
	db := testdb.Open(t, &Grant{})
	f := newOAuthFixture(t)
	f.config.BearerToken = "fixture-static"
	mount := func(cfg Config) http.Handler {
		mux := http.NewServeMux()
		cfg.Mount(mux, publicMCPOrigin, db, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
		return mux
	}
	h := mount(f.config)
	for _, path := range []string{"/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-authorization-server"} {
		if body := f.do(h, oauthRequest("GET", path), 200).Body.String(); !strings.Contains(body, publicMCPOrigin) {
			t.Fatal(body)
		}
	}
	reject := func(h http.Handler, token string) {
		r := oauthRequest("POST", "/mcp")
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		f.do(h, r, 401)
	}
	reject(h, "")
	reject(h, "provider-token")
	r := oauthRequest("POST", "/mcp")
	r.Header.Set("Authorization", "Bearer fixture-static")
	f.do(h, r, 204)
	verifier := oauth2.GenerateVerifier()
	for key, value := range map[string]string{"client_id": "https://evil.example/client.json", "redirect_uri": chatRedirect + "2", "code_challenge_method": "plain", "resource": "https://other.example/mcp", "scope": "write"} {
		q := authParams(verifier)
		q.Set(key, value)
		f.do(h, oauthRequest("POST", "/.idp/auth?"+q.Encode()), 400)
	}
	request := oauthRequest("POST", "/.idp/auth?"+authParams(verifier).Encode())
	request.Header.Set("Origin", "https://other.example")
	f.do(h, request, 403)
	f.owner = "other@example.com"
	f.authorize(h, verifier, 403)
	f.owner = email
	f.verified = false
	f.authorize(h, verifier, 403)
	f.verified = true
	f.wrongNonce = true
	f.authorize(h, verifier, 403)
	f.wrongNonce = false
	f.wrongSubject = true
	f.authorize(h, verifier, 403)
	f.wrongSubject = false
	f.direct = true
	code := f.authorize(h, verifier, 302)
	for key, value := range map[string]string{"code_verifier": oauth2.GenerateVerifier(), "redirect_uri": chatRedirect + "2", "client_secret": "fixture"} {
		q := codeParams(code, verifier)
		q.Set(key, value)
		f.exchange(h, q, 400)
	}
	q := codeParams(code, verifier)
	access, refresh := f.exchange(h, q, 200)
	f.exchange(h, q, 400)
	accept := func(h http.Handler, token string) {
		r := oauthRequest("POST", "/mcp")
		r.Header.Set("Authorization", "Bearer "+token)
		f.do(h, r, 204)
	}
	accept(h, access)
	reject(h, refresh)
	accept(mount(f.config), access)
	changed := f.config
	changed.Email = "changed@example.com"
	reject(mount(changed), access)
	q = url.Values{"client_id": {chatID}, "grant_type": {"refresh_token"}, "refresh_token": {refresh}, "resource": {publicMCPOrigin + "/mcp"}}
	next, rotated := f.exchange(h, q, 200)
	if next == access || rotated == refresh {
		t.Fatal("tokens not rotated")
	}
	reject(h, access)
	accept(h, next)
	f.exchange(h, q, 400)
	reject(h, next)
	q.Set("refresh_token", rotated)
	f.exchange(h, q, 400)
}
