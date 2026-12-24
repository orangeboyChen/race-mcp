package races

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

type entry struct {
	rows  []Race
	err   error
	until time.Time
}
type Service struct {
	Provider Provider
	TTL      time.Duration
	mu       sync.Mutex
	cache    map[string]entry
	flights  singleflight.Group
}

func (s *Service) load(ctx context.Context, key string) ([]Race, error) {
	if s.Provider == nil {
		return nil, errors.New("Calendar is disabled; enable SOURCE_ENABLED after arranging permitted data use")
	}
	get := func() (entry, bool) {
		s.mu.Lock()
		defer s.mu.Unlock()
		e, ok := s.cache[key]
		return e, ok && time.Now().Before(e.until)
	}
	if e, ok := get(); ok {
		return e.rows, e.err
	}
	ch := s.flights.DoChan(key, func() (any, error) {
		if e, ok := get(); ok {
			return e.rows, e.err
		}
		request, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		var rows []Race
		var err error
		if strings.HasPrefix(key, "list:") {
			year, _ := strconv.Atoi(strings.TrimPrefix(key, "list:"))
			rows, err = s.Provider.List(request, year)
		} else {
			var r Race
			r, err = s.Provider.Get(request, key)
			rows = []Race{r}
		}
		ttl := s.TTL
		if ttl <= 0 {
			ttl = 30 * time.Minute
		}
		if err != nil {
			ttl = time.Minute
		}
		s.mu.Lock()
		if s.cache == nil {
			s.cache = map[string]entry{}
		}
		for k, e := range s.cache {
			if time.Now().After(e.until) {
				delete(s.cache, k)
			}
		}
		if len(s.cache) >= 1024 {
			for k := range s.cache {
				if !strings.HasPrefix(k, "list:") {
					delete(s.cache, k)
					break
				}
			}
		}
		s.cache[key] = entry{rows: rows, err: err, until: time.Now().Add(ttl)}
		s.mu.Unlock()
		return rows, err
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-ch:
		if result.Err != nil {
			return nil, result.Err
		}
		return result.Val.([]Race), nil
	}
}

type SearchResult struct {
	Races        []Race   `json:"races"`
	Total        int      `json:"total"`
	NextOffset   *int     `json:"next_offset,omitempty"`
	Coverage     Coverage `json:"coverage"`
	SortedBy     string   `json:"sorted_by"`
	QueriedYears []int    `json:"queried_years"`
}

func (s *Service) Search(ctx context.Context, f Filter) (SearchResult, error) {
	result := SearchResult{Races: []Race{}, Coverage: CalendarCoverage, SortedBy: f.Sort}
	if result.SortedBy == "" {
		result.SortedBy = "date_asc"
	}
	if err := f.Validate(); err != nil {
		return result, err
	}
	queryCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	byID := map[string]Race{}
	result.QueriedYears = []int{}
	for _, year := range f.years() {
		rows, err := s.load(queryCtx, "list:"+strconv.Itoa(year))
		if err != nil {
			return result, err
		}
		if year != 0 {
			result.QueriedYears = append(result.QueriedYears, year)
		}
		for _, r := range rows {
			byID[r.ID] = r
		}
	}
	matched := []Race{}
	for _, r := range byID {
		if f.Match(r) {
			matched = append(matched, r)
		}
	}
	sort.Slice(matched, func(i, j int) bool {
		a, b := matched[i], matched[j]
		if a.Date == "" || b.Date == "" {
			if a.Date != b.Date {
				return b.Date == ""
			}
			return a.ID < b.ID
		}
		if a.Date == b.Date {
			return a.ID < b.ID
		}
		if result.SortedBy == "date_desc" {
			return a.Date > b.Date
		}
		return a.Date < b.Date
	})
	result.Total = len(matched)
	limit := f.Limit
	if limit == 0 {
		limit = 50
	}
	start := min(f.Offset, len(matched))
	end := min(start+limit, len(matched))
	result.Races = matched[start:end]
	if end < len(matched) {
		result.NextOffset = &end
	}
	return result, nil
}

func (s *Service) Get(ctx context.Context, id string) (Race, error) {
	if !numericID.MatchString(trimID(id)) {
		return Race{}, errors.New("race id must be calendar:<positive numeric id>")
	}
	rows, err := s.load(ctx, "calendar:"+trimID(id))
	if err != nil {
		return Race{}, err
	}
	return rows[0], nil
}
func trimID(id string) string {
	return strings.TrimPrefix(id, "calendar:")
}
