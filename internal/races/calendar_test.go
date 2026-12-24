package races

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func syntheticPage(annual, open string) []byte {
	data := `1:["$","$L1",null,{"initialRaces":` + annual + `,"initialOpenRaces":` + open + `,"currentYear":2027}]`
	var page strings.Builder
	page.WriteString(`<html><script>self.__next_f.push([0])</script>`)
	for _, part := range []string{data[:len(data)/2], data[len(data)/2:]} {
		chunk, _ := json.Marshal([]any{1, part})
		page.WriteString(`<script>self.__next_f.push(` + string(chunk) + `)</script>`)
	}
	return []byte(page.String())
}

const syntheticRace = `{"id":1,"title":"Synthetic Bay Half","province":"广东","location":"Example City","date":"2027-03-07 07:30","has_specific_date":true,"events":["半程"],"status":"upcoming","is_lottery":false}`

func TestParseList(t *testing.T) {
	open := strings.ReplaceAll(syntheticRace, `"upcoming"`, `"open"`)
	open = strings.ReplaceAll(open, `"id":1`, `"id":2`)
	rows, err := ParseList(syntheticPage("["+syntheticRace+"]", "["+open+"]"), time.Unix(1, 0))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[1].ID != "calendar:2" || rows[1].RegistrationStatus != "open" || rows[0].StartsAt != "2027-03-07T07:30:00+08:00" || rows[0].DistancesKM[0] != 21.0975 || rows[0].Lottery == nil || *rows[0].Lottery {
		t.Fatalf("unexpected rows: %+v", rows)
	}
	rows, err = ParseList(syntheticPage("["+syntheticRace+"]", "["+strings.ReplaceAll(syntheticRace, `"upcoming"`, `"open"`)+"]"), time.Now())
	if err != nil || len(rows) != 1 || rows[0].Status != "open" {
		t.Fatalf("merge: %+v %v", rows, err)
	}
	for _, page := range [][]byte{[]byte("<html>new layout</html>"), syntheticPage("null", "[]"), syntheticPage("[{}]", "[]"), syntheticPage("broken", "[]")} {
		if _, err := ParseList(page, time.Now()); err == nil {
			t.Fatal("accepted invalid page")
		}
	}
}

func TestNormalizeDatesAndUnknowns(t *testing.T) {
	var src sourceRace
	if err := json.Unmarshal([]byte(syntheticRace), &src); err != nil {
		t.Fatal(err)
	}
	src.Specific = false
	src.Status = "new-state"
	src.Events = []string{"全程", "5K", "半程"}
	r, err := src.normalize(time.Now())
	if err != nil || r.Date != "" || r.RegistrationStatus != "unknown" || len(r.DistancesKM) != 2 {
		t.Fatalf("uncertain date: %+v %v", r, err)
	}
	src.Specific = true
	src.Date = "bad"
	if _, err = src.normalize(time.Now()); err == nil {
		t.Fatal("accepted invalid confirmed date")
	}
	src.ActualDate = "2027-03-07T07:30:00+08:00"
	r, err = src.normalize(time.Now())
	if err != nil || r.Date != "2027-03-07" {
		t.Fatalf("actual_date: %+v %v", r, err)
	}
	src.ActualDate = ""
	src.Date = "2027-03-07"
	r, err = src.normalize(time.Now())
	if err != nil || r.StartsAt != "" {
		t.Fatalf("date only: %+v %v", r, err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestCalendarHTTP(t *testing.T) {
	status := 200
	body := string(syntheticPage("["+syntheticRace+"]", "[]"))
	calls := 0
	lastPath := ""
	p := &Calendar{Client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		lastPath = r.URL.Path
		if r.URL.Scheme+"://"+r.URL.Host != sourceOrigin || r.Header.Get("User-Agent") == "" {
			t.Fatal("unexpected request")
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Location": []string{"https://other.example/"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}}
	if _, err := p.List(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := p.List(t.Context(), 2027); err != nil || lastPath != "/2027" {
		t.Fatalf("annual calendar: %s %v", lastPath, err)
	}
	if _, err := p.List(t.Context(), 2026); err == nil {
		t.Fatal("accepted a different annual calendar")
	}
	for _, id := range []string{"../api/private", "calendar:0", "other:1", "1?x=y", "https://bad.example"} {
		before := calls
		if _, err := p.Get(t.Context(), id); err == nil || calls != before {
			t.Fatalf("accepted id %s", id)
		}
	}
	encoded, _ := json.Marshal(`1:["$","$L1",null,{"race":` + syntheticRace + `}]`)
	body = `<script>self.__next_f.push([1,` + string(encoded) + `])</script>`
	if r, err := p.Get(t.Context(), "calendar:1"); err != nil || r.ID != "calendar:1" {
		t.Fatalf("get: %+v %v", r, err)
	}
	if _, err := p.Get(t.Context(), "2"); err == nil {
		t.Fatal("accepted mismatched race")
	}
	status = 302
	before := calls
	if _, err := p.List(t.Context(), 0); err == nil || calls != before+1 {
		t.Fatal("followed redirect")
	}
	status = 200
	body = strings.Repeat("x", pageLimit+1)
	if _, err := p.List(t.Context(), 0); err == nil {
		t.Fatal("accepted oversized body")
	}
}
