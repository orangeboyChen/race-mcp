package mcpoauth

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/auth"
)

func TestStaticBearerWithoutOAuth(t *testing.T) {
	const token = "fixture-static-bearer"
	mux := http.NewServeMux()
	Config{BearerToken: token}.Mount(mux, "", nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info := auth.TokenInfoFromContext(r.Context())
		if info == nil || info.UserID == "" || info.Extra["grant"] != nil {
			t.Error("static credential should have its own identity and no OAuth grant")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	for _, test := range []struct {
		path, authorization string
		status              int
	}{
		{"/mcp", "", http.StatusUnauthorized},
		{"/mcp", "Bearer wrong", http.StatusUnauthorized},
		{"/mcp", "Basic " + token, http.StatusUnauthorized},
		{"/mcp", "Bearer " + token, http.StatusNoContent},
		{"/.well-known/oauth-authorization-server", "", http.StatusNotFound},
	} {
		request := httptest.NewRequest(http.MethodPost, test.path, nil)
		request.Header.Set("Authorization", test.authorization)
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, request)
		if response.Code != test.status {
			t.Errorf("%s: status %d, want %d", test.path, response.Code, test.status)
		}
	}
}
