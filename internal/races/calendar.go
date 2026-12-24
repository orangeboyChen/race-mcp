package races

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/html"
)

const sourceOriginBase64 = "aHR0cHM6Ly93d3cubm93cnVuLmNu"

var sourceOrigin = func() string {
	value, err := base64.StdEncoding.DecodeString(sourceOriginBase64)
	if err != nil {
		panic("invalid source origin")
	}
	return string(value)
}()

const pageLimit = 4 << 20

var numericID = regexp.MustCompile(`^[1-9][0-9]{0,11}$`)

type Calendar struct{ Client *http.Client }

func (*Calendar) Name() string { return "calendar" }

// No arbitrary URL, private API, browser execution or recursive traversal.
func (p *Calendar) fetch(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sourceOrigin+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "race-mcp/0.1 (+https://github.com/orangeboyChen/race-mcp)")
	req.Header.Set("Accept", "text/html")
	client := &http.Client{Timeout: 15 * time.Second}
	if p.Client != nil {
		*client = *p.Client
		client.Timeout = 15 * time.Second
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := client.Do(req)
	if err != nil {
		return nil, errors.New("Calendar request failed")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Calendar returned HTTP %d", res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, pageLimit+1))
	if err != nil || len(body) > pageLimit {
		return nil, errors.New("Calendar response unreadable or too large")
	}
	return body, nil
}

// Decode JSON string chunks, including chunks split in the middle of a record.
// Flight data is never evaluated as JavaScript.
func flight(body []byte) string {
	z := html.NewTokenizer(bytes.NewReader(body))
	var result strings.Builder
	for {
		switch z.Next() {
		case html.ErrorToken:
			return result.String()
		case html.StartTagToken:
			name, _ := z.TagName()
			if string(name) != "script" {
				continue
			}
			if z.Next() != html.TextToken {
				continue
			}
			script := string(z.Text())
			const marker = "self.__next_f.push("
			for {
				_, rest, ok := strings.Cut(script, marker)
				if !ok {
					break
				}
				script = rest
				var chunk []json.RawMessage
				dec := json.NewDecoder(strings.NewReader(rest))
				if dec.Decode(&chunk) != nil || len(chunk) != 2 || string(chunk[0]) != "1" {
					continue
				}
				var value string
				if json.Unmarshal(chunk[1], &value) == nil {
					result.WriteString(value)
				}
			}
		}
	}
}

func field(data, key string, target any) error {
	_, rest, ok := strings.Cut(data, strconv.Quote(key)+":")
	if !ok {
		return fmt.Errorf("Calendar page schema changed: missing %s", key)
	}
	if err := json.NewDecoder(strings.NewReader(rest)).Decode(target); err != nil {
		return fmt.Errorf("Calendar page schema changed: invalid %s", key)
	}
	return nil
}

type sourceRace struct {
	ID           int64    `json:"id"`
	Title        string   `json:"title"`
	Date         string   `json:"date"`
	ActualDate   string   `json:"actual_date"`
	DateOriginal string   `json:"date_original"`
	Specific     bool     `json:"has_specific_date"`
	Province     string   `json:"province"`
	Location     string   `json:"location"`
	Events       []string `json:"events"`
	Category     string   `json:"category"`
	Label        string   `json:"international_label"`
	Status       string   `json:"status"`
	Lottery      *bool    `json:"is_lottery"`
	DaysToClose  *int     `json:"days_to_close"`
}

func (s sourceRace) normalize(at time.Time) (Race, error) {
	if s.ID <= 0 || s.Title == "" || s.Status == "" || s.Province == "" {
		return Race{}, errors.New("Calendar race schema changed: required fields missing")
	}
	id := strconv.FormatInt(s.ID, 10)
	r := Race{ID: "calendar:" + id, Provider: "calendar", Name: s.Title, Province: s.Province, Location: s.Location, DateOriginal: s.DateOriginal, DateConfirmed: s.Specific, Events: s.Events, DistancesKM: []float64{}, Category: s.Category, InternationalLabel: s.Label, Status: s.Status, RegistrationStatus: "unknown", Lottery: s.Lottery, DaysToClose: s.DaysToClose, SourceURL: sourceOrigin + "/race/" + id, FetchedAt: at}
	// Preserve source calendar buckets without claiming a tentative day is confirmed.
	if len(s.Date) >= 10 {
		if date, err := time.Parse("2006-01-02", s.Date[:10]); err == nil {
			r.CalendarYear = date.Year()
			r.CalendarMonth = int(date.Month())
		}
	}
	if s.Status == "open" || s.Status == "upcoming" || s.Status == "closed" {
		r.RegistrationStatus = s.Status
	}
	for _, event := range s.Events {
		switch event {
		case "全程":
			r.DistancesKM = append(r.DistancesKM, 42.195)
		case "半程":
			r.DistancesKM = append(r.DistancesKM, 21.0975)
		}
	}
	if s.Specific {
		var parsed time.Time
		var err error
		if s.ActualDate != "" {
			parsed, err = time.Parse(time.RFC3339, s.ActualDate)
		} else {
			layout := "2006-01-02 15:04"
			if len(s.Date) == 10 {
				layout = "2006-01-02"
			}
			parsed, err = time.ParseInLocation(layout, s.Date, time.FixedZone("Asia/Shanghai", 8*3600))
		}
		if err != nil {
			return Race{}, errors.New("Calendar confirmed date is invalid")
		}
		r.Date = parsed.Format("2006-01-02")
		r.CalendarYear, r.CalendarMonth = parsed.Year(), int(parsed.Month())
		if s.ActualDate != "" || len(s.Date) > 10 {
			r.StartsAt = parsed.Format(time.RFC3339)
		}
	}
	return r, nil
}

func ParseList(body []byte, at time.Time) ([]Race, error) {
	data := flight(body)
	var annual, open []sourceRace
	if err := field(data, "initialRaces", &annual); err != nil {
		return nil, err
	}
	if err := field(data, "initialOpenRaces", &open); err != nil {
		return nil, err
	}
	if annual == nil || open == nil {
		return nil, errors.New("Calendar page contains null race arrays")
	}
	byID := map[string]Race{}
	for _, source := range append(annual, open...) {
		r, err := source.normalize(at)
		if err != nil {
			return nil, err
		}
		byID[r.ID] = r
	}
	result := make([]Race, 0, len(byID))
	for _, r := range byID {
		result = append(result, r)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Date == result[j].Date {
			return result[i].ID < result[j].ID
		}
		return result[i].Date < result[j].Date
	})
	return result, nil
}

