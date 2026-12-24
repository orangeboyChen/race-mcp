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

var CalendarCoverage = Coverage{Provider: "calendar", Scope: "Homepage annual calendar plus publicly embedded open registrations; not a complete multi-year calendar.", Warnings: []string{
	"Mainland China coverage only; Hong Kong, Macau, 5K and 10K coverage is not guaranteed. Empty results do not prove no races exist.",
	"Registration dates, fees, official registration links and lottery results are not exposed by this adapter. Check the organizer before registering.",
	"Upcoming is the source's status, not a confirmed future registration opening. Days to close is an observed relative value, not an exact deadline.",
}}

type Provider interface {
	Name() string
	List(context.Context) ([]Race, error)
	Get(context.Context, string) (Race, error)
}

type Filter struct {
	Query              string    `json:"query,omitempty" jsonschema:"Name or location text"`
	Regions            []string  `json:"regions,omitempty" jsonschema:"Province or region names, for example 广东"`
	DistancesKM        []float64 `json:"distances_km,omitempty" jsonschema:"Distances in kilometers, for example 21.0975"`
	DateFrom           string    `json:"date_from,omitempty" jsonschema:"Inclusive confirmed race date, YYYY-MM-DD"`
	DateTo             string    `json:"date_to,omitempty" jsonschema:"Inclusive confirmed race date, YYYY-MM-DD"`
	RegistrationStatus []string  `json:"registration_status,omitempty" jsonschema:"Any of open, upcoming, closed, unknown"`
	Limit              int       `json:"limit,omitempty" jsonschema:"Page size, default 50, maximum 200"`
	Offset             int       `json:"offset,omitempty" jsonschema:"Zero-based result offset"`
}

func (f Filter) Validate() error {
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

func (f Filter) Match(r Race) bool {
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
