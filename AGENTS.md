# Repository instructions

- Use Go and the official MCP SDK. Keep documentation, service text, commits and PR descriptions in English. Use Conventional Commits and focused branches; open PRs against main without merging them.
- Keep race queries stateless apart from bounded in-memory caches. Store only OAuth state in PostgreSQL. The client owns preferences, watched races, prior observations, comparisons and notifications; do not add race persistence or background monitoring.
- Use GORM for database access, migrations and transactions. Do not execute raw SQL through Raw/Exec or database/sql. Parameterized Where conditions, model conditions and GORM clauses are allowed. Database/sql access is limited to pool configuration, ping and close. Never commit credentials or copied live race catalogs. Use synthetic fixtures and keep CI independent of the live source.
- Parse only public page data; never execute upstream JavaScript or access private APIs. Keep source attribution, observation timestamps and coverage limitations in tool results.
- Preserve fail-closed authentication. OAuth follows Health Activity Relay's single-owner ChatGPT CIMD flow. Keep static bearer support alongside OAuth.
- Run gofmt, go vet ./..., go test -race ./..., and the PostgreSQL integration suite before submitting. Build Linux AMD64 and ARM64 images on native CI runners. Publish releases manually.
- Always request elevated execution when using gh locally.
