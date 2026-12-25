package articles

import (
	"context"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (s *Store) refreshSubscription(ctx context.Context, binding string, sub subscription, ttl time.Duration) (time.Time, error) {
	var expires time.Time
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now, err := databaseNow(tx)
		if err != nil {
			return err
		}
		expires = now.Add(ttl)
		row := subscriptionRecord{
			ID: sub.id, Binding: binding, CallbackURL: sub.endpoint, Secret: sub.secret, ActiveSince: now, ExpiresAt: expires,
		}
		// Lock an existing subscription without losing its previous expiry.
		// This also handles two replicas inserting the same subscription.
		err = tx.Clauses(
			clause.OnConflict{Columns: []clause.Column{{Name: "id"}}, DoUpdates: clause.AssignmentColumns([]string{"id"})},
			clause.Returning{Columns: []clause.Column{{Name: "active_since"}, {Name: "expires_at"}}},
		).Create(&row).Error
		if err != nil {
			return err
		}
		if !row.ExpiresAt.After(now) {
			row.ActiveSince = now
		}
		return tx.Model(&row).UpdateColumns(map[string]any{
			"secret": sub.secret, "expires_at": expires, "active_since": row.ActiveSince,
		}).Error
	})
	return expires, err
}

func (s *Store) pruneDeliveries(ctx context.Context) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now, err := databaseNow(tx)
		if err != nil {
			return err
		}
		if err := tx.Where(clause.Lte{Column: "expires_at", Value: now}).Delete(&subscriptionRecord{}).Error; err != nil {
			return err
		}
		table := (deliveryRecord{}).TableName()
		inactive := tx.Model(&subscriptionRecord{}).Select("id").
			Where(clause.Eq{Column: "id", Value: clause.Column{Table: table, Name: "subscription_id"}}).
			Where(clause.Gt{Column: "active_since", Value: clause.Column{Table: table, Name: "occurred_at"}})
		return tx.Where(clause.Lte{Column: "occurred_at", Value: now.Add(-24 * time.Hour)}).
			Or("EXISTS (?)", inactive).Delete(&deliveryRecord{}).Error
	})
}

func nextDelivery(tx *gorm.DB, binding string, accounts []string, retention time.Duration, now time.Time) (deliveryRecord, error) {
	articles := tx.Model(&articleRecord{}).Select("id").Where(clause.IN{Column: "account", Values: stringValues(accounts)}).
		Where(clause.Gt{Column: "published_at", Value: now.Add(-retention)})
	var row deliveryRecord
	// Lock both the delivery and its subscription until the callback ends.
	// The article filter is a subquery so it does not lock the article row.
	err := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).InnerJoins("Subscription").
		Where(clause.Eq{Column: clause.Column{Table: "Subscription", Name: "binding"}, Value: binding}).
		Where(clause.Gt{Column: clause.Column{Table: "Subscription", Name: "expires_at"}, Value: now}).
		Where(clause.Lte{Column: "next_attempt", Value: now}).
		Where("article_id IN (?)", articles).
		Where(clause.Gte{Column: "occurred_at", Value: clause.Column{Table: "Subscription", Name: "active_since"}}).
		Where(clause.Gt{Column: "occurred_at", Value: now.Add(-24 * time.Hour)}).
		Order("next_attempt").Order("event_id").Take(&row).Error
	return row, err
}
