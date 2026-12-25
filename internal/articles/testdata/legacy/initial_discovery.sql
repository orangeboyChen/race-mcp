CREATE TABLE race_mcp_article_initial_discovery (
    singleton boolean PRIMARY KEY CHECK (singleton)
);

-- Upgraded databases with evidence of earlier collection already had their first run.
INSERT INTO race_mcp_article_initial_discovery (singleton)
SELECT true WHERE EXISTS (SELECT 1 FROM race_mcp_articles)
    OR EXISTS (SELECT 1 FROM race_mcp_article_runs);
