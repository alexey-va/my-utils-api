# my-utils-api — architecture

## Stack and process

Go 1.26 · chi · pgx/PostgreSQL 16 · Redis 7 · OpenRouter ·
Telegram Bot API. Production runs one statically linked binary in Alpine.

`cmd/my-utils-api/main.go` wires the process. The listener starts only after
migrations, bootstrap admin, settings cache, JWT/Redis probes, scheduled jobs
and Telegram runner are ready. SIGTERM cancels workers and drains HTTP.

## Data

- PostgreSQL: users, exercises, workout entries, health data, `app_settings`,
  agent memory, test sandboxes, Telegram inbox, scheduled jobs and WireGuard desired state.
- Redis: JWT access-session records plus hashed, sliding refresh sessions and
  per-user revocation indexes.
- Agent messages keep OpenAI-compatible assistant tool calls and tool results as
  JSON. One rolling summary covers compacted history; a verbatim tail remains.
- SQL migrations stay under `src/main/resources/db/migration/`. The Go runner
  preserves Flyway version/description/type/checksum semantics for the existing
  production database.

## HTTP security

| Path | Access |
| --- | --- |
| `/api/health`, `/actuator/health`, `/actuator/prometheus` | public |
| `/api/auth/login`, `/api/auth/register`, `/api/auth/refresh` | public; refresh uses an HttpOnly SameSite cookie |
| `/api/workouts/**`, steps and body-weight endpoints | public personal-instance data |
| `POST /api/client-events` | public telemetry for My Utils workouts |
| `POST /api/telegram/files` | public route plus constant-time upload-token check |
| remaining `/api/auth/**` | JWT plus live Redis session |
| `/api/admin/**` | ready `ADMIN` only |
| `/api/internal/wireguard/**` | relay-scoped agent token |
| unknown route | anonymous `401`; authenticated `404`/`405` |

The frontend tab password is only a visibility gate. The route registration and
middleware in `internal/httpapi/` are the server-side source of truth.

Access JWTs keep the existing 24-hour JJWT-compatible contract. Login creates a
separate opaque refresh credential whose SHA-256 digest is stored in Redis. The
cookie is HttpOnly, SameSite=Lax, scoped to `/api/auth`, and Secure in
production. Successful refresh extends its 30-day idle TTL; logout and
credential changes revoke the corresponding Redis records.

## Telegram and agent

```text
Telegram getUpdates
  → PostgreSQL inbox keyed by update_id, then serial dispatch per chat
  → allowlist check
  → voice file download + OpenRouter STT (voice messages only)
  → shared turner with a per-chat lock
  → structured resolve_turn decision (read / write / clarify)
  → whole-plan schema, intent evidence and numeric validation
  → exact tool execution and persisted receipts
  → stored final assistant message
  → Telegram reply
```

`internal/agent/turner.go` owns interpretation, validation, execution and final
receipts. The model produces a typed `resolve_turn` decision. A read decision
cannot escalate to writes in later tool steps. Every write carries a literal
current-request quote. Workout values may be resolved from prior user turns
and the fresh journal; the runtime does not regex-parse numeric evidence or
require computed weights to appear literally in the current message. The
interpreter resolves contextual intent (including corrections and short replies),
so no lexical allowlist decides whether a natural sentence is writable.

The entire plan is validated before its first side effect. Duplicate operations
and delete-then-write replacements are rejected. All database actions and their receipts commit in one transaction; a failed
action rolls back the plan. External deliveries cannot join a database plan.
The server formats the final write reply from confirmed mutation results.
Each attempted tool call retains exact arguments,
matching call ID and an `ok/result/error` receipt. A failed operation is not
blindly replayed. `copy_workout` reads exact sets from the database: by default the latest
session before the target date, or an explicitly selected `source_date`. An
explicit weight override keeps the repetitions. A typed `weight_delta_kg`
is applied to the stored scalar weight; the service resolves the selected source
and performs the arithmetic. Optional `repetitions` uses repetition-only notation
and the same parser as `log_workout`. Tool notation without a multiplier is an
exact set list, including unequal pairs; only `3*A/B` expands to three working
sets plus a final max set. The model resolves user shorthand `A/B` to that
standard scheme, while explicit enumeration such as “10 и 10” and the current
dialogue's selected mode remain literal. No free-text regex decides set counts.
Delta and absolute weight are
mutually exclusive; ambiguous per-set source weights fail without mutations.
The real journal and sandbox share `workout.ApplyCopyOptions`. A date move
copies the selected
source before deleting it in the same transaction. Existing exercises resolve
by canonical ID; exact names take priority over fuzzy matches.

`agent.memory.recent-messages` now counts complete user turns, including every
tool round and final reply; the current turn remains in memory throughout
execution. Compaction keeps whole turns and excludes the newest one. Exact older
attempts remain available through same-chat `get_conversation_history`, including
compacted failures. Summary is background, never evidence of a mutation.

