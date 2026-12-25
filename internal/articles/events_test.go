package articles

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/orangeboyChen/race-mcp/internal/testdb"
	"golang.org/x/time/rate"
	"gorm.io/gorm"
)

func TestArticleEventNegotiationAndDelivery(t *testing.T) {
	dsn := testdb.URL(t)
	store, replica := openFixture(t, dsn), openFixture(t, dsn)
	const key = "synthetic-api-key"
	const endpoint = "https://events.example.invalid/callback"
	cfg, err := EventsFromEnv(func(name string) string {
		if name == "MCP_EVENTS_CALLBACK_HOST" {
			return "events.example.invalid"
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	articleCfg := Config{Accounts: []string{"fixture_handle"}, Retention: 24 * time.Hour}
	events := NewEvents(cfg, articleCfg, store, key, logger)
	peer := NewEvents(cfg, articleCfg, replica, key, logger)
	otherKey := NewEvents(cfg, articleCfg, replica, "rotated-upstream-key", logger)
	secret := []byte("synthetic-secret-for-callback-signing")
	eventReached := make(chan string, 4)
	failDelivery := make(chan struct{})
	var verifications, sent atomic.Int32
	events.client.Transport = fixtureTransport(func(r *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		id, stamp := r.Header.Get("Webhook-Id"), r.Header.Get("Webhook-Timestamp")
		mac := hmac.New(sha256.New, secret)
		mac.Write([]byte(id + "." + stamp + "."))
		mac.Write(raw)
		signature := "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
		if r.Method != "POST" || r.URL.Scheme != "https" || r.URL.Host != "events.example.invalid" ||
			r.Header.Get("Authorization") != "" || r.Header.Get("Webhook-Signature") != signature ||
			r.Header.Get("X-MCP-Subscription-Id") == "" || id == "" || stamp == "" {
			t.Errorf("invalid callback transport or signature")
		}
		var message struct {
			Type, Challenge, EventID, Name string
			Timestamp                      time.Time
			Data                           map[string]string
		}
		if err := json.Unmarshal(raw, &message); err != nil {
			return nil, err
		}
		switch message.Type {
		case "verification":
			verifications.Add(1)
			switch r.URL.Path {
			case "/bad":
				return fixtureResponse(200, "application/json", `{"challenge":"mismatch"}`), nil
			case "/redirect":
				res := fixtureResponse(307, "application/json", "")
				res.Header.Set("Location", endpoint)
				return res, nil
			}
			return fixtureResponse(200, "application/json", fmt.Sprintf(`{"challenge":%q}`, message.Challenge)), nil
		default:
			if message.Name != articleCreated || message.EventID != id || message.Timestamp.IsZero() ||
				message.Data["article_id"] != "wechat:current" || message.Data["account"] != "fixture_handle" ||
				message.Data["publisher_id"] != "gh_fixture" || message.Data["publisher"] != "Fixture Publisher" ||
				message.Data["title"] != "Readable fixture" || message.Data["published_at"] == "" ||
				message.Data["source_url"] != "https://mp.weixin.qq.com/s/Fixture" || message.Data["body_status"] != "available" || len(message.Data) != 8 {
				t.Errorf("invalid article event %+v", message)
			}
			eventReached <- id
			if sent.Add(1) == 1 {
				<-failDelivery
				return fixtureResponse(502, "application/json", "{}"), nil
			}
			return fixtureResponse(204, "application/json", ""), nil
		}
	})
	peer.client = events.client
	otherKey.client = events.client

	mcpServer := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	AddTool(mcpServer, store, articleCfg)
	streamable := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return mcpServer },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	protected := auth.RequireBearerToken(func(_ context.Context, value string, _ *http.Request) (*auth.TokenInfo, error) {
		if value != key {
			return nil, auth.ErrInvalidToken
		}
		return &auth.TokenInfo{UserID: "api-key"}, nil
	}, &auth.RequireBearerTokenOptions{AllowMissingExpiration: true})(events.Wrap(streamable))
	httpServer := httptest.NewServer(protected)
	defer httpServer.Close()

	rpc := func(method, name string, params any, bearer bool) (int, map[string]json.RawMessage) {
		t.Helper()
		raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(t.Context(), "POST", httpServer.URL, strings.NewReader(string(raw)))
		if err != nil {
			t.Fatal(err)
		}
		if bearer {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
		req.Header.Set("Mcp-Method", method)
		req.Header.Set("Mcp-Name", name)
		req.Header.Set("Mcp-Auth-Principal", "untrusted")
		req.Header.Set("Mcp-Auth-Grant-Id", "untrusted")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		reply := map[string]json.RawMessage{}
		if res.StatusCode == 200 {
			if err := json.NewDecoder(res.Body).Decode(&reply); err != nil {
				t.Fatal(err)
			}
		}
		return res.StatusCode, reply
	}

	meta := map[string]any{"io.modelcontextprotocol/protocolVersion": "2026-07-28", "io.modelcontextprotocol/clientCapabilities": map[string]any{}}
	if code, _ := rpc("events/list", "", nil, false); code != http.StatusUnauthorized {
		t.Fatalf("events need the same API key: %d", code)
	}
	_, discovery := rpc("server/discover", "", map[string]any{"_meta": meta}, true)
	if body := string(discovery["result"]); !strings.Contains(body, `"events":{}`) ||
		!strings.Contains(body, `"tools"`) || !strings.Contains(body, `"cacheScope":"private"`) {
		t.Fatalf("incomplete MCP discovery: %s", body)
	}
	_, definitions := rpc("events/list", "", map[string]any{"_meta": meta}, true)
	if !strings.Contains(string(definitions["result"]), articleCreated) {
		t.Fatalf("missing article event: %s", definitions["result"])
	}
	subscribe := func(url string) map[string]json.RawMessage {
		t.Helper()
		_, reply := rpc("events/subscribe", "", map[string]any{
			"_meta": meta, "name": articleCreated, "arguments": map[string]any{},
			"delivery": map[string]string{"mode": "webhook", "url": url, "secret": "whsec_" + base64.StdEncoding.EncodeToString(secret)},
		}, true)
		return reply
	}
	for _, bad := range []string{"https://localhost/callback", "https://events.example.invalid/bad", "https://events.example.invalid/redirect"} {
		if reply := subscribe(bad); len(reply["error"]) == 0 {
			t.Fatalf("invalid callback accepted: %s", bad)
		}
	}
	reply := subscribe(endpoint)
	var subscribed struct {
		ID            string
		RefreshBefore time.Time
	}
	if err := json.Unmarshal(reply["result"], &subscribed); err != nil ||
		subscribed.ID == "" || time.Until(subscribed.RefreshBefore) > 24*time.Hour {
		t.Fatalf("invalid subscription: %s %v", reply, err)
	}
	if renewed := subscribe(endpoint); len(renewed["result"]) == 0 || verifications.Load() != 3 {
		t.Fatalf("renewal unexpectedly challenged or a redirect was followed: %s, %d", renewed, verifications.Load())
	}
	if err := store.db.WithContext(t.Context()).Model(&subscriptionRecord{ID: subscribed.ID}).
		UpdateColumn("active_since", time.Now().Add(-time.Hour)).Error; err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	fixtures := []Article{
		{ID: "wechat:historic", Account: "fixture_handle", PublisherID: "gh_fixture", Title: "Historical",
			URL: "https://mp.weixin.qq.com/s/Old", PublishedAt: now.Add(-2 * time.Hour)},
		{ID: "wechat:current", Account: "fixture_handle", PublisherID: "gh_fixture", Title: "Fixture",
			URL: "https://mp.weixin.qq.com/s/Fixture", PublishedAt: now.Add(-30 * time.Minute)},
	}
	if _, err := store.savePage(t.Context(), fixtures); err != nil {
		t.Fatal(err)
	}
	if worked, err := events.deliver(t.Context()); worked || err != nil {
		t.Fatalf("metadata-only articles enqueued an event: %t %v", worked, err)
	}
	for _, article := range fixtures {
		for range 2 {
			if err := store.saveBody(t.Context(), article.ID, articlePage{
				title: "Readable fixture", body: "Synthetic body", publisher: "Fixture Publisher",
			}, events.binding); err != nil {
				t.Fatal(err)
			}
		}
	}
	var pending int64
	if err := store.db.WithContext(t.Context()).Model(&deliveryRecord{}).Count(&pending).Error; err != nil || pending != 1 {
		t.Fatalf("historic replay or duplicate event: %d %v", pending, err)
	}
	if worked, err := otherKey.deliver(t.Context()); worked || err != nil {
		t.Fatalf("another upstream key acquired the delivery: %t %v", worked, err)
	}
	delivered := make(chan error, 1)
	go func() {
		_, err := events.deliver(t.Context())
		delivered <- err
	}()
	t.Cleanup(func() {
		select {
		case <-failDelivery:
		default:
			close(failDelivery)
		}
	})
	var first string
	select {
	case first = <-eventReached:
	case <-time.After(3 * time.Second):
		t.Fatal("no event callback")
	}
	if worked, err := peer.deliver(t.Context()); worked || err != nil {
		t.Fatalf("a second replica acquired an active delivery: %t %v", worked, err)
	}
	close(failDelivery)
	if err := <-delivered; err != nil {
		t.Fatal(err)
	}
	if worked, err := peer.deliver(t.Context()); worked || err != nil {
		t.Fatalf("delivery did not back off: %t %v", worked, err)
	}
	if err := store.db.WithContext(t.Context()).Session(&gorm.Session{AllowGlobalUpdate: true}).Model(&deliveryRecord{}).
		UpdateColumn("next_attempt", gorm.Expr("CURRENT_TIMESTAMP")).Error; err != nil {
		t.Fatal(err)
	}
	if worked, err := peer.deliver(t.Context()); !worked || err != nil {
		t.Fatalf("callback retry failed: %t %v", worked, err)
	}
	if second := <-eventReached; second != first {
		t.Fatalf("retry changed event ID %s to %s", first, second)
	}

	_, toolResult := rpc("tools/call", "list_recent_articles", map[string]any{
		"_meta": meta, "name": "list_recent_articles", "arguments": map[string]string{"id": "wechat:current"},
	}, true)
	var lookup struct {
		StructuredContent recentResult
	}
	if err := json.Unmarshal(toolResult["result"], &lookup); err != nil || len(lookup.StructuredContent.Articles) != 1 ||
		lookup.StructuredContent.Articles[0].Body != "Synthetic body" {
		t.Fatalf("event ID could not resolve to its body: %s %v", toolResult["result"], err)
	}

	_, unsubscribed := rpc("events/unsubscribe", "", map[string]any{
		"_meta": meta, "name": articleCreated, "delivery": map[string]string{"url": endpoint},
	}, true)
	var remaining int64
	if err := store.db.WithContext(t.Context()).Model(&subscriptionRecord{}).Count(&remaining).Error; err != nil ||
		remaining != 0 || len(unsubscribed["result"]) == 0 {
		t.Fatalf("unsubscribe failed: %v %d %v", unsubscribed, remaining, err)
	}
}

func TestEventCallbackCIDRsValidateAllDNSAnswers(t *testing.T) {
	cfg, err := EventsFromEnv(func(name string) string {
		if name == "MCP_EVENTS_ALLOWED_CIDRS" {
			return "198.18.0.0/15, ::ffff:10.0.0.0/104"
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	for address, want := range map[string]bool{"198.18.0.1": true, "10.2.0.1": true, "8.8.8.8": true, "127.0.0.1": false, "169.254.169.254": false} {
		if allowedCallbackIP(netip.MustParseAddr(address), cfg.cidrs) != want {
			t.Errorf("unexpected callback policy for %s", address)
		}
	}
	dial := callbackDial(func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("127.0.0.1")}, nil
	}, func(context.Context, string, string) (net.Conn, error) {
		t.Fatal("mixed DNS answers reached the dialer")
		return nil, nil
	}, cfg.cidrs)
	if _, err := dial(t.Context(), "tcp", "events.example.invalid:443"); err != errCallbackAddress {
		t.Fatalf("unexpected mixed DNS answer result: %v", err)
	}
}

func TestArticleEventTerminalDeliveryAndPrune(t *testing.T) {
	store := openFixture(t, testdb.URL(t))
	cfg := Config{Accounts: []string{"gh_fixture"}, Retention: 24 * time.Hour}
	events := NewEvents(EventConfig{Enabled: true}, cfg, store, "fixture-bearer", slog.New(slog.NewTextHandler(io.Discard, nil)))
	now := time.Now()
	article := Article{ID: "wechat:fixture", Account: cfg.Accounts[0], Title: "Fixture",
		URL: "https://mp.weixin.qq.com/s/Fixture", PublishedAt: now.Add(-time.Hour)}
	if _, err := store.savePage(t.Context(), []Article{article}); err != nil {
		t.Fatal(err)
	}
	type subscriber struct {
		id, path string
		expires  time.Time
		attempts int
	}
	for _, fixture := range []subscriber{
		{"expired", "expired", now.Add(-time.Minute), 0},
		{"gone", "gone", now.Add(time.Hour), 0},
		{"exhausted", "exhausted", now.Add(time.Hour), 5},
	} {
		err := store.db.WithContext(t.Context()).Create(&subscriptionRecord{
			ID: fixture.id, Binding: events.binding, CallbackURL: "https://events.example.invalid/" + fixture.path,
			Secret: []byte("fixture"), ActiveSince: now.Add(-2 * time.Hour), ExpiresAt: fixture.expires,
		}).Error
		if err != nil {
			t.Fatal(err)
		}
		err = store.db.WithContext(t.Context()).Create(&deliveryRecord{
			SubscriptionID: fixture.id, ArticleID: article.ID, EventID: fixture.id,
			Payload: json.RawMessage("{}"), Attempts: fixture.attempts,
		}).Error
		if err != nil {
			t.Fatal(err)
		}
	}
	events.client.Transport = fixtureTransport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/gone":
			return fixtureResponse(410, "application/json", ""), nil
		case "/exhausted":
			return fixtureResponse(503, "application/json", ""), nil
		default:
			t.Error("expired or unknown subscription received an event")
			return fixtureResponse(200, "application/json", ""), nil
		}
	})
	for range 2 {
		worked, err := events.deliver(t.Context())
		if !worked || err != nil {
			t.Fatalf("terminal outcome failed: %t %v", worked, err)
		}
	}
	if worked, err := events.deliver(t.Context()); worked || err != nil {
		t.Fatalf("terminal or expired callback was replayed: %t %v", worked, err)
	}
	if err := events.prune(t.Context()); err != nil {
		t.Fatal(err)
	}
	var subscriptions, deliveries int64
	if err := store.db.WithContext(t.Context()).Model(&subscriptionRecord{}).Count(&subscriptions).Error; err != nil {
		t.Fatal(err)
	}
	err := store.db.WithContext(t.Context()).Model(&deliveryRecord{}).Count(&deliveries).Error
	if err != nil || subscriptions != 1 || deliveries != 0 {
		t.Fatalf("terminal cleanup left invalid state: subscriptions=%d deliveries=%d err=%v", subscriptions, deliveries, err)
	}
}

func TestSignedVerificationOverLocalTLS(t *testing.T) {
	var hits atomic.Int32
	receiver := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "/challenge", http.StatusTemporaryRedirect)
		case "/challenge":
			var request struct{ Type, Challenge string }
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Type != "verification" ||
				r.Header.Get("Webhook-Id") == "" || r.Header.Get("Webhook-Signature") == "" {
				t.Errorf("invalid HTTPS challenge: %+v %v", request, err)
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"challenge": request.Challenge})
		default:
			t.Error("unexpected local callback")
		}
	}))
	defer receiver.Close()
	e := &Events{host: "example.com", client: webhookClient(nil), logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	clientTransport := e.client.Transport.(*http.Transport)
	clientTransport.TLSClientConfig = receiver.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	loopback := netip.MustParseAddr("127.0.0.1")
	clientTransport.DialContext = callbackDial(func(_ context.Context, _, hostname string) ([]netip.Addr, error) {
		if hostname != "example.com" {
			t.Errorf("unexpected callback hostname %q", hostname)
		}
		return []netip.Addr{loopback}, nil
	}, func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != "127.0.0.1:443" {
			t.Errorf("did not pin callback to the approved address: %q", address)
		}
		return (&net.Dialer{}).DialContext(ctx, network, receiver.Listener.Addr().String())
	}, []netip.Prefix{netip.PrefixFrom(loopback, 32)})
	sub := subscription{id: "sub_fixture", endpoint: "https://example.com/challenge", secret: []byte("local-test-signing-secret")}
	if !e.verifyCallback(t.Context(), sub) {
		t.Fatal("signed callback over local TLS failed")
	}
	sub.endpoint = "https://example.com/redirect"
	if e.verifyCallback(t.Context(), sub) || hits.Load() != 2 {
		t.Fatal("callback redirect was unexpectedly followed")
	}
}

