package reports

import (
	"net/url"
	"testing"
	"time"
)

func TestReportsRequestValidation(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 13, 10, 30, 0, 0, time.UTC)
	for _, tt := range []struct {
		name     string
		query    string
		from, to time.Time
		invalid  bool
	}{
		{"preset", "range=7d", time.Date(2026, 10, 7, 0, 0, 0, 0, time.UTC), time.Date(2026, 10, 13, 10, 0, 0, 0, time.UTC), false},
		{"custom days", "from=2026-10-01&to=2026-10-05", time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 10, 6, 0, 0, 0, 0, time.UTC), false},
		{"custom through today ends at the last hour", "from=2026-10-12&to=2026-10-13", time.Date(2026, 10, 12, 0, 0, 0, 0, time.UTC), time.Date(2026, 10, 13, 10, 0, 0, 0, time.UTC), false},
		{"ninety days", "from=2026-07-15&to=2026-10-12", time.Date(2026, 7, 15, 0, 0, 0, 0, time.UTC), time.Date(2026, 10, 13, 0, 0, 0, 0, time.UTC), false},
		{"over ninety days", "from=2026-07-14&to=2026-10-12", time.Time{}, time.Time{}, true},
		{"reversed", "from=2026-10-05&to=2026-10-01", time.Time{}, time.Time{}, true},
		{"future", "from=2026-10-14&to=2026-10-15", time.Time{}, time.Time{}, true},
		{"one end", "from=2026-10-01", time.Time{}, time.Time{}, true},
		{"unknown range", "range=1y", time.Time{}, time.Time{}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			params, err := url.ParseQuery(tt.query)
			if err != nil {
				t.Fatal(err)
			}
			w, err := ReportsWindow(params, now)
			if (err != nil) != tt.invalid {
				t.Fatalf("err=%v invalid=%t", err, tt.invalid)
			}
			if !tt.invalid && (!w.From.Equal(tt.from) || !w.To.Equal(tt.to) || (w.To.Sub(w.From)-1)/w.Bucket+1 > 240) {
				t.Fatalf("window=%+v want %s..%s", w, tt.from, tt.to)
			}
		})
	}
	firstHour := time.Date(2026, 10, 13, 0, 30, 0, 0, time.UTC)
	if w, err := ReportsWindow(url.Values{"from": {"2026-10-13"}, "to": {"2026-10-13"}}, firstHour); err != nil || !w.From.Equal(firstHour.Truncate(24*time.Hour)) || !w.To.Equal(firstHour) {
		t.Fatalf("today in its first hour: window=%+v err=%v, want midnight to now", w, err)
	}
	for _, tt := range []struct {
		name    string
		query   string
		want    ReportsFilter
		invalid bool
	}{
		{"none", "", ReportsFilter{Labels: []string{}, Priorities: []string{}, Types: []string{}, FiledBy: []string{}, Runners: []string{}, Models: []string{}, Stages: []string{}}, false},
		{"repeated and bracketed", "labels=b&labels[]=a&labels=b&priorities=0&types=bug&filed_by=p&runners=r&models=m&stages=code", ReportsFilter{Labels: []string{"a", "b"}, Priorities: []string{"0"}, Types: []string{"bug"}, FiledBy: []string{"p"}, Runners: []string{"r"}, Models: []string{"m"}, Stages: []string{"code"}}, false},
		{"priority out of range", "priorities=4", ReportsFilter{}, true},
		{"priority not a number", "priorities=high", ReportsFilter{}, true},
		{"unknown type", "types=epic", ReportsFilter{}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			params, err := url.ParseQuery(tt.query)
			if err != nil {
				t.Fatal(err)
			}
			got, err := ParseReportsFilter(params)
			if (err != nil) != tt.invalid {
				t.Fatalf("err=%v invalid=%t", err, tt.invalid)
			}
			if !tt.invalid && !slicesEqualFilter(got, tt.want) {
				t.Fatalf("filter=%+v want %+v", got, tt.want)
			}
		})
	}
}
