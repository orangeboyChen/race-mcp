package articles

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/orangeboyChen/race-mcp/internal/testdb"
)

func TestArticleMediaBackfillAndNewImageEvent(t *testing.T) {
	dsn := testdb.URL(t)
	conn, err := pgx.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(t.Context())
	legacy := `CREATE TABLE race_mcp_article_migrations (version integer PRIMARY KEY);
		INSERT INTO race_mcp_article_migrations VALUES (1),(2),(3),(4),(5);` +
		schema + pushIdentitySchema + initialDiscoverySchema + eventsSchema + publisherIdentitySchema
	if _, err := conn.Exec(t.Context(), legacy, pgx.QueryExecModeSimpleProtocol); err != nil {
		t.Fatal(err)
	}
	_, err = conn.Exec(t.Context(), `INSERT INTO race_mcp_articles
		(id,account,title,url,published_at,body,body_fetched_at,body_failures,next_body_attempt) VALUES
		('wechat:failed','gh_fixture','Failed','https://mp.weixin.qq.com/s/Failed',now()-interval '2 hours','',NULL,6,now()+interval '1 day'),
		('wechat:end','gh_fixture','End','https://mp.weixin.qq.com/s/End',now()-interval '2 hours','- THE END -',now(),0,now()),
		('wechat:cached','gh_fixture','Cached','https://mp.weixin.qq.com/s/Cached',now()-interval '2 hours','Prior readable text',now(),0,now())`)
	if err != nil {
		t.Fatal(err)
	}

	store := openFixture(t, dsn)
	cfg := Config{Accounts: []string{"gh_fixture"}, Retention: 24 * time.Hour, MaxPages: 1}
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	events := NewEvents(EventConfig{Enabled: true}, cfg, store, "fixture-key", logger)
	_, err = conn.Exec(t.Context(), `INSERT INTO race_mcp_article_subscriptions (id,binding,callback_url,secret,active_since,expires_at)
		VALUES ('sub_fixture',$1,'https://events.example.invalid/callback','fixture',now()-interval '3 hours',now()+interval '1 hour')`, events.binding)
	if err != nil {
		t.Fatal(err)
	}
	initial, err := store.recent(t.Context(), cfg, recentInput{ID: "wechat:end"}, time.Now())
	if err != nil || len(initial.Articles) != 1 || initial.Articles[0].BodyStatus != "pending" || initial.Articles[0].Body != "" {
		t.Fatalf("old ending marker treated as readable text: %+v %v", initial, err)
	}
	if _, err := store.savePage(t.Context(), []Article{
		{ID: "wechat:fresh", Account: "gh_fixture", Title: "Fresh image-only notice",
			URL: "https://mp.weixin.qq.com/s/Fresh", PublishedAt: time.Now().Add(-time.Minute)},
	}); err != nil {
		t.Fatal(err)
	}
	collector := NewCollector(cfg, store, logger, events)
	collector.sources.list.Transport = fixtureTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("media backfill must not call paid discovery")
		return nil, nil
	})
	var visits []string
	collector.sources.body.Transport = fixtureTransport(func(r *http.Request) (*http.Response, error) {
		visits = append(visits, r.URL.Path)
		if r.URL.Path == "/s/Cached" {
			return fixtureResponse(503, "text/html", "synthetic provider secret in response"), nil
		}
		return fixtureResponse(200, "text/html", fixtureHTMLImageOnly), nil
	})
	collector.fetchMissing(t.Context())
	collector.fetchMissing(t.Context())
	text := logs.String()
	if !strings.Contains(text, "level=ERROR") || !strings.Contains(text, "public article body unavailable") ||
		!strings.Contains(text, "upstream HTTP status 503") || !strings.Contains(text, "attempt=1 backfill=true") ||
		strings.Contains(text, "provider secret") || strings.Contains(text, "mp.weixin.qq.com") {
		t.Fatalf("missing or unsafe article failure log: %s", text)
	}
	if len(visits) != 4 || visits[0] != "/s/Fresh" {
		t.Fatalf("new article was not prioritized or completed rows were retried: %v", visits)
	}
	recent, err := store.recent(t.Context(), cfg, recentInput{}, time.Now())
	if err != nil || len(recent.Articles) != 4 {
		t.Fatalf("articles missing after backfill: %+v %v", recent, err)
	}
	for _, article := range recent.Articles {
		if article.ID == "wechat:cached" {
			if article.Body != "Prior readable text" || article.BodyStatus != "available" {
				t.Fatalf("failed refetch discarded cached content: %+v", article)
			}
		} else if article.BodyStatus != "image_only" || article.Body != "" ||
			len(article.Images) != 1 || article.Images[0].URL != fixtureImage {
			t.Fatalf("image-only article not recovered: %+v", article)
		}
	}
	var count int
	var latest, status string
	err = conn.QueryRow(t.Context(), `SELECT count(*), max(article_id), max(payload->>'body_status') FROM race_mcp_article_deliveries`).Scan(&count, &latest, &status)
	if err != nil || count != 1 || latest != "wechat:fresh" || status != "image_only" {
		t.Fatalf("historical replay or missing new image event: %d %q %q %v", count, latest, status, err)
	}
}

