package articles

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lib/pq"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

const collectionLock int64 = 91605034232602

type Store struct {
	db          *gorm.DB
	connections *sql.DB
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
	db, err := gorm.Open(postgres.Open(databaseURL), &gorm.Config{
		DisableAutomaticPing: true, SkipDefaultTransaction: true, Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		return nil, errors.New("invalid article database configuration")
	}
	connections, err := db.DB()
	if err != nil {
		return nil, errors.New("invalid article database connection pool")
	}
	maxConnections := max(4, runtime.GOMAXPROCS(0))
	connections.SetMaxOpenConns(maxConnections)
	connections.SetMaxIdleConns(maxConnections)
	connections.SetConnMaxIdleTime(30 * time.Minute)
	connections.SetConnMaxLifetime(time.Hour)
	if err := connections.PingContext(ctx); err != nil {
		connections.Close()
		return nil, fmt.Errorf("could not reach article database (%s)", databaseFailure(err))
	}
	if err := migrate(ctx, db); err != nil {
		connections.Close()
		return nil, fmt.Errorf("could not migrate article database (%s)", databaseFailure(err))
	}
	return &Store{db: db, connections: connections}, nil
}

func (s *Store) Close() { _ = s.connections.Close() }

func databaseNow(db *gorm.DB) (time.Time, error) {
	var now time.Time
	err := db.Table("pg_catalog.pg_database").Select("CURRENT_TIMESTAMP").Limit(1).Row().Scan(&now)
	return now, err
}

func exists(query *gorm.DB) (bool, error) {
	var marker int
	found := query.Select("1").Limit(1).Scan(&marker)
	return found.RowsAffected != 0, found.Error
}

func hasCollectionHistory(tx *gorm.DB) (bool, error) {
	found, err := exists(tx.Model(&articleRecord{}))
	if err != nil || found {
		return found, err
	}
	return exists(tx.Model(&runRecord{}))
}

func (s *Store) claim(ctx context.Context, slot time.Time, initial bool) (bool, error) {
	var claimed bool
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := advisoryLock(tx, collectionLock); err != nil {
			return err
		}
		if initial {
			marker := markInitialDiscovery(tx)
			if marker.Error != nil || marker.RowsAffected == 0 {
				return marker.Error
			}
			if found, err := hasCollectionHistory(tx); err != nil || found {
				return err
			}
		}
		// A finished slot is never replayed. Later slots can proceed after
		// the previous worker's bounded discovery and shutdown window.
		active, err := exists(tx.Model(&runRecord{}).
			Where(clause.Eq{Column: "finished_at", Value: nil}).
			Where(clause.Gte{Column: "slot", Value: slot.Add(-discoveryTimeout - time.Minute)}))
		if err != nil || active {
			return err
		}
		result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&runRecord{Slot: slot})
		claimed = result.RowsAffected == 1
		if result.Error != nil || !claimed || initial {
			return result.Error
		}
		return markInitialDiscovery(tx).Error
	})
	return claimed && err == nil, err
}

func (s *Store) finish(ctx context.Context, slot time.Time, incomplete []string) error {
	return s.db.WithContext(ctx).Model(&runRecord{Slot: slot}).UpdateColumns(map[string]any{
		"finished_at": gorm.Expr("CURRENT_TIMESTAMP"), "incomplete_accounts": pq.StringArray(incomplete),
	}).Error
}

func (s *Store) cleanup(ctx context.Context, now time.Time, retention time.Duration) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where(clause.Lte{Column: "published_at", Value: now.Add(-retention)}).Delete(&articleRecord{}).Error; err != nil {
			return err
		}
		return tx.Where(clause.Lt{Column: "slot", Value: now.Add(-7 * 24 * time.Hour)}).Delete(&runRecord{}).Error
	})
}

