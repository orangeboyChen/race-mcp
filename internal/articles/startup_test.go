package articles

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/orangeboyChen/race-mcp/internal/testdb"
)

func TestInitialDiscoveryOnceAcrossReplicas(t *testing.T) {
	for _, tc := range []struct {
		name, list string
		wantRows   int
		incomplete bool
	}{
		{"data", `{"code":0,"data":{"wxid":"gh_fixture","list":[{"title":"Fixture","pub_time":%q,"art_url":"https://mp.weixin.qq.com/s/Fixture"}]}}`, 1, false},
		{"empty", `{"code":0,"data":{"wxid":"gh_fixture","list":[]}}`, 0, false},
		{"provider error", `{"code":1004}`, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dsn := testdb.URL(t)
			store, replica := openFixture(t, dsn), openFixture(t, dsn)
			now := time.Now()
			cfg := Config{Accounts: []string{"configured_handle"}, Retention: 24 * time.Hour, MaxPages: 1}
			var calls atomic.Int32
			result := tc.list
			if tc.wantRows > 0 {
				result = fmt.Sprintf(result, now.Add(-time.Hour).In(shanghai).Format(time.DateTime))
			}
			ctx, cancel := context.WithCancel(t.Context())
			var workers sync.WaitGroup
			defer func() { cancel(); workers.Wait() }()
			for _, local := range []*Store{store, replica} {
				collector := NewCollector(cfg, local, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
				collector.sources.list.Transport = fixtureTransport(func(*http.Request) (*http.Response, error) {
					calls.Add(1)
					return fixtureResponse(200, "application/json", result), nil
				})
				collector.sources.body.Transport = fixtureTransport(func(*http.Request) (*http.Response, error) {
					return fixtureResponse(200, "text/html", "<div id=js_content>Synthetic article</div>"), nil
				})
				workers.Go(func() { collector.Run(ctx) })
			}
			var view recentResult
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				var err error
				view, err = store.recent(t.Context(), cfg, recentInput{}, time.Now())
				if err != nil {
					t.Fatal(err)
				}
				if view.LatestRun != nil && view.LatestRun.FinishedAt != nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			cancel()
			workers.Wait()
			if calls.Load() != 1 || view.LatestRun == nil || view.LatestRun.FinishedAt == nil ||
				len(view.Articles) != tc.wantRows || (len(view.LatestRun.IncompleteAccounts) != 0) != tc.incomplete {
				t.Fatalf("unexpected startup result %+v with %d upstream calls", view, calls.Load())
			}
			if tc.wantRows == 1 {
				a := view.Articles[0]
				if a.PublisherID != "gh_fixture" || a.Account != "configured_handle" ||
					!a.PublishedAt.Equal(now.Add(-time.Hour).Truncate(time.Second)) {
					t.Fatalf("unexpected normalized publisher or publication time: %+v", a)
				}
			}
			if err := store.cleanup(t.Context(), now.Add(8*24*time.Hour), cfg.Retention); err != nil {
				t.Fatal(err)
			}
			restarted := openFixture(t, dsn)
			claimed, err := restarted.claim(t.Context(), now.Add(8*24*time.Hour), true)
			if err != nil || claimed {
				t.Fatalf("retention or restart reopened the initial attempt: %t %v", claimed, err)
			}
		})
	}
}

func TestInitialAndScheduledClaimsShareSlot(t *testing.T) {
	for _, initialFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("initial first %t", initialFirst), func(t *testing.T) {
			dsn := testdb.URL(t)
			store, replica := openFixture(t, dsn), openFixture(t, dsn)
			slot := time.Now().Truncate(time.Minute)
			claim := func(s *Store, at time.Time, initial bool, want bool) {
				t.Helper()
				got, err := s.claim(t.Context(), at, initial)
				if err != nil || got != want {
					t.Fatalf("initial=%t at %s: got %t, want %t (%v)", initial, at, got, want, err)
				}
			}
			claim(store, slot, initialFirst, true)
			claim(replica, slot, !initialFirst, false)
			claim(replica, slot.Add(time.Minute), !initialFirst, false)
			if err := store.finish(t.Context(), slot, []string{}); err != nil {
				t.Fatal(err)
			}
			claim(replica, slot, false, false)
			claim(replica, slot.Add(time.Minute), false, true)
			claim(replica, slot.Add(24*time.Hour), true, false)
		})
	}
}

func TestKnownArticleLearnsOriginalPublisherID(t *testing.T) {
	store := openFixture(t, testdb.URL(t))
	now := time.Now()
	article := Article{ID: "wechat:fixture", Account: "synthetic_handle", Title: "Fixture",
		URL: "https://mp.weixin.qq.com/s/Fixture", PublishedAt: now.Add(-time.Hour)}
	if n, err := store.savePage(t.Context(), []Article{article}); err != nil || n != 1 {
		t.Fatalf("setup could not insert fixture: %d %v", n, err)
	}
	article.PublisherID = "gh_synthetic"
	if n, err := store.savePage(t.Context(), []Article{article}); err != nil || n != 0 {
		t.Fatalf("publisher backfill counted as a new article: %d %v", n, err)
	}
	result, err := store.recent(t.Context(), Config{Accounts: []string{article.Account}, Retention: 24 * time.Hour}, recentInput{}, now)
	if err != nil || len(result.Articles) != 1 || result.Articles[0].PublisherID != article.PublisherID {
		t.Fatalf("known article lost its original publisher: %+v %v", result, err)
	}
}
