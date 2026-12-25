package articles

import (
	"context"
	"crypto/rand"
	_ "embed"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed schema.sql
var schema string

//go:embed push_identity.sql
var pushIdentitySchema string

//go:embed initial_discovery.sql
var initialDiscoverySchema string

//go:embed events.sql
var eventsSchema string

//go:embed publisher_identity.sql
var publisherIdentitySchema string

//go:embed article_media.sql
var articleMediaSchema string

const (
	migrationLock  int64 = 91605034232601
	collectionLock int64 = 91605034232602
)

type Store struct {
	pool *pgxpool.Pool
}

type Article struct {
	ID            string         `json:"id"`
	Account       string         `json:"account"`
	Title         string         `json:"title"`
	Author        string         `json:"author"`
	Publisher     string         `json:"publisher"`
	PublisherID   string         `json:"publisher_id"`
	Body          string         `json:"body"`
	Images        []ArticleImage `json:"images"`
	URL           string         `json:"url"`
	PublishedAt   time.Time      `json:"published_at"`
	BodyFetchedAt *time.Time     `json:"body_fetched_at"`
	BodyStatus    string         `json:"body_status"`
	ArticleIndex  int            `json:"article_index,omitempty"`

	pushBiz, pushMID, sourceSN, fallbackID string
}

type collectionRun struct {
	Slot               time.Time  `json:"slot"`
	FinishedAt         *time.Time `json:"finished_at"`
	IncompleteAccounts []string   `json:"incomplete_accounts"`
}

func Open(ctx context.Context, databaseURL string) (*Store, error) {
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return nil, errors.New("invalid article database configuration")
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("could not reach article database (%s)", databaseFailure(err))
	}
	if err := migrate(ctx, pool); err != nil {
		pool.Close()
		return nil, fmt.Errorf("could not migrate article database (%s)", databaseFailure(err))
	}
	return &Store{pool: pool}, nil
}

func (s *Store) Close() { s.pool.Close() }