func (s *Store) savePage(ctx context.Context, items []Article) (int64, error) {
	var inserted int64
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Serialize the alias lookup, promotion and insert across collectors.
		if err := advisoryLock(tx, collectionLock); err != nil {
			return err
		}
		for _, article := range items {
			stored, err := promoteOrFindArticle(tx, article)
			if err != nil {
				return err
			}
			if !stored {
				row := articleRecord{
					ID: article.ID, Account: article.Account, Title: article.Title,
					URL: article.URL, PublishedAt: article.PublishedAt, PublisherID: article.PublisherID,
				}
				if article.ArticleIndex != 0 {
					row.PushBiz, row.PushMID, row.ArticleIndex = &article.pushBiz, &article.pushMID, &article.ArticleIndex
				}
				if article.sourceSN != "" {
					row.SourceSN = &article.sourceSN
				}
				created := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
				if created.Error != nil {
					return created.Error
				}
				inserted += created.RowsAffected
				if created.RowsAffected == 1 {
					continue
				}
			}
			if err := fillPublisher(tx, article); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return inserted, nil
}

func pushIdentity(a Article) articleRecord {
	return articleRecord{PushBiz: &a.pushBiz, PushMID: &a.pushMID, ArticleIndex: &a.ArticleIndex}
}

func promoteOrFindArticle(tx *gorm.DB, article Article) (bool, error) {
	if article.ArticleIndex == 0 {
		if article.sourceSN == "" {
			return false, nil
		}
		return exists(tx.Model(&articleRecord{}).Where(&articleRecord{SourceSN: &article.sourceSN}).
			Where(clause.Neq{Column: "article_index", Value: nil}))
	}
	if found, err := exists(tx.Model(&articleRecord{}).Where(pushIdentity(article))); err != nil || found {
		return found, err
	}
	var aliases []string
	err := tx.Model(&articleRecord{}).
		Where(clause.IN{Column: "id", Values: []any{article.ID, article.fallbackID}}).
		Where(clause.Eq{Column: "article_index", Value: nil}).Pluck("id", &aliases).Error
	if err != nil || len(aliases) == 0 {
		return false, err
	}
	// Prefer the canonical ID when both variants already exist.
	id := aliases[0]
	if len(aliases) > 1 {
		id = article.ID
	}
	var signature *string
	if article.sourceSN != "" {
		signature = &article.sourceSN
	}
	result := tx.Model(&articleRecord{ID: id}).UpdateColumns(map[string]any{
		"push_biz": article.pushBiz, "push_mid": article.pushMID, "article_index": article.ArticleIndex,
		"source_sn": signature, "url": article.URL,
	})
	return result.RowsAffected != 0, result.Error
}

func fillPublisher(tx *gorm.DB, article Article) error {
	if article.PublisherID == "" {
		return nil
	}
	identity := tx.Session(&gorm.Session{NewDB: true}).Where(&articleRecord{ID: article.ID})
	if article.ArticleIndex > 0 {
		identity = identity.Or(pushIdentity(article))
	} else if article.sourceSN != "" {
		identity = identity.Or(&articleRecord{SourceSN: &article.sourceSN})
	}
	return tx.Model(&articleRecord{}).Where(&articleRecord{Account: article.Account}).
		Where(clause.Eq{Column: "publisher_id", Value: ""}).Where(identity).UpdateColumn("publisher_id", article.PublisherID).Error
}

type pendingArticle struct {
	id, url   string
	published time.Time
	failures  int
	backfill  bool
}

func bodyPending(tx *gorm.DB) *gorm.DB {
	return tx.Session(&gorm.Session{NewDB: true}).Where(clause.Eq{Column: "body_fetched_at", Value: nil}).
		Or(&articleRecord{NeedsImageBackfill: true})
}

func (s *Store) claimBody(ctx context.Context, cutoff time.Time, accounts []string) (pendingArticle, error) {
	var pending pendingArticle
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now, err := databaseNow(tx)
		if err != nil {
			return err
		}
		var row articleRecord
		err = tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
			Select("id", "url", "published_at", "body_failures", "needs_image_backfill").
			Where(clause.IN{Column: "account", Values: stringValues(accounts)}).
			Where(clause.Gt{Column: "published_at", Value: cutoff}).Where(bodyPending(tx)).
			Where(clause.Lt{Column: "body_failures", Value: 6}).
			Where(clause.Lte{Column: "next_body_attempt", Value: now}).
			Order("needs_image_backfill").Order("next_body_attempt").Order("published_at DESC").Order("id").Take(&row).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := tx.Model(&row).UpdateColumn("next_body_attempt", now.Add(2*time.Minute)).Error; err != nil {
			return err
		}
		pending = pendingArticle{row.ID, row.URL, row.PublishedAt, row.BodyFailures, row.NeedsImageBackfill}
		return nil
	})
	return pending, err
}

