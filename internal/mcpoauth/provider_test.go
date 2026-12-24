package mcpoauth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"golang.org/x/oauth2"
)

func TestProviderDiscovery(t *testing.T) {
	const issuer = "https://accounts.example/tenant/"
	doc := map[string]any{
		"issuer":                                issuer,
		"authorization_endpoint":                "https://login.example/authorize",
		"token_endpoint":                        issuer + "exchange",
		"jwks_uri":                              issuer + "public-keys",
		"token_endpoint_auth_methods_supported": []string{"client_secret_post"},
		"code_challenge_methods_supported":      []string{"S256"},
	}
	cfg := Config{Issuer: issuer, ClientID: "example", Transport: metadataTransport(func(r *http.Request) *http.Response {
		if r.URL.String() != issuer+".well-known/openid-configuration" {
			t.Fatal(r.URL)
		}
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(doc)
		return w.Result()
	})}
	discover := func() *provider { return cfg.newServer("https://mcp.example", nil).discoverProvider(t.Context()) }
	p := discover()
	if p == nil || p.oauth.Endpoint.AuthStyle != oauth2.AuthStyleInParams || p.oauth.Endpoint.AuthURL != doc["authorization_endpoint"] {
		t.Fatal("invalid issuer or auth method")
	}
	for key, invalid := range map[string]any{
		"issuer":                                "https://other.example/",
		"authorization_endpoint":                "http://insecure.example",
		"token_endpoint":                        "https://user@login.example/exchange",
		"jwks_uri":                              "https://login.example/keys#frag",
		"userinfo_endpoint":                     "http://insecure.example/profile",
		"code_challenge_methods_supported":      []string{"plain"},
		"token_endpoint_auth_methods_supported": []string{"none"},
	} {
		before := doc[key]
		doc[key] = invalid
		if discover() != nil {
			t.Fatal("invalid metadata accepted", key)
		}
		doc[key] = before
	}
}

func TestOptionalProvider(t *testing.T) {
	env := map[string]string{}
	read := func() Config { return FromEnv(func(k string) string { return env[k] }) }
	if c := read(); c.Enabled() || c.Validate("") == nil {
		t.Fatal("empty config must reject anonymous MCP")
	}
	for _, k := range []string{"OAUTH_ISSUER", "OAUTH_CLIENT_ID", "OAUTH_CLIENT_SECRET", "OAUTH_ALLOWED_EMAIL"} {
		env[k] = "value"
		if c := read(); !c.Enabled() || c.Validate("https://mcp.example") == nil {
			t.Fatalf("%s alone should fail startup", k)
		}
		delete(env, k)
	}
}
