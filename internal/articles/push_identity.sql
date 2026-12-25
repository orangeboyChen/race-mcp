ALTER TABLE race_mcp_articles
    ADD COLUMN push_biz text,
    ADD COLUMN push_mid text,
    ADD COLUMN article_index integer,
    ADD COLUMN source_sn text,
    ADD CONSTRAINT race_mcp_article_push_identity_check CHECK (
        (push_biz IS NULL AND push_mid IS NULL AND article_index IS NULL)
        OR (push_biz IS NOT NULL AND push_mid IS NOT NULL AND article_index IS NOT NULL
            AND article_index BETWEEN 1 AND 8)
    );

CREATE UNIQUE INDEX race_mcp_article_push_idx ON race_mcp_articles (push_biz, push_mid, article_index)
    WHERE article_index IS NOT NULL;
CREATE INDEX race_mcp_article_sn_idx ON race_mcp_articles (source_sn)
    WHERE source_sn IS NOT NULL;
