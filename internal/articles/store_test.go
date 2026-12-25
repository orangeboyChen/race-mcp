package articles

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/orangeboyChen/race-mcp/internal/testdb"
	"golang.org/x/time/rate"
	"gorm.io/gorm"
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
		c := NewCollector(config, s, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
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
	if availableBodies.Load() != 0 || unavailableBodies.Load() != 0 {
		t.Fatal("discovery made a public body request")
	}
	workers.Go(func() { collector(store).fetchMissing(t.Context()) })
	workers.Go(func() { collector(replica).fetchMissing(t.Context()) })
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
	missing, err := restarted.claimBody(t.Context(), now.Add(-config.Retention), config.Accounts)
	if err != nil || missing.id != "" {
		t.Fatalf("body retry did not back off: %+v %v", missing, err)
	}
	if err := restarted.db.WithContext(t.Context()).Model(&articleRecord{ID: second.Articles[0].ID}).
		UpdateColumn("next_body_attempt", gorm.Expr("CURRENT_TIMESTAMP")).Error; err != nil {
		t.Fatal(err)
	}
	recoverBody.Store(true)
	collector(restarted).fetchMissing(t.Context())
	if firstPage.Load() != 1 || secondPage.Load() != 1 || failedAccount.Load() != 1 ||
		availableBodies.Load() != 1 || unavailableBodies.Load() != 2 || expiredBodies.Load() != 0 {
		t.Fatal("body retry made a paid discovery call, fetched an expired article, or skipped the due retry")
	}
	collector(restarted).runSlot(t.Context(), now.Add(time.Minute))
	if firstPage.Load() != 2 || secondPage.Load() != 1 || failedAccount.Load() != 2 {
		t.Fatal("incremental discovery paged past an entirely known page")
	}
	result, err = restarted.recent(t.Context(), config, recentInput{}, now)
	if err != nil || len(result.Articles) != 2 || result.Articles[1].BodyStatus != "available" {
		t.Fatalf("unexpected final result: %+v %v", result, err)
	}
	if err := restarted.cleanup(t.Context(), now, config.Retention); err != nil {
		t.Fatal(err)
	}
	var count int64
	if err := restarted.db.WithContext(t.Context()).Model(&articleRecord{}).Count(&count).Error; err != nil || count != 2 {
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
	got, err := store.claim(t.Context(), now, false)
	if err != nil || !got {
		t.Fatalf("initial claim: %t %v", got, err)
	}
	replica := openFixture(t, dsn)
	for _, slot := range []time.Time{now, now.Add(time.Minute)} {
		got, err := replica.claim(t.Context(), slot, false)
		if err != nil || got {
			t.Fatalf("overlapping claim: %t %v", got, err)
		}
	}
	got, err = replica.claim(t.Context(), now.Add(12*time.Minute), false)
	if err != nil || !got {
		t.Fatalf("new slot did not recover: %t %v", got, err)
	}
}

func TestCollectorRunCleansUpAndFetchesBodiesWithoutDiscovery(t *testing.T) {
	store := openFixture(t, testdb.URL(t))
	old := Article{ID: "wechat:old", URL: "https://mp.weixin.qq.com/s/OldFixture", Account: "gh_fixture", Title: "Old",
		PublishedAt: time.Now().Add(-48 * time.Hour)}
	current := Article{ID: "wechat:current", URL: "https://mp.weixin.qq.com/s/CurrentFixture", Account: old.Account, Title: "Current",
		PublishedAt: time.Now().Add(-time.Hour)}
	if _, err := store.savePage(t.Context(), []Article{old, current}); err != nil {
		t.Fatal(err)
	}
	c := NewCollector(Config{Accounts: []string{old.Account}, Retention: 24 * time.Hour}, store, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	html := fixtureHTML(t)
	c.sources.body.Transport = fixtureTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/s/CurrentFixture" {
			t.Error("body worker fetched an expired article")
		}
		return fixtureResponse(200, "text/html", html), nil
	})
	c.sources.list.Transport = fixtureTransport(func(*http.Request) (*http.Response, error) {
		t.Error("body retry worker called paid discovery")
		return fixtureResponse(502, "", ""), nil
	})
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
		var rows []articleRecord
		if err := store.db.WithContext(t.Context()).Select("body_fetched_at").Find(&rows).Error; err != nil {
			t.Fatal(err)
		}
		if len(rows) == 1 && rows[0].BodyFetchedAt != nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("collector did not clean up and fetch pending bodies on startup")
}

