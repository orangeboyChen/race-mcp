package articles

import (
	"slices"
	"testing"
	"time"
)

func TestConfigFromEnvironment(t *testing.T) {
	configured := map[string]string{
		"RACE_DATABASE_URL": "postgres://fixture",
		"WX_RANK_TOKEN":     "fixture",
		"WX_RANK_ACCOUNTS":  "gh_fixture, handle, gh_fixture",
	}
	cfg, err := FromEnv(func(key string) string { return configured[key] })
	if err != nil || !cfg.Enabled() || !slices.Equal(cfg.Accounts, []string{"gh_fixture", "handle"}) ||
		!slices.Equal(cfg.Minutes, []int{480, 720, 1080}) || cfg.Retention != 14*24*time.Hour || cfg.MaxPages != 1 {
		t.Fatalf("%+v %v", cfg, err)
	}
	configured["WX_RANK_FETCH_TIMES"] = "23:59, 00:00, 07:30, 23:59"
	cfg, err = FromEnv(func(key string) string { return configured[key] })
	if err != nil || !slices.Equal(cfg.Minutes, []int{0, 450, 1439}) {
		t.Fatalf("%+v %v", cfg, err)
	}
	for _, tc := range []struct {
		at   string
		want bool
	}{{"2027-01-02T15:59:01Z", true}, {"2027-01-02T16:00:59Z", true}, {"2027-01-02T16:01:00Z", false}, {"2027-01-02T23:30:00Z", true}} {
		at, _ := time.Parse(time.RFC3339, tc.at)
		if cfg.scheduled(at) != tc.want {
			t.Errorf("schedule at %s", tc.at)
		}
	}
	for _, tc := range []struct{ key, value string }{
		{"RACE_DATABASE_URL", ""},
		{"WX_RANK_ACCOUNTS", "gh_fixture,"},
		{"WX_RANK_FETCH_TIMES", "8:00"},
		{"WX_RANK_FETCH_TIMES", "24:00"},
		{"WX_RANK_FETCH_TIMES", "01:00,"},
		{"WX_RANK_RETENTION_DAYS", "366"},
		{"WX_RANK_MAX_PAGES", "0"},
	} {
		if _, err := FromEnv(func(key string) string {
			if key == tc.key {
				return tc.value
			}
			return configured[key]
		}); err == nil {
			t.Errorf("unexpectedly accepted %s=%s", tc.key, tc.value)
		}
	}
	disabled, err := FromEnv(func(string) string { return "" })
	if disabled.Enabled() || err != nil {
		t.Fatal("empty configuration must disable the feed")
	}
}
