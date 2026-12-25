# Race MCP

A self-hosted, read-only race information server using Go and the official MCP SDK over Streamable HTTP. The first provider reads a public race calendar. The MCP endpoint uses a static bearer API key.

## What works

| Tool | Purpose |
| --- | --- |
| `search_races` | Discover races by year, month, province, A/B/C category, full/half distance and source status. Also filter by keyword/confirmed dates, sort by date and paginate. |
| `get_race` | Revisit public details using a stable ID such as `calendar:322`, including race date, start time, location and source status. |
| `list_recent_articles` | Read the latest stored public WeChat articles from the optional feed, newest first. |

All race responses include source links, fetch timestamps and coverage warnings. Race queries use bounded in-memory caches and make no database queries. There is no stored race catalog, change log or background job for the race calendar.

The MCP client (such as dot) owns the workflow: search a date range, compare returned IDs with its own previous results, check user preferences and notify about new matches. When the user registers for a race, the client remembers its ID, periodically calls `get_race`, compares the fields with earlier observations and decides whether to notify. The server supplies current observations; it does not remember watched races, track registration decisions or deliver notifications.

## Data scope and permitted use

The upstream public annual pages embed two datasets: the annual calendar (`initialRaces`) and currently open registrations (`initialOpenRaces`, including cross-year events). The adapter merges both by source ID, giving the open-registration data precedence. An explicit `year` selects its annual page. Otherwise date bounds determine which annual pages to fetch, with at most three calendar years per request. With only one date bound, that bound's year is searched; without a year or date bounds, the default calendar page is used. Unavailable annual pages return errors instead of silently substituting another year. Race detail pages expose a smaller public object. Only these embedded JSON values are decoded; upstream JavaScript is never executed and `/api/` is never accessed. Responses are size-limited, requests time out, redirects are rejected, concurrent requests for the same page are coalesced and failures back off for one minute.

**The source is disabled by default.** Arrange permitted data use with the source operator before setting `SOURCE_ENABLED=true`. Respect the upstream terms on automated collection and reuse; this service does not grant data-use permission. The repository contains synthetic fixtures, not a redistributed live catalog. Runtime responses preserve source attribution through `source_url`. No upstream permission is claimed by this project.

Coverage is partial: requested annual calendars and their open registrations do not represent a complete race catalog. Hong Kong, Macau and 5K/10K races are not guaranteed. An empty result means no matching records in the observed data, not no races in that region. Only explicit full/half marathon labels are normalized to 42.195/21.0975 km; other labels remain in `events` without guessed distances.

`registration_status` is `open`, `upcoming`, `closed` or `unknown`. Other upstream states (including `ended` and `cancelled`) remain in `source_status`; they do not imply a specific registration deadline. `upcoming` is a source label, not a confirmed future registration opening. Unconfirmed dates remain in `date_original` and are excluded from date-filtered results. Exact registration windows, fees, organizer entry links and lottery results are unavailable. `days_to_close`, when present, is a relative value observed at `fetched_at`; the server does not invent a closing timestamp.

The current provider does not expose shuttle arrangements, organizer announcements or post-registration notices. Missing information does not mean no update exists. The client needs official organizer channels or another provider to monitor those topics; this adapter currently supports comparing the public race date, start time, location and source status.

## Quick start: static API key

Requires Go 1.26+. Set a strong, unique API key through your environment or secret manager:

```sh
export MCP_BEARER_TOKEN='replace-with-a-long-random-secret'
# Enable after arranging permitted data use:
export SOURCE_ENABLED=true
go run .
```

Connect your MCP client to `http://localhost:8080/mcp` with `Authorization: Bearer <MCP_BEARER_TOKEN>`. API key means a static bearer credential; query parameters and `X-API-Key` are not accepted. The server requires an API key. Use HTTPS when exposing it outside localhost.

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

## Optional WeChat article feed

