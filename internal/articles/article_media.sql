ALTER TABLE race_mcp_articles
    ADD COLUMN images jsonb NOT NULL DEFAULT '[]',
    ADD COLUMN needs_image_backfill boolean NOT NULL DEFAULT false,
    ADD CONSTRAINT race_mcp_article_images_array_check CHECK (jsonb_typeof(images) = 'array');

-- Give retained rows one bounded HTML enrichment pass. Previously saved text
-- stays available if refetching fails, and these rows do not emit new events.
UPDATE race_mcp_articles
SET needs_image_backfill=true, body_failures=0, next_body_attempt=now();

DROP INDEX race_mcp_articles_pending_idx;
CREATE INDEX race_mcp_articles_pending_idx
    ON race_mcp_articles (needs_image_backfill, next_body_attempt, published_at DESC, id)
    WHERE body_fetched_at IS NULL OR needs_image_backfill;
