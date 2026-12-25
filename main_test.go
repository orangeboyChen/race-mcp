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
	"github.com/orangeboyChen/race-mcp/internal/articles"
	"github.com/orangeboyChen/race-mcp/internal/races"
	"github.com/orangeboyChen/race-mcp/internal/testdb"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestConfig(t *testing.T) {
	for _, test := range []struct {
		env   map[string]string
		valid bool
	}{
		{map[string]string{}, false}, {map[string]string{"MCP_BEARER_TOKEN": "fixture"}, true},
		{map[string]string{"MCP_BEARER_TOKEN": "fixture", "SOURCE_ENABLED": "wat"}, false},
		{map[string]string{"MCP_BEARER_TOKEN": "fixture", "CACHE_TTL": "1m"}, false},
		{map[string]string{"MCP_BEARER_TOKEN": "fixture", "SOURCE_ENABLED": "true", "DATABASE_URL": "unused"}, true},
		{map[string]string{"MCP_BEARER_TOKEN": "fixture", "MCP_EVENTS_ENABLED": "true"}, false},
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
func (fixtureProvider) List(context.Context, int) ([]races.Race, error) {
	return []races.Race{{ID: "calendar:1", Name: "Synthetic Race", Province: "广东", RegistrationStatus: "open", SourceURL: "https://source.example/race/1", FetchedAt: time.Now()}}, nil
}
func (p fixtureProvider) Get(ctx context.Context, _ string) (races.Race, error) {
	rows, e := p.List(ctx, 0)
	return rows[0], e
}

type bearerTransport struct{}

func (bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer fixture")
	return http.DefaultTransport.RoundTrip(r)
}
func TestMCPOverHTTP(t *testing.T) {
	h, s := handler(config{BearerToken: "fixture"}, nil, nil)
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
	if err != nil || len(listed.Tools) != 2 {
		t.Fatalf("tools: %+v %v", listed, err)
	}
	for _, name := range []string{"search_races", "get_race"} {
		args := map[string]any{}
		if name == "get_race" {
			args["id"] = "calendar:1"
		}
		result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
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

func TestMCPRequiresBearerKey(t *testing.T) {
	h, _ := handler(config{BearerToken: "fixture"}, nil, nil)
	for _, keys := range [][]string{nil, {"Bearer wrong"}, {"Bearer fixture", "Bearer fixture"}} {
		r := httptest.NewRequest("POST", "/mcp", nil)
		for _, key := range keys {
			r.Header.Add("Authorization", key)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("unexpected HTTP status %d", w.Code)
		}
	}
}

func TestArticleMCPOverHTTPWithPostgreSQL(t *testing.T) {
	dsn := testdb.URL(t)
	cfg, err := fromEnv(func(key string) string {
		return map[string]string{
			"MCP_BEARER_TOKEN":   "fixture",
			"RACE_DATABASE_URL":  dsn,
			"WX_RANK_TOKEN":      "synthetic",
			"WX_RANK_ACCOUNTS":   "gh_fixture",
			"MCP_EVENTS_ENABLED": "true",
		}[key]
	})
	if err != nil {
		t.Fatal(err)
	}
	store, err := articles.Open(t.Context(), cfg.Articles.DatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	connection, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	err = db.WithContext(t.Context()).Table("race_mcp_articles").Create(map[string]any{
		"id": "wechat:fixture", "account": "gh_fixture", "title": "Synthetic fixture title",
		"author": "Fixture Author", "publisher": "Fixture Publisher", "publisher_id": "gh_fixture",
		"body": "Fixture body", "url": "https://mp.weixin.qq.com/s/SyntheticFixture",
		"published_at": time.Now().Add(-time.Hour), "body_fetched_at": time.Now(),
		"push_biz": "FixtureBiz", "push_mid": "42", "article_index": 2,
	}).Error
	if err != nil {
		t.Fatal(err)
	}

	// The production run path starts the HTTP listener, migrates and launches
	// the collector. Keep its schedule empty here to avoid any live requests.
	cfg.Articles.Minutes = nil
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Listen = listener.Addr().String()
	listener.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	var runErr error
	go func() {
		defer close(done)
		runErr = run(ctx, cfg)
	}()
	defer func() {
		cancel()
		<-done
		if runErr != nil {
			t.Errorf("service stopped: %v", runErr)
		}
	}()
	base := "http://" + cfg.Listen
	deadline := time.Now().Add(3 * time.Second)
	for {
		ready, err := http.Get(base + "/readyz")
		if err == nil {
			ready.Body.Close()
			if ready.StatusCode == http.StatusNoContent {
				break
			}
		}
		select {
		case <-done:
			t.Fatal("service exited before becoming ready")
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("service did not become ready")
		}
		time.Sleep(10 * time.Millisecond)
	}
	bad, err := http.Get(base + "/mcp")
	if err != nil {
		t.Fatal(err)
	}
	bad.Body.Close()
	if bad.StatusCode != http.StatusUnauthorized {
		t.Fatalf("article MCP did not enforce existing API-key auth: %d", bad.StatusCode)
	}
	req, err := http.NewRequestWithContext(t.Context(), "POST", base+"/mcp",
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"events/list","params":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	clientHTTP := &http.Client{Transport: bearerTransport{}}
	eventResponse, err := clientHTTP.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var eventDefinitions struct {
		Result struct{ Events []struct{ Name string } }
	}
	err = json.NewDecoder(eventResponse.Body).Decode(&eventDefinitions)
	eventResponse.Body.Close()
	if err != nil || eventResponse.StatusCode != http.StatusOK || len(eventDefinitions.Result.Events) != 1 ||
		eventDefinitions.Result.Events[0].Name != "article.created" {
		t.Fatalf("article events missing from the production handler: %+v %v", eventDefinitions, err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "fixture", Version: "1"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: base + "/mcp", HTTPClient: clientHTTP,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	tools, err := session.ListTools(t.Context(), nil)
	if err != nil || len(tools.Tools) != 3 {
		t.Fatalf("expected three tools: %+v %v", tools, err)
	}
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "list_recent_articles", Arguments: map[string]any{}})
	if err != nil || result.IsError {
		t.Fatalf("unexpected tool result: %+v %v", result, err)
	}
	data, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var output struct {
		Articles []articles.Article `json:"articles"`
		Warnings []string           `json:"warnings"`
	}
	if err := json.Unmarshal(data, &output); err != nil {
		t.Fatal(err)
	}
	if len(output.Articles) != 1 || len(output.Warnings) < 2 {
		t.Fatalf("unexpected output: %s", data)
	}
	a := output.Articles[0]
	if a.Author != "Fixture Author" || a.Publisher != "Fixture Publisher" || a.PublisherID != "gh_fixture" || a.Title != "Synthetic fixture title" ||
		a.Body != "Fixture body" || a.BodyStatus != "available" || a.PublishedAt.IsZero() || a.ArticleIndex != 2 ||
		a.URL != "https://mp.weixin.qq.com/s/SyntheticFixture" {
		t.Fatalf("unexpected article: %+v", a)
	}
}
