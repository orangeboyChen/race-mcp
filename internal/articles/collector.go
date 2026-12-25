package articles

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const discoveryTimeout = 5 * time.Minute

type Collector struct {
	config       Config
	store        *Store
	sources      sources
	logger       *slog.Logger
	eventBinding string
}

func NewCollector(cfg Config, store *Store, logger *slog.Logger, events *Events) *Collector {
	c := &Collector{config: cfg, store: store, sources: newSources(cfg.Token), logger: logger}
	if events != nil {
		c.eventBinding = events.binding
	}
	return c
}

func (c *Collector) Run(ctx context.Context) {
	startupSlot := time.Now().UTC().Truncate(time.Minute)
	// Decide whether the store is fresh before startup retention can empty it.
	initial := ctx.Err() == nil && !c.config.scheduled(startupSlot) && c.claimSlot(ctx, startupSlot, true)
	wakeBodies := make(chan struct{}, 1)
	var workers sync.WaitGroup
	workers.Go(func() { c.cleanupLoop(ctx) })
	workers.Go(func() { c.bodyLoop(ctx, wakeBodies) })
	defer workers.Wait()
	for ctx.Err() == nil {
		var collected bool
		if initial {
			c.collect(ctx, startupSlot)
			initial = false
			collected = true
		} else {
			collected = c.runSlot(ctx, time.Now())
		}
		if collected {
			select {
			case wakeBodies <- struct{}{}:
			default:
			}
		}
		// Recompute wall-clock time after work so delays never trigger a missed slot.
		now := time.Now()
		timer := time.NewTimer(time.Until(now.Truncate(time.Minute).Add(time.Minute)))
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (c *Collector) cleanupLoop(ctx context.Context) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for ctx.Err() == nil {
		cleanupCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		if err := c.store.cleanup(cleanupCtx, time.Now(), c.config.Retention); err != nil && ctx.Err() == nil {
			c.logger.Error("article retention cleanup failed")
		}
		cancel()
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}

func (c *Collector) runSlot(ctx context.Context, now time.Time) bool {
	if !c.config.scheduled(now) {
		return false
	}
	slot := now.Truncate(time.Minute).UTC()
	if !c.claimSlot(ctx, slot, false) {
		return false
	}
	c.collect(ctx, slot)
	return true
}

func (c *Collector) claimSlot(ctx context.Context, slot time.Time, initial bool) bool {
	claimCtx, cancelClaim := context.WithTimeout(ctx, 5*time.Second)
	claimed, err := c.store.claim(claimCtx, slot, initial)
	cancelClaim()
	if err != nil {
		c.logger.Error("could not claim article collection slot", "slot", slot)
		return false
	}
	return claimed
}

func (c *Collector) collect(ctx context.Context, slot time.Time) {
	discoveryCtx, cancelDiscovery := context.WithTimeout(ctx, discoveryTimeout)
	incomplete := make([]string, 0)
	// wxrank documents a limit of five requests per second.
	limiter := rate.NewLimiter(rate.Every(250*time.Millisecond), 1)
	for _, account := range c.config.Accounts {
		if err := c.discoverAccount(discoveryCtx, limiter, account); err != nil {
			incomplete = append(incomplete, account)
			c.logger.Warn("article discovery incomplete", "account", account, "error", err)
		}
	}
	cancelDiscovery()
	finishCtx, cancelFinish := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancelFinish()
	if err := c.store.finish(finishCtx, slot, incomplete); err != nil {
		c.logger.Error("could not record article collection completion", "slot", slot)
	}
}

func (c *Collector) discoverAccount(ctx context.Context, limiter *rate.Limiter, account string) error {
	var cursor string
	seen := map[string]bool{}
	malformed := false
	for pageNum := 0; pageNum < c.config.MaxPages; pageNum++ {
		if err := limiter.Wait(ctx); err != nil {
			return errors.New("discovery time budget exhausted")
		}
		page, err := c.sources.discover(ctx, account, cursor)
		if err != nil {
			return err
		}
		now := time.Now()
		cutoff := now.Add(-c.config.Retention)
		publisherID := strings.TrimSpace(page.WXID)
		if !accountID.MatchString(publisherID) {
			publisherID = ""
			if originalAccountID.MatchString(account) {
				publisherID = account
			}
		}
		items := make([]Article, 0, len(page.Items))
		hasExpired := false
		for _, item := range page.Items {
			article, err := item.article(account)
			if err != nil || article.PublishedAt.After(now.Add(time.Hour)) {
				malformed = true
				continue
			}
			if !article.PublishedAt.After(cutoff) {
				hasExpired = true
				continue
			}
			article.PublisherID = publisherID
			items = append(items, article)
		}
		var inserted int64
		if len(items) > 0 {
			inserted, err = c.store.savePage(ctx, items)
			if err != nil {
				return errors.New("could not save article metadata")
			}
		}
		// Each run starts with the newest page. An entirely known page is
		// the usual stopping point. An expired item marks the retention boundary.
		if page.Cursor == "" || len(page.Items) == 0 || hasExpired || (len(items) > 0 && inserted == 0) {
			break
		}
		if seen[page.Cursor] {
			return errors.New("wxrank repeated a pagination cursor")
		}
		seen[page.Cursor] = true
		cursor = page.Cursor
	}
	if malformed {
		return errors.New("wxrank skipped one or more malformed articles")
	}
	return nil
}

func (c *Collector) bodyLoop(ctx context.Context, wake <-chan struct{}) {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for ctx.Err() == nil {
		sweep, cancel := context.WithTimeout(ctx, 4*time.Minute)
		c.fetchMissing(sweep)
		cancel()
		select {
		case <-ctx.Done():
		case <-ticker.C:
		case <-wake:
		}
	}
}

func (c *Collector) fetchMissing(ctx context.Context) {
	for range 250 {
		if ctx.Err() != nil {
			return
		}
		p, err := c.store.claimBody(ctx, time.Now().Add(-c.config.Retention), c.config.Accounts)
		if err != nil {
			c.logger.Error("could not claim pending article body")
			return
		}
		if p.id == "" {
			return
		}
		if !p.published.After(time.Now().Add(-c.config.Retention)) {
			continue
		}
		doc, err := c.sources.fetchBody(ctx, p.url)
		if ctx.Err() != nil {
			return // A later worker can retry after the database lease expires.
		}
		if err != nil {
			c.logger.Warn("public article body unavailable", "article_id", p.id, "error", err)
			if err := c.store.deferBody(ctx, p.id); err != nil {
				c.logger.Error("could not record article body retry", "article_id", p.id)
			}
			continue
		}
		if err := c.store.saveBody(ctx, p.id, doc, c.eventBinding); err != nil {
			c.logger.Error("could not save article body", "article_id", p.id)
		}
	}
}
