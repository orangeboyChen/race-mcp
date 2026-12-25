package articles

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"golang.org/x/time/rate"
)

const collectionTimeout = 10 * time.Minute

type Collector struct {
	config  Config
	store   *Store
	sources sources
	logger  *slog.Logger
}

func NewCollector(cfg Config, store *Store, logger *slog.Logger) *Collector {
	return &Collector{config: cfg, store: store, sources: newSources(cfg.Token), logger: logger}
}

func (c *Collector) Run(ctx context.Context) {
	cleanupDone := make(chan struct{})
	go func() {
		defer close(cleanupDone)
		c.cleanupLoop(ctx)
	}()
	defer func() { <-cleanupDone }()
	for ctx.Err() == nil {
		now := time.Now()
		c.runSlot(ctx, now)
		// Recompute wall-clock time after work so delays never trigger a missed slot.
		now = time.Now()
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

func (c *Collector) runSlot(ctx context.Context, now time.Time) {
	if !c.config.scheduled(now) {
		return
	}
	slot := now.Truncate(time.Minute).UTC()
	claimCtx, cancelClaim := context.WithTimeout(ctx, 5*time.Second)
	claimed, err := c.store.claim(claimCtx, slot)
	cancelClaim()
	if err != nil {
		c.logger.Error("could not claim article collection slot", "slot", slot)
		return
	}
	if !claimed {
		return
	}
	runCtx, cancelRun := context.WithTimeout(ctx, collectionTimeout)
	defer cancelRun()
	discoveryCtx, cancelDiscovery := context.WithTimeout(runCtx, 5*time.Minute)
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
	c.fetchMissing(runCtx)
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

func (c *Collector) fetchMissing(ctx context.Context) {
	missing, err := c.store.pending(ctx, time.Now().Add(-c.config.Retention), c.config.Accounts)
	if err != nil {
		c.logger.Error("could not load pending articles")
		return
	}
	for _, p := range missing {
		if ctx.Err() != nil {
			c.logger.Warn("article body collection time budget exhausted")
			return
		}
		if !p.published.After(time.Now().Add(-c.config.Retention)) {
			continue
		}
		doc, err := c.sources.fetchBody(ctx, p.url)
		if ctx.Err() != nil {
			c.logger.Warn("article body collection time budget exhausted")
			return
		}
		if err != nil {
			c.logger.Warn("public article body unavailable", "article_id", p.id, "error", err)
			if err := c.store.deferBody(ctx, p.id); err != nil {
				c.logger.Error("could not record article body retry", "article_id", p.id)
			}
			continue
		}
		if err := c.store.saveBody(ctx, p.id, doc); err != nil {
			c.logger.Error("could not save article body", "article_id", p.id)
		}
	}
}
