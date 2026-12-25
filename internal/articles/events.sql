CREATE TABLE race_mcp_article_subscriptions (
    id text PRIMARY KEY,
    binding text NOT NULL,
    callback_url text NOT NULL,
    secret bytea NOT NULL,
    active_since timestamptz NOT NULL,
    expires_at timestamptz NOT NULL
);

CREATE INDEX race_mcp_article_subscriptions_active_idx ON race_mcp_article_subscriptions (binding, expires_at);

CREATE TABLE race_mcp_article_deliveries (
    subscription_id text NOT NULL REFERENCES race_mcp_article_subscriptions(id) ON DELETE CASCADE,
    article_id text NOT NULL REFERENCES race_mcp_articles(id) ON DELETE CASCADE,
    event_id text NOT NULL,
    occurred_at timestamptz NOT NULL DEFAULT now(),
    payload jsonb NOT NULL,
    attempts integer NOT NULL DEFAULT 0,
    next_attempt timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (subscription_id, article_id)
);

CREATE INDEX race_mcp_article_deliveries_due_idx ON race_mcp_article_deliveries (next_attempt);
CREATE INDEX race_mcp_article_deliveries_article_idx ON race_mcp_article_deliveries (article_id);
