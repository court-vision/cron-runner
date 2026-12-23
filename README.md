# gofer

[Court Vision](https://github.com/court-vision)'s orchestration repo: it decides when work runs and in what order, and carries signals between the other services and to browsers. It runs errands and owns none of the work: no tables, no rules about teams. (Named `cron-runner` until December 2026.)

Four Railway services build from here. Each runs one binary, and the binary, its folder, its Dockerfile and its Railway service share a name:

| Service | Folder | Dockerfile | What it does |
|---|---|---|---|
| `clock` | `cmd/clock` | `Dockerfile.clock` | The clocks for outside sources, which can't tell us when they change. See **Jobs**. |
| `live-wire` | `cmd/live-wire` | `Dockerfile.live-wire` | Streams live stats and plays to open browsers. See **The live wire**. |
| `flows` | `cmd/flows` | `Dockerfile.flows` | The durable flows Restate runs: a team's pickups, lanes and asks, the game nights, and the outside sources with what follows from them. See **Durable flows on Restate**. |
| `restate` | `restate` | `Dockerfile.restate` | Restate's server: the pinned image, its settings and its key maker. |

`clock` is a small, always-on Go service: an in-process cron scheduler with five jobs. One reads the live box scores while games are on; the other four are beats, each a signed message that tells an outside source's flow that it is time to read. Everything else that runs at a time or after something else is a durable flow, with a timer of its own.

## How the clock fits into Court Vision

```
 clock (one Railway service, one Go process)
 ┌──────────────────────────────────────────┐
 │ gocron scheduler (UTC)                   │  POST /v1/internal/pipelines/live-stats
 │   live-stats, every 5 s of a game night ─┼──────────────────────────────────────────►  data-platform ──writes──► PostgreSQL
 │      its answer: the sheet ──────────────┼──►  live-wire ──► browsers                     ▲                         (nba.*)
 │                  plays that are due ─────┼──────────────────────────────────────────────  │
 │                  where the night stands ─┼──►  restate ──► flows ── a look at a time ─────┤
 │   availability, news, player-profiles,   │        ▲                                       └──►  backend, features
 │   schedule-sync: one beat each ──────────┼────────┘
 │ HTTP :8082   GET /health, GET /status    │
 └──────────────────────────────────────────┘
```

A call should be one that has work (James, 2026-12-13: "there should be no concept of a no-op event"). A clock is only for an outside source (the NBA, ESPN, the news feeds), never to find out whether our own data changed: a flow holds the time of its own next look, and what follows from a change follows from the look, or the command, that made it. No other service polls or loops.

## Tech stack

- **Go 1.25**, standard library `net/http`
- [`gocron/v2`](https://github.com/go-co-op/gocron) — in-process cron scheduler (robfig/cron syntax)
- [`zerolog`](https://github.com/rs/zerolog) — structured JSON logging
- Built as static binaries (`CGO_ENABLED=0`), one per service, into `FROM scratch` images (Restate's is its own pinned image)

## Directory structure

```
gofer/
├── cmd/
│   ├── clock/main.go          # Loads config, builds client + reporter, registers jobs, starts scheduler + HTTP server
│   ├── live-wire/main.go      # The live wire's server
│   └── flows/main.go          # The flows service: serves the flows to Restate and registers them with it
├── restate/
│   ├── entrypoint.sh          # Restate's startup: its request identity key, then the server
│   └── keygen/main.go         # Makes that key on the first boot
├── internal/
│   ├── config/config.go       # The clock's env var loading and validation (global settings only)
│   ├── jobs/registry.go       # THE job table — one JobDef per scheduled job
│   ├── jobs/tick.go           # A beat for an outside source, sent to its flow
│   ├── jobs/plays.go          # Reads the plays of the games a live-stats answer says are due, beside that job
│   ├── scheduler/scheduler.go # gocron wrapper: UTC, singleton mode, per-job timeout, run history
│   ├── task/                  # Task interface + TriggerTask (fire-and-forget POST) and PollTask (start job, poll to completion)
│   ├── pipeline/client.go     # HTTP client: TriggerEndpoint, PostEndpoint, FetchEndpoint, TriggerAll (+ retries)
│   ├── retry/retry.go         # Exponential backoff with Retry-After support
│   ├── reporter/reporter.go   # Async POST of each run's outcome to /v1/internal/cron/job-runs (one retry)
│   ├── server/server.go       # GET /health (Railway healthcheck, version) and GET /status
│   ├── ingress/               # Sends signed messages to the flows' objects: the client, and what the clock says of the night
│   ├── wire/                  # The live wire: sheet diffs, topics, the stream hub and server, and the clock's forwarder
│   ├── flows/                 # The durable flows Restate runs (pickups, stream lanes, asks, game nights, outside sources, settings), their steps' clients, registration
│   └── logger/logger.go       # zerolog setup (JSON or console)
├── Dockerfile.clock           # One per service (Railway: RAILWAY_DOCKERFILE_PATH)
├── Dockerfile.live-wire
├── Dockerfile.flows
├── Dockerfile.restate
├── .env.example               # The clock's local defaults; copy to .env
├── go.mod
└── go.sum
```

## Jobs

All schedules are evaluated in **UTC** (`gocron.WithLocation(time.UTC)`). NBA game times are US/Eastern, which is UTC-4 (EDT) from mid-March to early November and UTC-5 (EST) otherwise, so the live window is padded by an hour to hold across the DST switch. `live-stats` uses a six-field expression whose first field is seconds (`WithSeconds: true`); the others are standard five-field cron. What follows the fantasy day's turn at 3 AM ET is a flow's own timer (`Calendar/day-turn`).

| Job | UTC schedule | Eastern equivalent | What it calls | What it does |
|---|---|---|---|---|
| `live-stats` | `*/5 * 16-23,0-7 * * *` (6-field) | every 5 s while a game is on, every 15 s otherwise, noon–3:59 AM EDT (11:00 AM–2:59 AM EST) | data-platform `/v1/internal/pipelines/live-stats` | No-op unless games today and within 15 min of the first tip, and once every game is final and stored; runs in milliseconds then, and answers `data.quiet: true`. After a quiet answer the job rests: its ticks are passed over (not called, reported or logged) until 15 s after that run started, so it asks every 5 s only while games are on. Falls back to the live scoreboard for playoff dates missing from `nba.games`. Its answer carries the night's sheet for the live wire, names the games whose plays are due (`data.plays_due`), which the clock then asks for on their own (reported as `live-plays`; see **Plays** under **The live wire**), and says where the night stands (`data.night`), which goes to the night's flow. |
| `availability` | `*/2 * * * *` | every even minute, all day | the flows' `Source/availability` | A look (one `nba.games` read unless a feed is due): ESPN's injury list every 10 min and every beat in the 90 min before a tip, ESPN fantasy every 15 min on a game day from 11 AM ET (hourly otherwise), each game's box score in the 35 min before its tip. Its slots assume even minutes. |
| `news` | `*/5 * * * *` | every 5 minutes, all day | `Source/news` | ESPN's injury notes, Rotowire's newest items and a third of the ESPN per-player watch set (tracked rosters plus the most-rostered others) every beat, RealGM one beat in three. The data-platform counts beats in 5-minute slots. |
| `player-profiles` | `55 10 * * *` | daily 6:55 AM EDT (5:55 AM EST) | `Source/profiles` | Every active player's team and profile (one NBA call, a few seconds), and a new player's `nba.players` row: the only daily read of who plays where. Five minutes before the preseason snapshot, which needs today's rosters. |
| `schedule-sync` | `0 12 * * 1` | Mondays 8:00 AM EDT (7:00 AM EST) | `Source/schedule` | Future `nba.games` rows (tip-off times, moved or postponed games) from the NBA CDN feed. |

The last four are **beats** ([`tick.go`](internal/jobs/tick.go)): one signed message to the source's object, which has the data-platform read the source and passes on what changed (**The outside sources**). A beat Restate doesn't take is sent again until the job's timeout and only then reported as a failure; the read itself is reported by the flows, under the same name.

Job-level settings that apply to all of the above:

- **Singleton** — every job runs in `LimitModeReschedule`: if the previous run is still in flight, the new tick is skipped.
- **Timeout** — a beat goes on being sent for 90 s (`availability`), 4 minutes (`news`) or an hour (the daily and the weekly one). `live-stats` has none: its requests are bounded by `REQUEST_TIMEOUT` and `MAX_RETRIES`.
- **Reporting** — after every run of `live-stats` and `live-plays`, `TriggerTask` POSTs a `RunReport` (`job_name`, timings, HTTP status, attempts, error, response snippet) to `/v1/internal/cron/job-runs`. The `job_name` is the registry name, which is what the data-platform dashboard keys on.

All of this lives in one file: [`internal/jobs/registry.go`](internal/jobs/registry.go). The table above is asserted by `internal/jobs/registry_test.go`, so a schedule edit has to be made in both places.

## Running locally

**Prerequisites:** Go 1.25+, a `PIPELINE_API_TOKEN` for the data-platform you are pointing at (use a dev deployment, never production, unless you mean to trigger real pipelines), and an address for Restate's ingress (nothing has to answer there to work on `live-stats`: what isn't taken is logged and sent again).

```bash
cp .env.example .env      # then fill in PIPELINE_API_TOKEN
source .env
go run ./cmd/clock        # scheduler starts immediately; GET http://localhost:8082/status

go build ./... && go vet ./... && go test ./...
docker build -f Dockerfile.clock -t clock .
```

Jobs fire on their real UTC schedule, so a local run mostly idles. What a flow runs is run by hand through the data-platform's own routes and dashboard (its README lists them).

## Environment variables

All defined in [`internal/config/config.go`](internal/config/config.go). Durations are Go `time.ParseDuration` strings (`30s`, `15m`, `2h`) — a bare number is silently ignored and the default is used.

| Variable | Required | Default | Description |
|---|---|---|---|
| `DATA_PLATFORM_URL` | yes | `https://data.courtvision.dev` | Origin of the **data-platform** (named `BACKEND_URL` until 2026-12). Live stats and the plays are asked of it, and every run is reported to `$DATA_PLATFORM_URL/v1/internal/cron/job-runs`. |
| `PIPELINE_API_TOKEN` | yes | — | Bearer token sent on every request (`Authorization: Bearer <token>`), and the key that signs what goes to the flows. |
| `HEARTBEAT_URL` | no | — | An outside uptime monitor's heartbeat URL (Better Stack, Healthchecks): a `GET` after a success report of `live-stats` reaches the data-platform, at most once a minute. Must be `https://` (the URL is the monitor's credential; anything else is logged as an error and the heartbeat stays off), a redirect off https is refused, and logs name only its host. Unset: off. `flows` needs it too. See **Alerting**. |
| `RESTATE_INGRESS_URL` | yes | — | Restate's ingress (`http://${{restate.RAILWAY_PRIVATE_DOMAIN}}:8080`), through which the clock tells the flows where the night stands and that a source's beat has come. Missing, or not a URL, the clock doesn't start. |
| `LIVE_WIRE_URL` | no | — | Origin of the **live wire** (see **The live wire**), on Railway's private network. Each live-stats answer's sheet is sent to `$LIVE_WIRE_URL/v1/sheet`, and what each read of the plays changed to `/v1/plays`. Unset (or no token): they go nowhere (the plays are still read, and kept). |
| `LIVE_WIRE_TOKEN` | no | — | Bearer token for the live wire; a reference to the wire's variable of the same name. |
| `MAX_RETRIES` | no | `3` | Retries per trigger on network errors, `429`, and `5xx`. |
| `INITIAL_BACKOFF` | no | `2s` | First retry delay. |
| `MAX_BACKOFF` | no | `30s` | Ceiling for exponential backoff. |
| `BACKOFF_FACTOR` | no | `2.0` | Multiplier applied per attempt. |
| `REQUEST_TIMEOUT` | no | `30s` | Per-request HTTP timeout (independent of the job `Timeout`, which bounds the whole run including retries). |
| `POLL_INITIAL_INTERVAL` | no | `5s` | `PollTask` only: first status-poll interval. No registered job uses `PollTask` today. |
| `POLL_MAX_INTERVAL` | no | `30s` | `PollTask` only: poll interval ceiling (grows 1.5x per poll). |
| `POLL_MAX_WAIT_TIME` | no | `15m` | `PollTask` only: give up waiting for job completion. |
| `HTTP_PORT` | no | `$PORT`, else `8082` | Port for `/health` and `/status`. Falls back to `PORT` (which Railway injects and points its healthcheck at) before the default, so leave both unset on Railway. |
| `DRAIN_TIMEOUT` | no | `30s` | On `SIGTERM`/`SIGINT`, how long to wait for in-flight jobs before exiting. |
| `LOG_LEVEL` | no | `info` | `debug`, `info`, `warn`, or `error`. |
| `LOG_JSON` | no | `true` | `true` for JSON lines (production), `false` for a human-readable console writer. |

Job-specific settings (endpoints, schedules, timeouts) are deliberately **not** environment variables — they live in the registry so a change is a reviewed commit, not a Railway variable edit.

## HTTP endpoints

The process listens on `HTTP_PORT`, falling back to `PORT` and then `8082`. Both routes are unauthenticated and read-only.

### `GET /health`

Railway health check and the target for an uptime monitor. Always `200` while the process is running — the scheduler has no external dependency to gate on (the data-platform's own `/health` covers the database).

```json
{"status":"ok","uptime":"3h12m5s","jobs":5,"version":"270eb2e"}
```

`version` is the first seven characters of `RAILWAY_GIT_COMMIT_SHA`, or `dev` outside Railway — the quickest way to confirm which commit a deployment is running.

### `GET /status`

Scheduler uptime plus the runtime state of every registered job — `next_run` from gocron, and the last result, error, duration, total run count and the last 20 runs from the scheduler's in-memory ring buffer. State resets on restart; durable history is in the data-platform's `cron_job_runs` table.

```json
{
  "scheduler": "running",
  "uptime": "3h12m5s",
  "jobs": [
    {
      "name": "live-stats",
      "schedule": "*/5 * 16-23,0-7 * * *",
      "last_run": "2026-11-01T02:15:30.412Z",
      "next_run": "2026-11-01T02:15:35Z",
      "last_result": "success",
      "last_duration": "212ms",
      "run_count": 1234,
      "recent_runs": [
        { "triggered_at": "2026-11-01T02:15:30.2Z", "duration_ms": 212, "result": "success" }
      ]
    },
    {
      "name": "schedule-sync",
      "schedule": "0 12 * * 1",
      "next_run": "2026-11-02T12:00:00Z",
      "last_result": "never",
      "run_count": 0
    }
  ]
}
```

`last_result` is one of `never`, `running`, `success`, `failure`; `last_error` is present only after a failure.

## Retry behavior

Every call of the data-platform goes through `internal/retry` (a beat has its own: 2 s, doubling to a minute, until its job's timeout):

- Retries on network errors and on `429`, `500`, `502`, `503`, `504` (any `5xx`)
- Exponential backoff `INITIAL_BACKOFF * BACKOFF_FACTOR^attempt`, capped at `MAX_BACKOFF`
- Honors `Retry-After` on `429`
- Does **not** retry other `4xx` (bad request, bad token, unknown route)
- Stops early if the job's context is cancelled (timeout or shutdown)

A run that exhausts its retries is reported as `failure` with the last HTTP status and error, and the next scheduled tick tries again from scratch.

The run report itself (`POST /v1/internal/cron/job-runs`) is sent asynchronously and retried once, after 2 s, on a transport error or `5xx`; a `4xx` is logged and dropped. A lost report never fails the job, but a lost *failure* report is a missed alert (see below), which is why it gets one retry.

## Alerting

The clock does not alert on its own and carries no Sentry SDK. Three layers cover it:

- **Job failures** are alerted by the data-platform, not here. Every run's `RunReport` lands in `nba.cron_job_runs`, and the data-platform's alert notifier fires on a *streak* of consecutive failures per job (thresholds are per job — e.g. nine `live-stats` failures in a row, 45 s at its 5 s tick) and again on recovery. A single failed tick is noise by design, since the next tick retries; that is why the threshold is a streak and why the reporter retries a failed report once. The alerts reach the owners by push (data-platform `OPS_ALERT_USER_IDS`).
- **A crashed or restart-looping process** is caught by Railway: the project webhook (deploy failed, crashed, out of memory) posts to the data-platform's `/v1/webhooks/railway`, which alerts the owners, and the service's healthcheck path is `/health`.
- **A hung process, stopped clocks, or a data-platform that can't take the reports** report nothing, so an outside monitor listens for their absence: with `HEARTBEAT_URL` set on `clock` and `flows` (a Better Stack or Healthchecks heartbeat; the same URL on both will do), a success report that reached the data-platform pings it, at most once a minute: `live-stats` from the clock, and each read of a source from the flows, whose beat came from the clock. Restate taking a beat proves nothing about the data-platform, so it doesn't ping, and nor does a run that a timer of the flows set off, which would keep the monitor quiet while the clocks have stopped. Something succeeds every two minutes all day (`availability`), so a monitor set to expect a ping every 5 minutes hears within minutes when they stop. On a game night `live-stats` pings as well, so a monitor of its own for each service also tells when only the flows went quiet.

For a manual look, `GET /health` says which commit is running and `GET /status` shows every job's last result, last error and next fire time. Every trigger logs a `correlation_id` that the data-platform echoes on its `http_request` line (see Logging), so a failed run can be followed into the request it made.

## Adding a job

1. Append a `scheduler.JobDef` to `RegisterAll` in [`internal/jobs/registry.go`](internal/jobs/registry.go):

   ```go
   {
       Name:      "my-job",
       Schedule:  "30 11 * * *",   // UTC; add WithSeconds: true for a 6-field expression
       Singleton: true,
       Timeout:   5 * time.Minute,
       Task:      &task.TriggerTask{Client: client, Endpoint: "/v1/internal/pipelines/my-endpoint?some=param", JobName: "my-job", Log: named("my-job"), Reporter: rep},
   },
   ```

   A `TriggerTask` POSTs `$DATA_PLATFORM_URL` + endpoint (query strings are preserved) and reports the run under its name. For anything else, implement `task.Task` (`Name()` + `Run(ctx) error`) and pass that instead.

   A job here is a clock, so it is for an outside source, and a new one is best a **beat**: a key of the flows' `Source` object (`ingress.Sources`, `sourceRuns` in [`platform.go`](internal/flows/platform.go) and the data-platform's look at it), so that a failed read is tried again and what follows from it is passed on. Work that runs at a time of its own, or after something else, isn't a job: it is a flow, or a job of the `Calendar` object, which the data-platform adds on its own side.

2. Add a row to the `expected` table in `internal/jobs/registry_test.go`, and ideally a window-edge case in `TestScheduleNextFire`. `go test ./...` then proves the expression parses under gocron with the right seconds flag.

3. Add a row to the **Jobs** table above.

4. If the data-platform dashboard should attribute a pipeline to the new job, add the mapping to `PIPELINE_CRON_JOB_MAP` in the data-platform's `api/v1/dashboard.py`.

Nothing else changes: `cmd/clock/main.go` registers whatever the registry returns, and `/status` picks the job up automatically.

## Railway deployment

The `clock` service, built from `Dockerfile.clock` (`RAILWAY_DOCKERFILE_PATH`), always on (this is **not** a Railway cron-schedule service — the process schedules itself).

- Variables: `DATA_PLATFORM_URL` (the data-platform on the private network, `http://data-platform:8001`), `PIPELINE_API_TOKEN` (must match the data-platform's), `RESTATE_INGRESS_URL`, `LIVE_WIRE_URL` and `LIVE_WIRE_TOKEN` (see **The live wire**), optionally `HEARTBEAT_URL` and `LOG_LEVEL`.
- Health check: `GET /health` on Railway's `PORT` (the service falls back to it when `HTTP_PORT` is unset). Always `200` while the process runs, so a failing check means the process is down, not degraded.
- Alerts: none from this service — see **Alerting**. The project webhook for failed, crashed and out-of-memory deploys points at the data-platform's `/v1/webhooks/railway`.
- Restart policy: always. On `SIGTERM` the scheduler stops accepting ticks, in-flight runs get `DRAIN_TIMEOUT` to finish, then the HTTP server closes.
- A redeploy mid-window is safe: any tick lost during the restart is covered by the next one, and the first answer of the new process says again where the night stands. Only a restart across 10:55 UTC, or 12:00 UTC on a Monday, skips that day's read of the profiles or that week's of the schedule.

## The live wire

The live wire streams live stats and plays to the browsers that have the app open, as server-sent events. It is a small pub/sub: the clock publishes, a stream subscribes to topics, and the wire sends each event to the streams that take it. It is its own binary (`cmd/live-wire`, code in `internal/wire`) and Railway service, so the clock never holds browser connections.

```
 live-stats tick (5 s)  ──► data-platform run ──answer carries the sheet──► clock
                                                                              │ POST /v1/sheet (private network, token)
                                                                              ▼
                                         browsers ◄── GET /v1/live/stream ── live wire (holds the night's last sheet)
                                                                              ▲
                                                                              │ POST /v1/plays
 its answer names the games due ──► data-platform reads their plays ──what changed──► clock
```

The sheet is the data-platform's, and so are its types: they come from that service's contract in [typestry](https://github.com/court-vision/typestry), in Go here and in TypeScript in the browser. A field the data-platform adds goes out once the clock and the wire run a build that knows it.

The writer's own answer is the push: the data-platform answers each live run with the night as the run left it (every game's newest score snapshot, every player's line), the clock hands that sheet to the wire after the run (`TriggerTask.Then`; the job never waits for the wire, and a newer sheet replaces one not yet sent), and the wire sends every open stream what changed. Nothing watches a table, and the wire polls nothing.

A stream (`GET /v1/live/stream?topics=`, public, read only: the same data the API serves) asks for one or more topics, comma separated:

| Topic | Events |
|---|---|
| `sheet` (also when none is named) | `snapshot`, `lines`, `final` |
| `plays` | `plays`, for every game |
| `plays:<game id>` | `plays`, for that game |

and gets:

| Event | When | Data |
|---|---|---|
| `snapshot` | on connect, and when the night changes (a new date, or a game or line gone) | the whole sheet: `game_date`, `written_at`, `games`, `lines` |
| `lines` | after a run that changed something | the same shape, only the games and lines that changed (whole) |
| `final` | a game whose status went to 3 on that run | the same shape, only that game |
| `plays` | after a read of a game's plays that found something new | one game's change (`PlaysChange`): `game_id`, `game_date`, `rev`, `final`, `plays` (new or corrected, whole), `gone` (the ones the NBA took back) |

plus `retry: 2000` when it opens, a `: ping` comment every 20 s, and an end after about 10 minutes (Railway closes a request at 15), after which the browser reconnects on its own. A stream on the sheet starts again from a snapshot; one on plays gets none, and reads its games from the API again. Only the app's pages may open one (`LIVE_WIRE_ORIGINS`); a request with no `Origin` is served. A stream that falls 64 events behind is cut, and one address holds at most 8 streams. Nothing here needs a browser: `curl -N "$WIRE/v1/live/stream?topics=plays"` follows every game from a terminal.

**Plays.** A live-stats answer names the games whose plays are due (`data.plays_due`: those in play, and those just over until they have been read to the end). The clock's plays reader (`internal/jobs/plays.go`) then asks the data-platform for them (`POST /v1/internal/live-plays`), beside the 5 s tick rather than in it, so a slow read of the plays holds up no stat line: one call at a time, and an ask that waits is replaced by the next one, which names every game still due. No game on, no call. Its runs are reported as `live-plays`. The answer is only what changed, each game under its next revision (`rev`), and goes to the wire in order. The wire keeps no plays: a subscriber reads the game from the API once (`GET /v1/games/{date}/{game_id}/plays`), lays each change over it by `play_id`, and reads it again when a `rev` was skipped and each time its stream comes up. No later event shows that a game's last change was missed, so the app also reads a game that has gone a minute without a push, until it has the end. The clock sends a change the wire did not get again, with the next plays or the next live run.

| Wire variable | Default | Description |
|---|---|---|
| `LIVE_WIRE_TOKEN` | required | What the clock sends with each sheet and each batch of plays. |
| `PORT` | `8083` | Railway injects it. |
| `LIVE_WIRE_ORIGINS` | `https://www.courtvision.dev,https://courtvision.dev,http://localhost:3000` | Pages allowed to open a stream. |
| `LIVE_WIRE_MAX_STREAMS` / `LIVE_WIRE_MAX_PER_ADDR` | `2000` / `8` | Caps (503 / 429 past them, with `Retry-After`). |
| `LIVE_WIRE_BUFFER` | `64` | Events a stream may fall behind before it is cut. |
| `LIVE_WIRE_HEARTBEAT` / `LIVE_WIRE_STREAM_LIFE` | `20s` / `10m` | |

The wire also serves `GET /health` and `GET /status` (streams, sheets taken, the held sheet), and logs one `wire_published` line per sheet (`kind`, what changed, `finals`, `streams`, `bytes`, `lag_ms` from the sheet's newest write to its arrival) and one `wire_plays_published` per batch of plays (`changes`, `plays`, `sent`, `bytes`). The clock logs `live_wire_forward_failed` when a sheet or the plays (`what`) do not get through, and `live_wire_answer_unread` when an answer can't be read.

Railway: a service from this repo with `RAILWAY_DOCKERFILE_PATH=Dockerfile.live-wire`, `LIVE_WIRE_TOKEN` set, a public domain; on the clock's service, `LIVE_WIRE_URL` (the wire's private URL, `http://<service>.railway.internal:<port>`) and `LIVE_WIRE_TOKEN` (a reference to the wire's). Run it locally with `LIVE_WIRE_TOKEN=dev go run ./cmd/live-wire`.

## Durable flows on Restate

Restate runs the work that touches several services as durable flows: each step's result is
saved before the next line runs, and a flow that has to wait (until a pickup's time, say) holds a
timer in Restate. Postgres holds data, not events: no trigger or queue in it starts work. (The plan was Backboard
row `restate-flows`.) The flows are every scheduled pickup, every stream lane, everything a user asks Dime to do at
a time, the settings a user saves, the game nights (the post-game work, the morning after it, the jobs that come
round by the calendar and the pricing engine's reruns), and the outside sources with what follows from them (late
scratches, the news reader, and the teams Dime runs).

```
the desk ── POST /teams/{id}/pickups ──► backend (checks it, takes an id from the table's sequence)
                                            │  POST Pickup/{id}/schedule (idempotency-key), waits
                                            ▼
                                         restate (Dockerfile.restate) ── calls ──► flows (cmd/flows)
                                                                                     │ step "write": POST backend /v1/internal/flows/pickups/{id}/write
                                                                                     │ then a delayed "fire" to itself, for the first attempt
                                         ... at that time ...                        │ step "attempt": POST .../attempt
                                                                                     ▼ still pending: "fire" again at its retry time; ended: cleared
```

| Object | Key | Commands (the backend sends them, but for the ones that say otherwise) | What `fire`, its timer, does |
|---|---|---|---|
| `Pickup` ([`pickup.go`](internal/flows/pickup.go)) | a pickup's id | `schedule`, `cancel` | one attempt at the pickup |
| `Lane` ([`lane.go`](internal/flows/lane.go)) | a team's id | `start`, `change` (pause, resume, stop, where its owner hears of it) | the team's due decisions, all together; a switch is a pickup, whose own object is sent its time |
| `Ask` ([`ask.go`](internal/flows/ask.go)) | a team's id | `schedule`, `cancel`, `look` (a check-in on the team ended: the asks waiting for it can go) | starts the team's asks that are due |
| `Night` ([`night.go`](internal/flows/night.go)) | a game night's date | `state`, from the clock: every game final or not, and when box scores last went into the game log | one look at the night: runs the next post-game pipeline |
| `Morning` ([`morning.go`](internal/flows/morning.go)) | a day's date | none: the flows send it its time | one look at the day's rankings: the projection and boards, then the scores, then the analyst |
| `Calendar` ([`calendar.go`](internal/flows/calendar.go)) | a job: `day-turn`, `data-quality`, `preseason-market`, `playoffs`, `pre-game`, `question-retention` | `look` (a team was added: `pre-game` looks now) | runs the job, and times the next; once `day-turn` is through, both `Timers` lists are read |
| `Engine` ([`engine.go`](internal/flows/engine.go)) | `nba` | `poke` (unsigned), from the flows, and from the data platform when something is changed by hand | the pricing engine prices again, and the night's new prices are kept |
| `Source` ([`source.go`](internal/flows/source.go)) | an outside source: `availability`, `news`, `profiles`, `schedule` | `tick`, from the clock: its beat | reads the source, and passes on everything stored since the last answer |
| `NewsReader` ([`news_reader.go`](internal/flows/news_reader.go)) | `nba` | none: the news source's look sends it its time | a model reads the unread news |
| `LateScratch` ([`late_scratch.go`](internal/flows/late_scratch.go)) | a night and a player (`2026-12-25-1641705`) | none: a source's look tells it of the change | the swap it calls for, on every team that wants one |
| `Team` ([`team.go`](internal/flows/team.go)) | the id of a team Dime runs | `look` (its check-in ended) | records what came in about its players, and starts the check-in that is due |
| `Account` ([`account.go`](internal/flows/account.go)) | a user's id | `save`: settings, stored in one step, after which what they decide looks again | none |
| `Timers` ([`timers.go`](internal/flows/timers.go)) | `rows` (the backend's), `game-nights` (the data platform's) | none: `restore` is called by this service when it starts, or by hand | reads every timer the rows call for and sends each object its time |

One handler runs at a time per key, so a cancel waits for a running attempt. The steps are the backend's
and the data platform's routes (`/v1/internal/flows/...`, pipeline token): every business outcome is a 200
answer that says when the object is due next, so a step is tried again only when the call itself failed: three
tries for a cancel,
backoff up to six hours for a pickup's write, and twelve seconds for a lane's or an ask's (past its caller's
wait the step would only answer `late`; the object then looks again soon, since it can't know whether the
write got in). A timer's look is one call: one that fails (the backend down, or refusing the call) is
timed again for later, 30 seconds out and doubling to five minutes, for as long as it keeps failing, so the
object is free for a command the moment a call ends and never loses its timer; the first attempt the
backend answers settles a pickup past its deadline. The object's state shows `missed` (failed looks in a
row) and `due_at` meanwhile, and each miss logs an error.

The backend waits on a command only so long. If a pickup's answer doesn't come, it settles the pickup in
the database itself (the row if the write got in, otherwise a cancelled row under its id that a late write
finds and leaves untimed); a lane's start or an ask is good until its caller stops waiting, and then the
database says whether it got in. So the desk and the object always agree.

Settings are the same the other way round: a save the flows don't answer with `saved` or `refused` in time (`late`,
or nothing at all) is written by the backend itself.

**What the timers are is written in the database.** Each time the service starts, once Restate lists it, it
calls `Timers/rows/restore`: the backend lists every pending pickup, active lane and waiting ask with its
time (`/v1/internal/flows/timers`), and each object is sent its own, which it keeps unless it already holds
one as soon. `Timers/game-nights/restore` does the same with the data platform's list (its route of the same
path): every night, morning and calendar job that has a time. Both are read again each day once the day has turned,
by the calendar's `day-turn`, so only where the game nights are served. There, a row stored outside the flows, moved
by hand, whose word was lost, or lost with Restate's storage is timed again within a day; without the game nights,
at the next start of the service. Calling `Timers` / `rows` (or `game-nights`) / `restore` in Restate's UI does it at once.

**When this service is down**, Restate keeps what comes due and tries again until it is back, at most 30
seconds apart (`persistent` in [`objects.go`](internal/flows/objects.go)). Restate's own rule would give up
after about an hour and park the call, and a parked call holds its key: everything after it for that team
would wait until someone resumed it by hand.

The flows service holds nothing between calls and polls nothing. At startup it registers itself
with Restate's admin API (once; retried for three minutes until Restate lists this build's
handlers, since during a deploy the address can still reach the old container). If Restate never
lists it, the process exits with an error and Railway starts it again.

| Variable (flows) | Default | |
|---|---|---|
| `BACKEND_INTERNAL_URL` | required | The backend's private URL (`http://${{api.RAILWAY_PRIVATE_DOMAIN}}:${{api.PORT}}`). |
| `PIPELINE_API_TOKEN` | required | The bearer the step routes take (a reference to the api's). |
| `DATA_PLATFORM_URL` | required | The data platform's private URL (`http://data-platform:8001`): the looks, and where every run is reported. |
| `FEATURES_SERVER_ENDPOINT` | required | The features service's private URL (the pricing engine), as the backend has it. |
| `FEATURES_TOKEN` | required | Its bearer, as the backend has it. |
| `HEARTBEAT_URL` | — | The outside monitor's, as on the clock: a `GET` after the success report of a source's read reaches the data platform, at most once a minute (see **Alerting**). |
| `RESTATE_ADMIN_URL` | — | Restate's admin API (`http://${{restate.RAILWAY_PRIVATE_DOMAIN}}:9070`). Unset: no registration. |
| `RESTATE_INGRESS_URL` | the admin API's host, port 8080 | Restate's ingress, where it asks for the timers to be restored. |
| `FLOWS_SELF_URL` | `http://$RAILWAY_PRIVATE_DOMAIN:$PORT` | This service, as Restate reaches it. |
| `RESTATE_IDENTITY_KEYS` | required | Restate's request identity public key (`publickeyv1_...`; comma-separated while a key rotates): only requests Restate signed are served (anything else gets a 401 before a handler runs; `/health` stays open). `off` serves any caller, with a warning at startup: for a local run only. |
| `PORT` | `9080` | |

Restate signs what it sends with an ed25519 key that its image makes on the first boot, on its volume
(`/restate-data/identity/request-identity.pem`, by `restate/keygen` from `restate/entrypoint.sh`), so the
private key never leaves Restate's container. Restate logs the public half at startup (`Loaded request
identity key`, `kid: publickeyv1_...`): that goes in flows' `RESTATE_IDENTITY_KEYS`. A new volume makes a new
key, and flows refuses Restate until its kid is set. To rotate: delete the file, restart Restate, and set
the new kid on flows beside the old one; then drop the old one.

Who can do what on the private network. Restate has no authentication of its own on its ingress or
its admin API (by design: its docs leave that to the network), and Railway's private network reaches
every service in the project. So the checks are ours:

- A command (a pickup's `schedule`, a lane's `start`, a night's `state`, a source's `tick`) runs only when the backend or the
  clock signed it: the `x-cv-command` header is `v1=` and the HMAC-SHA256, under the pipeline token, of
  `{Object}/{key}/{handler}`, a newline and the body as sent (`internal/ingress`). Anything else is
  a terminal 401 before any step, so a service without the token can't reach the step routes through flows.
  What the flows send each other (`fire`, `time`, `drop`, `changed`, `hear`) is private to Restate. `Timers`' `restore` and
  `Engine`'s `poke` are open: all the first can do is set the timers to what the database says, and all the second
  can do is have the engine price from it.
- flows serves only what Restate signed (request identity, above), so a call that skips Restate can't
  run a handler either.
- The admin API (9070: registering deployments, the UI, the object state) has no credential. A peer
  that reaches it can read the objects' state (ids, times) and the messages they were sent, and
  re-register or remove the deployment, which stops every flow; it can't sign a command or call the backend's step
  routes, so it can't move a roster. It has no public domain; keeping it that way, and the project's
  services our own, is the boundary.

An operator who cancels a running `fire` in Restate's UI stops that object's only timer: it
shows `stopped: true` and no `due_at`, and the rows stay as they are in the backend. A cancel or any other
command from the desk still works on it. Its timer comes back when `Timers/rows/restore` is called, which
the next deploy of this service does by itself, and so does the next turn of the day where the game nights are
served (`Calendar/day-turn`), so to call a pickup off, cancel it on the desk.

Deploys: an invocation can outlive a deploy (the write retries for up to six hours), and Restate retries it
at the same address, so it replays its journal on the new build. A change to the order, names or inputs of
a handler's steps is a new handler under a new name, with the old one kept until nothing in flight uses it.

The messages: what a command and a step take and answer, the outcomes, and the names and routes both
services use are the backend's contract, and the data platform's for the game nights and the sources. Their own models are the
source; the type registry ([court-vision/typestry](https://github.com/court-vision/typestry), whose README has the
rules for a change) generates the Go packages this service imports,
`github.com/court-vision/typestry/go/backend` and `go/dataplatform`, pinned in `go.mod` to a commit:

```bash
go get github.com/court-vision/typestry/go@<commit> && go mod tidy
```

Railway: `restate` from this repo with `RAILWAY_DOCKERFILE_PATH=Dockerfile.restate`, a volume at
`/restate-data`, `PORT=9070` (so Railway's health check reads the admin API's `/health`), no public
domain (its UI is the admin port, 9070, reached over the private network). The node advertises
127.0.0.1 (in the Dockerfile): on a first boot it provisions the cluster through its own address,
and the private domain resolves only once a deployment is up. If the flows service starts while
Restate is down, it exits after its three minutes of registering and Railway restarts it (a
registration is kept on Restate's volume, so this is only a first-boot or lost-volume matter). `flows` with
`RAILWAY_DOCKERFILE_PATH=Dockerfile.flows`, the variables above, health check `/health`, no public
domain. The backend's `RESTATE_INGRESS_URL` (`http://${{restate.RAILWAY_PRIVATE_DOMAIN}}:8080`) is
where it sends the commands; without it in production it refuses them.

Locally: `go test ./internal/flows/` runs the unit tests; with `RESTATE_SERVER_BIN` set to a
`restate-server` binary (the npm package `@restatedev/restate-server-linux-x64`, as CI fetches it)
it also runs the objects end to end against a fake backend, data platform and engine.

### The game nights

```
 live-stats answer (data.night) ──► clock ── state ──► Night/{date} ── a look at a time ──► data platform
                                                        │      │        POST /v1/internal/flows/nights/{date}/look
                   a final box score is in the game log │      │ the game logs are stored
                                                        ▼      ▼
    the sources' looks, and what is ─── poke ──► Engine/nba   Morning/{next day} ── a look at a time ──► .../mornings/{day}/look
    changed by hand (data platform)                 │  ▲            ▲
                                                    │  └── poke ────┴── time ── Calendar/day-turn, 3 AM ET
                                                    ▼
                               features /v1/rerun, then the data platform's /v1/internal/night-prices
```

A **look** is one call that does one thing (runs one post-game pipeline, or one step of the morning). Its answer
says what it did, when the object looks next (now, while there is more; nothing, once it is done), whether what
the pricing engine reads has moved, and the times it sets for other objects. The data platform decides all of
that from its own tables. The object keeps the time, and for a night the data platform's notes on it (`memory`:
final, game logs stored, the batch that is running). A pipeline that failed is an answer like any other, with the
time it is tried again; a call that fails is the usual miss, 30 seconds out and doubling.

- **The night's state** goes from the clock to `Night/{date}/state` whenever it reads differently from the last
  one Restate took: signed, and off the live-stats job's path. One that didn't get through is kept
  and sent again until it does. It is a state, not a change: a clock that starts anew sends it once more and nothing happens, also
  once the night is closed, since a closed night keeps `memory`, `lines_at` and `closed`.
- **Pokes of the engine** that come within about two seconds are one run, and one that comes during a run sets
  another. A run the engine doesn't answer is timed again. When it published new prices, the same run has the data
  platform keep the night's: three tries, after which the failure is logged and the rerun stands, and never before
  `rest_until`, which that answer sets and the object keeps.
- **Every run is reported** to the data platform (`/v1/internal/cron/job-runs`) under the job's name, as the
  clock's are: `post-game` (Night), `daily-rankings` (Morning), a calendar job's own name, `engine-rerun`,
  `night-prices`, and for the teams `scheduled-pickups`, `stream-lanes` and `dime-asks`. Each call is a run, so one
  night is several of `post-game`. `success` means that the look was answered; a pipeline that failed inside it
  is the data platform's to alert on.
- **A look may be long**: 10 minutes for a night or a calendar job, 17 for a morning, whose last step is the
  analyst's run. One cut off by a deploy of this service is asked for again by the new build, and the data
  platform answers that it is running and when to look back.

### The outside sources

```
 clock ── tick ──► Source/{availability, news, profiles, schedule} ── a look, with the mark ──► data platform
 (every 2 min, 5 min,        │                                      POST /v1/internal/flows/sources/{source}/look
  a day, a week)             │ what was stored since the mark, whoever stored it
                             ├── the engine reads it ───────► Engine/nba
                             ├── a verdict for tonight ─────► LateScratch/{night}-{player} ──► backend .../late-scratches/answer
                             ├── about a Dime team's player ► Team/{id} ─────────────────────► backend .../teams/{id}/look
                             ├── news to read ──────────────► NewsReader/nba ── its claims ──► Source/availability looks
                             └── the schedule moved ────────► Calendar/pre-game, Team/*, Morning, Night (their times)

 the desk ── settings ──► backend ── save ──► Account/{user} ──► backend .../accounts/{user}/save, then Calendar/pre-game and Team
```

A source can't tell us when it changes, so the clock has a beat for each, and that is all it does about them. The
**look** has the data platform read whichever feed is due and store it, and answers with everything that was stored
since the object's **mark**, also by another run (live stats, a news claim, a run by hand). So a change is passed on from
one place, nothing has to watch a table to notice it, and an answer that gets lost loses nothing: the mark is the
data platform's own words, the object keeps it unread, and only an answer moves it.

- **Beats behind a long look** are one look after it. A look that isn't answered is tried again two minutes out,
  doubling to 15, or at the next beat. Restate keeps the journals of these calls for three hours (a day for the others):
  there are about two thousand a day, and the data platform has a row for each run.
- **A late scratch** keeps the newest change of its player and night. Which changes were answered, on which teams, is in
  the backend's tables, so one told twice is answered once. When a team couldn't be answered yet, the same change is
  asked for again at the time the answer gives; otherwise the object is cleared.
- **What a team has heard** is kept until a look that carried it was answered; what comes in during a look is for the next.
- **Pre-game** is one job for every team. A look runs what is due, up to eight teams, and says when the next team is
  due: now, while there are more.
- **A save** (`Account`) is tried until its caller stops waiting. Then each object whose time the settings decide hears it.
- **Reported** as the jobs they were: `availability`, `news`, `player-profiles`, `schedule-sync`, `news-claims`,
  `late-scratch`, `dime-checkins` (a look at a team) and `pre-game`.

## Logging

Structured JSON by default (`LOG_JSON=true`). Every line carries `service=<the service>` (`clock` here), a `component` (`scheduler`, `pipeline-client`, `reporter`, `http-server`) and, for job output, `job=<name>`.

Every call of the data-platform from the clock generates a UUID `correlation_id`. It is attached to the pipeline-client lines (retries included) and to the `trigger_succeeded` / `trigger_failed` line, and is sent to the data-platform as `X-Correlation-ID`, where it appears on the matching `http_request` log line. To follow a failure across services: find the `trigger_failed` line here, copy its `correlation_id`, and grep for it in the data-platform's logs.

```json
{"level":"info","service":"clock","component":"scheduler","job":"live-stats","time":"2026-11-01T02:15:00Z","message":"job_started"}
{"level":"info","service":"clock","component":"pipeline-client","correlation_id":"6f0c2b1e-4d1a-4c3b-9a7e-2f8d5c1b0a94","endpoint":"/v1/internal/pipelines/live-stats","status_code":200,"attempts":1,"duration":"245ms","time":"2026-11-01T02:15:00Z","message":"endpoint triggered successfully"}
{"level":"info","service":"clock","job":"live-stats","correlation_id":"6f0c2b1e-4d1a-4c3b-9a7e-2f8d5c1b0a94","attempts":1,"status_code":200,"duration":"245ms","time":"2026-11-01T02:15:00Z","message":"trigger_succeeded"}
```

Set `LOG_JSON=false` for a human-readable console writer during local development.