func TestPostgreSQLBodyLeaseAndRetryLimit(t *testing.T) {
	dsn := testdb.URL(t)
	store := openFixture(t, dsn)
	replica := openFixture(t, dsn)
	now := time.Now()
	const account = "gh_fixture"
	item := Article{ID: "wechat:fixture", Account: account, Title: "Fixture", URL: "https://mp.weixin.qq.com/s/Fixture", PublishedAt: now}
	if _, err := store.savePage(t.Context(), []Article{item}); err != nil {
		t.Fatal(err)
	}
	claim := func(store *Store) string {
		t.Helper()
		p, err := store.claimBody(t.Context(), now.Add(-time.Hour), []string{account})
		if err != nil {
			t.Fatal(err)
		}
		return p.id
	}
	makeDue := func() {
		t.Helper()
		if err := store.db.WithContext(t.Context()).Session(&gorm.Session{AllowGlobalUpdate: true}).Model(&articleRecord{}).
			UpdateColumn("next_body_attempt", gorm.Expr("CURRENT_TIMESTAMP")).Error; err != nil {
			t.Fatal(err)
		}
	}
	if first, other := claim(store), claim(replica); first != item.ID || other != "" {
		t.Fatalf("replica leased an in-flight body: %q %q", first, other)
	}
	for attempt := 1; attempt <= 6; attempt++ {
		makeDue()
		if got := claim(replica); got != item.ID {
			t.Fatalf("replica could not claim due body at attempt %d: %q", attempt, got)
		}
		if err := replica.deferBody(t.Context(), item.ID); err != nil {
			t.Fatal(err)
		}
	}
	makeDue()
	if got := claim(store); got != "" {
		t.Fatalf("body exceeded retry cap: %q", got)
	}
}

