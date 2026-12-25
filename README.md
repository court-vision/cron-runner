# gofer

[Court Vision](https://github.com/court-vision)'s orchestration repo: it decides when work runs and in what order, and carries signals between the other services, to browsers and to people. It runs errands and owns none of the work: no tables, no rules about teams. (Named `cron-runner` until December 2026.)

Five Railway services build from here. Each runs one binary, and the binary, its folder, its Dockerfile and its Railway service share a name:

| Service | Folder | Dockerfile | What it does |
|---|---|---|---|
| `clock` | `cmd/clock` | `Dockerfile.clock` | The clocks for outside sources and the events listener: starts every scheduled and event job. Most of this README. |
| `live-wire` | `cmd/live-wire` | `Dockerfile.live-wire` | Streams live stats and plays to open browsers. See **The live wire**. |
| `flows` | `cmd/flows` | `Dockerfile.flows` | The durable flows Restate runs: a team's pickups, lanes and asks, the game nights, and the outside sources with what follows from them. See **Durable flows on Restate**. |
| `notifier` | `cmd/notifier` | `Dockerfile.notifier` | Sends a push or an email to a user, for any service that asks. See **The notifier**. |
| `restate` | `restate` | `Dockerfile.restate` | Restate's server: the pinned image, its settings and its key maker. |

`clock` is a small, always-on Go service that triggers the scheduled data pipelines. It runs an in-process cron scheduler, and on each tick fires one authenticated `POST` at a `data-platform` pipeline endpoint, then reports the outcome back to the data-platform so the ops dashboard can show it.

## How the clock fits into Court Vision

```
 clock (one Railway service, one Go process)
 ┌───────────────────────────────────────────────┐
 │ gocron scheduler (UTC)                        │
 │   pre-game ─┐                                 │
 │   live-stats│  POST /v1/internal/pipelines/*  │──►  data-platform  ──writes──►  PostgreSQL (nba.*)
 │   post-game ├─────────────────────────────────┤                                     │
 │   ...       │  POST /v1/internal/cron/job-runs│──►  (run history for the dashboard)  ▼
 │ HTTP :8082  ┘  GET /health, GET /status       │                                  backend ──► frontend
 └───────────────────────────────────────────────┘
```

It also listens to Postgres for **events**, writes to our own tables that some job reacts to (see **Events**), and starts those jobs the same way. Polls of outside sources stay on clocks here; no other service polls our own data.

A call should be one that has work (James, 2026-12-13: "there should be no concept of a no-op event"). Clocks are only for outside sources (the NBA, ESPN, the news feeds), which can't tell us when they change, and for the fantasy day turning. Everything else is an event recorded when a job has something to do with it, or a due time the endpoint itself set for its next look (see **Events, not loops** below).

## Tech stack

- **Go 1.25**, standard library `net/http`
- [`gocron/v2`](https://github.com/go-co-op/gocron) — in-process cron scheduler (robfig/cron syntax)
- [`zerolog`](https://github.com/rs/zerolog) — structured JSON logging
- [`huma`](https://huma.rocks) and [`webpush-go`](https://github.com/SherClockHolmes/webpush-go): the notifier's contract and its pushes
- Built as static binaries (`CGO_ENABLED=0`), one per service, into `FROM scratch` images (Restate's is its own pinned image)

## Directory structure

```
gofer/
├── cmd/
│   ├── clock/main.go          # Loads config, builds client + reporter, registers jobs, starts scheduler + HTTP server
│   ├── live-wire/main.go      # The live wire's server
│   ├── notifier/main.go       # The notification service, and its contract (`notifier contract`)
│   └── flows/main.go          # The flows service: serves the flows to Restate and registers them with it
├── restate/
│   ├── entrypoint.sh          # Restate's startup: its request identity key, then the server
│   └── keygen/main.go         # Makes that key on the first boot
├── internal/
│   ├── config/config.go       # The clock's env var loading and validation (global settings only)
│   ├── jobs/registry.go       # THE job table — one JobDef per scheduled job
│   ├── jobs/tick.go           # The beats for the outside sources, once reading them is the flows'
│   ├── jobs/plays.go          # Reads the plays of the games a live-stats answer says are due, beside that job
│   ├── scheduler/scheduler.go # gocron wrapper: UTC, singleton mode, per-job timeout, run history, event runs (RunEvents)
│   ├── events/                # The events listener: LISTEN cv_events, ops.events reads, due timers, catch-up, 10-min backstop
│   ├── task/                  # Task interface + TriggerTask (fire-and-forget POST) and PollTask (start job, poll to completion)
│   ├── pipeline/client.go     # HTTP client: TriggerEndpoint, PostEndpoint, FetchEndpoint, TriggerAll (+ retries)
│   ├── retry/retry.go         # Exponential backoff with Retry-After support
│   ├── reporter/reporter.go   # Async POST of each run's outcome to /v1/internal/cron/job-runs (one retry)
│   ├── server/server.go       # GET /health (Railway healthcheck, version) and GET /status
│   ├── ingress/               # Sends signed messages to the flows' objects: the client, and what the clock says of the night
│   ├── notify/                # The notification service: its contract, the sender, push, email, the database and its user (role.sql)
│   ├── wire/                  # The live wire: sheet diffs, topics, the stream hub and server, and the clock's forwarder
│   ├── flows/                 # The durable flows Restate runs (pickups, stream lanes, asks, game nights, outside sources, leagues, settings), their steps' clients, registration
│   └── logger/logger.go       # zerolog setup (JSON or console)
├── Dockerfile.clock           # One per service (Railway: RAILWAY_DOCKERFILE_PATH)
├── Dockerfile.live-wire
├── Dockerfile.notifier
├── Dockerfile.flows
├── Dockerfile.restate
├── .env.example               # The clock's local defaults; copy to .env
├── go.mod
└── go.sum
```

## Jobs

All schedules are evaluated in **UTC** (`gocron.WithLocation(time.UTC)`). NBA game times are US/Eastern, which is UTC-4 (EDT) from mid-March to early November and UTC-5 (EST) otherwise, so every window is padded by an hour to hold across the DST switch. The two clocks that follow the fantasy day's turn at 3 AM ET (`daily-rankings`, `engine-rerun`) are written in New York time instead, with a `CRON_TZ=America/New_York` prefix, so they move with daylight saving; the binary embeds the zone database (`time/tzdata`), since the image has none. `live-stats` uses a six-field expression whose first field is seconds (`WithSeconds: true`); the others are standard five-field cron.

**With `RESTATE_INGRESS_URL` set, the game nights are the durable flows'** (see **The game nights** under **Durable flows on Restate**). `post-game`, `daily-rankings`, `analyst`, `playoffs`, `preseason-market`, `data-quality` and `question-retention` are then not registered here, and `engine-rerun` has no clock: it pokes the engine's object on `verdict.changed`, `note.changed`, `schedule.changed`, `player_team.changed` and `projections.stored`. Without it the clock runs everything in this table.

**With `SOURCES_IN_FLOWS=true` as well, so are the outside sources** (see **The outside sources**). The clock then runs `live-stats` and nothing else of its own: `availability`, `news`, `player-profiles` and `schedule-sync` keep their schedules, but each is one signed beat to its source's object, which has it read (`tick.go`). The jobs that take events (`pre-game`, `news-claims`, `dime-checkins`, `dime-events`, `late-scratch`, `engine-rerun`) aren't registered, so the listener isn't opened and `DATABASE_URL` isn't used. A beat Restate doesn't take is sent again until the job's timeout (90 s, 4 minutes, and an hour for the daily and the weekly one) and only then reported as a failure; a read is reported by the flows, under the same name.

| Job | UTC schedule | Eastern equivalent | Endpoint (`POST`) | Data-platform gate |
|---|---|---|---|---|
| `pre-game` | events `pre_game.due`, `schedule.changed` only (due events) | at each team's own pre-game time; and when the schedule changes | `/v1/internal/pipelines/pre-game` | No clock: each team with daily actions at Act or lineup alerts on holds its next pre-game time as a due event (`pre_game.due`, keys: `teams`), set by the endpoint's look at the team: its daily actions window opening (150 min before the first tip), its lineup alert's (its own minutes before the tip, until 15 min before it), a retry 15 min after a failed run while the window lasts, else the next game day's first window. The endpoint runs what is due on each team named, daily actions before the lineup alert, and answers when done (its request gets 4 minutes); at most 8 teams a call. A settings change or a team added sets the team due at once (backend migration 0073). A change to the schedule, or a `pre_game.due` naming no team, looks at every team and only sets times. Per-day dedup in `usr.notification_log` as before; a call with no body (by hand) still runs the old gated sweep. Until 2026-12 a clock asked every 15 min 13:00–01:45 UTC: 49 of 52 calls a day did nothing. |
| `live-stats` | `*/5 * 16-23,0-7 * * *` (6-field) | every 5 s while a game is on, every 15 s otherwise, noon–3:59 AM EDT (11:00 AM–2:59 AM EST) | `/v1/internal/pipelines/live-stats` | No-op unless games today and within 15 min of the first tip, and once every game is final and stored; runs in milliseconds then, and answers `data.quiet: true`. After a quiet answer the job rests: its ticks are passed over (not called, reported or logged) until 15 s after that run started, so it asks every 5 s only while games are on. Falls back to the live scoreboard for playoff dates missing from `nba.games`. Its answer names the games whose plays are due (`data.plays_due`), which the clock then asks for on their own; see **Plays** under **The live wire**. |
| `post-game` | events `slate.final`, `post_game.due` only | when live stats has every game of the night final and stored; then at each time the endpoint sets | `/v1/internal/pipelines/post-game` | No clock. Live stats records `slate.final` (keys: `dates`) on the run that leaves the night's last game final and stored, and each look the endpoint takes sets its next one as a due event (`post_game.due`, keys: `dates`): a pipeline waiting on ESPN's scoring period (2:30 AM CST fallback) or the 2 AM CST gate, a retry 15 min after a failure, the window's close (210 min after it opens 150 min past the latest tip), and at the close a fallback look for the next game night in case live stats never calls it. Per-pipeline dedup counts from the night's last tip. A night whose pipelines have all run is closed then and its due look cancelled. Needs `DATABASE_URL` (no clock to fall back on). Until 2026-12 a clock asked every 15 min 02:00–13:45 UTC: 43 of 48 calls a day started nothing. |
| `schedule-sync` | `0 12 * * 1` | Mondays 8:00 AM EDT (7:00 AM EST) | `/v1/internal/pipelines/game-start-times?source=cdn` | None on the cron side — an idempotent upsert of future `nba.games` rows (tip-off times, moved/postponed games) from the NBA CDN feed. |
| `playoffs` | event `playoffs.due` only (due event) | 06:00 UTC (2:00 AM EDT) each postseason morning | `/v1/internal/pipelines/playoffs` | No clock: the endpoint sets its own next look (`playoffs.due`, data-platform's `services/calendar_looks.py`): each morning whose night is in the postseason after this season's last regular-season night (75 days), before it the first postseason morning, otherwise again in 30 days. On a postseason morning it upserts `nba.playoff_series` from NBA SeriesStandings and starts the postseason box scores (`game_history`); otherwise it only writes the next look. A failed write of the next look answers `503`, so the event is sent again. Backend migration 0075 set it due once. Until 2026-12 a daily clock all year. |
| `preseason-market` | event `preseason_market.due` only (due event) | 11:00 UTC (7:00 AM EDT) each day of Aug 15–Oct 31 | `/v1/internal/pipelines/preseason-market` | No clock: the endpoint sets its own next look (`preseason_market.due`): each morning of the draft-prep window, else the window's next opening. In the window it snapshots ESPN's draft market into `nba.draft_market` / `nba.player_projections` and builds Court Vision's preseason projection; outside it only writes the next look. Backend migration 0075 set it due once. Until 2026-12 a daily clock all year that also carried the only daily `player_profiles` run. |
| `player-profiles` | `55 10 * * *` | daily 6:55 AM EDT (5:55 AM EST) | `/v1/internal/pipelines/player-profiles` | Every active player's team and profile (one NBA call, a few seconds) into `nba.player_profiles`, and a new player's `nba.players` row: the only daily read of who plays where. Five minutes before the preseason snapshot, which needs today's rosters. |
| `availability` | `*/2 * * * *` | every even minute, all day | `/v1/internal/pipelines/availability` | No-op (one `nba.games` read) unless a source is due: ESPN's injury list every 10 min and every tick in the 90 min before a tip, ESPN fantasy every 15 min on a game day from 11 AM ET (hourly otherwise), each game's box score in the 35 min before its tip. Writes only what changed to `nba.availability_reports` and the verdicts in `nba.player_availability`. Its slots assume even minutes. |
| `dime-checkins` | events `checkin.due`, `checkin.stale`, `schedule.changed` (due events) | when a team's next check-in look falls due, a running check-in outlives its turn, or the schedule changes | backend API `/v1/internal/jobs/checkins/run` | No clock: each team with Dime's check-ins switched on holds its next look as a due event (backend migration 0070): when its next check-in opens (the morning one from 09:00 ET, the weekly one on a matchup's first day, pre-lock from 45 min before the first tip, the night follow-up from 06:00 ET), or, when one is due while another check-in runs on the team, that one's stale time (its end puts the look back on the bus sooner). The backend starts the check-in that is due on each team named, records the windows that closed as missed, and writes the team's next look. Each running check-in holds the time it counts as dead (`checkin.stale`): the backend fails it then, which frees its team. A change to the schedule looks at every team. In shadow: nothing is sent to ESPN. The turns run on in the backend, so the call answers at once. Registered only when `BACKEND_INTERNAL_URL` is set. Until step 4 every quarter hour, 96 calls a day that nearly always found nothing due; until step 3 through the data-platform. |
| `news` | `*/5 * * * *` | every 5 minutes, all day | `/v1/internal/pipelines/news` | The news feed: ESPN's injury notes, Rotowire's newest items and a third of the ESPN per-player watch set (tracked rosters plus the most-rostered others) every tick, RealGM one tick in three, into `nba.news_items` with the players and teams each is about. What an item starts is an event: `news.to_read` for the news reader, `dime.news` for Dime. The data-platform counts ticks in 5-minute slots. |
| `daily-rankings` | `CRON_TZ=America/New_York 15 3 * * *`, and event `daily_rankings.due` | 3:15 AM ET (08:15 UTC in EST, 07:15 in EDT); then at each time the endpoint sets | `/v1/internal/pipelines/daily-rankings` | Stores Court Vision's two standard boards and ESPN's ranks for the day in `nba.daily_rankings`, once. No-op outside the regular season and (one query) once the day is stored. The clock is the day turning (last night's game logs are usually in by then); otherwise the next try is a due event (`daily_rankings.due`, keys: `dates`) set by the data-platform: by the post-game batch that stores the game logs after 3:15, by a morning still waiting (10 AM ET, when it stores what there is), a held lock (5 min) or an error (30 min). Until 2026-12 it ran on `post_game.finished`, which fired every 15 min overnight, plus 10:00 and 15:00 UTC: 11 of 12 calls a day did nothing. |
| `engine-rerun` | `CRON_TZ=America/New_York 5 3 * * *` (the day turning), and events (the seven kinds in **Events**) | when a table the pricing engine reads changes, and as the fantasy day turns | features service `/v1/rerun` | The pricing engine builds its state again from the tables (about 150 ms for the league) and answers once the new state is published, or `200` with `skipped` when it has no database. The one job that calls the **features** service (`FEATURES_SERVER_ENDPOINT`, `FEATURES_TOKEN`); registered only when that address is set. The engine prices from the fantasy day, which turns at 3 AM ET, so its clock is 3:05 AM ET in New York time (until 2026-12 two UTC ticks, 07:05 and 08:05, one of which changed nothing). The engine has no poll of its own, and the listener's backstop covers a missed notify. When the answer says new prices were published (`refreshed.outcome` `morning` or `rerun`), the same run then calls the data-platform's `/v1/internal/night-prices`, which keeps what they say of tonight's games for the dashboard's Model page. That call is reported as `night-prices`, gets 15 seconds with its retries, and never fails the rerun; once every game of the day has tipped off its answer says when the next day begins (`data.rest_until`), and it isn't made before then. |
| `news-claims` | event `news.to_read` only | when the news feed stores an item the reader reads | `/v1/internal/pipelines/news-claims` | The news reader (Jev, in shadow) reads each new injury, availability or lineup item about a player on a team into `nba.news_claims` (until 2026-12 it took every stored item, `news.stored`: 54 of 114 calls on Dec 17 asked nothing). Asks nothing when nothing is unread, the reader is off or the month's cap is spent. A run that leaves work (its cap, its time budget, a failed request, a claim not written) sets `news.to_read` due again for itself, 5 minutes on (30 when it got nothing done); one that leaves none drops it. Answers when its run is done, so its request gets 4 minutes, and a run that answered 200 with status `error` is a failure (its events are sent again). |
| `analyst` | event `boards.stored`, plus `30 10,15 * * *` | when the morning's boards are stored; fallbacks half an hour after each morning-build tick | `/v1/internal/pipelines/analyst?if_due=true` | The analyst's morning run (one AI read per short-listed player, a daily spend). `if_due`: starts it only when the projection and boards are in, none is running and none has succeeded today, and answers at once (the run takes minutes). The clock ticks start a run a failed one left due. |
| `dime-events` | events `dime.news`, `dime.verdicts` | when news or a late scratch is about a player on a roster Dime listens on | backend API `/v1/internal/jobs/events/dime` | Each becomes an event on every team Dime runs that rosters the player; an event sent twice records nothing new. Both kinds are recorded only for players on the roster of a team that takes Dime's events, as Dime last read it (backend migration 0075); until 2026-12 it took every stored item and every `verdict.reaction`, and 125 of 125 calls on Dec 17 recorded nothing. Registered only when `BACKEND_INTERNAL_URL` is set. |
| `late-scratch` | event `verdict.reaction` only | when the availability run records a late scratch | backend API `/v1/internal/jobs/events/late-scratch` | Each change is answered on every team whose Late scratches level is notify or act, in the order the verdicts changed, and the owner emailed. The backend answers each change once however often it is sent, and `500` when one must be sent again. Its request gets 9 minutes of the job's 10. Registered only when `BACKEND_INTERNAL_URL` is set. |
| `question-retention` | `20 9 * * *` | daily 09:20 UTC | backend API `/v1/internal/jobs/ai/questions/redact` | Nulls the text and context of AI questions past 90 days; `500` when the sweep failed (the next day's tries again). Registered only when `BACKEND_INTERNAL_URL` is set (until step 3 each API worker ran the sweep in a loop of its own). |
| `data-quality` | `CRON_TZ=America/New_York 0 7 * * *` | 7:00 AM ET (12:00 UTC in EST, 11:00 in EDT) | `/v1/internal/quality/run?triggered_by=gofer` | The morning check: the data-platform's quality suite (every table's structure, the last due night's tables against each other, and whether each pipeline ran when it was due), a few seconds of SQL. Its failures are the data-platform's to alert on: each critical check that failed pushes to the owners, and the warning checks that failed go in one email (only this run sends that list). The clock is the day turning: by 7 AM last night is due, so every morning has a night to check. Until 2026-12 a GitHub Actions schedule meant for 11:00 UTC that fired anywhere from 02:00 to 20:00 UTC. |

Job-level settings that apply to all of the above:

- **Singleton** — every job runs in `LimitModeReschedule`: if the previous run is still in flight, the new tick is skipped.
- **Timeout** — every trigger job except `live-stats` cancels its request context after 5 minutes (`data-quality` after 3, `availability`, `dime-checkins`, `question-retention`, `engine-rerun`, `analyst` and `dime-events` after 2, `news` after 4, `late-scratch` after 10). The batch endpoints return immediately and do their work in the background, so this only bites if the data-platform is hung; `availability` and `news` answer when their pipeline finishes. Some requests may run past `REQUEST_TIMEOUT`: `dime-checkins` 45 s, `question-retention` 90 s, `data-quality` 2 minutes, `late-scratch` 9 minutes, and `news` its whole 4 minutes, so a slow tick isn't cancelled and retried while the first still runs, and a tick whose pipeline answered 200 with status `error` is reported as failed.
- **Reporting** — after every run, `TriggerTask` POSTs a `RunReport` (`job_name`, timings, HTTP status, attempts, error, response snippet) to `/v1/internal/cron/job-runs`. The `job_name` is the registry name, which is what the data-platform dashboard keys on.

All of this lives in one file: [`internal/jobs/registry.go`](internal/jobs/registry.go). The table above is asserted by `internal/jobs/registry_test.go`, so a schedule edit has to be made in both places.

## Events

A job can also be started by **events**: writes to our own tables, as opposed to outside sources, which we can only poll on a clock. A job lists the event kinds it takes in `On`; it may keep a `Schedule` too (as fallbacks) or have none.

- **The write.** A trigger on the table (a backend migration; `ops.events` and the first trigger are migration 0066) adds a row to `ops.events` (`kind`, `keys` such as `dates`, `players`, `teams`, `at`) and calls `pg_notify('cv_events', '{"id":…,"kind":…}')` in the same transaction, once per statement. Writers change nothing.
- **The listener** ([`internal/events`](internal/events)) holds one `LISTEN cv_events` connection. A notify of a kind some job takes starts that job about 2 s later, so a burst of writes is one call. The call is the job's usual `POST`, with the events in the body: `{"trigger":"event","events":[{"id","kind","keys","at"}]}`. An endpoint may ignore the body; the event says what changed, and the endpoint still checks what it is asked.
- **Handled, per job.** A run that succeeds records its events in `ops.events_handled` for that job; one event can feed several jobs. What a job is sent is always read from the table (its kinds, not yet handled by it, under 24 h old), so nothing depends on a notify arriving: every event job is caught up at connect (startup, reconnect) and on a 10-minute backstop tick, which also resends the events of a failed run. A failed run holds its job a minute: nothing is sent to it before then, whatever asks (a notify, the backstop, a connect), and anything asked for inside the hold goes when it ends, so a failing endpoint is called once a minute at most. Events past 14 days are deleted once a day.
- **One run at a time.** An event run and a clock tick of the same job never overlap: the later one waits.
- **Due events** (backend migrations 0069, 0070 and 0073, the plan's step 4). An event can carry `due_at`, the time it is for: a row whose own time is its trigger (a team's next check-in) writes one through `ops.emit_due(kind, keys, due_at)`, which replaces that row's unhandled due event (same kind and keys), and `ops.cancel_due(kind, keys)` drops it when the row is no longer due. Such an event is held until `due_at` passes by the database's clock, then sent like any other, with `due_at` in the body, however late (the 24 h catch-up does not apply). After every flush of a job the listener asks when its next due event falls and sets a timer for a second after it, so nothing polls for due rows; a restart loses none (the connect flush sets the timers again). A call that fails leaves its due events for the minute its job is held. Marking a call's events handled skips one the call's own write replaced (a claim moving a pickup's time to its lease's end). A job may cap the events one call carries (`Batch`: `scheduled-pickups` takes 4, `pre-game` 8). Due events are deleted 14 days after their time.
- **Off without `DATABASE_URL`.** The listener needs Postgres; without it, jobs that also have a clock run on it alone. It is off too when no job takes events (`SOURCES_IN_FLOWS`). The triggers go on writing events then, which nobody handles or deletes.

| Event kind | Written when | Jobs |
|---|---|---|
| `slate.final` | no trigger: the data-platform's live-stats run records it with `ops.emit_event` on the run that leaves every game of the night final and stored (keys: `dates`) | `post-game` |
| `post_game.due` | no trigger: the post-game endpoint's next look at a night, written with `ops.emit_due` (and dropped with `ops.cancel_due` once the night is closed). Due event (keys: `dates`) | `post-game` |
| `game_logs.stored` | no trigger: the post-game batch that stores the night's game logs and season totals (`player_game_stats`, `player_season_stats`) records it once a night (keys: `dates`) | `engine-rerun` |
| `pre_game.due` | the pre-game endpoint's next look at a team, written with `ops.emit_due` (dropped with `ops.cancel_due` when the team has nothing switched on); due now from `usr.notification_preferences` (every team of the user) and `usr.notification_team_preferences` when lineup alerts, alert minutes or the daily actions level change, and from `usr.teams` when a team is added (backend migration 0073). Due event (keys: `teams`; none: every team) | `pre-game` |
| `daily_rankings.due` | no trigger: the morning build's next try, written with `ops.emit_due` by the data-platform (keys: `dates`). Due event | `daily-rankings` |
| `verdict.changed` | `nba.player_availability`: a date's first verdict that differs from the player's previous game (else `available`), or a verdict or expected return that moves; reason or detail alone is not one (keys: `players`, `dates`) | `engine-rerun` |
| `note.changed` | `nba.projection_adjustments`: a note written, replaced or retired (keys: `players`) | `engine-rerun` |
| `schedule.changed` | `nba.games`: a game added, removed, or moved (date, teams, tip time); scores and status are not (keys: `dates`, `teams`, `games`) | `engine-rerun`, `dime-checkins`, `pre-game` |
| `player_team.changed` | `nba.player_profiles`: a player's team set or changed (keys: `players`, `teams`, both sides) | `engine-rerun` |
| `projections.stored` | `nba.player_projections`: a snapshot stored, any source (keys: `sources`, `dates`, `runs`) | `engine-rerun` |
| `box_scores.stored` | no trigger: the data-platform's live-stats run records it with `ops.emit_event` when it writes a final box score's lines into `nba.player_game_stats` (a re-read that changes nothing records none). Keys: `games`, `dates`, `teams`, `players` | `engine-rerun` |
| `news.to_read` | no trigger: the news feed records it with the items it stores that the news reader reads (an injury, availability or lineup item about one to four players, one of them on a team), in the same transaction (keys: `items`). The reader's route also sets it due (keys `{}`) when a run leaves work. Replaced `news.stored` (every item, backend migration 0067) in 0075 | `news-claims` |
| `dime.news` | `nba.news_item_players`: an item's player links written, for an item of the kinds Dime reacts to (injury, availability, lineup, transaction) published in the last three hours, about a player on the stored roster of a team that takes Dime's events (`usr.autopilot_rosters`, `ops.dime_hears`; backend migration 0075). Keys: `items` | `dime-events` |
| `dime.verdicts` | `ops.events`: a `verdict.reaction` with changes about players on such a roster; the changes about them (keys: `players`, `changes`) | `dime-events` |
| `preseason_market.due` | no trigger: the preseason-market endpoint's next look, written with `ops.emit_due` (keys: none). Due event | `preseason-market` |
| `playoffs.due` | no trigger: the playoffs endpoint's next look, written with `ops.emit_due` (keys: none). Due event | `playoffs` |
| `boards.stored` | `nba.daily_rankings`: a board written or rewritten (keys: `dates`, `sources`), except the analyst's own boards (it names itself in their transaction, migration 0071), so its run does not start it again | `analyst` |
| `checkin.due` | `usr.autopilot`, row by row: a team with check-ins on is due at its next look (`next_checkin_at`, written by the backend after each look); a paused team, or one with nothing ahead, drops its event. Due event (keys: `teams`) | `dime-checkins` |
| `checkin.stale` | `usr.ai_checkins`, row by row: a running check-in is due at the time it counts as dead (`stale_at`, its turn's deadline and a margin); one that settles drops its event. A check-in leaving running puts its team's look back on the bus (the backend tells the team's `Ask` object itself). Due event (keys: `checkins`) | `dime-checkins` |
| `verdict.reaction` | no trigger: the availability run records it with `ops.emit_event` when a verdict changes to out, doubtful or available for a game not yet tipped (a verdict written the evening before counts on its game's day). Keys: `players`, `dates`, and `changes`, each `{player_id, game_date, verdict, previous_verdict, reason, source, changed_at}` | `late-scratch` (Dime's copy is `dime.verdicts`) |

Keys are sorted arrays of what the write touched. The same kind and keys from several statements of one transaction (a snapshot stored in batches) is one event.

`GET /status` shows each job's `on` list, `trigger` (`clock` or `event`) on each recent run, and the listener's state under `events`, with `next_due`: when each job with a due event waiting is woken for it. Steps 1 (the bus) and 4 (due events) of the "One trigger runner: cron-runner" plan.

## Events, not loops

James's rule (2026-12-09, 2026-12-13): build as if every change arrives as a pushed event, and "there should be no concept of a no-op event". So:

- A clock is for an outside source we can't make push to us (the NBA's box scores and schedule, ESPN, the news feeds) or for the fantasy day turning, never to find out whether our own data changed.
- A write to our own tables that some job acts on records an event (a trigger, or `ops.emit_event` in the writer's transaction), and only when that job has something to do with it: `dime.news` is recorded for news about a rostered player, not for every item.
- A job that runs at a time of its own (a team's pre-game window, a night's next post-game look, the postseason's mornings) holds that time as a due event, which its endpoint writes after each look (`ops.emit_due`). Outside its stretch of the calendar it sets one look at the stretch's start, not one a day.
- The endpoints still check what they are asked and answer `200` with nothing done when the moment has passed (a game moved, a lock held): that guards the exception, it is not how a job finds its work. No game times are hardcoded here.

Not yet on events (2026-12-18): `daily-rankings` and `engine-rerun` keep their 3 AM ET clocks all year, and `daily-rankings` skips outside the regular season.

`data-quality` (2026-12-20) is a day-turning clock with work every morning: it checks the night that just became due, whatever happened in it. Something that should have happened and didn't writes nothing, so no event could start this check; the morning clock is how its absence is noticed. A restart across 7:00 skips that morning's check (a missed tick is not run late); the next morning's run reads the tables as they are then, so anything still wrong is found a day later, and the data-platform's Quality page shows when the suite last ran.

## Running locally

**Prerequisites:** Go 1.25+ and a `PIPELINE_API_TOKEN` for the data-platform you are pointing at (use a dev deployment, never production, unless you mean to trigger real pipelines).

```bash
cp .env.example .env      # then fill in PIPELINE_API_TOKEN
source .env
go run ./cmd/clock        # scheduler starts immediately; GET http://localhost:8082/status

go build ./... && go vet ./... && go test ./...
docker build -f Dockerfile.clock -t clock .
```

Jobs fire on their real UTC schedule, so a local run mostly idles. To exercise an endpoint by hand, `curl -X POST -H "Authorization: Bearer $PIPELINE_API_TOKEN" "$DATA_PLATFORM_URL/v1/internal/pipelines/pre-game?force=true"` — the gates accept `?force=true` / `?date=YYYY-MM-DD` for manual runs and backfills.

## Environment variables

All defined in [`internal/config/config.go`](internal/config/config.go). Durations are Go `time.ParseDuration` strings (`30s`, `15m`, `2h`) — a bare number is silently ignored and the default is used.

| Variable | Required | Default | Description |
|---|---|---|---|
| `DATA_PLATFORM_URL` | yes | `https://data.courtvision.dev` | Origin of the **data-platform** (named `BACKEND_URL` until 2026-12). Every job POSTs to `$DATA_PLATFORM_URL/v1/internal/pipelines/*` and reports to `$DATA_PLATFORM_URL/v1/internal/cron/job-runs`. |
| `PIPELINE_API_TOKEN` | yes | — | Bearer token sent on every request (`Authorization: Bearer <token>`). |
| `HEARTBEAT_URL` | no | — | An outside uptime monitor's heartbeat URL (Better Stack, Healthchecks): a `GET` after a clock run's success report reaches the data-platform, at most once a minute. Must be `https://` (the URL is the monitor's credential; anything else is logged as an error and the heartbeat stays off), a redirect off https is refused, and logs name only its host. Unset: off. Once the sources are the flows', `flows` needs it too. See **Alerting**. |
| `DATABASE_URL` | no | — | Postgres, for the events listener (`LISTEN cv_events`, `ops.events`). On Railway a reference to the Postgres service's private URL. Unset: no events, clocks only. |
| `FEATURES_SERVER_ENDPOINT` | no | — | Origin of the **features** service (the pricing engine), for `engine-rerun`. The backend's variable of the same name. Unset: that job is not registered. |
| `FEATURES_TOKEN` | no | — | Bearer token for the features service; the backend's variable of the same name. |
| `BACKEND_INTERNAL_URL` | no, but set it | — | Origin of the **backend API**, for `dime-checkins`, `question-retention`, `dime-events` and `late-scratch` (sent `PIPELINE_API_TOKEN`). The data-platform's variable of the same name. Unset: those jobs are not registered, so nothing starts Dime's check-ins. |
| `RESTATE_INGRESS_URL` | no | — | Restate's ingress (`http://${{restate.RAILWAY_PRIVATE_DOMAIN}}:8080`). Set: the game nights are the flows' (see **The game nights**), so their seven jobs are not registered, each live-stats answer's `data.night` goes to the night's object, and `engine-rerun` pokes the engine's. Set it only once `flows` serves those objects. Unset: the clock runs those jobs itself. A value that is not a URL stops the clock at startup. |
| `SOURCES_IN_FLOWS` | no | `false` | `true`: the outside sources are the flows' too (see **The outside sources**), so the clock runs `live-stats` and a beat for each source. Needs `RESTATE_INGRESS_URL`, and `flows` with the same variable first. Without the one, or neither true nor false, the clock doesn't start. |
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
{"status":"ok","uptime":"3h12m5s","jobs":6,"version":"270eb2e"}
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
        { "triggered_at": "2026-11-01T02:15:30.2Z", "duration_ms": 212, "result": "success", "trigger": "clock" }
      ]
    },
    {
      "name": "daily-rankings",
      "schedule": "CRON_TZ=America/New_York 15 3 * * *",
      "on": ["daily_rankings.due"],
      "last_result": "success",
      "recent_runs": [
        { "triggered_at": "2026-11-01T08:52:03Z", "duration_ms": 41210, "result": "success", "trigger": "event" }
      ]
    },
    {
      "name": "post-game",
      "on": ["slate.final", "post_game.due"],
      "last_result": "never",
      "run_count": 0
    }
  ],
  "events": {
    "connected": true,
    "since": "2026-11-01T00:00:04Z",
    "last_notify": "2026-11-01T08:52:01Z",
    "notifies": 412,
    "jobs": ["post-game", "daily-rankings", "engine-rerun", "pre-game"],
    "next_due": { "post-game": "2026-11-01T06:31:01Z", "pre-game": "2026-11-01T20:30:01Z" }
  }
}
```

`events` is `{"connected": false, "off": "no DATABASE_URL"}` when the listener is off, or `"no job takes events"` when that is why. `last_result` is one of `never`, `running`, `success`, `failure`; `last_error` is present only after a failure.

## Retry behavior

Every trigger goes through `internal/retry`:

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
- **A hung process, stopped clocks, or a data-platform that can't take the reports** report nothing, so an outside monitor listens for their absence: with `HEARTBEAT_URL` set (a Better Stack or Healthchecks heartbeat), a clock run's success report that reached the data-platform pings it, at most once a minute. Event runs don't ping, so the listener alone can't keep the monitor quiet while the clocks have stopped. Something succeeds every two minutes all day (`availability`), so a monitor set to expect a ping every 5 minutes hears within minutes when they stop. Once the sources are the flows', that ping comes from `flows`: Restate taking the clock's beat proves nothing about the data-platform, so the read's own success report pings, and `flows` needs `HEARTBEAT_URL` too. The same URL on both services will do. On a game night `live-stats` pings from the clock as well, so a monitor of its own for each also tells when only the flows went quiet.

For a manual look, `GET /health` says which commit is running and `GET /status` shows every job's last result, last error and next fire time. Every trigger logs a `correlation_id` that the data-platform echoes on its `http_request` line (see Logging), so a failed run can be followed into the request it made.

## Adding a job

1. Append a `scheduler.JobDef` to `RegisterAll` in [`internal/jobs/registry.go`](internal/jobs/registry.go):

   ```go
   {
       Name:      "my-job",
       Schedule:  "30 11 * * *",   // UTC; add WithSeconds: true for a 6-field expression
       Singleton: true,
       Timeout:   5 * time.Minute,
       Task:      trigger("my-job", "/v1/internal/pipelines/my-endpoint?some=param"),
   },
   ```

   `trigger(name, endpoint)` builds a `TriggerTask` that POSTs `$DATA_PLATFORM_URL` + endpoint (query strings are preserved) and reports the run under `name`. For anything other than a fire-and-forget POST, implement `task.Task` (`Name()` + `Run(ctx) error`) and pass that instead.

   A job started by writes to our own tables takes `On: []string{"<kind>"}` (with or without a `Schedule`); its kind needs a trigger in a backend migration, and a row in `eventJobs` in the registry test and in the **Events** table above. A job that runs at a row's own time takes that row's due kind the same way (its writer calls `ops.emit_due`); set `Batch` when each event is real work.

2. Add a row to the `expected` table in `internal/jobs/registry_test.go`, and ideally a window-edge case in `TestScheduleNextFire`. `go test ./...` then proves the expression parses under gocron with the right seconds flag.

3. Add a row to the **Jobs** table above. A job should be called only when it has work (**Events, not loops**): a clock only for an outside source, otherwise an event its writer records, or a due time its endpoint sets.

4. If the data-platform dashboard should attribute a pipeline to the new job, add the mapping to `PIPELINE_CRON_JOB_MAP` in the data-platform's `api/v1/dashboard.py`.

Nothing else changes: `cmd/clock/main.go` registers whatever the registry returns, and `/status` picks the job up automatically.

## Railway deployment

The `clock` service, built from `Dockerfile.clock` (`RAILWAY_DOCKERFILE_PATH`), always on (this is **not** a Railway cron-schedule service — the process schedules itself).

- Variables: `DATA_PLATFORM_URL` (the data-platform on the private network, `http://data-platform:8001`), `PIPELINE_API_TOKEN` (must match the data-platform's), `DATABASE_URL` (`${{Postgres.DATABASE_URL}}`, the private URL, for events), `FEATURES_SERVER_ENDPOINT` and `FEATURES_TOKEN` (references to the backend's variables of those names), `BACKEND_INTERNAL_URL` (a reference to the data-platform's), `RESTATE_INGRESS_URL` once the game nights are the flows', optionally `HEARTBEAT_URL` and `LOG_LEVEL`.
- Health check: `GET /health` on Railway's `PORT` (the service falls back to it when `HTTP_PORT` is unset). Always `200` while the process runs, so a failing check means the process is down, not degraded.
- Alerts: none from this service — see **Alerting**. The project webhook for failed, crashed and out-of-memory deploys points at the data-platform's `/v1/webhooks/railway`.
- Restart policy: always. On `SIGTERM` the scheduler stops accepting ticks, in-flight runs get `DRAIN_TIMEOUT` to finish, then the HTTP server closes.
- A redeploy mid-window is safe: any tick lost during the restart is covered by the next one, and the endpoints dedup on their side. Events written during the restart are sent when the listener reconnects.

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

## The notifier

`cmd/notifier` sends one notification to one user, for any service that asks, in any language. It is the sending half of cv-core's Python alert sender: it knows how to reach someone, and what an alert says stays with the service that knows what happened. The users' own alerts still go through cv-core, and move here one kind at a time.

```
 a service that has something to say
     │  POST /v1/send (Authorization: Bearer NOTIFIER_TOKEN)
     ▼
 notifier ── the user's address, picks and devices ──► Postgres (a user that can touch nothing else)
     ├── push ──► Apple, Google, Mozilla, Microsoft ──► the phone
     └── email ─► Resend
```

- **The call** is `Notification` in, `Sent` out, in [`internal/notify/contract.go`](internal/notify/contract.go) and nowhere else. `go run ./cmd/notifier contract` prints the OpenAPI document that [Huma](https://huma.rocks) makes of those types, and CI publishes it to typestry as `notifier`, which writes the callers' types. Huma stays at v2.39 while the images build with Go 1.25: v2.40 needs 1.26.
- **How it goes** is `by`: `push`, `email`, `both`, or `pick`, the user's own choice for that `kind` of alert (the team's, else the account's, else the account's one choice for them all, else email). Switched off, nothing goes and the answer says so.
- **A push that no device takes goes by email**, so nothing is lost for want of a phone. By `both`, an email that fails is a failure whatever the push did.
- **Asked again, it arrives once.** The service remembers each `key` for a day, in memory, and what of it went: a second ask gets what is missing. Callers share the keys, so each starts its own with its name (`moxie/...`). After a restart Resend still refuses a second email under the key, and a push replaces the first by its tag.
- **It never tries again by itself.** `502` (nothing could go out, or by `both` the email couldn't) and `503` (the user can't be looked up) are worth asking again with the same key. A `4xx` isn't.
- **With Postgres down** it still reaches the owners (`OPS_ALERT_USER_IDS`): it keeps their address, devices and picks, read as it starts and again on each send to them. `/health` answers `503` until it has read them once, so a build deployed while Postgres is down doesn't replace the one that knows them.
- **A device that is gone** (`404` or `410`) has its row deleted, and so has one whose endpoint isn't one of the browser vendors' push services, which is never posted to. Other failures are counted on the row.
- **No address and no endpoint is logged**, nor in an error it answers.

| Notifier variable | Default | Description |
|---|---|---|
| `NOTIFIER_TOKEN` | required | What a caller shows. |
| `DATABASE_URL` | required | The shared database, as the user that [`internal/notify/role.sql`](internal/notify/role.sql) makes. It connects for each send and keeps nothing open. |
| `RESEND_API_KEY` | required | Without it an email can't go, so the service doesn't start. |
| `VAPID_PRIVATE_KEY` | required | The push key the devices subscribed with: the backend's. |
| `OPS_ALERT_USER_IDS` | none | The owners, comma separated. |
| `NOTIFICATION_FROM_EMAIL` | `alerts@courtvision.dev` | |
| `VAPID_SUBJECT` | `https://www.courtvision.dev` | Whom a push service may write to about the pushes. |
| `PORT` | `8084` | Railway injects it. |

Railway: a service from this repo with `RAILWAY_DOCKERFILE_PATH=Dockerfile.notifier`, the variables above, health check `/health` and a public domain, so that an outside monitor can ask `/health` too. Callers use the private one. Give it 45 seconds to drain, so a deploy doesn't cut off a send. Tests: `go test ./internal/notify/` plays the push services and Resend itself. `NOTIFIER_TEST_DATABASE_URL`, a superuser on a throwaway Postgres, adds the queries, run as the user that `role.sql` makes.

## Durable flows on Restate

Restate runs the work that touches several services as durable flows: each step's result is
saved before the next line runs, and a flow that has to wait (until a pickup's time, say) holds a
timer in Restate instead of a row on the event bus. The plan is Backboard row `restate-flows`. So far:
every scheduled pickup, every stream lane, everything a user asks Dime to do at a time, the settings a user
saves, the game nights (the post-game work, the morning after it, the jobs that come round by the calendar and
the pricing engine's reruns), and the outside sources with what follows from them (late scratches, the news
reader, and the teams Dime runs).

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
| `Engine` ([`engine.go`](internal/flows/engine.go)) | `nba` | `poke` (unsigned), from the clock and the flows | the pricing engine prices again, and the night's new prices are kept |
| `Source` ([`source.go`](internal/flows/source.go)) | an outside source: `availability`, `news`, `profiles`, `schedule` | `tick`, from the clock: its beat | reads the source, and passes on everything stored since the last answer |
| `NewsReader` ([`news_reader.go`](internal/flows/news_reader.go)) | `nba` | none: the news source's look sends it its time | a model reads the unread news |
| `LateScratch` ([`late_scratch.go`](internal/flows/late_scratch.go)) | a night and a player (`2026-12-25-1641705`) | none: a source's look tells it of the change | the swap it calls for, on every team that wants one |
| `Team` ([`team.go`](internal/flows/team.go)) | the id of a team Dime runs | `look` (its check-in ended) | records what came in about its players, and starts the check-in that is due |
| `Account` ([`account.go`](internal/flows/account.go)) | a user's id | `save`: settings, stored in one step, after which what they decide looks again | none |
| `League` ([`league.go`](internal/flows/league.go)) | the id of a fantasy league that somebody here has a team in | `open`: somebody has it open, until a time | asks ESPN whether the league has changed, and keeps our copy of it |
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
| `DATA_PLATFORM_URL` | — | The data platform's private URL (`http://data-platform:8001`): the looks, and where every run is reported. Without it or the next one, the game nights are not served (a warning at startup says so). |
| `FEATURES_SERVER_ENDPOINT` | — | The features service's private URL (the pricing engine), as the backend has it. |
| `FEATURES_TOKEN` | — | Its bearer, as the backend has it. |
| `SOURCES_IN_FLOWS` | `false` | `true`: `Source`, `NewsReader`, `LateScratch` and `Team` are served, and the calendar's `pre-game`. Needs the game nights (the service doesn't start otherwise). |
| `LEAGUES_IN_FLOWS` | `false` | `true`: `League` is served (see **The leagues**). Needs the game nights (the service doesn't start otherwise). |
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
command from the desk still works on it. Its timer comes back when `Timers/rows/restore` is called
(`Timers/game-nights/restore` for a night, a morning, a job of the calendar or a league), which
the next deploy of this service does by itself, and so does the next turn of the day where the game nights are
served (`Calendar/day-turn`), so to call a pickup off, cancel it on the desk.

Deploys: an invocation can outlive a deploy (the write retries for up to six hours), and Restate retries it
at the same address, so it replays its journal on the new build. A change to the order, names or inputs of
a handler's steps is a new handler under a new name, with the old one kept until nothing in flight uses it.
A switch (`SOURCES_IN_FLOWS`, `LEAGUES_IN_FLOWS`) decides which of the times in an answer are sent on, so a `fire` that
the deploy flipping one stops in the few milliseconds between its answer and its sends no longer matches its journal
either. Restate then shows it failing with RT0016 again and again: kill it there. A list is asked for again as this
service starts; for any other object, call `restore` as above.

The messages: what a command and a step take and answer, the outcomes, and the names and routes both
services use are the backend's contract, and the data platform's for the game nights. Their own models are the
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
      verdicts, notes, the schedule, ─── poke ──► Engine/nba   Morning/{next day} ── a look at a time ──► .../mornings/{day}/look
      teams, projections (the clock's events)       │  ▲            ▲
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

**Moving over, and back.** Three services' variables do it, on a day without games or with few, once the night before
is closed and its morning done, and not between 3 and 7 AM ET (the day turns and the morning check runs then):

1. `flows` gets `DATA_PLATFORM_URL`, `FEATURES_SERVER_ENDPOINT` and `FEATURES_TOKEN`. It then serves the four objects
   and reads their timers. Go on once its log says `timers read back from the database` for the list `game-nights`.
2. `data-platform` gets `RESTATE_INGRESS_URL`: the dashboard's button pokes the engine's object.
3. `clock` gets `RESTATE_INGRESS_URL`: it stops running their jobs and says where the night stands.

Between 1 and 3 both run the same work, so be quick: what one did the other finds done, but the morning check
(`data-quality`) would run, and mail, twice.

To go back, unset the flows' three, then the clock's variable, then the data platform's: for a moment nobody runs the
work, which the clock's jobs then find still to do. A timer that comes due while the four objects aren't served waits
in Restate until they are again, and its look asks the data platform what is due at that time. The jobs that only have due events need theirs: `post-game`'s come
with the next night, but `playoffs.due` and `preseason_market.due` are deleted 14 days past their time, so after a
longer stay set each due once, as backend migration 0075 did
(`SELECT ops.emit_due('playoffs.due', '{}'::jsonb, now())`).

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
one place, no trigger and no event is needed to notice it, and an answer that gets lost loses nothing: the mark is the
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

**Moving over, and back.** `SOURCES_IN_FLOWS=true` on two services, once the game nights are the flows':

1. `flows`: it serves the four objects and `pre-game`, and reads their timers. Go on once its log says `timers read back
   from the database` for both lists.
2. `clock`: it lets go of the jobs that take events and sends the beats.

In between both run the teams' work, and what one did the other finds done. To go back, unset it on `flows` and then on
`clock`. A timer that comes due while the four objects aren't served waits in Restate until they are again, and then
looks once at what is due at that time; `pre-game`, whose object stays, lets go of the one it holds without running
anything. The triggers go on writing events meanwhile, so the clock's listener picks up those of the last 24 hours and
every due event left, and finds what the flows did already done. Before the game nights go back (above), this has to: a
`flows` with the sources and without the game nights doesn't start.

### The leagues

```
 somebody opens a team's page ──► backend ── open, good for 3 min ──► League/{id} ── a look, with the mark ──► data platform
                                  (once a minute while they do)           │           POST /v1/internal/flows/leagues/{league}/look
                                                                          └─ again in 10 s, or in 15 min once nobody has it open
```

ESPN can't tell us when a league changes, so each league that somebody here has a team in is asked about on a beat of its
own. The data platform asks ESPN whether anything has changed since its last read (nearly always no: an empty answer),
stores what has in our one copy of the league (`usr.league_copies`), and says when to ask again. How often is its to
decide; the object holds the timer, its own notes on the last check of the copy (the mark), and until when somebody has
the league open.

- **A league that nobody has opened yet** gets its first time from the list that is read when this service starts and once
  each day has turned (`Timers/game-nights`).
- **Not reported** as runs of a job: an open league is asked about six times a minute. The data platform logs each league
  it can't read.
- **On and off**: `LEAGUES_IN_FLOWS=true` on `flows`, and nothing on any other service. Off, the times are left out, and the
  backend's word is refused (it says it again a minute later).

## Logging

Structured JSON by default (`LOG_JSON=true`). Every line carries `service=<the service>` (`clock` here), a `component` (`scheduler`, `pipeline-client`, `reporter`, `http-server`) and, for job output, `job=<name>`.

Every trigger generates a UUID `correlation_id`. It is attached to the pipeline-client lines (retries included) and to the `trigger_succeeded` / `trigger_failed` line, and is sent to the data-platform as `X-Correlation-ID`, where it appears on the matching `http_request` log line. To follow a failure across services: find the `trigger_failed` line here, copy its `correlation_id`, and grep for it in the data-platform's logs.

```json
{"level":"info","service":"clock","component":"scheduler","job":"post-game","time":"2026-11-01T02:15:00Z","message":"job_started"}
{"level":"info","service":"clock","component":"pipeline-client","correlation_id":"6f0c2b1e-4d1a-4c3b-9a7e-2f8d5c1b0a94","endpoint":"/v1/internal/pipelines/post-game","status_code":200,"attempts":1,"duration":"245ms","time":"2026-11-01T02:15:00Z","message":"endpoint triggered successfully"}
{"level":"info","service":"clock","job":"post-game","correlation_id":"6f0c2b1e-4d1a-4c3b-9a7e-2f8d5c1b0a94","attempts":1,"status_code":200,"duration":"245ms","time":"2026-11-01T02:15:00Z","message":"trigger_succeeded"}
```

Set `LOG_JSON=false` for a human-readable console writer during local development.
