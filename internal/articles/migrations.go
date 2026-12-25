package articles

import (
	"context"
	"errors"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const migrationLock int64 = 91605034232601

// Keep the existing PostgreSQL lock keys so old and new replicas coordinate
// during a rolling upgrade. GORM builds the SELECT around the native function.
func advisoryLock(tx *gorm.DB, key int64) error {
	var ignored any
	return tx.Table("pg_catalog.pg_database").Select("pg_advisory_xact_lock(?)", key).Limit(1).Row().Scan(&ignored)
}

func migrate(ctx context.Context, db *gorm.DB) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := advisoryLock(tx, migrationLock); err != nil {
			return err
		}
		m := tx.Migrator()
		if !m.HasTable(&migrationRecord{}) {
			if err := m.CreateTable(&migrationRecord{}); err != nil {
				return err
			}
		}
		var versions []int
		if err := tx.Model(&migrationRecord{}).Order("version").Pluck("version", &versions).Error; err != nil {
			return err
		}
		upgrades := []func(*gorm.DB) error{
			addPushIdentity, addInitialDiscovery, createEventRecords, addPublisherIdentity, addArticleMedia,
		}
		if len(versions) == 0 {
			// A fresh store gets the complete schema. Existing installations
			// continue from their recorded version, including intermediate ones.
			if err := m.CreateTable(&articleRecord{}, &runRecord{}, &initialDiscoveryRecord{}, &subscriptionRecord{}, &deliveryRecord{}); err != nil {
				return err
			}
			return recordVersions(tx, len(upgrades)+1)
		}
		for i, version := range versions {
			if version != i+1 {
				return errors.New("article migration history is incomplete")
			}
		}
		for i, apply := range upgrades {
			version := i + 2
			if version <= len(versions) {
				continue
			}
			if err := apply(tx); err != nil {
				return err
			}
			if err := tx.Create(&migrationRecord{Version: version}).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func recordVersions(tx *gorm.DB, number int) error {
	versions := make([]migrationRecord, number)
	for i := range versions {
		versions[i].Version = i + 1
	}
	return tx.Create(&versions).Error
}

func createEventRecords(tx *gorm.DB) error {
	return tx.Migrator().CreateTable(&subscriptionRecord{}, &deliveryRecord{})
}

func addArticleColumns(tx *gorm.DB, fields ...string) error {
	for _, field := range fields {
		if err := tx.Migrator().AddColumn(&articleRecord{}, field); err != nil {
			return err
		}
	}
	return nil
}

func addPushIdentity(tx *gorm.DB) error {
	if err := addArticleColumns(tx, "PushBiz", "PushMID", "ArticleIndex", "SourceSN"); err != nil {
		return err
	}
	m := tx.Migrator()
	if err := m.CreateConstraint(&articleRecord{}, "race_mcp_article_push_identity_check"); err != nil {
		return err
	}
	if err := m.CreateIndex(&articleRecord{}, "race_mcp_article_push_idx"); err != nil {
		return err
	}
	return m.CreateIndex(&articleRecord{}, "race_mcp_article_sn_idx")
}

func addInitialDiscovery(tx *gorm.DB) error {
	if err := tx.Migrator().CreateTable(&initialDiscoveryRecord{}); err != nil {
		return err
	}
	found, err := hasCollectionHistory(tx)
	if err != nil || !found {
		return err
	}
	return markInitialDiscovery(tx).Error
}

func addPublisherIdentity(tx *gorm.DB) error {
	if err := addArticleColumns(tx, "PublisherID"); err != nil {
		return err
	}
	var accounts []string
	if err := tx.Model(&articleRecord{}).Distinct().Pluck("account", &accounts).Error; err != nil {
		return err
	}
	for _, account := range accounts {
		if originalAccountID.MatchString(account) {
			if err := tx.Model(&articleRecord{}).Where(&articleRecord{Account: account}).UpdateColumn("publisher_id", account).Error; err != nil {
				return err
			}
		}
	}
	return nil
}

func addArticleMedia(tx *gorm.DB) error {
	if err := addArticleColumns(tx, "Images", "NeedsImageBackfill"); err != nil {
		return err
	}
	m := tx.Migrator()
	if err := m.CreateConstraint(&articleRecord{}, "race_mcp_article_images_array_check"); err != nil {
		return err
	}
	if err := tx.Session(&gorm.Session{AllowGlobalUpdate: true}).Model(&articleRecord{}).UpdateColumns(map[string]any{
		"needs_image_backfill": true, "body_failures": 0, "next_body_attempt": gorm.Expr("CURRENT_TIMESTAMP"),
	}).Error; err != nil {
		return err
	}
	if err := m.DropIndex(&articleRecord{}, "race_mcp_articles_pending_idx"); err != nil {
		return err
	}
	return m.CreateIndex(&articleRecord{}, "race_mcp_articles_pending_idx")
}

func markInitialDiscovery(tx *gorm.DB) *gorm.DB {
	return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&initialDiscoveryRecord{Singleton: true})
}
