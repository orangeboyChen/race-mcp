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
	Provider   string `gorm:"primaryKey"`
	Payload    []byte
	ObservedAt time.Time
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

type historyState struct {
	Key            string `gorm:"primaryKey"`
	RetiredThrough uint64
}

func (historyState) TableName() string { return "race_history_state" }

func Migrate(db *gorm.DB) error { return db.AutoMigrate(&snapshot{}, &Change{}, &historyState{}) }

func lockHistory(tx *gorm.DB) (*historyState, error) {
	state := historyState{Key: "registration"}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&state).Error; err != nil {
		return nil, err
	}
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where(&historyState{Key: state.Key}).Take(&state).Error; err != nil {
		return nil, err
	}
	return &state, nil
}

// Remember actual retention deletions. Sequence gaps can also come from rolled
// back transactions and must never be treated as proof of missing history.
func pruneHistory(tx *gorm.DB, state *historyState) error {
	expired := clause.Lt{Column: "observed_at", Value: time.Now().Add(-30 * 24 * time.Hour)}
	var last Change
	err := tx.Where(expired).Order(clause.OrderByColumn{Column: clause.Column{Name: "id"}, Desc: true}).Take(&last).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if last.ID > state.RetiredThrough {
		if err := tx.Model(state).Update("retired_through", last.ID).Error; err != nil {
			return err
		}
		state.RetiredThrough = last.ID
	}
	return tx.Where(expired).Delete(&Change{}).Error
}

// Commit the baseline and its changes together. A row lock serializes replicas.
// Absence from a partial calendar never implies registration closure.
func Record(ctx context.Context, db *gorm.DB, provider string, races []Race) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		state, err := lockHistory(tx)
		if err != nil {
			return err
		}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&snapshot{Provider: provider, Payload: []byte("null")}).Error; err != nil {
			return err
		}
		var row snapshot
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where(&snapshot{Provider: provider}).Take(&row).Error; err != nil {
			return err
		}
		observedAt := time.Time{}
		for _, r := range races {
			if r.FetchedAt.IsZero() {
				return errors.New("race observation timestamp is required")
			}
			if r.FetchedAt.After(observedAt) {
				observedAt = r.FetchedAt
			}
		}
		if observedAt.IsZero() {
			observedAt = time.Now().UTC()
		}
		observedAt = observedAt.Truncate(time.Microsecond)
		if !row.ObservedAt.IsZero() && !observedAt.After(row.ObservedAt) {
			return pruneHistory(tx, state)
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
		if err = tx.Model(&row).Updates(map[string]any{"payload": payload, "observed_at": observedAt}).Error; err != nil {
			return err
		}
		return pruneHistory(tx, state)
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
	rows := []Change{}
	expiredCursor := false
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		state, err := lockHistory(tx)
		if err != nil {
			return err
		}
		if err := pruneHistory(tx, state); err != nil {
			return err
		}
		if after > 0 && after < state.RetiredThrough {
			expiredCursor = true
			return nil
		}
		return tx.Where(clause.Gt{Column: "id", Value: after}).Order(clause.OrderByColumn{Column: clause.Column{Name: "id"}}).Limit(limit).Find(&rows).Error
	})
	if err != nil {
		return nil, errors.New("registration history unavailable")
	}
	if expiredCursor {
		return nil, errExpiredCursor
	}
	return rows, nil
}

var errExpiredCursor = errors.New("change cursor predates retained history; restart from after_id=0")
