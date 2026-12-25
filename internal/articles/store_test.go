package articles

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/orangeboyChen/race-mcp/internal/testdb"
)

func openFixture(t *testing.T, dsn string) *Store {
	t.Helper()
	store, err := Open(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	return store
}

func TestPostgreSQLCollectionAndRecentArticles(t *testing.T) {
	dsn := testdb.URL(t)
	store := openFixture(t, dsn)
	replica := openFixture(t, dsn)
	now := time.Now().Truncate(time.Minute)
	minute := func(at time.Time) int {
		local := at.In(shanghai)
		return local.Hour()*60 + local.Minute()
	}
	config := Config{
		Accounts: []string{"gh_broken", "gh_fixture"}, Minutes: []int{minute(now), minute(now.Add(time.Minute))},
		MaxPages: 3, Retention: 2 * 24 * time.Hour,
	}
	html := fixtureHTML(t)
	makeItem := func(path string, stamp time.Time) listItem {
		return listItem{Title: "List fixture title", URL: "https://mp.weixin.qq.com/s/" + path,
			Published: stamp.In(shanghai).Format(time.DateTime)}
	}
	expired := makeItem("ExpiredFixture", now.Add(-config.Retention))
	expiredRow, err := expired.article("gh_fixture")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.savePage(t.Context(), []Article{expiredRow}); err != nil {
		t.Fatal(err)
	}
	var firstPage, secondPage, failedAccount, availableBodies, unavailableBodies, expiredBodies atomic.Int32
	var recoverBody atomic.Bool
	listTransport := fixtureTransport(func(r *http.Request) (*http.Response, error) {
		var req struct{ WXID, Cursor string }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return nil, err
		}
		if req.WXID == "gh_broken" {
			failedAccount.Add(1)
			return fixtureResponse(502, "text/plain", "fixture"), nil
		}
		var page listPage
		if req.Cursor == "" {
			firstPage.Add(1)
			page = listPage{WXID: req.WXID, Cursor: "page-2", Items: []listItem{
				makeItem("AvailableFixture", now.Add(-2*time.Minute)),
				makeItem("UnavailableFixture", now.Add(-3*time.Minute)),
			}}
		} else {
			secondPage.Add(1)
			page = listPage{WXID: req.WXID, Cursor: "unused", Items: []listItem{expired}}
		}
		payload, _ := json.Marshal(struct {
			Code int      `json:"code"`
			Data listPage `json:"data"`
		}{Data: page})
		return fixtureResponse(200, "application/json", string(payload)), nil
	})
	bodyTransport := fixtureTransport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/s/AvailableFixture":
			availableBodies.Add(1)
		case "/s/UnavailableFixture":
			unavailableBodies.Add(1)
			if !recoverBody.Load() {
				return fixtureResponse(200, "text/html", "<p>Validation required</p>"), nil
			}
		default:
			expiredBodies.Add(1)
		}
		return fixtureResponse(200, "text/html", html), nil
	})
	collector := func(s *Store) *Collector {
		c := NewCollector(config, s, slog.New(slog.NewTextHandler(io.Discard, nil)))
		c.sources.list.Transport = listTransport
		c.sources.body.Transport = bodyTransport
		return c
	}
	before, err := store.recent(t.Context(), config, recentInput{}, now)
	if err != nil || before.LatestRun != nil || len(before.Articles) != 0 {
		t.Fatalf("initial empty retained window: %+v %v", before, err)
	}
	collector(store).runSlot(t.Context(), now.Add(-time.Minute))
	if firstPage.Load() != 0 || failedAccount.Load() != 0 {
		t.Fatal("off-schedule collection consumed quota")
	}
	var workers sync.WaitGroup
	workers.Go(func() { collector(store).runSlot(t.Context(), now) })
	workers.Go(func() { collector(replica).runSlot(t.Context(), now.Add(10*time.Second)) })
	workers.Wait()
	if firstPage.Load() != 1 || secondPage.Load() != 1 || failedAccount.Load() != 1 ||
		availableBodies.Load() != 1 || unavailableBodies.Load() != 1 || expiredBodies.Load() != 0 {
		t.Fatalf("unexpected calls: %d %d %d %d %d %d", firstPage.Load(), secondPage.Load(), failedAccount.Load(),
			availableBodies.Load(), unavailableBodies.Load(), expiredBodies.Load())
	}
	restarted := openFixture(t, dsn)
	collector(restarted).runSlot(t.Context(), now)
	if firstPage.Load() != 1 || failedAccount.Load() != 1 {
		t.Fatal("same slot was replayed after restart")
	}

	result, err := restarted.recent(t.Context(), config, recentInput{Limit: 1}, now)
	if err != nil || len(result.Articles) != 1 || result.LatestRun == nil ||
		result.LatestRun.FinishedAt == nil || !slices.Equal(result.LatestRun.IncompleteAccounts, []string{"gh_broken"}) {
		t.Fatalf("unexpected collection status: %+v %v", result, err)
	}
	first := result.Articles[0]
	if first.Title != "Synthetic spring race" || first.Author != "Fixture Writer" || first.Publisher != "Fixture Running Club" ||
		first.BodyStatus != "available" || first.BodyFetchedAt == nil || first.Body == "" || result.NextCursor == "" {
		t.Fatalf("unexpected stored article: %+v", first)
	}
	second, err := restarted.recent(t.Context(), config, recentInput{Limit: 1, Account: "gh_fixture", Cursor: result.NextCursor}, now)
	if err != nil || len(second.Articles) != 1 || second.NextCursor != "" || second.Articles[0].BodyStatus != "unavailable" ||
		second.Articles[0].Body != "" || second.Articles[0].BodyFetchedAt != nil {
		t.Fatalf("unexpected next page: %+v %v", second, err)
	}
	missing, err := restarted.pending(t.Context(), now.Add(-config.Retention), config.Accounts)
	if err != nil || len(missing) != 0 {
		t.Fatalf("body retry did not back off: %+v %v", missing, err)
	}
	if _, err := restarted.pool.Exec(t.Context(), "UPDATE race_mcp_articles SET next_body_attempt=now() WHERE id=$1", second.Articles[0].ID); err != nil {
		t.Fatal(err)
	}
	recoverBody.Store(true)
	collector(restarted).runSlot(t.Context(), now.Add(time.Minute))
	if firstPage.Load() != 2 || secondPage.Load() != 1 || availableBodies.Load() != 1 ||
		unavailableBodies.Load() != 2 || expiredBodies.Load() != 0 {
		t.Fatal("incremental collection fetched redundant pages, fetched expired records or skipped a due retry")
	}
	result, err = restarted.recent(t.Context(), config, recentInput{}, now)
	if err != nil || len(result.Articles) != 2 || result.Articles[1].BodyStatus != "available" {
		t.Fatalf("unexpected final result: %+v %v", result, err)
	}
	if err := restarted.cleanup(t.Context(), now, config.Retention); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := restarted.pool.QueryRow(t.Context(), "SELECT count(*) FROM race_mcp_articles").Scan(&count); err != nil || count != 2 {
		t.Fatalf("retention failed: %d %v", count, err)
	}
	for _, input := range []recentInput{{Limit: 21}, {Account: "gh_unconfigured"}, {Cursor: "invalid"}} {
		if _, err := restarted.recent(t.Context(), config, input, now); err == nil {
			t.Fatalf("accepted invalid input %+v", input)
		}
	}
}

