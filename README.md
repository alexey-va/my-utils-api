# my-utils-api

Go REST API for [my-utils](https://github.com/alexey-va/my-utils).

**Для разработки:** [AGENTS.md](AGENTS.md) ·
**Документация:** [docs/README.md](docs/README.md) ·
**Архитектура:** [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md).

## Stack

- **Go 1.26** — один статический application binary;
- **PostgreSQL 16** — users, workout, health, settings, agent memory; SQL-миграции совместимы с существующей таблицей Flyway history;
- **Redis 7** — JWT access sessions and sliding refresh sessions;
- **Go workers on PostgreSQL** — the Telegram inbox, reminders, notifications and Saturday reports;
- **OpenRouter + Telegram Bot API** — прямые HTTP-клиенты без JVM/Chromium.

## Run everything in Docker

```bash
DOCKER_BUILDKIT=1 docker compose -f docker-compose.yml -f docker-compose.bundled.yml up -d --build
```

| Service | URL |
| --- | --- |
| API | http://localhost:8080 |
| Postgres | localhost:5432 (`myutils` / `myutils`) |
| Redis | localhost:6379 |

```bash
docker compose -f docker-compose.yml -f docker-compose.bundled.yml up -d --build api
docker compose logs -f api
docker compose -f docker-compose.yml -f docker-compose.bundled.yml down
```

Health: `GET http://localhost:8080/api/health`. Container healthcheck invokes
the application binary itself and does not install curl.

## Local development and tests

```bash
cp .env.example .env
docker compose -f docker-compose.dev.yml up -d
go run ./cmd/my-utils-api
```

The complete local gate needs PostgreSQL and Redis:

```bash
TEST_POSTGRES_URL='postgres://myutils:myutils@localhost:5432/myutils?sslmode=disable' go test ./...
go vet ./...
CGO_ENABLED=0 go build ./cmd/my-utils-api
git diff --check
```

Integration tests never call real Telegram or OpenRouter endpoints. If Go is
not installed on the host, use the same `golang:1.26.5-alpine` image as CI.

## Startup contract

The HTTP listener opens only after all startup warmers succeed, in order:

1. SQL migrations;
2. bootstrap admin;
3. runtime settings cache;
4. JWT sign/verify warmup;
5. Redis session write/read/delete probe;
6. scheduled jobs for enabled Telegram users
7. Telegram inbox recovery and polling.

A failed dependency therefore fails the container before it can report ready.

## HTTP and telemetry

The private Business workspace at `/api/admin/business/**` manages invoice and
service-act history, authenticated document downloads, local PDF invoice
creation and incoming-payment allocation. It is protected by the ready-ADMIN
middleware and each administrator's owner ID. Imported historical versions do
not become extra receivables. An optional Tochka connection stores its token
encrypted, retrieves statements on request and can create a bank invoice only
through an explicit action. There is no outgoing-payment operation or automatic
background sync. See [the business contract](docs/BUSINESS.md) for payloads,
initial private import and money/coverage invariants.

Stable REST paths are unchanged. The detailed access matrix is in
[docs/ARCHITECTURE.md](docs/ARCHITECTURE.md). Unknown routes are default-deny:
anonymous requests receive `401`, authenticated requests receive `404`/`405`.

`POST /api/client-events` logs normalized browser activity for My Utils workouts.
Batches must include `"clientApp": "my-utils"` to be logged. The endpoint returns
`204` even for malformed input. To view workout events in Loki, use this query.

```logql
{app="my-utils-api"} | json | event_type="client_event" | client_app="my-utils"
```

### Monitoring retention on Utils

Loki retains logs for 168 hours using its TSDB Compactor. Keep its working
directory `/tmp/loki/compactor` on the persistent Loki data mount. Prometheus
retains seven days using `storage.tsdb.retention.time`. Both expire whole
chunks or blocks, so a chunk or block that overlaps the cutoff stays until
it expires in full.

On `utils-vds`, the standalone `loki-vds` and `prometheus-vds` containers
read their configuration and data under `/srv/monitoring-vds`. Apply
retention changes to the existing host files and preserve their other
settings. Restart the affected containers after replacing the bind-mounted
files. The API image delivery and legacy Compose sync are separate from
these containers.

Check Loki's `/config` and its last successful retention run, and verify
`prometheus_tsdb_retention_limit_seconds 604800` on Prometheus. Query the
same fresh and expired time windows before and after the background cleanup.

### Apple Health import

The iOS Shortcut imports daily steps through `POST /api/health/steps` and body
weight through `POST /api/health/weight/import`. It sends grouped daily values
as a multiline string in the empty JSON key; the final line is today. Blank or
zero lines preserve missing calendar days.

## Telegram agent and scheduled jobs

The main bot stores incoming updates in PostgreSQL before advancing the Telegram
polling offset. Each chat has its own FIFO. The worker checks access before
downloading voice files (20 MB limit) and transcribing them through OpenRouter STT.
The shared agent
interprets each request as a typed plan, checks it before execution, and returns
actual service receipts for writes. Complete recent user turns stay verbatim;
older exact calls and failures remain retrievable from the archive after
compaction. An explicit request via `send_weekly_health_report` uses the
same report renderer as the Saturday schedule. See [the agent contract](docs/ARCHITECTURE.md#telegram-and-agent).

The Telegram inbox and scheduler run inside the API and use the existing
PostgreSQL database. Run one active polling instance. Pending messages survive
restarts. An interrupted turn with possible writes is flagged for review,
without automatic replay. Retain the existing `temporal.*` settings keys.

For every allowed Telegram user the schedule sends 90-day steps and
body-weight PNGs each Saturday at 12:00 in `temporal.zone-id`. Steps include a
table for the latest ten calendar days with placeholders; weight includes the
latest ten actual measurements.

| Variable | Description |
| --- | --- |
| `MYUTILS_TELEGRAM_ENABLED` | Enable Bot API integration |
| `MYUTILS_TELEGRAM_POLLING_ENABLED` | Enable inbound long polling |
| `TELEGRAM_BOT_TOKEN` | Bot token |
| `TELEGRAM_ALLOWED_USER_IDS` | Comma-separated Telegram user IDs |
| `TELEGRAM_FILE_UPLOAD_TOKEN` | Optional override for file delivery |
| `OPENROUTER_API_KEY` | OpenRouter API key |
| `OPENROUTER_PROXY_*` | Optional HTTP proxy for OpenRouter |

Agent model, `openrouter.transcription-model`, retry policy, recent memory,
compaction threshold and reminders are runtime settings in PostgreSQL. Change
existing values only through `PUT /api/admin/settings/{key}` and read them back.

### WireGuard and AmneziaWG self-service bot

The optional VPN bot uses a separate Telegram bot token and polling runner in
the same API process. It is a deterministic menu application: it never invokes
OpenRouter, the workout agent, or free-text tool selection.

- A new private-chat user submits an access request. Every configured admin is
  notified and must approve or reject it explicitly.
- Approved users can choose WireGuard or AmneziaWG when both relays are available,
  manage only their own tunnels, download a `.conf` or QR code, and view 30-day traffic totals.
  The bot uses names such as `username_1_wg` and `username_1_awg` for newly
  issued tunnels and `.conf` files, within the Android tunnel name length limit.
- From `/start`, admins can open “Мой доступ к Яндекс Cloud” even before
  creating their first device. “Разрешить Яндекс Cloud” enables issuance.
  Tap “➕ Новый туннель” and select “WireGuard · Яндекс Cloud” or
  “AmneziaWG · Яндекс Cloud”. “Запретить Яндекс Cloud” revokes issuance.
- To manage another approved user, open “Все пользователи” and select
  their card. The list marks granted accounts with “☑ Яндекс Cloud”.
  Access defaults to off, including for admins. Only allowed users see
  the two extra protocol choices. All profiles
  share the existing account limit. The premium host must have exactly one
  initialized WireGuard relay and at most one matching AmneziaWG relay.
- Removing permission blocks new Premium profiles, downloads and key rotation.
  Installed tunnels keep working. Block the account to disable all its peers.
  Pre-existing profiles retain their original access and use the neutral alias
  for both QR and file delivery. Configure both hostnames together without ports.
- Configured admins are notified after another user creates or deletes a tunnel.
- The default limit is one tunnel. An admin can set 1, 2, 3 or 5 from the bot;
  the database contract permits up to 10.
- Configured bot admins also have a personal “My tunnels” area. Their own
  tunnel count is unlimited; user limits and approval checks remain unchanged.
- Admins can open “Проверить как новичок” to run the complete application,
  approval and tunnel-delivery flow in their own chat. The isolated test user
  and its tunnels are reset when the admin starts or exits the check.
- Blocking a user disables every owned WireGuard peer in the same transaction
  as the access decision. Re-approval enables the same peers again. Access and
  peer mutations commit with their audit event; credential delivery records a
  durable attempt before Telegram and marks its result afterward. Audit data
  never contains private key material.
- Group chats are rejected. Ownership is checked in PostgreSQL for every peer
  operation, even when callback data contains a valid peer UUID.

The feature is disabled by default. Create a separate bot with BotFather, then
set these deployment secrets/values and restart through the normal pipeline:

| Variable | Purpose |
| --- | --- |
| `MYUTILS_VPN_TELEGRAM_ENABLED` | Enable the separate VPN bot |
| `MYUTILS_VPN_TELEGRAM_POLLING_ENABLED` | Enable its inbound long polling |
| `VPN_TELEGRAM_BOT_TOKEN` | Separate BotFather token; must differ from the workout bot token |
| `VPN_TELEGRAM_ADMIN_USER_IDS` | Comma-separated Telegram IDs allowed to approve and manage users |
| `VPN_TELEGRAM_RELAY_ID` | Default WireGuard relay for self-service peers |
| `VPN_TELEGRAM_PREMIUM_HOST` | Optional host for restricted WireGuard and AmneziaWG issuance |
| `VPN_TELEGRAM_LEGACY_HOST` | Neutral DNS alias of the same host for profiles created before tiering |

Do not commit or paste the token into configuration files. Startup fails closed
when the bot is enabled without a token, admin IDs or relay ID. After enabling,
each configured admin must open the new bot and press `/start` once; Telegram
does not allow a bot to initiate a private chat before that.

### Agent test console

`/api/admin/agent-test-chats/**` creates isolated sandbox conversations through
the same LLM/tool loop. Sandbox tools never read or mutate real workout,
body-weight, fact, notification or Telegram data.

### Send a file through Telegram

`POST /api/telegram/files` accepts multipart `file` and optional `caption`, up
to 20 MB. `X-Telegram-File-Token` must match the configured token; if the
override is empty it is derived from the bot token.

## Configuration

See [.env.example](.env.example). Important variables:

| Variable | Default |
| --- | --- |
| `POSTGRES_HOST` / `POSTGRES_PORT` | `localhost` / `5432` |
| `POSTGRES_DB` / `POSTGRES_USER` / `POSTGRES_PASSWORD` | `myutils` |
| `REDIS_HOST` / `REDIS_PORT` | `localhost` / `6379` |
| `MYUTILS_JWT_SECRET` | development-only built-in value |
| `MYUTILS_JWT_EXPIRATION_HOURS` | `24` |
| `MYUTILS_REFRESH_SESSION_DAYS` | `30` |
| `MYUTILS_REFRESH_COOKIE_NAME` | `myutils_refresh_session` |
| `MYUTILS_REFRESH_COOKIE_SECURE` | `true` in production mode; production overlay sets it explicitly |
| `WIREGUARD_CREDENTIALS_ENCRYPTION_KEY` | required for recoverable client keys |

Set `MYUTILS_ENV=production` together with an explicit secret of at least 32
bytes; production mode refuses the development JWT default.

The SPA keeps the short-lived access JWT locally. Login also sets an HttpOnly
refresh cookie backed by a hashed Redis session. A protected request that gets
`401` refreshes once and retries transparently; active refresh sessions slide
for 30 days, while an actually expired or revoked session returns the user to
the login page.

## Deployment

GitHub Actions builds and verifies the Linux/amd64 production image. A push to
`main` or a manual workflow run on `main` ships the verified image through S3.
On Utils, `bash deploy-vds.sh <full-commit-sha>` expects the matching image
`myutils-api-vds:<full-commit-sha>` to be loaded and reads the host runtime file
at `/srv/my-utils-vds/runtime/api.env`. It checks the image revision and restores
the previous container if the new container fails its startup or health check.
`docker-compose.jenkins.yml` documents the production topology under its historical name.

| File | Purpose |
| --- | --- |
| `docker-compose.yml` | local API with external PostgreSQL and Redis |
| `docker-compose.bundled.yml` | add local PostgreSQL + Redis |
| `docker-compose.dev.yml` | infrastructure for host Go process |
| `docker-compose.jenkins.yml` | production topology |
| `docker-compose.utils.yml` | shared/utility deployment variant |

## WireGuard relay

`/api/admin/wireguard/**` stores relay desired state and encrypts recoverable
private keys with AES-256-GCM. The host agent uses a relay-scoped hashed token
on `/api/internal/wireguard/relays/{id}/**`. Operational scripts and the safe
installation procedure live in [ops/wireguard/README.md](ops/wireguard/README.md).
Every heartbeat converts cumulative WireGuard and routing counters into interval
deltas and persists the current download/upload rate. Traffic history stores
the sum of nonzero deltas per peer per UTC minute. After two hours, completed
15-minute intervals are rolled up to one row per peer. Heartbeats trigger
incremental cleanup of traffic older than 31 days.
`GET .../peers?range=HOUR|DAY|WEEK|MONTH` returns the persisted rates and per-peer
traffic for the selected period. The peer metrics endpoint returns the same
period summary together with chart buckets. All three traffic responses set
`from` to the start of the first overlapping UTC interval. This extends
`HOUR` by less than a minute and longer ranges by less than 15 minutes.
Traffic points are evenly spaced and `to` remains the request time.
`GET .../relays/{id}/snapshot?range=HOUR|DAY|WEEK|MONTH` is the dashboard read
model: one request returns the relay, every peer, all compact traffic previews,
and persisted healthcheck history for both AWG exits. Exit samples are recorded
from validated agent heartbeats and retained for 31 days.
`PUT .../relays/{id}/exit-preference` accepts `AUTO`, `PRIMARY`, or `SECONDARY`.
The preference is delivered through agent desired state and keeps a safe
fallback to the other healthy exit.
Peer metadata is managed independently from WireGuard key material: `PATCH
.../relays/{id}/peers/{peerId}` updates the display name, category, or enabled
state, while `PUT .../relays/{id}/peers/order` atomically persists the complete
ordered peer list and its categories. Categories are first-class relay records:
`POST/PATCH/DELETE .../relays/{id}/categories` manages empty and populated
categories, and `PUT .../relays/{id}/categories/order` persists their complete
order. Renaming a category updates every peer in it atomically; a non-empty
category cannot be deleted. Deleting a peer also removes its retained traffic
samples in the same transaction.

The Prometheus endpoint exports relay readiness, routing health, agent
freshness, per-exit health/selection/latency, configured preference, and Internal/External packet loss
and RTT. Versioned Grafana provisioning under `observability/` alerts through
the existing Discord receiver for a stale agent, broken routing, both exits
down, primary degradation, reserve use, and sustained packet loss. The
recovery playbook and its encrypted-key workflow live in
[`ops/wireguard/ansible/`](ops/wireguard/ansible/README.md).

### RCNet server gateway

The `/api/admin/network/v1` endpoints use the existing JWT, Redis session and
administrator checks. Gateway requests are forwarded through a fixed internal URL.
The admin-only `/api/network/v1/audit` endpoint exposes the gateway audit feed
through the same proxy and attaches the authenticated My Utils user as the
trusted web actor. The rest of the public `/api/network/v1` surface accepts
RCNet's own scoped Bearer tokens for agent jobs and node polling. It never
injects the administrator credential and does not expose enrollment issuance,
credential management or node disabling. Public clients may send
`X-RCNet-Source: cli` or `X-RCNet-Source: mcp`; other or missing hints are
recorded as `api`, and actor identity headers are never forwarded from callers.

`RCNET_URL` configures the fixed upstream (production `http://rcnet:18770`).
`RCNET_TOKEN_FILE` points to the private service credential and takes precedence
over `RCNET_TOKEN`. Without `RCNET_URL`, the rest of the application starts
normally and gateway routes return 503. Request/response limits are 2/4 MiB;
redirects and caller-selected upstreams are rejected.

#### RCNet topology snapshot

`GET /api/admin/network/v1/topology` uses the existing ready-ADMIN session. It
reads `/run/rcnet-topology/topology.json`, with a size limit of 256 KiB. The
response includes nodes, routes, link status and up to 15 minutes of measurements
at 30-second intervals. Observations expire after 90 seconds, except for Plan's
anonymous health probe, which runs every 180 seconds and expires after 240.
A snapshot older than 90 seconds makes all measured links stale, including Plan.
A fresh snapshot is enriched with a bounded read of the RCNet node list.
Only gateway availability, response time and the status of the Gercena agent
are exposed. No agent jobs are created. A failed gateway lookup leaves the
agent's state unknown. An unavailable or invalid snapshot returns 503. All snapshot
responses use `Cache-Control: no-store`.

The VDS deploy script mounts the monitor's `/var/lib/rcnet-topology` state
directory read-only in the API container. Docker creates the directory if needed,
so the API starts before the first measurement is present. The monitor publishes
the snapshot by atomically replacing a regular `topology.json` readable by
container UID 10001. Its display fields contain fixed topology descriptions and
summary metrics.

Before deploying the production Compose overlay, install the RCNet gateway using
`ruscrafting-ops/scripts/mc gateway install-gateway --host utils ... --apply`.
It prepares `/home/freedeeml/.local/share/rcnet/gateway/auth/admin.token`, owned by
UID 10001 with private permissions. The API mounts that auth directory read-only
at `/run/rcnet`; no token is included in source, images, API responses or logs.
The gateway joins `my-utils-api_default` as `rcnet` and has no public host port.
