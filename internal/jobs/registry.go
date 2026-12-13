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
//	pre-game       Daily actions, lineup alerts. The endpoint
//	               opens 150 min before the first tip of the NBA date. Every
//	               15 min 13:00–01:45 UTC (9 AM–9:45 PM EDT / 8 AM–8:45 PM EST),
//	               early enough for a noon-ET holiday matinee in either offset.
//	live-stats     Live box scores → nba.live_player_stats. Every 5 s while a
//	               game is on, 16:00–07:59 UTC (noon–3:59 AM EDT / 11 AM–2:59 AM
//	               EST) so late West-coast finishes are covered in EST. The
//	               endpoint no-ops until 15 min before the first tip and once
//	               every game is final and stored, and says so (data.quiet):
//	               the job then rests, asking every 15 s as it did before the
//	               5 s tick, so only game time is asked for more often. A stat
//	               waits half a tick for our next read of its box score, 2.5 s
//	               on average (7.5 s at 15 s); a run that outlasts its tick
//	               skips the next one (Singleton). Each answer carries the
//	               night's sheet (every game's score, every player's line),
//	               which goes on to the live wire (LIVE_WIRE_URL, internal/wire)
//	               for the browsers' streams; the job never waits for the wire.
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
//	scheduled-pickups  The executor tick for usr.scheduled_pickups: the backend
//	               attempts every due pickup and stream lane decision and emails
//	               each owner the outcome. Every minute, all day: a pickup is due
//	               at the previous day's first tip-off (from noon ET on) or at the
//	               02:00 ET rollover, with retries in between. An idle tick is one
//	               EXISTS query. POST /v1/internal/jobs/pickups/run on the backend
//	               API; its request gets 150 s (a few ESPN calls per row, then the
//	               emails). Registered only when BACKEND_INTERNAL_URL is set.
//	               (Until step 3 it asked the data platform, which called the
//	               backend and sent the emails.)
//	availability   Injury lists and pre-tip box scores → nba.availability_reports
//	               and the per-game verdicts in nba.player_availability. Every
//	               2 minutes, all day: the endpoint decides from the clock and
//	               the date's games which source is due (ESPN's injury list every
//	               10 min and every tick in the 90 min before a tip, ESPN fantasy
//	               every 15 min on a game day, each box score in the 35 min
//	               before its tip). Its slots assume even minutes, so keep */2.
//	dime-checkins  Dime's check-ins: the backend starts the check-ins that are
//	               due on each team Dime runs on (the morning one from 09:00 ET,
//	               pre-lock from 45 min before the first tip, the night follow-up
//	               from 06:00 ET). Every 15 minutes, all day; an idle tick is a
//	               query or two, and the turns run on in the backend after it
//	               answers. POST /v1/internal/jobs/checkins/run on the backend API.
//	               Registered only when BACKEND_INTERNAL_URL is set. (Until step 3
//	               through the data platform.)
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
//	               note, the schedule, a player's team, a stored snapshot, a
//	               game's box score at its final (box_scores.stored, from the
//	               live-stats run), or last night's box scores
//	               (post_game.finished). Its clock is the day turning: the
//	               engine prices from the fantasy day, which turns at 3 AM ET,
//	               so it runs at 07:05 and 08:05 UTC (one of them is 3:05 AM ET
//	               whatever the season; the other changes nothing). The engine
//	               has no poll of its own, and cron-runner's backstop pass
//	               covers a missed notify. POST /v1/rerun on the
//	               features service (FEATURES_SERVER_ENDPOINT, FEATURES_TOKEN);
//	               the engine answers once its new state is published (about
//	               150 ms for the league), or 200 skipped when it has no
//	               database. Registered only when FEATURES_SERVER_ENDPOINT is set.
//	news-claims    The news reader (Jev, in shadow): what each new injury,
//	               availability or lineup item says about its players' next game,
//	               stored in nba.news_claims. Events only: a news.stored event
//	               (an item the news feed stored) starts it, and the endpoint
//	               asks nothing when nothing is unread, the reader is off or the
//	               month's cap is spent. It answers when the run is done (a few
//	               requests to an outside model, one after another), so its
//	               request gets the job's time, and a run that failed is
//	               reported failed though it answered 200 (its events are sent
//	               again). (Until step 2 the news trigger started it.)
//	analyst        The analyst's morning run (one AI read per short-listed
//	               player, a daily spend): started when the morning's boards are
//	               stored (boards.stored), with clock ticks at 10:30 and 15:30
//	               UTC that start a run a failed one left due. ?if_due=true: the
//	               endpoint starts it only when the projection and boards are in,
//	               none is running and none has succeeded today, and answers at
//	               once (the run takes minutes). (Until step 2 the morning build
//	               started it, and each later morning tick again.)
//	dime-events    Dime's event check-ins: a news item stored (news.stored) or a
//	               late scratch (verdict.reaction, the availability run's own
//	               record of a verdict change for a game not yet tipped) becomes
//	               an event on every team Dime runs that rosters the player.
//	               POST /v1/internal/jobs/events/dime on the backend API; an
//	               event sent twice records nothing new. Events only.
//	               Registered only when BACKEND_INTERNAL_URL is set.
//	late-scratch   The late-scratch swap: each verdict.reaction change is
//	               answered on every team whose Late scratches level is notify
//	               or act (bench him, or start him), in the order the verdicts
//	               changed, and the owner emailed what it did or suggests.
//	               POST /v1/internal/jobs/events/late-scratch on the backend
//	               API, which answers each change once however often it is sent
//	               (and 500 when one must be sent again). A pass reads each
//	               team's board and may write it, so its request gets most of
//	               the job's ten minutes. Events only. Registered only when
//	               BACKEND_INTERNAL_URL is set. (Until step 2 the availability
//	               run posted each change and sent the emails itself.)
//	dime-asks      What users asked Dime to do at a time ("at 6:30 tonight, check
//	               whether he plays"): the backend starts each ask that is due,
//	               once, as a check-in of its own (one Dime turn on the check-ins
//	               budget). Every minute, all day: an ask is saved to the minute,
//	               so it starts in its minute. An idle tick is two queries, and the
//	               turns run on in the backend after it answers. POST
//	               /v1/internal/jobs/asks/run on the backend API. Registered only
//	               when BACKEND_INTERNAL_URL is set. (Until step 3 through the data
//	               platform.)
//	question-retention  The 90-day redaction of AI question text: the backend
//	               nulls the text and context of every question past 90 days.
//	               Daily 09:20 UTC. POST /v1/internal/jobs/ai/questions/redact on
//	               the backend API, which answers 500 when the sweep failed (the
//	               next day's tries again). Registered only when
//	               BACKEND_INTERNAL_URL is set. (Until step 3 each API worker ran
//	               it in a loop of its own.)

