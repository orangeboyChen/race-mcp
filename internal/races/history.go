package races

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type snapshot struct {
	Provider string `gorm:"primaryKey"`
	Payload  []byte
}

func (snapshot) TableName() string { return "race_snapshots" }

type Change struct {
	ID             uint64    `json:"id" gorm:"primaryKey;autoIncrement"`
	RaceID         string    `json:"race_id"`
	Name           string    `json:"name"`
	Province       string    `json:"province"`
	Kind           string    `json:"kind"`
	PreviousStatus string    `json:"previous_source_status,omitempty"`
	Status         string    `json:"source_status"`
	ObservedAt     time.Time `json:"observed_at" gorm:"index"`
	SourceURL      string    `json:"source_url"`
}

func (Change) TableName() string { return "race_registration_changes" }

func Migrate(db *gorm.DB) error { return db.AutoMigrate(&snapshot{}, &Change{}) }

// Commit the baseline and its changes together. A row lock serializes replicas.
// Absence from a partial calendar never implies registration closure.
func Record(ctx context.Context, db *gorm.DB, provider string, races []Race) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&snapshot{Provider: provider, Payload: []byte("null")}).Error; err != nil {
			return err
		}
		var row snapshot
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&row, "provider = ?", provider).Error; err != nil {
			return err
		}
		var previous map[string]string
		if err := json.Unmarshal(row.Payload, &previous); err != nil {
			return errors.New("invalid stored race baseline")
		}
		initial := previous == nil
		if initial {
			previous = map[string]string{}
		}
		for _, r := range races {
			old, known := previous[r.ID]
			if !initial && (!known || old != r.Status) {
				kind := "registration.updated"
				switch {
				case !known:
					kind = "race.discovered"
				case r.Status == "open":
					kind = "registration.opened"
				case r.Status == "closed":
					kind = "registration.closed"
				case r.Status == "cancelled":
					kind = "race.cancelled"
				case r.Status == "ended":
					kind = "race.ended"
				}
				change := Change{RaceID: r.ID, Name: r.Name, Province: r.Province, Kind: kind, PreviousStatus: old, Status: r.Status, ObservedAt: r.FetchedAt, SourceURL: r.SourceURL}
				if err := tx.Create(&change).Error; err != nil {
					return err
				}
			}
			previous[r.ID] = r.Status
		}
		payload, err := json.Marshal(previous)
		if err != nil {
			return err
		}
		if err = tx.Model(&row).Update("payload", payload).Error; err != nil {
			return err
		}
		return tx.Where("observed_at < ?", time.Now().Add(-30*24*time.Hour)).Delete(&Change{}).Error
	})
}

func Changes(ctx context.Context, db *gorm.DB, after uint64, limit int) ([]Change, error) {
	if db == nil {
		return nil, errors.New("registration history requires DATABASE_URL")
	}
	if limit == 0 {
		limit = 50
	}
	if limit < 1 || limit > 200 {
		return nil, errors.New("limit must be 1..200")
	}
	var first Change
	err := db.WithContext(ctx).Order("id").First(&first).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, errors.New("registration history unavailable")
	}
	if after > 0 && first.ID > 0 && after < first.ID-1 {
		return nil, errors.New("change cursor predates retained history; restart from after_id=0")
	}
	rows := []Change{}
	if err = db.WithContext(ctx).Where("id > ?", after).Order("id").Limit(limit).Find(&rows).Error; err != nil {
		return nil, errors.New("registration history unavailable")
	}
	return rows, nil
}