The main bot persists updates before the next long poll can acknowledge them.
A duplicate update ID cannot trigger a second turn. The runner restores pending
messages on startup and isolates chats from one another. A turn that might
already have performed a write must not run again after an interrupted request.
The test console uses the same turner and an isolated sandbox.
On shutdown, stop polling and taking jobs first. Allow started work to finish
within the container's 30-second stop timeout. A completed or uncertain turn
keeps only its deduplication marker and status for 48 hours.

OpenRouter action names are snake_case end to end. The test console uses a
persisted sandbox; unsupported operations fail closed instead of reaching real
workout, health, facts, notifications or Telegram delivery.

The fresh workout/health snapshot is rebuilt for each LLM step. Historic
messages therefore do not own current-day or current-week state. Auto
compaction is queued outside the request path, respects tool-call boundaries,
and keeps one rolling summary.

The optional WireGuard self-service bot has a different bot token, client,
runner and dispatcher in the same process. Its private-chat callback flow is
fully deterministic and never reaches the agent or OpenRouter. PostgreSQL owns
the `PENDING`/`APPROVED`/`REJECTED`/`BLOCKED` access state, tunnel limit,
peer-to-Telegram-user ownership and audit events. Every credential or peer
mutation resolves ownership server-side; blocking an account changes its state
and every owned peer in one PostgreSQL transaction. Database mutations commit
with their audit event, while Telegram credential delivery persists an attempt
before sending and records the outcome afterward. QR codes and `.conf` files
are generated locally and sent with Telegram content protection.

## Scheduled jobs

`internal/jobs` runs in the API process when the main Telegram bot is enabled.
`scheduled_jobs` holds the due time, one-off notifications, weekly reports and
per-chat reminder state in the main PostgreSQL database. A cancellation is
scoped to the requesting chat and a pending one-off notification. The recurring
report runs on Saturday at noon in the configured time zone. `time/tzdata`
is embedded in the binary. The existing `temporal.*` setting names are
preserved for compatibility with the admin API.

The worker locks a due row for preparation. It advances the recurring due date
or consumes a one-off job immediately before attempting external delivery.
Explicit rate limiting and connection failures before transmission permit a
bounded retry. An ambiguous response must not trigger a replay. A hard crash
between the commit and the send can therefore lose a notification. During a
planned stop an in-flight report gets a short grace period for both images.

The evening check looks at the last 90 days of the diary. It can nudge after a
week without a recorded workout or weight measurement. An exercise is eligible
after three weeks away when it appeared at least three times and other
training is still current. Each chat gets at most one nudge in five days and
none on Saturdays. The scheduler keeps the last gap mentioned for each
topic across restarts and pauses.

## Runtime settings

`internal/settings/catalog.go` defines typed values backed by `app_settings`.
They refresh every minute. Agent and voice-transcription models, OpenRouter
retry policy, agent context and compaction, report/reminder timing are read
through callbacks so edits apply without rebuilding clients. Existing values
must be changed through the admin API and read back.

## Observability

- JSON logs to stdout → Promtail/Loki (`app=my-utils-api`).
- `/actuator/prometheus` exposes Go runtime, process RSS, HTTP, agent, LLM and
  tool metrics.
- Grafana source lives in `observability/`; dashboard UID remains stable.
- `POST /api/client-events` requires `"clientApp": "my-utils"` for structured
  logging. It strips query strings and control characters and ignores unknown
  or invalid fields.

## Development and deployment

```bash
docker compose -f docker-compose.dev.yml up -d
go run ./cmd/my-utils-api
TEST_POSTGRES_URL='postgres://myutils:myutils@localhost:5432/myutils?sslmode=disable' go test ./...
go vet ./...
```

GitHub Actions builds and smoke-tests the production image, then delivers it
through S3 for pushes to `main` and manual runs on `main`. The deploy script
starts the loaded image on `127.0.0.1:18080`. Nginx owns public routing. The
`docker-compose.jenkins.yml` name is historical.

## Optional model behavior checks

`cmd/agent-eval` is an opt-in synthetic dialogue runner. It creates disposable
sandbox chats, has no real workout/health/Telegram adapters, reads state after
each turn and removes only the chats it created. Ordinary `go test` uses fakes
and never calls OpenRouter. Run it only with an explicitly selected local test
database and approved model credentials; do not import production conversations
into a model eval without the user's specific authorization.

```bash
AGENT_EVAL_DATABASE_URL=... AGENT_EVAL_BASE_URL=... AGENT_EVAL_API_KEY=... \
AGENT_EVAL_MODEL=... go run ./cmd/agent-eval cmd/agent-eval/testdata/scenarios.json
```

The checked-in synthetic corpus covers decimals and typos, historical copying,
short clarification/correction, independent multi-exercise values and pounds,
hypothetical instructions, exact failed-call history, ambiguous exercise IDs,
copy overrides/date moves, and failed multi-action plans. Inspect each result's
`turns` (including linked calls and receipts) and `states` against the requested
changes; a fluent reply alone is not a pass.
