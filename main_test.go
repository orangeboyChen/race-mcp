package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/orangeboyChen/race-mcp/internal/mcpoauth"
	"github.com/orangeboyChen/race-mcp/internal/races"
)

func TestConfig(t *testing.T) {
	for _, test := range []struct {
		env   map[string]string
		valid bool
	}{
		{map[string]string{}, false}, {map[string]string{"MCP_BEARER_TOKEN": "fixture"}, true},
		{map[string]string{"MCP_BEARER_TOKEN": "fixture", "SOURCE_ENABLED": "wat"}, false},
		{map[string]string{"MCP_BEARER_TOKEN": "fixture", "CACHE_TTL": "1m"}, false},
		{map[string]string{"MCP_BEARER_TOKEN": "fixture", "POLL_INTERVAL": "30m"}, false},
		{map[string]string{"MCP_BEARER_TOKEN": "fixture", "SOURCE_ENABLED": "true", "DATABASE_URL": "fixture", "POLL_INTERVAL": "30m"}, true},
		{map[string]string{"OAUTH_ISSUER": "https://id.example", "OAUTH_CLIENT_ID": "fixture", "OAUTH_CLIENT_SECRET": "fixture", "OAUTH_ALLOWED_EMAIL": "owner@example.com", "MCP_PUBLIC_ORIGIN": "https://races.example", "DATABASE_URL": "fixture"}, true},
	} {
		_, err := fromEnv(func(k string) string { return test.env[k] })
		if (err == nil) != test.valid {
			t.Fatalf("config %v: %v", test.env, err)
		}
	}
}

func TestGracefulShutdownWaitsForHandlers(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	started := make(chan struct{})
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	shutdownStarted := make(chan struct{})
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { close(started); <-release; w.WriteHeader(204) })}
	server.RegisterOnShutdown(func() { close(shutdownStarted) })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- serve(ctx, server, listener) }()
	requestDone := make(chan error, 1)
	go func() {
		response, err := http.Get("http://" + listener.Addr().String())
		if err == nil {
			response.Body.Close()
		}
		requestDone <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not start")
	}
	cancel()
	select {
	case <-shutdownStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not start")
	}
	select {
	case err := <-done:
		t.Fatalf("shutdown returned before active handler: %v", err)
	default:
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not finish")
	}
	if err := <-requestDone; err != nil {
		t.Fatal(err)
	}
}

type fixtureProvider struct{}

func (fixtureProvider) Name() string { return "calendar" }
func (fixtureProvider) List(context.Context) ([]races.Race, error) {
	return []races.Race{{ID: "calendar:1", Name: "Synthetic Race", Province: "广东", RegistrationStatus: "open", SourceURL: "https://source.example/race/1", FetchedAt: time.Now()}}, nil
}
func (p fixtureProvider) Get(ctx context.Context, _ string) (races.Race, error) {
	rows, e := p.List(ctx)
	return rows[0], e
}

type bearerTransport struct{}

func (bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer fixture")
	return http.DefaultTransport.RoundTrip(r)
}
func TestMCPOverHTTP(t *testing.T) {
	h, s := handler(config{Auth: mcpoauth.Config{BearerToken: "fixture"}}, nil)
	s.Provider = fixtureProvider{}
	for _, path := range []string{"/healthz", "/readyz", "/mcp"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		want := 200
		if path == "/readyz" {
			want = 204
		}
		if path == "/mcp" {
			want = 401
		}
		if w.Code != want {
			t.Fatalf("%s: %d", path, w.Code)
		}
	}
	server := httptest.NewServer(h)
	defer server.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "fixture", Version: "1"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: server.URL + "/mcp", HTTPClient: &http.Client{Transport: bearerTransport{}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	listed, err := session.ListTools(t.Context(), nil)
	if err != nil || len(listed.Tools) != 3 {
		t.Fatalf("tools: %+v %v", listed, err)
	}
	for _, name := range []string{"search_races", "get_race", "list_registration_changes"} {
		args := map[string]any{}
		if name == "get_race" {
			args["id"] = "calendar:1"
		}
		result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		if name == "list_registration_changes" {
			if !result.IsError {
				t.Fatal("history without DB succeeded")
			}
			continue
		}
		if result.IsError {
			t.Fatalf("%s: %+v", name, result)
		}
		raw, _ := json.Marshal(result)
		if !strings.Contains(string(raw), "Synthetic Race") || !strings.Contains(string(raw), "warnings") {
			t.Fatal(string(raw))
		}
	}
	request, _ := http.NewRequest("POST", server.URL+"/mcp", io.NopCloser(strings.NewReader(`{}`)))
	request.Header.Set("Authorization", "Bearer wrong")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != 401 {
		t.Fatal(response.StatusCode)
	}
}
