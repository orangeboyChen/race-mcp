package mcpsidecar

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/auth"
)

type contextKey struct{}

func GrantFromContext(ctx context.Context) string {
	id, _ := ctx.Value(contextKey{}).(string)
	return id
}

// Protect accepts the app's bearer key or the sidecar's verified OAuth identity.
func (c Config) Protect(key string, next http.Handler) http.Handler {
	expected := sha256.Sum256([]byte(key))
	verified := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Del("Authorization")
		next.ServeHTTP(w, r)
	})
	protected := auth.RequireBearerToken(func(ctx context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
		if id := GrantFromContext(ctx); id != "" {
			return &auth.TokenInfo{UserID: "sidecar:" + id, Extra: map[string]any{"grant": id}}, nil
		}
		actual := sha256.Sum256([]byte(token))
		if key == "" || subtle.ConstantTimeCompare(actual[:], expected[:]) != 1 {
			return nil, auth.ErrInvalidToken
		}
		return &auth.TokenInfo{UserID: "static-bearer"}, nil
	}, &auth.RequireBearerTokenOptions{AllowMissingExpiration: true})(verified)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id := c.Grant(r)
		for name := range r.Header {
			if strings.HasPrefix(strings.ToLower(name), "mcp-auth-") {
				r.Header.Del(name)
			}
		}
		if id != "" {
			// The SDK's middleware requires a bearer value before it can attach
			// TokenInfo. Only a verified sidecar grant can set this context.
			r.Header.Set("Authorization", "Bearer sidecar")
			protected.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), contextKey{}, id)))
			return
		}
		if key == "" || len(r.Header.Values("Authorization")) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "Authentication required", http.StatusUnauthorized)
			return
		}
		protected.ServeHTTP(w, r)
	})
}
