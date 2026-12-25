package races

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"
)

func TestCalendarFilterParity(t *testing.T) {
	var source sourceRace
	if err := json.Unmarshal([]byte(syntheticRace), &source); err != nil {
		t.Fatal(err)
	}
	source.Category = "B"
	source.Status = "racing"
	source.Specific = false
	r, err := source.normalize(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	f := Filter{Year: 2027, Months: []int{2, 3}, Categories: []string{"A", "B"}, Statuses: []string{"racing"}, Regions: []string{"广东"}, DistancesKM: []float64{21.0975}}
	if err = f.Validate(); err != nil || !f.Match(r) || r.Date != "" || r.CalendarMonth != 3 {
		t.Fatalf("combined filters rejected tentative calendar bucket: %+v %v", r, err)
	}
	for _, test := range []Filter{{Year: 2026}, {Months: []int{2}}, {Categories: []string{"A"}}, {Statuses: []string{"ended"}}, {DateFrom: "2027-01-01"}} {
		if test.Match(r) {
			t.Fatalf("mismatching filter accepted: %+v", test)
		}
	}
	for _, test := range []Filter{{Year: 1899}, {Months: []int{0}}, {Months: []int{13}}, {Categories: []string{"D"}}, {Statuses: []string{"other"}}, {Year: 2027, DateFrom: "2026-12-01"}, {DateFrom: "2026-01-01", DateTo: "2029-01-01"}} {
		if test.Validate() == nil {
			t.Fatalf("invalid filter accepted: %+v", test)
		}
	}
}

type annualProvider struct {
	fakeProvider
	years []int
}

func (p *annualProvider) List(_ context.Context, year int) ([]Race, error) {
	p.years = append(p.years, year)
	return []Race{{ID: fmt.Sprint("calendar:", year), CalendarYear: year, CalendarMonth: 3, Date: fmt.Sprintf("%04d-03-01", year), DateConfirmed: true, Category: "A", Status: "open"}}, nil
}

func TestRequestedAnnualCalendars(t *testing.T) {
	p := &annualProvider{}
	s := &Service{Provider: p}
	r, err := s.Search(t.Context(), Filter{Year: 2027, Months: []int{3}, Categories: []string{"A"}, Statuses: []string{"open"}})
	if err != nil || r.Total != 1 || !slices.Equal(r.QueriedYears, []int{2027}) {
		t.Fatalf("year query: %+v %v", r, err)
	}
	r, err = s.Search(t.Context(), Filter{DateFrom: "2026-01-01", DateTo: "2027-12-31"})
	if err != nil || r.Total != 2 || !slices.Equal(r.QueriedYears, []int{2026, 2027}) || !slices.Equal(p.years, []int{2027, 2026}) {
		t.Fatalf("range query/cache: %+v %v requests=%v", r, err, p.years)
	}
}