func TestPostgreSQLPushIdentityMigration(t *testing.T) {
	dsn := testdb.URL(t)
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	_, err = pool.Exec(t.Context(), schema+`
		CREATE TABLE race_mcp_article_migrations (version integer PRIMARY KEY);
		INSERT INTO race_mcp_article_migrations (version) VALUES (1);
		INSERT INTO race_mcp_articles (id, account, title, url, published_at, body, body_fetched_at)
		VALUES ('wechat:0123456789abcdef0123456789abcdef', 'gh_fixture', 'Existing title',
			'https://mp.weixin.qq.com/s/Existing', now() - interval '1 hour', 'Existing body', now());
	`, pgx.QueryExecModeSimpleProtocol)
	if err != nil {
		t.Fatal(err)
	}
	store := openFixture(t, dsn)
	now := time.Now()
	const sn = "0123456789abcdef0123456789abcdef"
	item := func(raw, signature string) Article {
		t.Helper()
		row, err := (listItem{Title: "Fixture", URL: raw, SN: signature,
			Published: now.Add(-time.Hour).In(shanghai).Format(time.DateTime)}).article("gh_fixture")
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	original := item("http://mp.weixin.qq.com/s?__biz=Fixture%3D%3D&mid=42&idx=1&scene=99#rd", sn)
	second := item("https://mp.weixin.qq.com/s?idx=2&mid=42&__biz=Fixture%3D%3D", sn)
	variant := item("https://mp.weixin.qq.com/s?sn=11111111111111111111111111111111&idx=01&scene=0&mid=042&__biz=Fixture%3D%3D", "")
	sameOrdinalDifferentPush := item("https://mp.weixin.qq.com/s?idx=1&mid=43&__biz=Fixture%3D%3D", "")
	short := item("https://mp.weixin.qq.com/s/Existing", sn)
	if original.ID != variant.ID || original.ID == second.ID || original.ID == sameOrdinalDifferentPush.ID {
		t.Fatal("composite identity failed to distinguish siblings and push boundaries")
	}
	inserted, err := store.savePage(t.Context(), []Article{original, second, variant, sameOrdinalDifferentPush, short})
	if err != nil || inserted != 2 {
		t.Fatalf("unexpected new rows %d: %v", inserted, err)
	}
	result, err := store.recent(t.Context(), Config{Accounts: []string{"gh_fixture"}, Retention: 24 * time.Hour}, recentInput{}, now)
	if err != nil || len(result.Articles) != 3 {
		t.Fatalf("unexpected persisted set: %+v %v", result, err)
	}
	var originalFound, siblingFound bool
	for _, article := range result.Articles {
		if article.ID == short.ID {
			originalFound = article.ArticleIndex == 1 && article.Body == "Existing body" && article.BodyStatus == "available"
		}
		if article.ID == second.ID {
			siblingFound = article.ArticleIndex == 2
		}
	}
	if !originalFound || !siblingFound {
		t.Fatalf("migration lost an ordinal or existing body: %+v", result.Articles)
	}
}

func TestPostgreSQLCursorIsScopedToOneDiscovery(t *testing.T) {
	store := openFixture(t, testdb.URL(t))
	c := NewCollector(Config{Retention: 24 * time.Hour, MaxPages: 5}, store, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	var calls []string
	c.sources.list.Transport = fixtureTransport(func(req *http.Request) (*http.Response, error) {
		var input struct{ Cursor string }
		if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
			t.Fatal(err)
		}
		calls = append(calls, input.Cursor)
		if len(calls) == 2 {
			return fixtureResponse(200, "application/json", `{"code":1003}`), nil
		}
		row := listItem{Title: "Fixture", URL: "https://mp.weixin.qq.com/s/Fixture" + strconv.Itoa(len(calls)),
			Published: time.Now().In(shanghai).Format(time.DateTime)}
		payload, _ := json.Marshal(struct {
			Code int      `json:"code"`
			Data listPage `json:"data"`
		}{Data: listPage{Items: []listItem{row}, WXID: "gh_fixture", Cursor: "once"}})
		return fixtureResponse(200, "application/json", string(payload)), nil
	})
	limit := rate.NewLimiter(rate.Inf, 1)
	if err := c.discoverAccount(t.Context(), limit, "gh_fixture"); fmt.Sprint(err) != "wxrank returned code 1003" {
		t.Fatalf("cursor validation failure was not surfaced: %v", err)
	}
	if err := c.discoverAccount(t.Context(), limit, "gh_fixture"); fmt.Sprint(err) != "wxrank repeated a pagination cursor" {
		t.Fatalf("duplicate cursor did not terminate discovery: %v", err)
	}
	if !slices.Equal(calls, []string{"", "once", "", "once"}) {
		t.Fatalf("discovery reused or retried a cursor: %v", calls)
	}
}

func TestGORMPageRollsBackWhenAnArticleViolatesPushIdentity(t *testing.T) {
	store := openFixture(t, testdb.URL(t))
	now := time.Now()
	valid := Article{ID: "wechat:valid", Account: "gh_fixture", Title: "Valid fixture", URL: "https://mp.weixin.qq.com/s/Valid", PublishedAt: now}
	invalid := Article{ID: "wechat:invalid", Account: valid.Account, Title: "Invalid push ordinal", URL: valid.URL, PublishedAt: now,
		ArticleIndex: 9, pushBiz: "fixture", pushMID: "42"}
	if inserted, err := store.savePage(t.Context(), []Article{valid, invalid}); err == nil || inserted != 0 || databaseFailure(err) != "23514" {
		t.Fatalf("expected push constraint failure and transaction rollback: %d %v", inserted, err)
	}
	var count int64
	if err := store.db.WithContext(t.Context()).Model(&articleRecord{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("partial page remained after rollback: %d %v", count, err)
	}
}

func TestGORMBodyRollsBackWhenEventCannotBeQueued(t *testing.T) {
	store := openFixture(t, testdb.URL(t))
	now := time.Now()
	article := Article{ID: "wechat:fixture", Account: "gh_fixture", Title: "Fixture", URL: "https://mp.weixin.qq.com/s/Fixture", PublishedAt: now}
	if _, err := store.savePage(t.Context(), []Article{article}); err != nil {
		t.Fatal(err)
	}
	if err := store.db.WithContext(t.Context()).Create(&subscriptionRecord{
		ID: "sub_fixture", Binding: "fixture-binding", CallbackURL: "https://events.example.invalid/fixture",
		Secret: []byte("fixture"), ActiveSince: now.Add(-time.Hour), ExpiresAt: now.Add(time.Hour),
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := store.db.WithContext(t.Context()).Migrator().DropTable(&deliveryRecord{}); err != nil {
		t.Fatal(err)
	}
	if err := store.saveBody(t.Context(), article.ID, articlePage{body: "Fixture body"}, "fixture-binding"); err == nil {
		t.Fatal("saved body without its required delivery")
	}
	var row articleRecord
	err := store.db.WithContext(t.Context()).Where(&articleRecord{ID: article.ID}).Take(&row).Error
	if err != nil || row.BodyFetchedAt != nil || row.Body != "" {
		t.Fatalf("failed enqueue committed the article body: %+v %v", row, err)
	}
}

func TestGORMBackfillsPublisherAcrossKnownLinkVariants(t *testing.T) {
	store := openFixture(t, testdb.URL(t))
	const signature = "0123456789abcdef0123456789abcdef"
	item := listItem{Title: "Fixture", URL: "https://mp.weixin.qq.com/s?__biz=Fixture&mid=42&idx=2",
		SN: signature, Published: time.Now().In(shanghai).Format(time.DateTime)}
	original, err := item.article("fixture_handle")
	if err != nil {
		t.Fatal(err)
	}
	if n, err := store.savePage(t.Context(), []Article{original}); err != nil || n != 1 {
		t.Fatalf("insert fixture: %d %v", n, err)
	}
	for _, link := range []string{item.URL + "&scene=4", "https://mp.weixin.qq.com/s/ShortFixture"} {
		if err := store.db.WithContext(t.Context()).Model(&articleRecord{ID: original.ID}).UpdateColumn("publisher_id", "").Error; err != nil {
			t.Fatal(err)
		}
		item.URL = link
		variant, err := item.article(original.Account)
		if err != nil {
			t.Fatal(err)
		}
		variant.PublisherID = "gh_fixture"
		if n, err := store.savePage(t.Context(), []Article{variant}); err != nil || n != 0 {
			t.Fatalf("duplicate counted as new metadata: %d %v", n, err)
		}
		var rows []articleRecord
		err = store.db.WithContext(t.Context()).Find(&rows).Error
		if err != nil || len(rows) != 1 || rows[0].ID != original.ID || rows[0].PublisherID != variant.PublisherID {
			t.Fatalf("publisher was not filled on the original article: %+v %v", rows, err)
		}
	}
}

func TestGORMStaleBodyRetryDoesNotTouchCompletedArticle(t *testing.T) {
	store := openFixture(t, testdb.URL(t))
	article := Article{ID: "wechat:fixture", Account: "gh_fixture", Title: "Fixture",
		URL: "https://mp.weixin.qq.com/s/Fixture", PublishedAt: time.Now()}
	if _, err := store.savePage(t.Context(), []Article{article}); err != nil {
		t.Fatal(err)
	}
	if err := store.saveBody(t.Context(), article.ID, articlePage{body: "Fixture body"}, ""); err != nil {
		t.Fatal(err)
	}
	if err := store.deferBody(t.Context(), article.ID); err != nil {
		t.Fatal(err)
	}
	var row articleRecord
	err := store.db.WithContext(t.Context()).Where(&articleRecord{ID: article.ID}).Take(&row).Error
	if err != nil || row.BodyFailures != 0 || row.Body != "Fixture body" {
		t.Fatalf("late retry modified a completed article: %+v %v", row, err)
	}
}

func TestGORMDistinguishesQueryErrorsFromMissingArticles(t *testing.T) {
	store := openFixture(t, testdb.URL(t))
	ctx := t.Context()
	now := time.Now()
	cfg := Config{Accounts: []string{"gh_fixture"}, Retention: 24 * time.Hour}
	if err := store.db.WithContext(ctx).Migrator().DropTable(&runRecord{}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.recent(ctx, cfg, recentInput{}, now); fmt.Sprint(err) != "could not read article collection status" {
		t.Fatalf("collection status error was not surfaced: %v", err)
	}

	m := store.db.WithContext(ctx).Migrator()
	if err := m.DropTable(&deliveryRecord{}, &articleRecord{}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.recent(ctx, cfg, recentInput{}, now); fmt.Sprint(err) != "could not read stored articles" {
		t.Fatalf("article query error was not surfaced: %v", err)
	}
	if _, err := store.claimBody(ctx, now.Add(-cfg.Retention), cfg.Accounts); databaseFailure(err) != "42P01" {
		t.Fatalf("claim query failure was treated as an empty queue: %v", err)
	}
	if err := store.deferBody(ctx, "wechat:fixture"); databaseFailure(err) != "42P01" {
		t.Fatalf("retry query failure was ignored: %v", err)
	}
	if err := store.saveBody(ctx, "wechat:fixture", articlePage{body: "fixture"}, ""); databaseFailure(err) != "42P01" {
		t.Fatalf("body query failure was ignored: %v", err)
	}
	if err := store.cleanup(ctx, now, cfg.Retention); databaseFailure(err) != "42P01" {
		t.Fatalf("retention error was ignored: %v", err)
	}
}
