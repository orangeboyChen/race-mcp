// Package races provides normalized race data from explicitly enabled providers.
package races

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
)

type Race struct {
	ID                 string    `json:"id"`
	Provider           string    `json:"provider"`
	Name               string    `json:"name"`
	Province           string    `json:"province"`
	Location           string    `json:"location"`
	Date               string    `json:"date,omitempty"`
	StartsAt           string    `json:"starts_at,omitempty"`
	DateOriginal       string    `json:"date_original,omitempty"`
	DateConfirmed      bool      `json:"date_confirmed"`
	CalendarYear       int       `json:"calendar_year,omitempty"`
	CalendarMonth      int       `json:"calendar_month,omitempty"`
	DistancesKM        []float64 `json:"distances_km"`
	Events             []string  `json:"events"`
	Category           string    `json:"category,omitempty"`
	InternationalLabel string    `json:"international_label,omitempty"`
	Status             string    `json:"source_status"`
	RegistrationStatus string    `json:"registration_status"`
	Lottery            *bool     `json:"lottery,omitempty"`
	DaysToClose        *int      `json:"days_to_close,omitempty"`
	SourceURL          string    `json:"source_url"`
	FetchedAt          time.Time `json:"fetched_at"`
}

type Coverage struct {
	Provider string   `json:"provider"`
	Scope    string   `json:"scope"`
	Warnings []string `json:"warnings"`
}

var CalendarCoverage = Coverage{Provider: "calendar", Scope: "Requested annual calendar pages plus publicly embedded open registrations; source coverage is not guaranteed complete.", Warnings: []string{
	"Mainland China coverage only; Hong Kong, Macau, 5K and 10K coverage is not guaranteed. Empty results do not prove no races exist.",
	"Registration dates, fees, official registration links and lottery results are not exposed by this adapter. Check the organizer before registering.",
	"Upcoming is the source's status, not a confirmed future registration opening. Days to close is an observed relative value, not an exact deadline.",
	"Shuttle arrangements, organizer announcements and post-registration notices are not exposed by this provider. Check official organizer channels for these updates.",
}}

type Provider interface {
	Name() string
	List(context.Context, int) ([]Race, error)
	Get(context.Context, string) (Race, error)
}

type Filter struct {
	Year               int       `json:"year,omitempty" jsonschema:"Calendar year, for example 2027; otherwise inferred from date bounds or the default source page"`
	Months             []int     `json:"months,omitempty" jsonschema:"Calendar months, integers 1 through 12; provider calendar buckets can include tentative dates"`
	Categories         []string  `json:"categories,omitempty" jsonschema:"Race categories: A, B or C"`
	Statuses           []string  `json:"statuses,omitempty" jsonschema:"Source race states: upcoming (registration not yet open), open, closed (awaiting race), racing, ended, cancelled"`
	Query              string    `json:"query,omitempty" jsonschema:"Name or location text"`
	Regions            []string  `json:"regions,omitempty" jsonschema:"Province or region names, for example 广东"`
	DistancesKM        []float64 `json:"distances_km,omitempty" jsonschema:"Distances in kilometers, for example 21.0975"`
	DateFrom           string    `json:"date_from,omitempty" jsonschema:"Inclusive confirmed race date, YYYY-MM-DD"`
	DateTo             string    `json:"date_to,omitempty" jsonschema:"Inclusive confirmed race date, YYYY-MM-DD"`
	RegistrationStatus []string  `json:"registration_status,omitempty" jsonschema:"Any of open, upcoming, closed, unknown"`
	Limit              int       `json:"limit,omitempty" jsonschema:"Page size, default 50, maximum 200"`
	Offset             int       `json:"offset,omitempty" jsonschema:"Zero-based result offset"`
	Sort               string    `json:"sort,omitempty" jsonschema:"date_asc (default) or date_desc; undated races are always last"`
}