// newsTimeout bounds a news tick, its request included: under the 5-minute
// schedule, so a tick never runs into the next.
const newsTimeout = 4 * time.Minute

// liveQuietEvery is how often live-stats asks while the data-platform answers
// that no game is on: its cadence before the 5 s tick. The window opens 15 min
// before the first tip, so a 15 s look still finds every game before it starts,
// and the hours before and after the games report (nba.cron_job_runs) and read
// the scoreboard on a day without games no more often than they did.
const liveQuietEvery = 15 * time.Second

// engineInputs are the event kinds the pricing engine reruns on: every write to
// a table it reads (the triggers in backend migration 0066), and each final box
// score the live-stats run writes into the game log (box_scores.stored,
// recorded in its write).
var engineInputs = []string{
	"post_game.finished",
	"verdict.changed",
	"note.changed",
	"schedule.changed",
	"player_team.changed",
	"projections.stored",
	"box_scores.stored",
}

// newsInputs are what the news feed stores: each item it adds to nba.news_items
// (backend migration 0067).
var newsInputs = []string{"news.stored"}

// lateScratches are the availability run's own record of the verdict changes a
// late scratch answers (recorded with ops.emit_event in its write).
var lateScratches = []string{"verdict.reaction"}

// boardsStored are the morning's boards written to nba.daily_rankings (0067).
var boardsStored = []string{"boards.stored"}

// pickupsTimeout bounds one scheduled-pickups call: a few ESPN calls for each
// row it takes (four at most), then the emails. A run that outlasts its minute
// skips the next tick (Singleton). A call that times out is retried like any
// network error; the retry finds the rows still leased by the first run and
// answers ran=false, so the backend's leases are what keep it from acting twice.
const pickupsTimeout = 150 * time.Second

// dimeTimeout bounds the calls that start Dime's turns (check-ins, asks): they
// answer once the turns are started, which run on in the backend.
const dimeTimeout = 45 * time.Second

// retentionTimeout bounds the daily question-retention sweep (one UPDATE).
const retentionTimeout = 90 * time.Second

// lateScratchTimeout bounds one late-scratch call: each change reads (and at act
// may write) the board of every team at notify or act, a minute at worst each.
const lateScratchTimeout = 10 * time.Minute

// Targets are the services other than the data-platform that jobs call. A nil
// target leaves its jobs out, and their events wait in ops.events.
type Targets struct {
	Features *pipeline.Client // the features service (the pricing engine)
	API      *pipeline.Client // the backend API
	// Wire gets each live-stats answer, for the live wire (internal/wire's
	// Forwarder.Offer). Nil: the answers go nowhere.
	Wire func(answer string)
}

