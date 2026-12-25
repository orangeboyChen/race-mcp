# Race MCP

A self-hosted, read-only race information server using Go and the official MCP SDK over Streamable HTTP. The first provider reads a public race calendar. Authentication follows [Health Activity Relay](https://github.com/orangeboyChen/health-activity-relay): single-owner OIDC login, ChatGPT Client ID Metadata Documents (CIMD), PKCE, rotating refresh tokens, and an optional static bearer API key.

## What works

| Tool | Purpose |
| --- | --- |
| `search_races` | Discover races by year, month, province, A/B/C category, full/half distance and source status. Also filter by keyword/confirmed dates, sort by date and paginate. |
| `get_race` | Revisit public details using a stable ID such as `calendar:322`, including race date, start time, location and source status. |

All race responses include source links, fetch timestamps and coverage warnings. Race queries use bounded in-memory caches and make no database queries. PostgreSQL is used only for OAuth state. There is no stored race catalog, change log or background polling job.

The MCP client (such as dot) owns the workflow: search a date range, compare returned IDs with its own previous results, check user preferences and notify about new matches. When the user registers for a race, the client remembers its ID, periodically calls `get_race`, compares the fields with earlier observations and decides whether to notify. The server supplies current observations; it does not remember watched races, track registration decisions or deliver notifications.

## Data scope and permitted use

The upstream public annual pages embed two datasets: the annual calendar (`initialRaces`) and currently open registrations (`initialOpenRaces`, including cross-year events). The adapter merges both by source ID, giving the open-registration data precedence. An explicit `year` selects its annual page. Otherwise date bounds determine which annual pages to fetch, with at most three calendar years per request. With only one date bound, that bound's year is searched; without a year or date bounds, the default calendar page is used. Unavailable annual pages return errors instead of silently substituting another year. Race detail pages expose a smaller public object. Only these embedded JSON values are decoded; upstream JavaScript is never executed and `/api/` is never accessed. Responses are size-limited, requests time out, redirects are rejected, concurrent requests for the same page are coalesced and failures back off for one minute.

**The source is disabled by default.** Arrange permitted data use with the source operator before setting `SOURCE_ENABLED=true`. Respect the upstream terms on automated collection and reuse; this service does not grant data-use permission. The repository contains synthetic fixtures, not a redistributed live catalog. Runtime responses preserve source attribution through `source_url`. No upstream permission is claimed by this project.

Coverage is partial: requested annual calendars and their open registrations do not represent a complete race catalog. Hong Kong, Macau and 5K/10K races are not guaranteed. An empty result means no matching records in the observed data, not no races in that region. Only explicit full/half marathon labels are normalized to 42.195/21.0975 km; other labels remain in `events` without guessed distances.

`registration_status` is `open`, `upcoming`, `closed` or `unknown`. Other upstream states (including `ended` and `cancelled`) remain in `source_status`; they do not imply a specific registration deadline. `upcoming` is a source label, not a confirmed future registration opening. Unconfirmed dates remain in `date_original` and are excluded from date-filtered results. Exact registration windows, fees, organizer entry links and lottery results are unavailable. `days_to_close`, when present, is a relative value observed at `fetched_at`; the server does not invent a closing timestamp.

The current provider does not expose shuttle arrangements, organizer announcements or post-registration notices. Missing information does not mean no update exists. The client needs official organizer channels or another provider to monitor those topics; this adapter currently supports comparing the public race date, start time, location and source status.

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
  "year": 2027,
  "months": [1, 2, 3, 4, 5, 6],
  "regions": ["广东", "香港", "澳门"],
  "categories": ["A", "B"],
  "distances_km": [21.0975],
  "date_from": "2027-01-01",
  "date_to": "2027-06-30",
  "statuses": ["open", "upcoming"],
  "sort": "date_asc",
  "limit": 50
}
```

The source calendar's filter controls map to MCP arguments as follows. Multiple values within one filter are ORed; different filters are ANDed.

| Calendar filter | Argument | Values |
| --- | --- | --- |
| Year | `year` | Published calendar year |
| Month | `months` | Integers 1–12 |
| Province | `regions` | Province names, such as 广东 |
| Category | `categories` | `A`, `B`, `C` |
| Race event | `distances_km` | Full marathon `42.195`, half marathon `21.0975` |
| Current state | `statuses` | `upcoming` (registration not yet open), `open` (registration open), `closed` (awaiting race), `racing`, `ended`; `cancelled` is also supported |

`query`, `date_from`, `date_to` and the normalized `registration_status` filter remain available. `year` and `months` use the source's calendar buckets, including tentative dates exposed as `calendar_year` and `calendar_month`. `date_from` and `date_to` require confirmed dates; an explicit `year` must agree with the bounds. A tentative calendar month never confirms an exact race date.

Search returns `total`, `sorted_by`, `queried_years` and an optional `next_offset`. An empty `queried_years` means the default calendar page was used. `sort` accepts `date_asc` (default) or `date_desc`; races without confirmed dates are placed last. The default limit is 50 and the maximum is 200. Pagination is over the current cached observation; records may shift after refresh. Results represent current known races, not publication order or a feed of newly added records. The client identifies new matches by remembering stable IDs.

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

## Configuration and deployment

See [.env.example](.env.example) for all settings. Environment files are not automatically loaded by the binary. `CACHE_TTL` defaults to `30m` and must be at least `5m`. Refreshes happen only on client requests. The binary listens on `:8080` by default. PostgreSQL is opened only when OAuth is enabled and stores only OAuth state; `DATABASE_URL` is ignored in API-key-only mode. OAuth database access, transactions and migrations use GORM without raw SQL execution; parameterized `Where` conditions are supported. The OAuth database user needs schema creation/update permissions.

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


## MCP authentication sidecar

Route the public MCP endpoint and its OAuth discovery, authorization, token
and client registration endpoints to [mcp-auth-sidecar](https://github.com/orangeboyChen/mcp-auth-sidecar).
Direct the sidecar upstream to this application's private `/mcp` endpoint.
Keep any non-MCP routes on their existing handlers.

Set `MCP_SIDECAR_UPSTREAM_TOKEN` to a fresh secret of 32 or more bearer
characters and set the same value as `UPSTREAM_AUTH_TOKEN` on the sidecar.
Choose a different secret for each service, separate from its API key.
Set `MCP_SIDECAR_PRINCIPAL` to the exact escaped owner principal returned
by the sidecar, for example `local:owner` for an explicitly configured local
login. For OIDC the value is Go `url.PathEscape("oidc:" + issuer + "\n" + subject)`,
using the configured OIDC issuer and its verified subject. The configured
principal is the only OAuth identity that can use this service.

Remove the native MCP `OAUTH_*` settings from the business container.
Keep `MCP_BEARER_TOKEN` for existing direct API-key clients. If clients reach
the service through the sidecar, use `Mcp-Api-Key` for that same key instead
of an OAuth bearer token. OAuth metadata is served by the sidecar.

Business containers in sidecar or static-key mode do not need a PostgreSQL DSN. Leave any existing native OAuth database intact during the rollback window.

Reauthorize the MCP connection after cutover. The old native table
`race_mcp_grants` stays in the previous database for rollback. To roll back,
restore the former OAuth routing and configuration with their prior database
before reconnecting clients. For the shared database and cleanup sequence,
see the sidecar deployment guide.
