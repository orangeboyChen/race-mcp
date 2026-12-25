package articles

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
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
	err = store.db.WithContext(t.Context()).Create(&subscriptionRecord{
		ID: "sub_fixture", Binding: events.binding, CallbackURL: "https://events.example.invalid/callback",
		Secret: []byte("fixture"), ActiveSince: time.Now().Add(-3 * time.Hour), ExpiresAt: time.Now().Add(time.Hour),
	}).Error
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
	var deliveries []deliveryRecord
	err = store.db.WithContext(t.Context()).Find(&deliveries).Error
	if err != nil || len(deliveries) != 1 || deliveries[0].ArticleID != "wechat:fresh" {
		t.Fatalf("historical replay or missing new image event: %+v %v", deliveries, err)
	}
	var payload struct {
		BodyStatus string `json:"body_status"`
	}
	if err := json.Unmarshal(deliveries[0].Payload, &payload); err != nil || payload.BodyStatus != "image_only" {
		t.Fatalf("new image event has incorrect body status: %+v %v", payload, err)
	}
}

func TestArticleImageLinksOverMCPHTTP(t *testing.T) {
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
		err := store.saveBody(t.Context(), item.ID, articlePage{images: []ArticleImage{{Index: 1, URL: fixtureImage, Alt: "Fixture map"}, {Index: 2, URL: secondImage}}}, "")
		if err != nil {
			t.Fatal(err)
		}
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "fixture-server", Version: "1"}, nil)
	AddTool(server, store, cfg)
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
	tools, err := session.ListTools(t.Context(), nil)
	if err != nil || len(tools.Tools) != 1 || tools.Tools[0].Name != "list_recent_articles" {
		t.Fatalf("unexpected article tool list: %+v %v", tools, err)
	}
	for _, arguments := range []map[string]any{{}, {"id": "wechat:image"}} {
		listed := call("list_recent_articles", arguments)
		jsonBody, err := json.Marshal(listed.StructuredContent)
		var metadata recentResult
		if err == nil {
			err = json.Unmarshal(jsonBody, &metadata)
		}
		if err != nil || listed.IsError || len(metadata.Articles) != 1 {
			t.Fatalf("query did not return one retained configured article: %s %v", jsonBody, err)
		}
		a := metadata.Articles[0]
		if a.ID != "wechat:image" || a.BodyStatus != "image_only" || a.Body != "" || len(a.Images) != 2 ||
			a.Images[0].Index != 1 || a.Images[0].URL != fixtureImage || a.Images[0].Alt != "Fixture map" ||
			a.Images[1].Index != 2 || a.Images[1].URL != secondImage {
			t.Fatalf("query did not return ordered original links: %s", jsonBody)
		}
		for _, content := range listed.Content {
			if _, ok := content.(*mcp.TextContent); !ok {
				t.Fatal("list returned embedded media instead of links")
			}
		}
	}
}
