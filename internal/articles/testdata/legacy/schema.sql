CREATE TABLE race_mcp_articles (
    id text PRIMARY KEY,
    account text NOT NULL,
    title text NOT NULL,
    author text NOT NULL DEFAULT '',
    publisher text NOT NULL DEFAULT '',
    body text NOT NULL DEFAULT '',
    url text NOT NULL,
    published_at timestamptz NOT NULL,
    body_fetched_at timestamptz,
    next_body_attempt timestamptz NOT NULL DEFAULT now(),
    body_failures integer NOT NULL DEFAULT 0
);

CREATE INDEX race_mcp_articles_recent_idx ON race_mcp_articles (published_at DESC, id DESC);
CREATE INDEX race_mcp_articles_pending_idx ON race_mcp_articles (next_body_attempt) WHERE body_fetched_at IS NULL;

CREATE TABLE race_mcp_article_runs (
    slot timestamptz PRIMARY KEY,
    finished_at timestamptz,
    incomplete_accounts text[] NOT NULL DEFAULT '{}'
);