func (p *Calendar) List(ctx context.Context, year int) ([]Race, error) {
	if year != 0 && (year < 1900 || year > 2100) {
		return nil, errors.New("invalid calendar year")
	}
	startedAt := time.Now().UTC()
	path := "/"
	if year != 0 {
		path += strconv.Itoa(year)
	}
	body, err := p.fetch(ctx, path)
	if err != nil {
		return nil, err
	}
	if year != 0 {
		var servedYear int
		if field(flight(body), "currentYear", &servedYear) != nil || servedYear != year {
			return nil, errors.New("Calendar page did not confirm the requested year")
		}
	}
	return ParseList(body, startedAt)
}
func (p *Calendar) Get(ctx context.Context, id string) (Race, error) {
	startedAt := time.Now().UTC()
	id = strings.TrimPrefix(id, "calendar:")
	if !numericID.MatchString(id) {
		return Race{}, errors.New("race id must be calendar:<positive numeric id>")
	}
	body, err := p.fetch(ctx, "/race/"+id)
	if err != nil {
		return Race{}, err
	}
	var source sourceRace
	if err = field(flight(body), "race", &source); err != nil {
		return Race{}, err
	}
	if strconv.FormatInt(source.ID, 10) != id {
		return Race{}, errors.New("Calendar returned a different race id")
	}
	return source.normalize(startedAt)
}