func TestPostgreSQLInterruptedSlot(t *testing.T) {
	dsn := testdb.URL(t)
	store := openFixture(t, dsn)
	now := time.Now().Truncate(time.Minute)
	got, err := store.claim(t.Context(), now)
	if err != nil || !got {
		t.Fatalf("initial claim: %t %v", got, err)
	}
	replica := openFixture(t, dsn)
	for _, slot := range []time.Time{now, now.Add(time.Minute)} {
		got, err := replica.claim(t.Context(), slot)
		if err != nil || got {
			t.Fatalf("overlapping claim: %t %v", got, err)
		}
	}
	got, err = replica.claim(t.Context(), now.Add(12*time.Minute))
	if err != nil || !got {
		t.Fatalf("new slot did not recover: %t %v", got, err)
	}
}

func TestCollectorRunPerformsStartupCleanup(t *testing.T) {
	store := openFixture(t, testdb.URL(t))
	old := Article{ID: "wechat:old", URL: "https://mp.weixin.qq.com/s/OldFixture", Account: "gh_fixture", Title: "Old",
		PublishedAt: time.Now().Add(-48 * time.Hour)}
	if _, err := store.savePage(t.Context(), []Article{old}); err != nil {
		t.Fatal(err)
	}
	c := NewCollector(Config{Retention: 24 * time.Hour}, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		var n int
		if err := store.pool.QueryRow(t.Context(), "SELECT count(*) FROM race_mcp_articles").Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("collector did not clean up on startup")
}
