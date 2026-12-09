package jobs

import (
	"time"

	"cron-runner/internal/pipeline"
	"cron-runner/internal/reporter"
	"cron-runner/internal/scheduler"
	"cron-runner/internal/task"

	"github.com/rs/zerolog"
)

// Job schedules — read this before editing.
//
// Every schedule is a cron expression evaluated in UTC (the scheduler is built
// with gocron.WithLocation(time.UTC)). NBA game times are US/Eastern, which is
// UTC-4 (EDT) from mid-March to early November and UTC-5 (EST) for the rest of
// the season, so each window below is padded by an hour to hold across the DST
// switch. When WithSeconds is true the expression has six fields and the first
// field is seconds.
//
// Every endpoint here is self-gating on the data-platform side: it inspects the
// game schedule, pipeline-run history and time windows and returns HTTP 200
// immediately ("no games", "outside window", "already ran") when there is
// nothing to do. Firing a job outside its useful window, or all summer, is
// harmless. The cron-runner never decides whether to run — only when to ask.
//
// A job is started by its clock (Schedule), by events (On), or both. An event
// is a write to our own tables: a trigger adds a row to ops.events and
// notifies cron-runner, which sends the job the events it has not handled, in
// the request body ({"trigger":"event","events":[...]}), a couple of seconds
// after the first notify. Polls of outside sources stay clocks; nothing in
// another service polls our own data. See internal/events and the "One trigger
// runner: cron-runner" plan.
//
//	pre-game       Injury status, breakout detection, lineup alerts. The endpoint
//	               opens 150 min before the first tip of the NBA date. Every
//	               15 min 13:00–01:45 UTC (9 AM–9:45 PM EDT / 8 AM–8:45 PM EST),
//	               early enough for a noon-ET holiday matinee in either offset.
//	live-stats     Live box scores → nba.live_player_stats. Every 15 s
//	               16:00–07:59 UTC (noon–3:59 AM EDT / 11 AM–2:59 AM EST) so late
//	               West-coast finishes are covered in EST. The endpoint no-ops
//	               until 15 min before the first tip. NBA's box score files move
//	               every 10 s or faster, so a shorter tick would mostly re-read
//	               the same file; a run that outlasts its tick skips the next
//	               one (Singleton).
//	post-game      Game logs, season/rolling/advanced stats, ownership, matchup
//	               scores, schedule. The endpoint runs only inside a window that
//	               opens 150 min after the latest tip and lasts 210 min, once all
//	               games are Final; ESPN-gated pipelines wait for ESPN's scoring
//	               period to advance (2:30 AM CST fallback). Every 15 min
//	               02:00–13:45 UTC (10 PM–9:45 AM EDT / 9 PM–8:45 AM EST).
//	schedule-sync  Refreshes future rows of nba.games (tip-off times, moved or
//	               postponed games) from the NBA CDN schedule feed. Mondays
//	               12:00 UTC (8 AM EDT / 7 AM EST).
//	playoffs       Playoff bracket / series standings → nba.playoff_series.
//	               Daily 06:00 UTC (2 AM EDT / 1 AM EST), after the last game.
//	preseason-market  Draft-market snapshot (ESPN draft ranks, ADP, auction
//	               values — and stat projections once ESPN publishes them) →
//	               nba.draft_market / nba.player_projections. Daily 11:00 UTC
//	               (7 AM EDT / 6 AM EST). The endpoint no-ops outside the
//	               Aug 15–Oct 31 draft-prep window and while the public league
//	               has not rolled to the target season.
//	scheduled-pickups  The executor tick for usr.scheduled_pickups: the endpoint
//	               asks the backend to attempt every due pickup and emails each
//	               outcome. Every minute, all day — a pickup is due at the previous
//	               day's first tip-off (from noon ET on) or at the 02:00 ET
//	               rollover, with retries in between. An idle tick is one EXISTS
//	               query on the data-platform side.
//	availability   Injury lists and pre-tip box scores → nba.availability_reports
//	               and the per-game verdicts in nba.player_availability. Every
//	               2 minutes, all day: the endpoint decides from the clock and
//	               the date's games which source is due (ESPN's injury list every
//	               10 min and every tick in the 90 min before a tip, ESPN fantasy
//	               every 15 min on a game day, each box score in the 35 min
//	               before its tip). Its slots assume even minutes, so keep */2.
//	dime-checkins  Dime's check-ins, in shadow: the endpoint asks the backend to
//	               start the check-ins that are due on each team Dime runs on
//	               (the morning one from 09:00 ET, pre-lock from 45 min before
//	               the first tip, the night follow-up from 06:00 ET). Every 15
//	               minutes, all day; an idle tick is one EXISTS query on the
//	               data-platform side, and the turns run on in the backend.
//	news           The news feed: ESPN's injury notes, Rotowire and a third of the
//	               ESPN per-player watch set every tick, RealGM one tick in three,
//	               into nba.news_items; new items about rostered players go to
//	               Dime's event check-ins. Every 5 minutes, all day; the
//	               data-platform counts ticks in 5-minute slots, so keep */5.
//	daily-rankings  The morning's live projection (every player's line for each
//	               game left, nba.player_projections source cv_live), then
//	               Court Vision's two standard boards built on it and ESPN's
//	               ranks, stored once a morning in nba.daily_rankings. One
//	               endpoint runs both, in that order. Runs when a post-game
//	               batch finishes (event post_game.finished: last night's box
//	               scores are in), plus two clock ticks as fallbacks: 10:00 UTC
//	               (5 AM EST / 6 AM EDT), for a morning whose event was missed or
//	               came before the backend's day turned at 3 AM ET, and 15:00
//	               UTC (10 AM EST / 11 AM EDT), when the endpoint stores what
//	               there is. The endpoint skips outside the regular season and
//	               once the day is stored, so a tick after the build is one
//	               query. (Until 2026-12-09 it tried hourly 10:00–16:00 UTC.)
//	engine-rerun   The pricing engine (features service) builds its state again
//	               from the tables when what it reads changes: a verdict, a
//	               note, the schedule, a player's team, a stored snapshot, or
//	               last night's box scores (post_game.finished). Events only, no
//	               clock: the engine has no poll of its own, and cron-runner's
//	               backstop pass covers a missed notify. POST /v1/rerun on the
//	               features service (FEATURES_SERVER_ENDPOINT, FEATURES_TOKEN);
//	               the engine answers once its new state is published (about
//	               150 ms for the league), or 200 skipped when it has no
//	               database. Registered only when FEATURES_SERVER_ENDPOINT is set.
//	dime-asks      What users asked Dime to do at a time ("at 6:30 tonight, check
//	               whether he plays"): the endpoint asks the backend to start each
//	               ask that is due, once, as a check-in of its own (one Dime turn
//	               on the check-ins budget). Every minute, all day: an ask is saved
//	               to the minute, so it starts in its minute. An idle tick is one
//	               EXISTS query on the data-platform side, and the turns run on in
//	               the backend.