func stringValues(items []string) []any {
	values := make([]any, len(items))
	for i, item := range items {
		values[i] = item
	}
	return values
}

func (s *Store) saveBody(ctx context.Context, id string, doc articlePage, eventBinding string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row articleRecord
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where(&articleRecord{ID: id}).Where(bodyPending(tx)).Take(&row).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		now, err := databaseNow(tx)
		if err != nil {
			return err
		}
		if doc.title != "" {
			row.Title = doc.title
		}
		if doc.images == nil {
			doc.images = []ArticleImage{}
		}
		images, err := json.Marshal(doc.images)
		if err != nil {
			return err
		}
		backfill := row.NeedsImageBackfill
		if err := tx.Model(&row).UpdateColumns(map[string]any{
			"author": doc.author, "publisher": doc.publisher, "body": doc.body, "title": row.Title,
			"images": images, "body_fetched_at": now, "needs_image_backfill": false,
		}).Error; err != nil {
			return err
		}
		if eventBinding == "" || backfill {
			return nil
		}
		return enqueueArticleEvent(tx, eventBinding, row, doc, now)
	})
}

func enqueueArticleEvent(tx *gorm.DB, binding string, article articleRecord, doc articlePage, now time.Time) error {
	var subscribers []string
	err := tx.Model(&subscriptionRecord{}).Where(&subscriptionRecord{Binding: binding}).
		Where(clause.Lt{Column: "active_since", Value: article.PublishedAt}).
		Where(clause.Gt{Column: "expires_at", Value: now}).Pluck("id", &subscribers).Error
	if err != nil || len(subscribers) == 0 {
		return err
	}
	status := "available"
	if doc.body == "" {
		status = "image_only"
	}
	payload, err := json.Marshal(map[string]any{
		"article_id": article.ID, "account": article.Account, "publisher": doc.publisher, "publisher_id": article.PublisherID,
		"title": article.Title, "published_at": article.PublishedAt.UTC(), "source_url": article.URL, "body_status": status,
	})
	if err != nil {
		return err
	}
	// A body may be extracted shortly ahead of its publication time.
	due := now
	if article.PublishedAt.After(due) {
		due = article.PublishedAt
	}
	eventID := "evt_" + rand.Text()
	deliveries := make([]deliveryRecord, 0, len(subscribers))
	for _, id := range subscribers {
		deliveries = append(deliveries, deliveryRecord{
			SubscriptionID: id, ArticleID: article.ID, EventID: eventID, OccurredAt: due, NextAttempt: due, Payload: payload,
		})
	}
	return tx.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(&deliveries, 100).Error
}

func (s *Store) deferBody(ctx context.Context, id string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row articleRecord
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id", "body_failures").
			Where(&articleRecord{ID: id}).Where(bodyPending(tx)).Take(&row).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		now, err := databaseNow(tx)
		if err != nil {
			return err
		}
		return tx.Model(&row).UpdateColumns(map[string]any{
			"body_failures": row.BodyFailures + 1, "next_body_attempt": now.Add(time.Hour << min(row.BodyFailures, 5)),
		}).Error
	})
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
