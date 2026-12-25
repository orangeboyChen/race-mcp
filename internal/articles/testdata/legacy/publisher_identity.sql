ALTER TABLE race_mcp_articles ADD COLUMN publisher_id text NOT NULL DEFAULT '';

-- Legacy original identifiers are usable. Mutable account handles are filled
-- in when a later wxrank list response supplies the original identifier.
UPDATE race_mcp_articles SET publisher_id=account
WHERE account ~* '^(gh|wxid)_[a-z0-9_-]+$';