// newsTimeout bounds a news tick, its request included: under the 5-minute
// schedule, so a tick never runs into the next.
const newsTimeout = 4 * time.Minute

// engineInputs are the event kinds the pricing engine reruns on: every write to
// a table it reads (the triggers in backend migration 0066).
var engineInputs = []string{
	"post_game.finished",
	"verdict.changed",
	"note.changed",
	"schedule.changed",
	"player_team.changed",
	"projections.stored",
}

// RegisterAll returns all scheduled job definitions.
// To add a new job, append a JobDef here — no other changes needed.
//
// client sends to the data-platform; features, when not nil, to the features
// service (the pricing engine), whose job is left out without it.
func RegisterAll(client, features *pipeline.Client, rep *reporter.Reporter, log zerolog.Logger) []scheduler.JobDef {
	// trigger builds the fire-and-forget task shared by every job. name is both
	// the log field and the job_name reported to /v1/internal/cron/job-runs.
	trigger := func(name, endpoint string) *task.TriggerTask {
		return &task.TriggerTask{
			Client:   client,
			Endpoint: endpoint,
			JobName:  name,
			Log:      log.With().Str("job", name).Logger(),
			Reporter: rep,
		}
	}

	// The news tick answers once its reads are stored, which can take most of the
	// job's four minutes: its requests get that long (not REQUEST_TIMEOUT), and a
	// tick whose pipeline failed is reported failed though it answered 200.
	news := trigger("news", "/v1/internal/pipelines/news")
	news.Client = client.WithRequestTimeout(newsTimeout)
	news.CheckStatus = true

	defs := []scheduler.JobDef{
		{
			Name:      "pre-game",
			Schedule:  "0/15 13-23,0-1 * * *",
			Singleton: true,
			Timeout:   5 * time.Minute, // endpoint returns at once; pipelines run in the background
			Task:      trigger("pre-game", "/v1/internal/pipelines/pre-game"),
		},
		{
			Name:        "live-stats",
			Schedule:    "*/15 * 16-23,0-7 * * *",
			WithSeconds: true,
			Singleton:   true,
			Task:        trigger("live-stats", "/v1/internal/pipelines/live-stats"),
		},
		{
			Name:      "post-game",
			Schedule:  "0/15 2-13 * * *",
			Singleton: true,
			Timeout:   5 * time.Minute,
			Task:      trigger("post-game", "/v1/internal/pipelines/post-game"),
		},
		{
			Name:      "schedule-sync",
			Schedule:  "0 12 * * 1", // Mondays 12:00 UTC = 8 AM EDT / 7 AM EST
			Singleton: true,
			Timeout:   5 * time.Minute,
			Task:      trigger("schedule-sync", "/v1/internal/pipelines/game-start-times?source=cdn"),
		},
		{
			Name:      "playoffs",
			Schedule:  "0 6 * * *", // 06:00 UTC = 2 AM EDT / 1 AM EST — refresh bracket after games finish
			Singleton: true,
			Timeout:   5 * time.Minute,
			Task:      trigger("playoffs", "/v1/internal/pipelines/playoffs"),
		},
		{
			Name:      "preseason-market",
			Schedule:  "0 11 * * *", // 11:00 UTC = 7 AM EDT / 6 AM EST — daily draft-prep snapshot; endpoint self-gates
			Singleton: true,
			Timeout:   5 * time.Minute,
			Task:      trigger("preseason-market", "/v1/internal/pipelines/preseason-market"),
		},
		{
			Name:      "scheduled-pickups",
			Schedule:  "* * * * *", // every minute; the endpoint no-ops unless a pickup is due
			Singleton: true,
			Timeout:   2 * time.Minute,
			Task:      trigger("scheduled-pickups", "/v1/internal/pipelines/scheduled-pickups"),
		},
		{
			Name:      "availability",
			Schedule:  "*/2 * * * *", // every even minute; the endpoint no-ops unless a source is due
			Singleton: true,
			Timeout:   2 * time.Minute,
			Task:      trigger("availability", "/v1/internal/pipelines/availability"),
		},
		{
			Name:      "dime-checkins",
			Schedule:  "*/15 * * * *", // every quarter hour; the endpoint no-ops unless a team is switched on
			Singleton: true,
			Timeout:   2 * time.Minute,
			Task:      trigger("dime-checkins", "/v1/internal/pipelines/dime-checkins"),
		},
		{
			Name:      "news",
			Schedule:  "*/5 * * * *", // every 5 minutes; the endpoint answers when the tick's reads are stored
			Singleton: true,
			Timeout:   newsTimeout,
			Task:      news,
		},
		{
			Name:      "daily-rankings",
			Schedule:  "0 10,15 * * *", // fallbacks: 10:00 UTC (5 AM EST / 6 AM EDT) and 15:00 UTC (10 AM EST / 11 AM EDT)
			On:        []string{"post_game.finished"},
			Singleton: true,
			Timeout:   5 * time.Minute,
			Task:      trigger("daily-rankings", "/v1/internal/pipelines/daily-rankings"),
		},
		{
			Name:      "dime-asks",
			Schedule:  "* * * * *", // every minute; the endpoint no-ops unless an ask is due
			Singleton: true,
			Timeout:   2 * time.Minute,
			Task:      trigger("dime-asks", "/v1/internal/pipelines/dime-asks"),
		},
	}

	if features != nil {
		rerun := trigger("engine-rerun", "/v1/rerun")
		rerun.Client = features
		defs = append(defs, scheduler.JobDef{
			Name:      "engine-rerun",
			On:        engineInputs,
			Singleton: true,
			Timeout:   2 * time.Minute,
			Task:      rerun,
		})
	}
	return defs
}
