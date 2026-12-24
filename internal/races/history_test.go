package races

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/orangeboyChen/race-mcp/internal/testdb"
)

func TestDurableChanges(t *testing.T) {
	db := testdb.Open(t, &snapshot{}, &Change{}, &historyState{})
	ctx := t.Context()
	r := Race{ID: "calendar:1", Name: "Synthetic Race", Province: "广东", Status: "upcoming", FetchedAt: time.Now().UTC()}
	if err := Record(ctx, db, "calendar", []Race{r}); err != nil {
		t.Fatal(err)
	}
	rows, err := Changes(ctx, db, 0, 0)
	if err != nil || len(rows) != 0 {
		t.Fatalf("baseline emitted events: %+v %v", rows, err)
	}
	r.Status = "open"
	r.FetchedAt = time.Now().UTC()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if err := Record(ctx, db, "calendar", []Race{r}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	rows, err = Changes(ctx, db, 0, 1)
	if err != nil || len(rows) != 1 || rows[0].Kind != "registration.opened" || rows[0].PreviousStatus != "upcoming" {
		t.Fatalf("transition: %+v %v", rows, err)
	}
	cursor := rows[0].ID
	if err = Record(ctx, db, "calendar", nil); err != nil {
		t.Fatal(err)
	}
	rows, err = Changes(ctx, db, cursor, 50)
	if err != nil || len(rows) != 0 {
		t.Fatalf("absence emitted closure: %+v %v", rows, err)
	}
	s := &Service{Provider: &fakeProvider{}, DB: db}
	if _, err = s.Search(ctx, Filter{}); err != nil {
		t.Fatal(err)
	}
	r.Status = "closed"
	r.FetchedAt = time.Now().UTC()
	if err = Record(ctx, db, "calendar", []Race{r}); err != nil {
		t.Fatal(err)
	}
	rows, err = Changes(ctx, db, cursor, 50)
	if err != nil || len(rows) != 2 || rows[len(rows)-1].Kind != "registration.closed" {
		t.Fatalf("restart/history: %+v %v", rows, err)
	}
	if _, err = Changes(ctx, db, 0, 201); err == nil {
		t.Fatal("invalid limit accepted")
	}
}

func TestHistoryRejectsOlderObservations(t *testing.T) {
	db := testdb.Open(t, &snapshot{}, &Change{}, &historyState{})
	base := time.Now().Add(-time.Minute).UTC()
	r := Race{ID: "calendar:1", Status: "upcoming", FetchedAt: base}
	if err := Record(t.Context(), db, "calendar", []Race{r}); err != nil {
		t.Fatal(err)
	}
	r.Status, r.FetchedAt = "open", base.Add(20*time.Second)
	if err := Record(t.Context(), db, "calendar", []Race{r}); err != nil {
		t.Fatal(err)
	}
	r.Status, r.FetchedAt = "closed", base.Add(10*time.Second)
	if err := Record(t.Context(), db, "calendar", []Race{r}); err != nil {
		t.Fatal(err)
	}
	rows, err := Changes(t.Context(), db, 0, 50)
	if err != nil || len(rows) != 1 || rows[0].Status != "open" {
		t.Fatalf("old observation changed history: %+v %v", rows, err)
	}
}

func TestHistoryCursorUsesRetentionWatermark(t *testing.T) {
	db := testdb.Open(t, &snapshot{}, &Change{}, &historyState{})
	// Explicit IDs reproduce sequence gaps without SQL or database sequence manipulation.
	changes := []Change{{ID: 100, ObservedAt: time.Now()}, {ID: 110, ObservedAt: time.Now()}}
	if err := db.Create(&changes).Error; err != nil {
		t.Fatal(err)
	}
	rows, err := Changes(t.Context(), db, 50, 50)
	if err != nil || len(rows) != 2 {
		t.Fatalf("sequence gap rejected valid cursor: %+v %v", rows, err)
	}
	if err := db.Model(&Change{}).Where(&Change{ID: 100}).Update("observed_at", time.Now().Add(-31*24*time.Hour)).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := Changes(t.Context(), db, 50, 50); !errors.Is(err, errExpiredCursor) {
		t.Fatalf("expired cursor accepted: %v", err)
	}
	if rows, err := Changes(t.Context(), db, 0, 50); err != nil || len(rows) != 1 || rows[0].ID != 110 {
		t.Fatalf("retained records: %+v %v", rows, err)
	}
	if err := db.Model(&Change{}).Where(&Change{ID: 110}).Update("observed_at", time.Now().Add(-31*24*time.Hour)).Error; err != nil {
		t.Fatal(err)
	}
	if rows, err := Changes(t.Context(), db, 0, 50); err != nil || len(rows) != 0 {
		t.Fatalf("full expiry: %+v %v", rows, err)
	}
	if _, err := Changes(t.Context(), db, 100, 50); !errors.Is(err, errExpiredCursor) {
		t.Fatalf("empty retained log forgot expiry: %v", err)
	}
	if _, err := Changes(t.Context(), db, 110, 50); err != nil {
		t.Fatalf("fully processed cursor rejected: %v", err)
	}
}
