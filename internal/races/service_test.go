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
}

func (*fakeProvider) Name() string { return "calendar" }
func (p *fakeProvider) List(context.Context) ([]Race, error) {
	p.calls.Add(1)
	if p.fail {
		return nil, errors.New("fixture failure")
	}
	return ParseList(syntheticPage("["+syntheticRace+"]", "[]"), time.Now())
}
func (p *fakeProvider) Get(ctx context.Context, _ string) (Race, error) {
	r, e := p.List(ctx)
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
	for _, f := range []Filter{{Limit: 201}, {Offset: -1}, {DateFrom: "tomorrow"}, {DateFrom: "2027-01-01", DateTo: "2026-01-01"}, {DistancesKM: []float64{-1}}, {RegistrationStatus: []string{"invented"}}} {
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
	if _, e := s.Get(t.Context(), "calendar:1"); e != nil {
		t.Fatal(e)
	}
	if _, e := s.Get(t.Context(), "calendar:1"); e != nil {
		t.Fatal(e)
	}
	if p.calls.Load() != 2 {
		t.Fatal("detail cache")
	}
	if _, e := s.Get(t.Context(), "other:1"); e == nil {
		t.Fatal("accepted other provider")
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
