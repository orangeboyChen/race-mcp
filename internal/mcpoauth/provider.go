package mcpoauth

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

func FromEnv(env func(string) string) Config {
	get := func(k string) string { return strings.TrimSpace(env(k)) }
	return Config{
		Issuer: get("OAUTH_ISSUER"), ClientID: get("OAUTH_CLIENT_ID"),
		ClientSecret: get("OAUTH_CLIENT_SECRET"), Email: get("OAUTH_ALLOWED_EMAIL"),
		BearerToken: get("MCP_BEARER_TOKEN"),
	}
}

type provider struct {
	oauth    oauth2.Config
	verifier *oidc.IDTokenVerifier
	userinfo string
}

type providerCache struct {
	mu      sync.Mutex
	current *provider
	expires time.Time
}

func secureEndpoint(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && !strings.Contains(raw, "#")
}

// Discover on login so an upstream outage does not block unrelated endpoints.
func (s *server) discoverProvider(ctx context.Context) *provider {
	cache := &s.providers
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if time.Now().Before(cache.expires) {
		return cache.current
	}
	ctx = oidc.ClientContext(ctx, s.client)
	p, err := oidc.NewProvider(ctx, s.issuer)
	if err != nil {
		return nil
	}
	var doc struct {
		Keys    string   `json:"jwks_uri"`
		Methods []string `json:"token_endpoint_auth_methods_supported"`
		PKCE    []string `json:"code_challenge_methods_supported"`
	}
	cfg := s.upstream
	cfg.Endpoint = p.Endpoint()
	if p.Claims(&doc) != nil || !secureEndpoint(doc.Keys) || !secureEndpoint(cfg.Endpoint.AuthURL) || !secureEndpoint(cfg.Endpoint.TokenURL) ||
		(p.UserInfoEndpoint() != "" && !secureEndpoint(p.UserInfoEndpoint())) ||
		(doc.PKCE != nil && !slices.Contains(doc.PKCE, "S256")) {
		return nil
	}
	switch {
	case doc.Methods == nil || slices.Contains(doc.Methods, "client_secret_basic"):
		cfg.Endpoint.AuthStyle = oauth2.AuthStyleInHeader
	case slices.Contains(doc.Methods, "client_secret_post"):
		cfg.Endpoint.AuthStyle = oauth2.AuthStyleInParams
	default:
		return nil
	}
	cache.current = &provider{cfg, p.VerifierContext(ctx, &oidc.Config{ClientID: cfg.ClientID}), p.UserInfoEndpoint()}
	cache.expires = time.Now().Add(time.Hour)
	return cache.current
}

func (s *server) owner(ctx context.Context, code, verifier, nonce string) bool {
	p := s.discoverProvider(ctx)
	if p == nil {
		return false
	}
	ctx = oidc.ClientContext(ctx, s.client)
	token, err := p.oauth.Exchange(ctx, code, oauth2.VerifierOption(verifier))
	if err != nil {
		return false
	}
	raw, _ := token.Extra("id_token").(string)
	id, err := p.verifier.Verify(ctx, raw)
	if err != nil || id.Subject == "" || id.Nonce != nonce {
		return false
	}
	var claims struct {
		Subject         string `json:"sub"`
		Email           string `json:"email"`
		Verified        *bool  `json:"email_verified"`
		AuthorizedParty string `json:"azp"`
	}
	if id.Claims(&claims) != nil || ((len(id.Audience) > 1 || claims.AuthorizedParty != "") && claims.AuthorizedParty != p.oauth.ClientID) {
		return false
	}
	if claims.Email != "" && claims.Email != s.email || claims.Verified != nil && !*claims.Verified {
		return false
	}
	if claims.Email != "" && claims.Verified != nil {
		return true
	}
	if p.userinfo == "" {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.userinfo, nil)
	if err != nil {
		return false
	}
	token.SetAuthHeader(req)
	claims.Subject, claims.Email, claims.Verified = "", "", nil
	return s.readJSON(req, &claims) && claims.Subject == id.Subject && claims.Email == s.email && claims.Verified != nil && *claims.Verified
}
