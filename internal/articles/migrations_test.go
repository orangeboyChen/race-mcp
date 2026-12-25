package articles

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/orangeboyChen/race-mcp/internal/testdb"
)

func TestGORMOpensReleasedSchemaWithoutReplayingMigrations(t *testing.T) {
	dsn := testdb.URL(t)
	conn, err := pgx.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(t.Context())
	old := schema + pushIdentitySchema + initialDiscoverySchema + eventsSchema + publisherIdentitySchema + articleMediaSchema + `
		CREATE TABLE race_mcp_article_migrations (version integer PRIMARY KEY);
		INSERT INTO race_mcp_article_migrations VALUES (1),(2),(3),(4),(5),(6);
		INSERT INTO race_mcp_article_initial_discovery VALUES (true);
		INSERT INTO race_mcp_articles (
			id,account,title,url,published_at,body,body_fetched_at,body_failures,images
		) VALUES ('wechat:legacy','gh_fixture','Legacy','https://mp.weixin.qq.com/s/Legacy',now()-interval '1 hour',
			'Existing text',now(),4,'[{"index":1,"url":"https://mmbiz.qpic.cn/mmbiz_png/Legacy/640"}]');
		INSERT INTO race_mcp_article_subscriptions (id,binding,callback_url,secret,active_since,expires_at)
		VALUES ('sub_legacy','fixture-binding','https://events.example.invalid/callback','fixture',now()-interval '2 hours',now()+interval '1 hour');
		INSERT INTO race_mcp_article_deliveries (subscription_id,article_id,event_id,payload,attempts)
		VALUES ('sub_legacy','wechat:legacy','evt_legacy','{}',2);
	`
	if _, err := conn.Exec(t.Context(), old, pgx.QueryExecModeSimpleProtocol); err != nil {
		t.Fatal(err)
	}
	store := openFixture(t, dsn)
	var article articleRecord
	if err := store.db.WithContext(t.Context()).Where(&articleRecord{ID: "wechat:legacy"}).Take(&article).Error; err != nil ||
		article.NeedsImageBackfill || article.BodyFailures != 4 || article.Body != "Existing text" || len(article.Images) != 1 {
		t.Fatalf("existing article changed: %+v %v", article, err)
	}
	var delivery deliveryRecord
	if err := store.db.WithContext(t.Context()).Take(&delivery).Error; err != nil || delivery.EventID != "evt_legacy" || delivery.Attempts != 2 {
		t.Fatalf("existing delivery changed: %+v %v", delivery, err)
	}
	now := time.Now()
	if err := store.cleanup(t.Context(), now, time.Minute); err != nil {
		t.Fatal(err)
	}
	var queued int64
	if err := store.db.WithContext(t.Context()).Model(&deliveryRecord{}).Count(&queued).Error; err != nil || queued != 0 {
		t.Fatalf("retention did not cascade to pending deliveries: %d %v", queued, err)
	}
	if claimed, err := store.claim(t.Context(), now, true); err != nil || claimed {
		t.Fatalf("upgraded store repeated its initial discovery: %t %v", claimed, err)
	}
}

func TestGORMCoordinatesConcurrentFreshMigrations(t *testing.T) {
	dsn := testdb.URL(t)
	var workers sync.WaitGroup
	for range 2 {
		workers.Go(func() {
			store, err := Open(t.Context(), dsn)
			if err != nil {
				t.Errorf("concurrent migration: %v", err)
				return
			}
			store.Close()
		})
	}
	workers.Wait()
	store := openFixture(t, dsn)
	var versions []int
	if err := store.db.WithContext(t.Context()).Model(&migrationRecord{}).Order("version").Pluck("version", &versions).Error; err != nil ||
		len(versions) == 0 || versions[len(versions)-1] != len(versions) {
		t.Fatalf("migration records are incomplete or duplicated: %v %v", versions, err)
	}
}

func TestGORMUpgradesEmptyLegacyStore(t *testing.T) {
	dsn := testdb.URL(t)
	conn, err := pgx.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(t.Context())
	legacy := schema + pushIdentitySchema + `
		CREATE TABLE race_mcp_article_migrations (version integer PRIMARY KEY);
		INSERT INTO race_mcp_article_migrations VALUES (1),(2);
	`
	if _, err := conn.Exec(t.Context(), legacy, pgx.QueryExecModeSimpleProtocol); err != nil {
		t.Fatal(err)
	}
	store := openFixture(t, dsn)
	if claimed, err := store.claim(t.Context(), time.Now().Truncate(time.Minute), true); err != nil || !claimed {
		t.Fatalf("upgrade consumed an empty store's initial discovery: %t %v", claimed, err)
	}
}

func TestGORMRejectsIncompleteMigrationHistory(t *testing.T) {
	dsn := testdb.URL(t)
	store := openFixture(t, dsn)
	if err := store.db.WithContext(t.Context()).Delete(&migrationRecord{Version: 3}).Error; err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(t.Context(), dsn)
	if reopened != nil || err == nil || !strings.Contains(err.Error(), "could not migrate article database") {
		t.Fatalf("expected migration failure: %v %v", reopened, err)
	}
}

func TestGORMDoesNotExposeCredentialsOnOpenFailure(t *testing.T) {
	if db, err := Open(t.Context(), "invalid-connection-string-synthetic-secret"); db != nil || err == nil ||
		strings.Contains(err.Error(), "synthetic-secret") {
		t.Fatalf("invalid connection handling: %v %v", db, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if db, err := Open(ctx, "postgres://fixture:synthetic-secret@127.0.0.1:1/fixture?sslmode=disable"); db != nil || err == nil ||
		strings.Contains(err.Error(), "synthetic-secret") {
		t.Fatalf("canceled connection handling: %v %v", db, err)
	}
}

func TestGORMFailedUpgradeRollsBackSchemaAndVersion(t *testing.T) {
	dsn := testdb.URL(t)
	conn, err := pgx.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(t.Context())
	legacy := schema + pushIdentitySchema + initialDiscoverySchema + eventsSchema + publisherIdentitySchema + `
		CREATE TABLE race_mcp_article_migrations (version integer PRIMARY KEY);
		INSERT INTO race_mcp_article_migrations VALUES (1),(2),(3),(4),(5);
		DROP INDEX race_mcp_articles_pending_idx;
	`
	if _, err := conn.Exec(t.Context(), legacy, pgx.QueryExecModeSimpleProtocol); err != nil {
		t.Fatal(err)
	}
	store, err := Open(t.Context(), dsn)
	if store != nil || err == nil || !strings.Contains(err.Error(), "could not migrate article database") {
		t.Fatalf("expected migration failure when the old pending index is missing: %v %v", store, err)
	}
	var added bool
	err = conn.QueryRow(t.Context(), `SELECT EXISTS (
		SELECT 1 FROM information_schema.columns WHERE table_schema=current_schema()
		AND table_name='race_mcp_articles' AND column_name='images'
	) OR EXISTS (SELECT 1 FROM race_mcp_article_migrations WHERE version=6)`).Scan(&added)
	if err != nil || added {
		t.Fatalf("failed migration partially committed: %t %v", added, err)
	}
}