func (f Filter) Validate() error {
	if f.Year != 0 && (f.Year < 1900 || f.Year > 2100) {
		return fmt.Errorf("year must be between 1900 and 2100")
	}
	for _, month := range f.Months {
		if month < 1 || month > 12 {
			return fmt.Errorf("months must be 1..12")
		}
	}
	for _, category := range f.Categories {
		if !slices.Contains([]string{"A", "B", "C"}, category) {
			return fmt.Errorf("categories must be A, B or C")
		}
	}
	for _, status := range f.Statuses {
		if !slices.Contains([]string{"upcoming", "open", "closed", "racing", "ended", "cancelled"}, status) {
			return fmt.Errorf("invalid source status")
		}
	}
	if f.Sort != "" && f.Sort != "date_asc" && f.Sort != "date_desc" {
		return fmt.Errorf("sort must be date_asc or date_desc")
	}
	if f.Limit < 0 || f.Limit > 200 || f.Offset < 0 {
		return fmt.Errorf("limit must be 0..200 and offset must be nonnegative")
	}
	for _, d := range []string{f.DateFrom, f.DateTo} {
		if d != "" {
			if _, err := time.Parse("2006-01-02", d); err != nil {
				return fmt.Errorf("dates must use YYYY-MM-DD")
			}
		}
	}
	if f.DateFrom != "" && f.DateTo != "" && f.DateFrom > f.DateTo {
		return fmt.Errorf("date_from must not exceed date_to")
	}
	if f.DateFrom != "" && f.DateTo != "" {
		from, _ := time.Parse("2006-01-02", f.DateFrom)
		to, _ := time.Parse("2006-01-02", f.DateTo)
		if to.Year()-from.Year() > 2 {
			return fmt.Errorf("date range may span at most three calendar years")
		}
	}
	for _, date := range []string{f.DateFrom, f.DateTo} {
		if date != "" {
			parsed, _ := time.Parse("2006-01-02", date)
			if parsed.Year() < 1900 || parsed.Year() > 2100 {
				return fmt.Errorf("calendar years must be between 1900 and 2100")
			}
		}
	}
	if f.Year != 0 {
		for _, date := range []string{f.DateFrom, f.DateTo} {
			if date != "" {
				parsed, _ := time.Parse("2006-01-02", date)
				if parsed.Year() != f.Year {
					return fmt.Errorf("date bounds must be within the selected year")
				}
			}
		}
	}
	for _, s := range f.RegistrationStatus {
		if !slices.Contains([]string{"open", "upcoming", "closed", "unknown"}, s) {
			return fmt.Errorf("invalid registration status")
		}
	}
	for _, d := range f.DistancesKM {
		if d <= 0 || math.IsNaN(d) || math.IsInf(d, 0) {
			return fmt.Errorf("distances must be positive finite numbers")
		}
	}
	return nil
}

func (f Filter) years() []int {
	if f.Year != 0 {
		return []int{f.Year}
	}
	if f.DateFrom == "" && f.DateTo == "" {
		return []int{0}
	}
	first, last := f.DateFrom, f.DateTo
	if first == "" {
		first = last
	}
	if last == "" {
		last = first
	}
	from, _ := time.Parse("2006-01-02", first)
	to, _ := time.Parse("2006-01-02", last)
	var years []int
	for year := from.Year(); year <= to.Year(); year++ {
		years = append(years, year)
	}
	return years
}

func (f Filter) Match(r Race) bool {
	if f.Year != 0 && r.CalendarYear != f.Year {
		return false
	}
	if len(f.Months) > 0 && !slices.Contains(f.Months, r.CalendarMonth) {
		return false
	}
	if len(f.Categories) > 0 && !slices.Contains(f.Categories, r.Category) {
		return false
	}
	if len(f.Statuses) > 0 && !slices.Contains(f.Statuses, r.Status) {
		return false
	}
	q := strings.ToLower(strings.TrimSpace(f.Query))
	if q != "" && !strings.Contains(strings.ToLower(r.Name+" "+r.Province+" "+r.Location), q) {
		return false
	}
	if len(f.Regions) > 0 && !slices.ContainsFunc(f.Regions, func(region string) bool {
		return strings.TrimSuffix(region, "省") == strings.TrimSuffix(r.Province, "省")
	}) {
		return false
	}
	if len(f.DistancesKM) > 0 && !slices.ContainsFunc(f.DistancesKM, func(d float64) bool {
		return slices.ContainsFunc(r.DistancesKM, func(actual float64) bool { return math.Abs(d-actual) < 0.02 })
	}) {
		return false
	}
	if len(f.RegistrationStatus) > 0 && !slices.Contains(f.RegistrationStatus, r.RegistrationStatus) {
		return false
	}
	if (f.DateFrom != "" || f.DateTo != "") && (!r.DateConfirmed || r.Date == "") {
		return false
	}
	return (f.DateFrom == "" || r.Date >= f.DateFrom) && (f.DateTo == "" || r.Date <= f.DateTo)
}