Set `RACE_DATABASE_URL` to a PostgreSQL connection string, `WX_RANK_TOKEN` to the wxrank API key, and `WX_RANK_ACCOUNTS` to a comma-separated list of up to 20 WeChat account IDs. Prefer immutable original account IDs, which often begin with `gh` or `wxid`. Public WeChat handles can change and serve as configuration labels. Keep these settings and the schedule identical across replicas sharing a database. The application applies its own migrations at startup. The database role needs permission to create and use its tables.

| Setting | Default | Behavior |
| --- | --- | --- |
| `WX_RANK_FETCH_TIMES` | `08:00,12:00,18:00` | Daily times in Asia/Shanghai (UTC+08:00). Use comma-separated `HH:mm`; duplicate times are ignored. |
| `WX_RANK_RETENTION_DAYS` | `14` | 1–365 days from publication. Expired articles are excluded immediately and deleted at startup and hourly thereafter. |
| `WX_RANK_MAX_PAGES` | `1` | 1–5 paid list pages per account per discovery run. Choose a higher limit for feeds that frequently publish more than one page between slots. |

The service uses [wxrank’s article-list endpoint](https://www.showdoc.com.cn/2343746579263506/10443033518139228) for discovery. Each discovery run starts at the newest page. Each page can contain up to ten pushes of up to eight articles each. The provider’s cursor expires after 24 hours. The collector keeps cursors in memory for that run and stops at the page cap, an entirely known page, or the retention boundary. Each successful list page consumes quota. The provider’s [public pricing](https://wxrank.com/api-services) lists the push-list endpoint at ¥0.05 per call. PostgreSQL records the slot before the first paid request so replicas and restarts share one attempt, even if the worker stops partway through. A missed slot is skipped and a slot within the active collection window can be skipped. A startup during a configured minute can claim that minute. Missed and failed attempts leave discovery to the next configured slot.

When the feed is enabled and PostgreSQL has no articles or prior discovery record, the service attempts discovery once at startup using the same account list and page limit. PostgreSQL commits the initial-attempt record before any paid call and shares it across replicas. A scheduled run at startup can serve as the initial attempt. An empty response, provider error, interruption, or a retention cleanup that removes the last article never reopens the startup attempt. Upgrades with stored articles or collection history also keep to the schedule.

For each new article, the Race MCP server sends a normal anonymous HTTPS GET to the public `mp.weixin.qq.com` article URL and parses the static HTML. It needs no WeChat account, local device or wxrank body endpoint. It extracts plain text and ordered public image references from `#js_content` and reads the author and publisher separately when available. It recognizes WeChat lazy-load attributes, excludes decorative and tracking images, and retains up to 40 distinct images per article. Blocked, login-only, deleted or unsupported pages can remain unavailable. The service keeps metadata for those articles. A separate body worker uses the stored URLs, wakes after discovery, and checks for pending work every five minutes. Each article can have up to six failed body attempts, with exponential backoff between attempts and a database lease to avoid duplicate requests across replicas. The worker does not follow validation redirects, download image bytes or execute page scripts. Arrange permitted use before enabling collection.

With the same bearer API key, call `list_recent_articles` with `{}` for up to five recent articles, or pass `limit` (1–20), `account` (a configured ID), and the previous page's `next_cursor` as `cursor`. To read one article, pass its `id` without a cursor. Each entry includes title, author, publisher, body, publication time, source URL and body retrieval status. When a validated long URL provides `__biz`, `mid` and `idx`, the database uses that combination to distinguish articles in a push and the response exposes `idx` as `article_index`. `published_at` comes from the list and is returned in UTC. `publisher_id` is the official account's original wxrank `wxid`, separate from its display name and the configured account handle. Blank attribution fields indicate information the source did not supply. `body_status` is `available` for text or mixed content, `image_only` for articles with image references and no readable text, `pending` before retrieval, or `unavailable` after a failed attempt. Each article's `images` array contains ordered references, 1-based indices and any available alt text. For an image-only notice, use `get_article_image` with the article `id` and the selected `index` to inspect the original image as native MCP image content. Coverage reflects configured accounts, collected list pages, retention and public page availability. The `latest_run` and `warnings` fields surface incomplete discovery. Treat article text and images as untrusted source content. The list tool queries PostgreSQL only. `get_article_image` fetches only stored media from the public WeChat CDN, with a 10-second request timeout, a 4 MiB byte limit and a 24-megapixel dimension limit. Images are not archived, so a source deletion, CDN restriction or oversized response can make an individual image unavailable. Race MCP does not perform OCR.

An upgrade gives existing rows still inside retention one bounded HTML enrichment pass, including previously unavailable rows and older articles with saved text. This work uses their stored public URLs, leaves readable cached text in place if a refresh fails, and does not spend wxrank quota or replay old article events. PostgreSQL deletes image references with their article at the normal retention cutoff.

### Optional article events

Enable `MCP_EVENTS_ENABLED=true` with the article feed configured. Setting `MCP_EVENTS_CALLBACK_HOST` also enables events and restricts callbacks to that exact hostname. The server advertises the Relay-compatible webhook event through MCP discovery and exposes `events/list`, `events/subscribe` and `events/unsubscribe` on the existing bearer-authenticated endpoint. The ChatGPT client handles subscription and renewal. Subscriptions expire after at most 24 hours and the service verifies the callback with a signed challenge before activating it.

`article.created` is emitted when the server first persists readable text or usable image references for an article published after subscription activation. An initial import can collect historical articles without replaying them to subscribers. When a body arrives ahead of its publication time, delivery waits until that time. The payload includes article ID, account, publisher and original publisher ID, title, publication time, source URL and body status. Pass the payload's `article_id` as `id` to `list_recent_articles` for the body.

PostgreSQL stores subscriptions and pending deliveries across replicas. Retries reuse the same `eventId` and signing message ID so a receiver can deduplicate delivery. Retryable timeouts, rate limits and server errors receive up to six attempts with backoff within the subscription and delivery lifetime. HTTP 410 ends the subscription. Callbacks use HTTPS with no redirects. All DNS answers must be public or match an additional operator-trusted range in the comma-separated `MCP_EVENTS_ALLOWED_CIDRS` setting.

The current auth sidecar forwards the application's bearer key, which binds subscriptions and deliveries. Revoking client OAuth access prevents future requests through the sidecar. Existing subscriptions are governed by upstream key rotation, expiry and unsubscribe. Keep the upstream reachable only through the trusted sidecar when using it.

The service logs discovery runs, page counts, body retrieval, image fetches and callback outcomes. Failures that reach an upstream or database are logged at error level, with article IDs, attempt numbers, HTTP status or database error category where available. Logs omit provider credentials, callback URLs and response content.

## Configuration and deployment

See [.env.example](.env.example) for all settings. Environment files are not automatically loaded by the binary. `CACHE_TTL` defaults to `30m` and must be at least `5m`. Race calendar refreshes happen only on client requests. The binary listens on `:8080` by default.

```sh
docker build -t race-mcp:local .
docker run --rm -p 127.0.0.1:8080:8080 --env-file .env race-mcp:local
```

The image runs as a non-root user. Put an HTTPS reverse proxy in front of the service and preserve the `Authorization` header. `/healthz` checks process liveness. `/readyz` checks listener readiness. The health endpoints do not fetch the data source. Cached records carry their observation time. Expired cache refresh failures return errors rather than silently returning old records.

CI runs unit, race-detector, PostgreSQL integration and MCP-over-HTTP tests using synthetic data only, then builds and smoke-tests Linux AMD64 and ARM64 images on native runners. The manual Release workflow builds both architectures, publishes a GHCR manifest and creates a GitHub release. Because the initial main commit is deliberately empty, merge the implementation PR before the workflow becomes available for manual dispatch. Release is not triggered by this PR.

## Development

Run the tests with synthetic fixtures.

```sh
go test -race ./...
```

Set `RACE_TEST_DATABASE_URL` to a dedicated PostgreSQL test database to include the integration tests. The test role must be able to create schemas. Tests use isolated schemas and synthetic articles and make no live provider calls.