// RegisterAll returns all scheduled job definitions.
// To add a new job, append a JobDef here — no other changes needed.
//
// client sends to the data-platform; targets name the other services, whose
// jobs are left out without them.
func RegisterAll(client *pipeline.Client, targets Targets, rep *reporter.Reporter, log zerolog.Logger) []scheduler.JobDef {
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
	// Each live run's answer carries the night as the run left it; the live
	// wire streams it to browsers.
	live := trigger("live-stats", "/v1/internal/pipelines/live-stats")
	live.Then = targets.Wire
	// With no game on, the 5 s tick goes back to every 15 s (liveQuietEvery).
	live.Quiet = pipeline.Quiet
	live.QuietEvery = liveQuietEvery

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
			Schedule:    "*/5 * 16-23,0-7 * * *",
			WithSeconds: true,
			Singleton:   true,
			Task:        live,
			Rest:        live.Resting,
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
			Name:      "availability",
			Schedule:  "*/2 * * * *", // every even minute; the endpoint no-ops unless a source is due
			Singleton: true,
			Timeout:   2 * time.Minute,
			Task:      trigger("availability", "/v1/internal/pipelines/availability"),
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
	}

	// The news reader answers when its run is done: its request gets the news
	// tick's time, and a run that failed is a failure (its events are sent again).
	claims := trigger("news-claims", "/v1/internal/pipelines/news-claims")
	claims.Client = client.WithRequestTimeout(newsTimeout)
	claims.CheckStatus = true
	defs = append(defs,
		scheduler.JobDef{
			Name:      "news-claims",
			On:        newsInputs,
			Singleton: true,
			Timeout:   newsTimeout + time.Minute,
			Task:      claims,
		},
		scheduler.JobDef{
			Name:      "analyst",
			Schedule:  "30 10,15 * * *", // fallbacks: a run a failed one left due, after each morning-build tick
			On:        boardsStored,
			Singleton: true,
			Timeout:   2 * time.Minute,
			Task:      trigger("analyst", "/v1/internal/pipelines/analyst?if_due=true"),
		},
	)

	if targets.API != nil {
		// The backend's clock jobs (step 3): cron-runner calls the backend straight,
		// and each endpoint looks for work itself.
		api := func(name, endpoint string, timeout time.Duration) *task.TriggerTask {
			t := trigger(name, endpoint)
			t.Client = targets.API.WithRequestTimeout(timeout)
			return t
		}
		defs = append(defs,
			scheduler.JobDef{
				Name:      "scheduled-pickups",
				Schedule:  "* * * * *", // every minute; the endpoint ends at one query unless a pickup is due
				Singleton: true,
				Timeout:   pickupsTimeout + 30*time.Second,
				Task:      api("scheduled-pickups", "/v1/internal/jobs/pickups/run", pickupsTimeout),
			},
			scheduler.JobDef{
				Name:      "dime-checkins",
				Schedule:  "*/15 * * * *", // every quarter hour; the endpoint starts nothing unless a check-in is due
				Singleton: true,
				Timeout:   2 * time.Minute,
				Task:      api("dime-checkins", "/v1/internal/jobs/checkins/run", dimeTimeout),
			},
			scheduler.JobDef{
				Name:      "dime-asks",
				Schedule:  "* * * * *", // every minute; the endpoint starts nothing unless an ask is due
				Singleton: true,
				Timeout:   2 * time.Minute,
				Task:      api("dime-asks", "/v1/internal/jobs/asks/run", dimeTimeout),
			},
			scheduler.JobDef{
				Name:      "question-retention",
				Schedule:  "20 9 * * *", // daily 09:20 UTC
				Singleton: true,
				Timeout:   2 * time.Minute,
				Task:      api("question-retention", "/v1/internal/jobs/ai/questions/redact", retentionTimeout),
			},
		)

		dime := trigger("dime-events", "/v1/internal/jobs/events/dime")
		dime.Client = targets.API
		late := trigger("late-scratch", "/v1/internal/jobs/events/late-scratch")
		late.Client = targets.API.WithRequestTimeout(lateScratchTimeout - time.Minute)
		defs = append(defs,
			scheduler.JobDef{
				Name:      "dime-events",
				On:        append(append([]string{}, newsInputs...), lateScratches...),
				Singleton: true,
				Timeout:   2 * time.Minute,
				Task:      dime,
			},
			scheduler.JobDef{
				Name:      "late-scratch",
				On:        lateScratches,
				Singleton: true,
				Timeout:   lateScratchTimeout,
				Task:      late,
			},
		)
	}

	if targets.Features != nil {
		rerun := trigger("engine-rerun", "/v1/rerun")
		rerun.Client = targets.Features
		defs = append(defs, scheduler.JobDef{
			Name:      "engine-rerun",
			Schedule:  "5 7,8 * * *", // the day turning: 3:05 AM ET is 07:05 UTC in summer, 08:05 UTC in winter
			On:        engineInputs,
			Singleton: true,
			Timeout:   2 * time.Minute,
			Task:      rerun,
		})
	}
	return defs
}
