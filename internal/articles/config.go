package articles

import (
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

var accountID = regexp.MustCompile("^[a-zA-Z0-9_-]{1,64}$")
var originalAccountID = regexp.MustCompile("(?i)^(gh|wxid)_[a-z0-9_-]+$")

// Current WeChat publication and schedule times use China Standard Time (UTC+08:00).
var shanghai = time.FixedZone("Asia/Shanghai", 8*60*60)

type Config struct {
	DatabaseURL string
	Token       string
	Accounts    []string
	Minutes     []int
	Retention   time.Duration
	MaxPages    int
}

func (c Config) Enabled() bool { return c.DatabaseURL != "" }

func FromEnv(env func(string) string) (Config, error) {
	c := Config{
		DatabaseURL: strings.TrimSpace(env("RACE_DATABASE_URL")),
		Token:       strings.TrimSpace(env("WX_RANK_TOKEN")),
	}
	accounts := strings.TrimSpace(env("WX_RANK_ACCOUNTS"))
	if c.DatabaseURL == "" && c.Token == "" && accounts == "" {
		return c, nil
	}
	if c.DatabaseURL == "" || c.Token == "" || accounts == "" {
		return Config{}, errors.New("article collection requires RACE_DATABASE_URL, WX_RANK_TOKEN and WX_RANK_ACCOUNTS")
	}
	for _, value := range strings.Split(accounts, ",") {
		id := strings.TrimSpace(value)
		if !accountID.MatchString(id) {
			return Config{}, errors.New("WX_RANK_ACCOUNTS must contain comma-separated WeChat IDs or original IDs")
		}
		c.Accounts = append(c.Accounts, id)
	}
	slices.Sort(c.Accounts)
	c.Accounts = slices.Compact(c.Accounts)
	if len(c.Accounts) > 20 {
		return Config{}, errors.New("WX_RANK_ACCOUNTS supports at most 20 accounts")
	}

	times := strings.TrimSpace(env("WX_RANK_FETCH_TIMES"))
	if times == "" {
		times = "08:00,12:00,18:00"
	}
	for _, value := range strings.Split(times, ",") {
		clock := strings.TrimSpace(value)
		t, err := time.Parse("15:04", clock)
		if err != nil || t.Format("15:04") != clock {
			return Config{}, errors.New("WX_RANK_FETCH_TIMES must contain comma-separated HH:mm times")
		}
		c.Minutes = append(c.Minutes, t.Hour()*60+t.Minute())
	}
	slices.Sort(c.Minutes)
	c.Minutes = slices.Compact(c.Minutes)
	days, err := envInt(env, "WX_RANK_RETENTION_DAYS", 14, 365)
	if err != nil {
		return Config{}, err
	}
	c.Retention = time.Duration(days) * 24 * time.Hour
	c.MaxPages, err = envInt(env, "WX_RANK_MAX_PAGES", 1, 5)
	return c, err
}

func envInt(env func(string) string, key string, fallback, maxValue int) (int, error) {
	value := strings.TrimSpace(env(key))
	if value == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(value)
	if err != nil || n < 1 || n > maxValue {
		return 0, errors.New(key + " must be an integer from 1 to " + strconv.Itoa(maxValue))
	}
	return n, nil
}

func (c Config) scheduled(now time.Time) bool {
	local := now.In(shanghai)
	return slices.Contains(c.Minutes, local.Hour()*60+local.Minute())
}