func migrate(ctx context.Context, pool *pgxpool.Pool) error {
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", migrationLock); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS race_mcp_article_migrations
			(version integer PRIMARY KEY)`); err != nil {
			return err
		}
		for i, ddl := range []string{schema, pushIdentitySchema, initialDiscoverySchema, eventsSchema, publisherIdentitySchema, articleMediaSchema} {
			version := i + 1
			var applied bool
			err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM race_mcp_article_migrations WHERE version=$1)", version).Scan(&applied)
			if err != nil {
				return err
			}
			if applied {
				continue
			}
			if _, err := tx.Exec(ctx, ddl, pgx.QueryExecModeSimpleProtocol); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "INSERT INTO race_mcp_article_migrations (version) VALUES ($1)", version); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) claim(ctx context.Context, slot time.Time, initial bool) (bool, error) {
	var claimed bool
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", collectionLock); err != nil {
			return err
		}
		if initial {
			// The startup decision survives an empty response, failure and retention cleanup.
			var eligible bool
			err := tx.QueryRow(ctx, `WITH first_start AS (
					INSERT INTO race_mcp_article_initial_discovery (singleton) VALUES (true)
					ON CONFLICT DO NOTHING RETURNING singleton
				)
				SELECT EXISTS (SELECT 1 FROM first_start)
					AND NOT EXISTS (SELECT 1 FROM race_mcp_articles)
					AND NOT EXISTS (SELECT 1 FROM race_mcp_article_runs)`).Scan(&eligible)
			if err != nil || !eligible {
				return err
			}
		}
		// An interrupted slot is never replayed. Other slots can start once
		// the previous worker's bounded collection and shutdown window expires.
		tag, err := tx.Exec(ctx, `INSERT INTO race_mcp_article_runs (slot)
			SELECT $1::timestamptz WHERE NOT EXISTS (
				SELECT 1 FROM race_mcp_article_runs WHERE finished_at IS NULL AND slot >= $2
			) ON CONFLICT DO NOTHING`, slot, slot.Add(-discoveryTimeout-time.Minute))
		claimed = tag.RowsAffected() == 1
		if err != nil || !claimed || initial {
			return err
		}
		// A scheduled run can supply the initial discovery in the same transaction.
		_, err = tx.Exec(ctx, `INSERT INTO race_mcp_article_initial_discovery (singleton)
			VALUES (true) ON CONFLICT DO NOTHING`)
		return err
	})
	return claimed && err == nil, err
}

func (s *Store) finish(ctx context.Context, slot time.Time, incomplete []string) error {
	_, err := s.pool.Exec(ctx, `UPDATE race_mcp_article_runs SET finished_at=now(), incomplete_accounts=$2
		WHERE slot=$1`, slot, incomplete)
	return err
}

func (s *Store) cleanup(ctx context.Context, now time.Time, retention time.Duration) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "DELETE FROM race_mcp_articles WHERE published_at <= $1", now.Add(-retention)); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "DELETE FROM race_mcp_article_runs WHERE slot < $1", now.Add(-7*24*time.Hour))
		return err
	})
}

func (s *Store) savePage(ctx context.Context, items []Article) (int64, error) {
	var inserted int64
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		batch := &pgx.Batch{}
		for _, article := range items {
			// Promote a previously seen short-link or legacy row in place when
			// the provider later supplies the push identity. Preserve fetched bodies.
			batch.Queue(`WITH promoted AS (
					UPDATE race_mcp_articles SET push_biz=$6, push_mid=$7, article_index=$8,
						source_sn=NULLIF($9, ''), url=$4
					WHERE id=(SELECT id FROM race_mcp_articles WHERE id IN ($1, $10)
						AND article_index IS NULL ORDER BY (id=$1) DESC LIMIT 1) AND $8::integer>0
						AND NOT EXISTS (SELECT 1 FROM race_mcp_articles
							WHERE push_biz=$6 AND push_mid=$7 AND article_index=$8)
					RETURNING id
				)
				INSERT INTO race_mcp_articles (id, account, title, url, published_at, push_biz, push_mid, article_index, source_sn, publisher_id)
				SELECT $1, $2, $3, $4, $5, NULLIF($6, ''), NULLIF($7, ''), NULLIF($8, 0), NULLIF($9, ''), $11
				WHERE NOT EXISTS (SELECT 1 FROM promoted)
					AND NOT ($8=0 AND $9<>'' AND EXISTS (
						SELECT 1 FROM race_mcp_articles WHERE source_sn=$9 AND article_index IS NOT NULL
					))
				ON CONFLICT DO NOTHING`,
				article.ID, article.Account, article.Title, article.URL, article.PublishedAt,
				article.pushBiz, article.pushMID, article.ArticleIndex, article.sourceSN, article.fallbackID, article.PublisherID).
				Exec(func(tag pgconn.CommandTag) error {
					inserted += tag.RowsAffected()
					return nil
				})
			if article.PublisherID != "" {
				// Fill missing publisher IDs on known articles without treating
				// a metadata update as a new article for pagination.
				batch.Queue(`UPDATE race_mcp_articles SET publisher_id=$1 WHERE publisher_id=''
					AND account=$2 AND (id=$3 OR (push_biz=$4 AND push_mid=$5 AND article_index=$6)
						OR ($6=0 AND $7<>'' AND source_sn=$7))`,
					article.PublisherID, article.Account, article.ID, article.pushBiz, article.pushMID, article.ArticleIndex, article.sourceSN)
			}
		}
		return tx.SendBatch(ctx, batch).Close()
	})
	return inserted, err
}

type pendingArticle struct {
	id, url   string
	published time.Time
	failures  int
	backfill  bool
}

func (s *Store) claimBody(ctx context.Context, cutoff time.Time, accounts []string) (pendingArticle, error) {
	var p pendingArticle
	// Claim an individual public GET across replicas. The lease outlives the
	// bounded request and allows a different worker to recover after a crash.
	err := s.pool.QueryRow(ctx, `WITH picked AS (
			SELECT id FROM race_mcp_articles
			WHERE account=ANY($1) AND published_at>$2 AND (body_fetched_at IS NULL OR needs_image_backfill)
				AND body_failures<6 AND next_body_attempt<=now()
			ORDER BY needs_image_backfill, next_body_attempt, published_at DESC, id LIMIT 1 FOR UPDATE SKIP LOCKED
		)
		UPDATE race_mcp_articles AS a SET next_body_attempt=now() + interval '2 minutes'
		FROM picked WHERE a.id=picked.id RETURNING a.id, a.url, a.published_at, a.body_failures, a.needs_image_backfill`, accounts, cutoff).
		Scan(&p.id, &p.url, &p.published, &p.failures, &p.backfill)
	if errors.Is(err, pgx.ErrNoRows) {
		return pendingArticle{}, nil
	}
	return p, err
}

func (s *Store) saveBody(ctx context.Context, id string, doc articlePage, eventBinding string) error {
	// Only the first body write can enqueue an event. Metadata discovery and
	// subsequent body attempts cannot emit a second event for the same article.
	// Discovery accepts a small future time window. Hold those deliveries
	// until publication instead of dropping them when the body arrives early.
	_, err := s.pool.Exec(ctx, `WITH prior AS (
			SELECT id, needs_image_backfill FROM race_mcp_articles
			WHERE id=$1 AND (body_fetched_at IS NULL OR needs_image_backfill) FOR UPDATE
		), saved AS (
			UPDATE race_mcp_articles a SET author=$2, publisher=$3, body=$4, body_fetched_at=now(),
				title=COALESCE(NULLIF($5, ''), a.title), images=COALESCE($8::jsonb, '[]'),
				needs_image_backfill=false
			FROM prior WHERE a.id=prior.id
			RETURNING a.id, a.account, a.publisher, a.publisher_id, a.title, a.published_at, a.url,
				a.body, prior.needs_image_backfill
		)
		INSERT INTO race_mcp_article_deliveries (subscription_id, article_id, event_id, occurred_at, next_attempt, payload)
		SELECT sub.id, a.id, $7, GREATEST(now(), a.published_at), GREATEST(now(), a.published_at), jsonb_build_object(
			'article_id', a.id, 'account', a.account, 'publisher', a.publisher, 'publisher_id', a.publisher_id,
			'title', a.title, 'published_at', a.published_at, 'source_url', a.url,
			'body_status', CASE WHEN a.body='' THEN 'image_only' ELSE 'available' END)
		FROM saved a JOIN race_mcp_article_subscriptions sub ON sub.binding=$6
			AND sub.active_since<a.published_at AND sub.expires_at>now()
		WHERE $6<>'' AND NOT a.needs_image_backfill
		ON CONFLICT DO NOTHING`, id, doc.author, doc.publisher, doc.body, doc.title, eventBinding, "evt_"+rand.Text(), doc.images)
	return err
}

func (s *Store) deferBody(ctx context.Context, id string) error {
	_, err := s.pool.Exec(ctx, `UPDATE race_mcp_articles SET
		next_body_attempt=now() + (2 ^ LEAST(body_failures, 5)) * interval '1 hour',
		body_failures=body_failures+1 WHERE id=$1 AND (body_fetched_at IS NULL OR needs_image_backfill)`, id)
	return err
}

// Log SQLSTATE instead of driver error text, which can expose database details.
func databaseFailure(err error) string {
	var pgErr *pgconn.PgError
	switch {
	case errors.As(err, &pgErr):
		return pgErr.SQLState()
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "database_error"
	}
}
