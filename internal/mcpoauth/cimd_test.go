package mcpoauth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type metadataTransport func(*http.Request) *http.Response

func (fn metadataTransport) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r), nil }

func TestPublicClientMetadata(t *testing.T) {
	const id = "https://chatgpt.com/oauth/client.json"
	const redirect = "https://chatgpt.com/connector_platform_oauth_redirect"
	const valid = `{"client_id":"` + id + `","redirect_uris":["` + redirect + `"],"token_endpoint_auth_method":"none","response_types":["code"],"grant_types":["authorization_code"]}`
	body := valid

	c := Config{Issuer: "https://dex.example", ClientID: "relay", Email: "owner@example.com", ClientSecret: "fixture", Transport: metadataTransport(func(r *http.Request) *http.Response {
		if r.URL.String() != id {
			t.Fatalf("untrusted URL fetched: %s", r.URL)
		}
		w := httptest.NewRecorder()
		if body == "" {
			http.Redirect(w, r, "https://other.example", 302)
		} else {
			w.WriteString(body)
		}
		return w.Result()
	})}
	if c.Validate("http://relay.example") == nil {
		t.Fatal("accepted insecure origin")
	}
	s := c.newServer("https://relay.example", nil)
	if _, ok := s.clientMetadata(t.Context(), id); !ok {
		t.Fatal("valid public client rejected")
	}
	for _, bad := range []string{"http://chatgpt.com/oauth/client.json", id + "?query", id + "#fragment", "https://chatgpt.com@other.example/oauth/client.json", "https://chatgpt.com/oauth/%2e%2e/client.json"} {
		if callbackFor(bad) != "" {
			t.Fatalf("permitted invalid ID %s", bad)
		}
	}
	for _, body = range []string{"", valid + strings.Repeat(" ", 32<<10), strings.Replace(valid, redirect, "https://other.example", 1), strings.Replace(valid, "none", "private_key_jwt", 1)} {
		if _, ok := s.clientMetadata(t.Context(), id); ok {
			t.Fatal("invalid metadata accepted")
		}
	}
}
