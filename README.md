# Race MCP

A self-hosted, read-only race information server using Go and the official MCP SDK over Streamable HTTP. The first provider reads a public race calendar. Authentication follows [Health Activity Relay](https://github.com/orangeboyChen/health-activity-relay): single-owner OIDC login, ChatGPT Client ID Metadata Documents (CIMD), PKCE, rotating refresh tokens, and an optional static bearer API key.

## What works

| Tool | Purpose |
| --- | --- |
| `search_races` | Filter by name/location, province, distance, confirmed race date and registration status; paginate with limit/offset. |
| `get_race` | Read public details using an ID such as `calendar:322`. |
| `list_registration_changes` | Poll durable observed status changes using `after_id`; requires PostgreSQL. |

All race responses include source links, fetch timestamps and coverage warnings. There are no booking or registration actions. This version does not deliver webhooks, provide ICS/RSS, or include other providers.

## Data scope and permitted use

The upstream public homepage embeds two separate datasets: the annual calendar (`initialRaces`) and currently open registrations (`initialOpenRaces`, including cross-year events). The adapter merges both by source ID, giving the open-registration data precedence. Race detail pages expose a smaller public object. Only these embedded JSON values are decoded; upstream JavaScript is never executed and `/api/` is never accessed. Responses are size-limited, requests time out, redirects are rejected, concurrent requests for the same page are coalesced and failures back off for one minute.

**The source is disabled by default.** Arrange permitted data use with the source operator before setting `SOURCE_ENABLED=true`. Respect the upstream terms on automated collection and reuse; this service does not grant data-use permission. The repository contains synthetic fixtures, not a redistributed live catalog. Runtime responses preserve source attribution through `source_url`. No upstream permission is claimed by this project.

Coverage is partial: the default annual calendar and the homepage's open registrations do not represent a complete multi-year catalog. Hong Kong, Macau and 5K/10K races are not guaranteed. An empty result means no matching records in the observed data, not no races in that region. Only explicit full/half marathon labels are normalized to 42.195/21.0975 km; other labels remain in `events` without guessed distances.

`registration_status` is `open`, `upcoming`, `closed` or `unknown`. Other upstream states (including `ended` and `cancelled`) remain in `source_status`; they do not imply a specific registration deadline. `upcoming` is a source label, not a confirmed future registration opening. Unconfirmed dates remain in `date_original` and are excluded from date-filtered results. Exact registration windows, fees, organizer entry links and lottery results are unavailable. `days_to_close`, when present, is a relative value observed at `fetched_at`; the server does not invent a closing timestamp.

## Quick start: static API key

Requires Go 1.26+. Set a strong, unique bearer token through your environment or secret manager:

```sh
export MCP_BEARER_TOKEN='replace-with-a-long-random-secret'
# Enable after arranging permitted data use:
export SOURCE_ENABLED=true
go run .
```

Connect your MCP client to `http://localhost:8080/mcp` with `Authorization: Bearer <MCP_BEARER_TOKEN>`. API key means a static bearer credential; query parameters and `X-API-Key` are not accepted. The server refuses startup without an API key or complete OAuth configuration. Use HTTPS when exposing it outside localhost.

```json
{
  "regions": ["广东", "香港", "澳门"],
  "distances_km": [21.0975],
  "date_from": "2027-01-01",
  "date_to": "2027-06-30",
  "registration_status": ["open", "upcoming"],
  "limit": 50
}
```

Search returns `total` and an optional `next_offset`. The default limit is 50 and the maximum is 200. Pagination is over the current cached observation; records may shift after refresh.

## OAuth for ChatGPT

Set the following in addition to the provider configuration:

```dotenv
DATABASE_URL=postgres://race:password@postgres:5432/race?sslmode=require
MCP_PUBLIC_ORIGIN=https://races.example.com
OAUTH_ISSUER=https://id.example.com/realms/owner
OAUTH_CLIENT_ID=race-mcp
OAUTH_CLIENT_SECRET=replace-me
OAUTH_ALLOWED_EMAIL=owner@example.com
```

Register `https://races.example.com/.auth/oidc/callback` as the exact redirect URI with your OIDC provider. It must provide a verified email matching `OAUTH_ALLOWED_EMAIL`. Add `https://races.example.com/mcp` in ChatGPT using OAuth and Client ID Metadata Document. Discovery is available at `/.well-known/oauth-authorization-server` and `/.well-known/oauth-protected-resource/mcp`.

Like Relay, this implementation accepts only the documented ChatGPT CIMD client URLs and their exact associated redirects. It does not implement arbitrary CIMD, dynamic client registration, or generic OAuth client onboarding. Other MCP clients can use the static bearer key; it can coexist with OAuth. No OAuth sidecar is required.

PostgreSQL stores only credential digests. Authorization codes are single-use, browser sessions use secure HTTP-only cookies, access tokens expire after an hour, and refresh token families expire after 30 days. Refresh reuse revokes the family. Changes to the origin, issuer, client credentials or allowed email invalidate earlier grants. Back up PostgreSQL if grants should survive replacement of the service.

## Registration change polling

With `DATABASE_URL`, every successful catalog refresh commits observed source statuses and their changes in one transaction. The first fetch establishes a silent baseline. Subsequent observations record `race.discovered`, `registration.opened`, `registration.closed`, `registration.updated`, `race.cancelled` and `race.ended`. Older observations cannot replace a newer persisted baseline. Missing records do not produce closure events. Relative countdown changes and race detail reads do not produce events.

Call `list_registration_changes` with `{"after_id":0,"limit":50}`, process the results, and save `next_after_id` for the next call. Changes are retained for 30 days; actual retention deletions determine whether a cursor is expired, including when the retained log is empty. Database ID gaps alone do not invalidate a cursor. Advance the cursor only after processing each batch. If refreshing the source fails or it is disabled, persisted history is still returned with `refresh_warning`; this does not indicate that the source is up to date. Database failures still return errors. This is a polling interface, not an MCP Events extension or webhook subscription. Filtering the returned changes and scheduling notifications belongs to the consuming client in this version.

By default refreshes happen on demand and respect `CACHE_TTL`. Enable optional background observation with `POLL_INTERVAL=30m` or longer. It requires an enabled source, PostgreSQL and an interval at least `CACHE_TTL`. Intermediate state transitions between observations can be missed. Replicas share a locked durable baseline, but each has its own HTTP cache; use a single instance for predictable upstream request volume and observation ordering.

## Configuration and deployment

See [.env.example](.env.example) for all settings. Environment files are not automatically loaded by the binary. `CACHE_TTL` defaults to `30m` and must be at least `5m`. `POLL_INTERVAL=0` disables background synchronization. The binary listens on `:8080` by default. PostgreSQL access, transactions and migrations use GORM without raw SQL execution; parameterized `Where` conditions are supported. The database user needs schema creation/update permissions. API-key-only queries can run without a database.

```sh
docker build -t race-mcp:local .
docker run --rm -p 127.0.0.1:8080:8080 --env-file .env race-mcp:local
```

The image runs as a non-root user. Put an HTTPS reverse proxy in front of the service and preserve the `Authorization` header. `/healthz` checks process liveness. `/readyz` checks PostgreSQL when configured; neither endpoint fetches the source or proves upstream data freshness. Cached records carry their observation time. Expired cache refresh failures return errors rather than silently returning old records.

CI runs unit, race-detector, MCP-over-HTTP and PostgreSQL/OIDC integration tests using synthetic data only, then builds and smoke-tests Linux AMD64 and ARM64 images on native runners. The manual Release workflow builds both architectures, publishes a GHCR manifest and creates a GitHub release. Because the initial main commit is deliberately empty, merge the implementation PR before the workflow becomes available for manual dispatch. Release is not triggered by this PR.

## Development

Use a **disposable** PostgreSQL database: integration tests clear the service's own tables.

```sh
gofmt -w .
go vet ./...
TEST_DATABASE_URL='postgres://postgres:test@localhost:5432/race_test?sslmode=disable' go test -race ./...
```

Without `TEST_DATABASE_URL`, database integration tests are explicitly skipped. No test contacts the live source. OAuth implementation is adapted from the same owner's Health Activity Relay; this repository changes consent text, table names and anonymous-access defaults for race queries.
