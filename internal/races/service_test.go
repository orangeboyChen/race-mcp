package races

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeProvider struct {
	calls atomic.Int32
	fail  bool
	rows  []Race
}

func (*fakeProvider) Name() string { return "calendar" }
func (p *fakeProvider) List(context.Context, int) ([]Race, error) {
	p.calls.Add(1)
	if p.fail {
		return nil, errors.New("fixture failure")
	}
	if p.rows != nil {
		return p.rows, nil
	}
	return ParseList(syntheticPage("["+syntheticRace+"]", "[]"), time.Now())
}
func (p *fakeProvider) Get(ctx context.Context, _ string) (Race, error) {
	r, e := p.List(ctx, 0)
	if e != nil {
		return Race{}, e
	}
	return r[0], nil
}
func TestSearchCacheAndValidation(t *testing.T) {
	p := &fakeProvider{}
	s := &Service{Provider: p, TTL: time.Hour}
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			r, e := s.Search(t.Context(), Filter{Regions: []string{"广东省"}, DistancesKM: []float64{21.1}, DateFrom: "2027-01-01", RegistrationStatus: []string{"upcoming"}})
			if e != nil || r.Total != 1 {
				t.Errorf("search: %+v %v", r, e)
			}
		})
	}
	wg.Wait()
	if p.calls.Load() != 1 {
		t.Fatal("concurrent fetches were not coalesced")
	}
	for _, f := range []Filter{{Sort: "invalid"}, {Limit: 201}, {Offset: -1}, {DateFrom: "tomorrow"}, {DateFrom: "2027-01-01", DateTo: "2026-01-01"}, {DistancesKM: []float64{-1}}, {RegistrationStatus: []string{"invented"}}} {
		if _, err := s.Search(t.Context(), f); err == nil {
			t.Fatalf("accepted filter %+v", f)
		}
	}
	for _, f := range []Filter{{Query: "no such race"}, {Regions: []string{"香港"}}, {DistancesKM: []float64{5}}, {RegistrationStatus: []string{"open"}}, {DateTo: "2026-01-01"}} {
		r, e := s.Search(t.Context(), f)
		if e != nil || r.Total != 0 || len(r.Coverage.Warnings) == 0 {
			t.Fatalf("filter %+v: %+v %v", f, r, e)
		}
	}
	if r, e := s.Search(t.Context(), Filter{Query: "synthetic", Offset: 10}); e != nil || r.Total != 1 || len(r.Races) != 0 {
		t.Fatalf("offset: %+v %v", r, e)
	}
	beforeDetails := p.calls.Load()
	if _, e := s.Get(t.Context(), "calendar:1"); e != nil {
		t.Fatal(e)
	}
	if _, e := s.Get(t.Context(), "calendar:1"); e != nil {
		t.Fatal(e)
	}
	if p.calls.Load() != beforeDetails+1 {
		t.Fatal("detail cache")
	}
	if _, e := s.Get(t.Context(), "other:1"); e == nil {
		t.Fatal("accepted other provider")
	}
}

func TestSearchDateOrderingAndPagination(t *testing.T) {
	p := &fakeProvider{rows: []Race{
		{ID: "calendar:4"},
		{ID: "calendar:3", Date: "2027-03-01", DateConfirmed: true},
		{ID: "calendar:2", Date: "2027-01-01", DateConfirmed: true},
		{ID: "calendar:1", Date: "2027-01-01", DateConfirmed: true},
	}}
	s := &Service{Provider: p}
	for _, test := range []struct {
		sort string
		want []string
	}{{"", []string{"calendar:1", "calendar:2", "calendar:3", "calendar:4"}}, {"date_desc", []string{"calendar:3", "calendar:1", "calendar:2", "calendar:4"}}} {
		r, err := s.Search(t.Context(), Filter{Sort: test.sort})
		if err != nil || len(r.Races) != 4 {
			t.Fatalf("search: %+v %v", r, err)
		}
		for i, id := range test.want {
			if r.Races[i].ID != id {
				t.Fatalf("sort %s: %+v", test.sort, r.Races)
			}
		}
	}
	r, err := s.Search(t.Context(), Filter{DateFrom: "2027-01-01", DateTo: "2027-02-01", Limit: 1})
	if err != nil || r.Total != 2 || r.Races[0].ID != "calendar:1" || r.NextOffset == nil || *r.NextOffset != 1 || r.SortedBy != "date_asc" {
		t.Fatalf("first page: %+v %v", r, err)
	}
	r, err = s.Search(t.Context(), Filter{DateFrom: "2027-01-01", DateTo: "2027-02-01", Limit: 1, Offset: 1})
	if err != nil || r.Races[0].ID != "calendar:2" || r.NextOffset != nil {
		t.Fatalf("second page: %+v %v", r, err)
	}
	if p.calls.Load() != 2 || p.rows[0].ID != "calendar:4" {
		t.Fatal("sorting modified source data or bypassed cache")
	}
}
func TestDisabledAndFailureBackoff(t *testing.T) {
	if _, err := (&Service{}).Search(t.Context(), Filter{}); err == nil {
		t.Fatal("disabled provider queried")
	}
	p := &fakeProvider{fail: true}
	s := &Service{Provider: p}
	for range 2 {
		if _, err := s.Search(t.Context(), Filter{}); err == nil {
			t.Fatal("hidden provider error")
		}
	}
	if p.calls.Load() != 1 {
		t.Fatal("failure not cached")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s = &Service{Provider: &fakeProvider{}}
	_, err := s.Search(ctx, Filter{})
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
