// Package mcpoauth authenticates clients of Race MCP clients.
package mcpoauth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"net/mail"
	"net/url"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"golang.org/x/oauth2"
	"gorm.io/gorm"
)

const (
	metadataPath = "/.well-known/oauth-protected-resource"
	authPath     = "/.idp/auth"
	tokenPath    = "/.idp/token"
	callbackPath = "/.auth/oidc/callback"
)

type Config struct {
	Issuer, ClientID, ClientSecret, Email string
	BearerToken                           string
	Transport                             http.RoundTripper
}

func (c Config) Enabled() bool {
	return c.Issuer != "" || c.ClientID != "" || c.ClientSecret != "" || c.Email != ""
}

func (c Config) Validate(origin string) error {
	if !c.Enabled() {
		if c.BearerToken == "" {
			return errors.New("configure MCP_BEARER_TOKEN or OAuth; anonymous access is disabled")
		}
		return nil
	}
	email, err := mail.ParseAddress(c.Email)
	if err != nil || email.Address != c.Email || c.ClientID == "" || c.ClientSecret == "" {
		return errors.New("set OAUTH_CLIENT_ID, OAUTH_CLIENT_SECRET and one exact OAUTH_ALLOWED_EMAIL")
	}
	for _, raw := range []string{c.Issuer, origin} {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") ||
			(raw == origin && u.EscapedPath() != "" && u.EscapedPath() != "/") {
			return errors.New("MCP requires an HTTPS OAUTH_ISSUER and an HTTPS origin in MCP_PUBLIC_ORIGIN")
		}
	}
	return nil
}

type server struct {
	origin, issuer, email, binding string
	upstream                       oauth2.Config
	providers                      providerCache
	client                         *http.Client
	db                             *gorm.DB
}

func (c Config) newServer(origin string, db *gorm.DB) *server {
	origin = strings.TrimSuffix(origin, "/")
	issuer := c.Issuer
	return &server{
		origin: origin, issuer: issuer, email: c.Email, db: db,
		binding: digest(strings.Join([]string{origin, issuer, c.ClientID, c.ClientSecret, c.Email}, "\x00")),
		client: &http.Client{
			Transport: c.Transport, Timeout: 8 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		upstream: oauth2.Config{
			ClientID: c.ClientID, ClientSecret: c.ClientSecret, RedirectURL: origin + callbackPath,
			Scopes: []string{"openid", "email"},
		},
	}
}

// EventBinding identifies the current single-owner OAuth configuration.
func (c Config) EventBinding(origin string) string {
	return c.newServer(origin, nil).binding
}

func (c Config) Mount(mux *http.ServeMux, origin string, db *gorm.DB, handler http.Handler) {
	if !c.Enabled() {
		handler = c.protect(handler, nil, "")
		mux.Handle("/mcp", private(handler.ServeHTTP))
		return
	}
	s := c.newServer(origin, db)
	resource := auth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
		Resource: s.origin + "/mcp", AuthorizationServers: []string{s.origin}, BearerMethodsSupported: []string{"header"},
	})
	mux.Handle(metadataPath, resource)
	mux.Handle(metadataPath+"/mcp", resource)
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", s.discovery)
	mux.Handle("GET "+authPath, private(s.authorize))
	mux.Handle("POST "+authPath, private(s.authorize))
	mux.Handle("GET "+callbackPath, private(s.callback))
	mux.Handle("POST "+tokenPath, private(s.token))
	protected := c.protect(handler, s.verify, s.origin+metadataPath+"/mcp")
	mux.Handle("/mcp", private(protected.ServeHTTP))
}

func (c Config) protect(handler http.Handler, oauth auth.TokenVerifier, metadataURL string) http.Handler {
	verify := oauth
	if c.BearerToken != "" {
		expected := sha256.Sum256([]byte(c.BearerToken))
		verify = func(ctx context.Context, token string, r *http.Request) (*auth.TokenInfo, error) {
			actual := sha256.Sum256([]byte(token))
			if subtle.ConstantTimeCompare(expected[:], actual[:]) == 1 {
				return &auth.TokenInfo{UserID: "static-bearer"}, nil
			}
			if oauth == nil {
				return nil, auth.ErrInvalidToken
			}
			return oauth(ctx, token, r)
		}
	}
	if verify == nil {
		verify = func(context.Context, string, *http.Request) (*auth.TokenInfo, error) {
			return nil, auth.ErrInvalidToken
		}
	}
	return auth.RequireBearerToken(verify, &auth.RequireBearerTokenOptions{
		ResourceMetadataURL:    metadataURL,
		AllowMissingExpiration: c.BearerToken != "",
	})(handler)
}

func private(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "same-origin")
		next(w, r)
	}
}

func (s *server) discovery(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                s.origin,
		"authorization_endpoint":                s.origin + authPath,
		"token_endpoint":                        s.origin + tokenPath,
		"client_id_metadata_document_supported": true,
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"token_endpoint_auth_methods_supported": []string{"none"},
		"code_challenge_methods_supported":      []string{"S256"},
	})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func (s *server) validParams(q url.Values) bool {
	for _, values := range q {
		if len(values) != 1 {
			return false
		}
	}
	return (!q.Has("resource") || q.Get("resource") == s.origin+"/mcp") && q.Get("scope") == ""
}

func (s *server) verify(ctx context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
	var grant Grant
	result := s.db.WithContext(ctx).Select("access_until", "hash").
		Where("kind = 'active' AND binding = ? AND access_hash = ? AND expires_at > ?", s.binding, digest(token), time.Now()).Take(&grant)
	if errors.Is(result.Error, gorm.ErrRecordNotFound) {
		return nil, auth.ErrInvalidToken
	}
	if result.Error != nil {
		return nil, errors.New("token store unavailable")
	}
	if grant.AccessUntil.IsZero() {
		return nil, auth.ErrInvalidToken
	}
	return &auth.TokenInfo{Expiration: grant.AccessUntil, UserID: s.binding, Extra: map[string]any{"grant": grant.Hash}}, nil
}