func TestArticleEventsRejectInvalidConfiguration(t *testing.T) {
	for _, tc := range []struct{ key, value string }{
		{"MCP_EVENTS_ENABLED", "nonboolean"},
		{"MCP_EVENTS_CALLBACK_HOST", "https://example.com"},
		{"MCP_EVENTS_CALLBACK_HOST", "one.-invalid.example"},
		{"MCP_EVENTS_ALLOWED_CIDRS", "198.18.0.0/15, invalid"},
		{"MCP_EVENTS_ALLOWED_CIDRS", "::ffff:10.0.0.0/90"},
	} {
		_, err := EventsFromEnv(func(key string) string {
			if key == tc.key {
				return tc.value
			}
			return ""
		})
		if err == nil {
			t.Errorf("accepted invalid %s", tc.key)
		}
	}
}

func TestArticleEventWaitsForPublication(t *testing.T) {
	store := openFixture(t, testdb.URL(t))
	cfg := Config{Accounts: []string{"gh_fixture"}, Retention: 24 * time.Hour, MaxPages: 1}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	e := NewEvents(EventConfig{Enabled: true}, cfg, store, "fixture-key", logger)
	now := time.Now().UTC().Truncate(time.Second)
	publishedAt := now.Add(10 * time.Minute)
	articleID := hashedArticleID("/s/Future")
	err := store.db.WithContext(t.Context()).Create(&subscriptionRecord{
		ID: "sub_fixture", Binding: e.binding, CallbackURL: "https://events.example.invalid/callback",
		Secret: []byte("fixture"), ActiveSince: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
	}).Error
	if err != nil {
		t.Fatal(err)
	}
	collector := NewCollector(cfg, store, logger, e)
	collector.sources.list.Transport = fixtureTransport(func(*http.Request) (*http.Response, error) {
		payload := fmt.Sprintf(`{"code":0,"data":{"wxid":"gh_fixture","list":[
			{"title":"Future fixture","pub_time":%q,"art_url":"https://mp.weixin.qq.com/s/Future"}]}}`,
			publishedAt.In(shanghai).Format(time.DateTime))
		return fixtureResponse(200, "application/json", payload), nil
	})
	collector.sources.body.Transport = fixtureTransport(func(*http.Request) (*http.Response, error) {
		return fixtureResponse(200, "text/html", "<div id=js_content>Early synthetic body</div>"), nil
	})
	if err := collector.discoverAccount(t.Context(), rate.NewLimiter(rate.Inf, 1), cfg.Accounts[0]); err != nil {
		t.Fatal(err)
	}
	collector.fetchMissing(t.Context())

	var queued deliveryRecord
	err = store.db.WithContext(t.Context()).Where(&deliveryRecord{ArticleID: articleID}).Take(&queued).Error
	if err != nil || !queued.OccurredAt.Equal(publishedAt) || !queued.NextAttempt.Equal(publishedAt) {
		t.Fatalf("expected a queued event at publication %s, got occurred=%s next=%s err=%v", publishedAt, queued.OccurredAt, queued.NextAttempt, err)
	}
	var callbacks int
	e.client.Transport = fixtureTransport(func(*http.Request) (*http.Response, error) {
		callbacks++
		return fixtureResponse(204, "application/json", ""), nil
	})
	if worked, err := e.deliver(t.Context()); worked || err != nil || callbacks != 0 {
		t.Fatalf("event escaped ahead of publication: %t %v, callbacks=%d", worked, err, callbacks)
	}
	// Move the publication and delivery times back in this fixture to exercise
	// the worker when publication is due, without sleeping.
	err = store.db.WithContext(t.Context()).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&articleRecord{ID: articleID}).UpdateColumn("published_at", now).Error; err != nil {
			return err
		}
		return tx.Model(&queued).UpdateColumns(map[string]any{"occurred_at": now, "next_attempt": now}).Error
	})
	if err != nil {
		t.Fatal(err)
	}
	if worked, err := e.deliver(t.Context()); !worked || err != nil || callbacks != 1 {
		t.Fatalf("due article event was not delivered: %t %v, callbacks=%d", worked, err, callbacks)
	}
	if worked, err := e.deliver(t.Context()); worked || err != nil || callbacks != 1 {
		t.Fatalf("successful article event was replayed: %t %v, callbacks=%d", worked, err, callbacks)
	}
}

