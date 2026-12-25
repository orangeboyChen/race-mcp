package articles

import (
	"encoding/json"
	"time"

	"github.com/lib/pq"
)

type articleRecord struct {
	ID                 string    `gorm:"type:text;primaryKey;index:race_mcp_articles_recent_idx,priority:2,sort:desc;index:race_mcp_articles_pending_idx,priority:4,where:body_fetched_at IS NULL OR needs_image_backfill"`
	Account            string    `gorm:"type:text;not null"`
	Title              string    `gorm:"type:text;not null"`
	Author             string    `gorm:"type:text;not null;default:''"`
	Publisher          string    `gorm:"type:text;not null;default:''"`
	PublisherID        string    `gorm:"type:text;not null;default:''"`
	Body               string    `gorm:"type:text;not null;default:''"`
	URL                string    `gorm:"column:url;type:text;not null"`
	PublishedAt        time.Time `gorm:"not null;index:race_mcp_articles_recent_idx,priority:1,sort:desc;index:race_mcp_articles_pending_idx,priority:3,sort:desc"`
	BodyFetchedAt      *time.Time
	NextBodyAttempt    time.Time      `gorm:"not null;default:CURRENT_TIMESTAMP;index:race_mcp_articles_pending_idx,priority:2"`
	BodyFailures       int            `gorm:"type:integer;not null;default:0"`
	PushBiz            *string        `gorm:"type:text;uniqueIndex:race_mcp_article_push_idx,priority:1,where:article_index IS NOT NULL"`
	PushMID            *string        `gorm:"column:push_mid;type:text;uniqueIndex:race_mcp_article_push_idx,priority:2"`
	ArticleIndex       *int           `gorm:"type:integer;uniqueIndex:race_mcp_article_push_idx,priority:3;check:race_mcp_article_push_identity_check,(push_biz IS NULL AND push_mid IS NULL AND article_index IS NULL) OR (push_biz IS NOT NULL AND push_mid IS NOT NULL AND article_index IS NOT NULL AND article_index BETWEEN 1 AND 8)"`
	SourceSN           *string        `gorm:"column:source_sn;type:text;index:race_mcp_article_sn_idx,where:source_sn IS NOT NULL"`
	Images             []ArticleImage `gorm:"serializer:json;type:jsonb;not null;default:'[]';check:race_mcp_article_images_array_check,jsonb_typeof(images) = 'array'"`
	NeedsImageBackfill bool           `gorm:"not null;default:false;index:race_mcp_articles_pending_idx,priority:1"`
}

func (articleRecord) TableName() string { return "race_mcp_articles" }

type runRecord struct {
	Slot               time.Time `gorm:"primaryKey"`
	FinishedAt         *time.Time
	IncompleteAccounts pq.StringArray `gorm:"type:text[];not null;default:'{}'"`
}

func (runRecord) TableName() string { return "race_mcp_article_runs" }

type initialDiscoveryRecord struct {
	Singleton bool `gorm:"primaryKey;check:race_mcp_article_initial_discovery_singleton_check,singleton"`
}

func (initialDiscoveryRecord) TableName() string { return "race_mcp_article_initial_discovery" }

type subscriptionRecord struct {
	ID          string    `gorm:"type:text;primaryKey"`
	Binding     string    `gorm:"type:text;not null;index:race_mcp_article_subscriptions_active_idx,priority:1"`
	CallbackURL string    `gorm:"column:callback_url;type:text;not null"`
	Secret      []byte    `gorm:"type:bytea;not null"`
	ActiveSince time.Time `gorm:"not null"`
	ExpiresAt   time.Time `gorm:"not null;index:race_mcp_article_subscriptions_active_idx,priority:2"`
}

func (subscriptionRecord) TableName() string { return "race_mcp_article_subscriptions" }

type deliveryRecord struct {
	SubscriptionID string             `gorm:"type:text;primaryKey"`
	ArticleID      string             `gorm:"type:text;primaryKey;index:race_mcp_article_deliveries_article_idx"`
	Subscription   subscriptionRecord `gorm:"foreignKey:SubscriptionID;constraint:OnDelete:CASCADE"`
	Article        articleRecord      `gorm:"foreignKey:ArticleID;constraint:OnDelete:CASCADE"`
	EventID        string             `gorm:"type:text;not null"`
	OccurredAt     time.Time          `gorm:"not null;default:CURRENT_TIMESTAMP"`
	Payload        json.RawMessage    `gorm:"type:jsonb;not null"`
	Attempts       int                `gorm:"type:integer;not null;default:0"`
	NextAttempt    time.Time          `gorm:"not null;default:CURRENT_TIMESTAMP;index:race_mcp_article_deliveries_due_idx"`
}

func (deliveryRecord) TableName() string { return "race_mcp_article_deliveries" }

type migrationRecord struct {
	Version int `gorm:"type:integer;primaryKey;autoIncrement:false"`
}

func (migrationRecord) TableName() string { return "race_mcp_article_migrations" }
