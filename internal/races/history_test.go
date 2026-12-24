package races

import (
	"sync"
	"testing"
	"time"

	"github.com/orangeboyChen/race-mcp/internal/testdb"
)

func TestDurableChanges(t *testing.T) {
	db := testdb.Open(t, &snapshot{}, &Change{})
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