func TestCallbackTransportFailuresAreClassified(t *testing.T) {
	for _, tc := range []struct {
		name, outcome string
		err           error
	}{
		{"disallowed resolved address", "address_rejected", fmt.Errorf("synthetic detail: %w", errCallbackAddress)},
		{"DNS resolution failed", "dns_error", fmt.Errorf("synthetic detail: %w", errCallbackDNS)},
		{"callback deadline", "timeout", context.DeadlineExceeded},
		{"network failure", "transport_error", errors.New("synthetic secret in transport error")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			e := &Events{client: &http.Client{Transport: fixtureTransport(func(*http.Request) (*http.Response, error) {
				return nil, tc.err
			})}, logger: slog.New(slog.NewTextHandler(&logs, nil))}
			sub := subscription{id: "fixture", endpoint: "https://events.example.invalid/callback?private=synthetic", secret: []byte("synthetic")}
			if e.verifyCallback(t.Context(), sub) {
				t.Fatal("verification succeeded with a transport error")
			}
			if !strings.Contains(logs.String(), "outcome="+tc.outcome) ||
				strings.Contains(logs.String(), "events.example.invalid") || strings.Contains(logs.String(), "synthetic") {
				t.Fatalf("unexpected diagnostic: %s", logs.String())
			}
		})
	}
}

func TestGORMExpiredSubscriptionRefreshStartsNewWindow(t *testing.T) {
	store := openFixture(t, testdb.URL(t))
	ctx := t.Context()
	start := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	const secret = "original-fixture"
	row := subscriptionRecord{ID: "sub_fixture", Binding: "fixture-binding", CallbackURL: "https://events.example.invalid/callback",
		ActiveSince: start, ExpiresAt: start.Add(time.Hour), Secret: []byte(secret)}
	if err := store.db.WithContext(ctx).Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	sub := subscription{id: row.ID, endpoint: row.CallbackURL, secret: []byte("updated-fixture")}
	expires, err := store.refreshSubscription(ctx, row.Binding, sub, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	var current subscriptionRecord
	if err := store.db.WithContext(ctx).Where(&subscriptionRecord{ID: row.ID}).Take(&current).Error; err != nil ||
		!current.ActiveSince.After(start.Add(time.Hour)) || !current.ExpiresAt.Equal(expires) || string(current.Secret) != string(sub.secret) {
		t.Fatalf("expired subscription carried over invalid state: %+v %v", current, err)
	}
}
