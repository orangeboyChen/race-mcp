package mcpsidecar

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/auth"
)

func TestBridgeAndDirectKey(t *testing.T) {
	env := map[string]string{"MCP_SIDECAR_UPSTREAM_TOKEN": strings.Repeat("a", 32), "MCP_SIDECAR_PRINCIPAL": "local:owner"}
	read := func(k string) string { return env[k] }
	cfg, err := FromEnv(read)
	if err != nil || !cfg.Enabled() {
		t.Fatalf("load sidecar configuration: %v", err)
	}
	id := strings.Repeat("g", 43)
	for _, tc := range []struct {
		name, secret, principal, grantID, bearer, want string
		duplicate                                      bool
	}{
		{name: "OAuth", secret: env["MCP_SIDECAR_UPSTREAM_TOKEN"], principal: "local:owner", grantID: id, want: "sidecar:" + id},
		{name: "forged", secret: strings.Repeat("z", 32), principal: "local:owner", grantID: id},
		{name: "other owner", secret: env["MCP_SIDECAR_UPSTREAM_TOKEN"], principal: "local:other", grantID: id},
		{name: "malformed grant", secret: env["MCP_SIDECAR_UPSTREAM_TOKEN"], principal: "local:owner", grantID: "invalid"},
		{name: "duplicate", secret: env["MCP_SIDECAR_UPSTREAM_TOKEN"], principal: "local:owner", grantID: id, duplicate: true},
		{name: "direct", bearer: "Bearer business-fixture", want: "static-bearer"},
		{name: "bad direct", bearer: "Bearer wrong"},
		{name: "mixed", secret: env["MCP_SIDECAR_UPSTREAM_TOKEN"], principal: "local:owner", grantID: id, bearer: "Bearer wrong"},
		{name: "anonymous"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("POST", "/mcp", nil)
			for k, v := range map[string]string{tokenHeader: tc.secret, principalHeader: tc.principal, grantHeader: tc.grantID, "Authorization": tc.bearer} {
				if v != "" {
					req.Header.Set(k, v)
				}
			}
			if tc.duplicate {
				req.Header.Add(grantHeader, id)
			}
			rec := httptest.NewRecorder()
			cfg.Protect("business-fixture", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				info := auth.TokenInfoFromContext(r.Context())
				if tc.want == "" || info == nil || info.UserID != tc.want || r.Header.Get("Authorization") != "" || r.Header.Get(tokenHeader) != "" || r.Header.Get(grantHeader) != "" {
					t.Errorf("unexpected authenticated request with identity %+v", info)
				}
				w.WriteHeader(http.StatusNoContent)
			})).ServeHTTP(rec, req)
			if (rec.Code == http.StatusNoContent) != (tc.want != "") {
				t.Fatalf("unexpected HTTP status %d", rec.Code)
			}
		})
	}
	if err := cfg.CheckKey(env["MCP_SIDECAR_UPSTREAM_TOKEN"]); err == nil {
		t.Fatal("sidecar token reused as business key")
	}
	delete(env, "MCP_SIDECAR_PRINCIPAL")
	if _, err := FromEnv(read); err == nil {
		t.Fatal("sidecar principal must be explicitly set")
	}
}
