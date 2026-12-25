# Repository instructions

- Use Go and the official MCP SDK. Keep documentation, service text, commits and PR descriptions in English. Use Conventional Commits and focused branches; open PRs against main without merging them.
- Keep race queries stateless apart from bounded in-memory caches. The client owns preferences, watched races, prior observations, comparisons and notifications; do not add race persistence or background monitoring.
- The optional WeChat article feed uses service-managed PostgreSQL migrations, one-time initial discovery, scheduled discovery, publication-time retention and optional article event delivery. Use synthetic fixtures and keep CI independent of live providers.
- Use GORM models, migrations, transactions and query clauses for PostgreSQL storage. Legacy SQL schema snapshots are upgrade test fixtures.
- Parse only public page data; never execute upstream JavaScript or access private APIs. Keep source attribution, observation timestamps and coverage limitations in tool results.
- Preserve fail-closed bearer API-key authentication.
- Run gofmt, go vet ./..., go test -race ./..., and the PostgreSQL integration suite before submitting. Build Linux AMD64 and ARM64 images on native CI runners. Publish releases manually.
- Always request elevated execution when using gh locally.