func TestArticleImageOverMCPHTTP(t *testing.T) {
	store := openFixture(t, testdb.URL(t))
	cfg := Config{Accounts: []string{"gh_fixture"}, Retention: 24 * time.Hour}
	now := time.Now()
	articles := []Article{
		{ID: "wechat:image", Account: cfg.Accounts[0], Title: "Fixture", URL: "https://mp.weixin.qq.com/s/Fixture", PublishedAt: now},
		{ID: "wechat:expired", Account: cfg.Accounts[0], Title: "Old", URL: "https://mp.weixin.qq.com/s/Old", PublishedAt: now.Add(-25 * time.Hour)},
		{ID: "wechat:other", Account: "gh_other", Title: "Other", URL: "https://mp.weixin.qq.com/s/Other", PublishedAt: now},
	}
	if _, err := store.savePage(t.Context(), articles); err != nil {
		t.Fatal(err)
	}
	for _, item := range articles {
		err := store.saveBody(t.Context(), item.ID, articlePage{images: []ArticleImage{{Index: 1, URL: fixtureImage, Alt: "Fixture map"}}}, "")
		if err != nil {
			t.Fatal(err)
		}
	}
	pngData := testPNG(t)
	var calls atomic.Int32
	mediaClient := newMediaClient()
	mediaClient.Transport = fixtureTransport(func(req *http.Request) (*http.Response, error) {
		attempt := calls.Add(1)
		if req.URL.String() != fixtureImage {
			t.Errorf("fetched a non-stored image %s", req.URL)
		}
		if attempt > 1 {
			return fixtureResponse(403, "text/html", "synthetic CDN secret in response"), nil
		}
		return fixtureResponse(200, "image/png", string(pngData)), nil
	})
	server := mcp.NewServer(&mcp.Implementation{Name: "fixture-server", Version: "1"}, nil)
	logs := make(chan string, 16)
	logger := slog.New(slog.NewTextHandler(logWriter(func(p []byte) (int, error) {
		logs <- string(p)
		return len(p), nil
	}), nil))
	addTools(server, store, cfg, mediaClient, logger)
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	protected := auth.RequireBearerToken(func(_ context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
		if token != "fixture" {
			return nil, auth.ErrInvalidToken
		}
		return &auth.TokenInfo{UserID: "api-key"}, nil
	}, &auth.RequireBearerTokenOptions{AllowMissingExpiration: true})(mcpHandler)
	httpServer := httptest.NewServer(protected)
	defer httpServer.Close()
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "fixture-client", Version: "1"}, nil)
	session, err := mcpClient.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: httpServer.URL,
		HTTPClient: &http.Client{Transport: fixtureTransport(func(req *http.Request) (*http.Response, error) {
			req.Header.Set("Authorization", "Bearer fixture")
			return http.DefaultTransport.RoundTrip(req)
		})}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	call := func(name string, arguments any) *mcp.CallToolResult {
		t.Helper()
		out, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: arguments})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	listed := call("list_recent_articles", map[string]any{"id": "wechat:image"})
	jsonBody, err := json.Marshal(listed.StructuredContent)
	var metadata recentResult
	if err == nil {
		err = json.Unmarshal(jsonBody, &metadata)
	}
	if err != nil || listed.IsError || len(metadata.Articles) != 1 || calls.Load() != 0 {
		t.Fatalf("ordinary query did not return reference-only metadata: %s %v", jsonBody, err)
	}
	listedArticle := metadata.Articles[0]
	if listedArticle.BodyStatus != "image_only" || listedArticle.Body != "" || len(listedArticle.Images) != 1 ||
		listedArticle.Images[0].Index != 1 || listedArticle.Images[0].URL != fixtureImage || strings.Contains(string(jsonBody), "iVBOR") {
		t.Fatalf("invalid image references in ordinary query: %s", jsonBody)
	}

	for _, input := range []map[string]any{
		{"id": "wechat:expired", "index": 1},
		{"id": "wechat:other", "index": 1},
		{"id": "wechat:image", "index": 2},
		{"id": "wechat:image", "index": 0},
		{"id": "https://example.invalid/", "index": 1},
	} {
		if result := call("get_article_image", input); !result.IsError || calls.Load() != 0 {
			t.Fatalf("unavailable image input unexpectedly reached CDN: %+v, count %d", input, calls.Load())
		}
	}
	result := call("get_article_image", map[string]any{"id": "wechat:image", "index": 1})
	if result.IsError || len(result.Content) != 1 || result.StructuredContent != nil || calls.Load() != 1 {
		t.Fatalf("wrong image response: %+v", result)
	}
	image, ok := result.Content[0].(*mcp.ImageContent)
	if !ok || image.MIMEType != "image/png" || !bytes.Equal(image.Data, pngData) {
		t.Fatalf("image was not delivered in a native MCP content block")
	}
	if failure := call("get_article_image", map[string]any{"id": "wechat:image", "index": 1}); !failure.IsError {
		t.Fatal("CDN error did not surface as an MCP tool error")
	}
	logged := false
	close(logs)
	for line := range logs {
		if strings.Contains(line, "MCP article image fetch failed") {
			logged = strings.Contains(line, "level=ERROR") && strings.Contains(line, "upstream HTTP status 403") &&
				strings.Contains(line, "article_id=wechat:image")
		}
		if strings.Contains(line, fixtureImage) || strings.Contains(line, "CDN secret") {
			t.Fatalf("image diagnostics leaked source content: %s", line)
		}
	}
	if !logged {
		t.Fatal("image HTTP failure was not recorded at error level")
	}
}

type logWriter func([]byte) (int, error)

func (w logWriter) Write(p []byte) (int, error) { return w(p) }
