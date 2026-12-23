package jobs

import (
	"slices"
	"time"

	"gofer/internal/ingress"
	"gofer/internal/pipeline"
	"gofer/internal/reporter"
	"gofer/internal/scheduler"
	"gofer/internal/task"

	"github.com/court-vision/typestry/go/dataplatform"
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
// A call should be one that has work (James, 2026-12-13: "there should be no
// concept of a no-op event"). Clocks are for outside sources only (the NBA,
// ESPN, the news feeds), which can't tell us when they change, and for the day
// turning; everything else is an event, recorded only when a job has something
// to do with it, or a due time the endpoint itself set for its next look. An
// endpoint still checks what it is asked (a window, a game, a lock) and answers
// 200 with nothing done when the moment has passed, but that is the exception
// it guards against, not how a job finds out whether there is work.
//
// A job is started by its clock (Schedule), by events (On), or both. An event
// is a write to our own tables: a trigger adds a row to ops.events and
// notifies the clock, which sends the job the events it has not handled, in
// the request body ({"trigger":"event","events":[...]}), a couple of seconds
// after the first notify. Polls of outside sources stay clocks; nothing in
// another service polls our own data. See internal/events and the "One trigger
// runner: cron-runner" plan.
//
// With SOURCES_IN_FLOWS set, the clock is what a clock should be: live-stats, and one
// beat for each outside source (tick.go). Reading the source, and everything that follows
// from what changed, is the flows'. No job takes an event then, so the listener isn't
// opened, and nothing below but live-stats runs here.
//
// The game nights can be the durable flows' (internal/flows, on Restate), and are
// once RESTATE_INGRESS_URL is set. The jobs post-game, daily-rankings, analyst,
// playoffs, preseason-market, data-quality and question-retention are then not
// registered: a night, its morning and the calendar are objects there, which hold their
// own times. Two things still start here. Each live-stats answer says where the
// night stands (data.night), which goes to the night's object whenever it reads
// differently (internal/ingress), so its last final starts the post-game work and
// each box score at its final an engine rerun. And engine-rerun becomes a poke of the
// engine's object, on the writes no flow makes (a verdict, a note, the schedule, a
// player's team, a stored projection), with no clock. What is said of those jobs
// below is what they do without the variable, which is also the way back: unset it
// and the clock runs them again, from the same tables.
//
//	pre-game       Daily actions and lineup alerts (auto-lineup), each on its
//	               own team. Due events only, no clock: each team with either
//	               switched on holds its next pre-game time on the bus
//	               (pre_game.due {teams}, data-platform's look at the team):
//	               its daily actions window opening (150 min before the first
//	               tip), its lineup alert's (its own minutes before the tip), a
//	               retry 15 min after a failed run while the window lasts, else
//	               the next game day's first window. The endpoint runs what is
//	               due on each team named, daily actions first, and answers
//	               when done, so its request gets four minutes; at most eight
//	               teams a call. A settings change or a team added sets the
//	               team due at once (backend migration 0073), and a change to
//	               the schedule (schedule.changed) or a pre_game.due naming no
//	               team looks at every team. (Until 2026-12 a clock asked every
//	               15 min 13:00-01:45 UTC; 49 of 52 calls a day did nothing.)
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
//	               It also names the games whose plays are due (data.plays_due:
//	               those in play, and those just over until read to the end),
//	               and the plays reader (plays.go) then asks for those beside
//	               this tick, one call at a time. Reported as live-plays, which
//	               has no schedule of its own: no game on, no call.
//	post-game      Game logs, season/rolling/advanced stats, ownership, matchup
//	               scores, schedule. Events only, no clock: live stats says when
//	               every game of the night is final and stored (slate.final
//	               {dates}), and each look the endpoint takes sets the time of
//	               the next one on the bus (post_game.due {dates}): a pipeline
//	               that waits on ESPN's scoring period or the 2 AM CST gate, a
//	               retry after a failure, the window's close, and at the close
//	               a fallback for the next game night in case live stats never
//	               calls it. A night whose pipelines have all run cancels its
//	               due look. (Until 2026-12 a clock asked every 15 min
//	               02:00-13:45 UTC; 43 of 48 calls a day did nothing.)
//	schedule-sync  Refreshes future rows of nba.games (tip-off times, moved or
//	               postponed games) from the NBA CDN schedule feed. Mondays
//	               12:00 UTC (8 AM EDT / 7 AM EST).
//	playoffs       Playoff bracket / series standings → nba.playoff_series,
//	               then the postseason's games and box scores. Due events only,
//	               no clock: the endpoint sets its own next look (playoffs.due,
//	               data-platform's services/calendar_looks.py): 06:00 UTC (2 AM
//	               EDT) each morning whose night is in the postseason, before
//	               it the first postseason morning, otherwise in 30 days.
//	               (Until 2026-12 a daily clock all year; the postseason is
//	               about 75 of its 365 calls.)
//	preseason-market  Draft-market snapshot (ESPN draft ranks, ADP, auction
//	               values — and stat projections once ESPN publishes them) →
//	               nba.draft_market / nba.player_projections, then Court
//	               Vision's own preseason projection. Due events only, no
//	               clock: the endpoint sets its own next look
//	               (preseason_market.due): 11:00 UTC (7 AM EDT) each day of the
//	               Aug 15–Oct 31 draft-prep window, else the window's next
//	               opening. (Until 2026-12 a daily clock all year, 78 of 365
//	               calls in the window.)
//	player-profiles  Every active player's team and profile → nba.player_profiles
//	               and a new player's nba.players row (one NBA call). Daily
//	               10:55 UTC, before the preseason snapshot in its window: the
//	               only daily read of who plays where (an outside source, so a
//	               clock). (Until 2026-12 the first link of the preseason-market
//	               call.)
//	availability   Injury lists and pre-tip box scores → nba.availability_reports
//	               and the per-game verdicts in nba.player_availability. Every
//	               2 minutes, all day: the endpoint decides from the clock and
//	               the date's games which source is due (ESPN's injury list every
//	               10 min and every tick in the 90 min before a tip, ESPN fantasy
//	               every 15 min on a game day, each box score in the 35 min
//	               before its tip). Its slots assume even minutes, so keep */2.
//	dime-checkins  Dime's check-ins: the backend starts the check-in that is due
//	               on each team named (the morning one from 09:00 ET, pre-lock
//	               from 45 min before the first tip, the night follow-up from
//	               06:00 ET) and writes the team's next look. Due events only,
//	               no clock (backend migration 0070): each switched-on team
//	               holds its next look (checkin.due: a check-in opening, or one
//	               due once the check-in running on the team is through), each
//	               running check-in the time it counts as dead (checkin.stale:
//	               its process went; the backend fails it, which frees the
//	               team), and a change to the schedule (schedule.changed) looks
//	               at every team. The turns run on in the backend after it
//	               answers. POST /v1/internal/jobs/checkins/run on the backend
//	               API. Registered only when BACKEND_INTERNAL_URL is set. (Until
//	               step 4 every quarter hour, 96 calls a day that nearly always
//	               found nothing due; until step 3 through the data platform.)
//	news           The news feed: ESPN's injury notes, Rotowire and a third of the
//	               ESPN per-player watch set every tick, RealGM one tick in three,
//	               into nba.news_items. Every 5 minutes, all day; the
//	               data-platform counts ticks in 5-minute slots, so keep */5.
//	               What an item starts is an event: news.to_read for the news
//	               reader, dime.news for Dime (below).
//	daily-rankings  The morning's live projection (every player's line for each
//	               game left, nba.player_projections source cv_live), then
//	               Court Vision's two standard boards built on it and ESPN's
//	               ranks, stored once a morning in nba.daily_rankings. One
//	               endpoint runs both, in that order. One clock, 3:15 AM ET
//	               (CRON_TZ, so it follows daylight saving): the fantasy day has
//	               turned and last night's game logs are usually in. Otherwise
//	               the endpoint sets its own next time (daily_rankings.due): the
//	               post-game batch that stores the game logs after 3:15 asks for
//	               it at once; a morning still waiting looks again at 10 AM ET
//	               (when it stores what there is); a held lock in five minutes;
//	               an error in thirty. The endpoint skips outside the regular
//	               season and once the day is stored. (Until 2026-12 it ran on
//	               every post_game.finished, which fired every 15 min overnight,
//	               plus 10:00 and 15:00 UTC: 11 of 12 calls a day did nothing.)
//	engine-rerun   The pricing engine (features service) builds its state again
//	               from the tables when what it reads changes: a verdict, a
//	               note, the schedule, a player's team, a stored snapshot, a
//	               game's box score at its final (box_scores.stored, from the
//	               live-stats run), or last night's game logs
//	               (game_logs.stored, once a night from the post-game batch that
//	               stores them). Its clock is the day turning: the engine prices
//	               from the fantasy day, which turns at 3 AM ET, so it runs at
//	               3:05 AM ET (CRON_TZ, whatever the offset). The engine
//	               has no poll of its own, and the clock's backstop pass
//	               covers a missed notify. POST /v1/rerun on the
//	               features service (FEATURES_SERVER_ENDPOINT, FEATURES_TOKEN);
//	               the engine answers once its new state is published (about
//	               150 ms for the league), or 200 skipped when it has no
//	               database. Registered only when FEATURES_SERVER_ENDPOINT is set.
//	               When the answer says new prices were published, the same run
//	               then calls POST /v1/internal/night-prices on the
//	               data-platform, which keeps what they say of tonight's games
//	               (reported as night-prices; a failure of it doesn't fail the
//	               rerun). Once every game has tipped off its answer says when
//	               the next day begins, and it isn't called before then.
//	news-claims    The news reader (Jev, in shadow): what each new injury,
//	               availability or lineup item says about its players' next game,
//	               stored in nba.news_claims. Events only: news.to_read (the
//	               news feed stored items of the kinds it reads, about a player
//	               on a team; backend migration 0075) starts it, and the
//	               endpoint asks nothing when nothing is unread, the reader is
//	               off or the month's cap is spent. A run that leaves work (its
//	               cap, its time budget, a failed request) sets news.to_read due
//	               again for itself, 5 minutes on (30 when it got nothing done);
//	               one that leaves none drops it. It answers when the run is done (a few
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
//	               once (the run takes minutes). The analyst's own boards record
//	               no boards.stored (backend migration 0071), so its run does
//	               not start it again. (Until step 2 the morning build started
//	               it, and each later morning tick again.)
//	dime-events    Dime's event check-ins: news about a player (dime.news) or a
//	               late scratch (dime.verdicts, the changes of the availability
//	               run's verdict.reaction) becomes an event on every team Dime
//	               runs that rosters the player. Both are recorded only for
//	               players on the roster of a team that takes Dime's events, as
//	               Dime last read it (backend migration 0075), and news only of
//	               the kinds Dime reacts to, written in the last three hours.
//	               POST /v1/internal/jobs/events/dime on the backend API; an
//	               event sent twice records nothing new. Events only.
//	               Registered only when BACKEND_INTERNAL_URL is set. (Until
//	               2026-12 every stored item and every verdict.reaction: 125 of
//	               125 calls on Dec 17 recorded nothing.)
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
//	question-retention  The 90-day redaction of AI question text: the backend
//	               nulls the text and context of every question past 90 days.
//	               Daily 09:20 UTC. POST /v1/internal/jobs/ai/questions/redact on
//	               the backend API, which answers 500 when the sweep failed (the
//	               next day's tries again). Registered only when
//	               BACKEND_INTERNAL_URL is set. (Until step 3 each API worker ran
//	               it in a loop of its own.)
//	data-quality   The morning check: the data platform's quality suite (every
//	               table's structure, last night's tables against each other,
//	               and whether each pipeline ran when it was due), whose
//	               failures go to the owners as ops alerts: each critical check
//	               that failed pushes, and the warning checks that failed go in
//	               one email (triggered_by=gofer; a run by hand sends no
//	               list). One clock, 7:00 AM ET (CRON_TZ): the day has turned and
//	               last night's work is due, so every morning has a night to
//	               check. POST /v1/internal/quality/run on the data platform; it
//	               answers when the checks are done (seconds). (Until 2026-12 a
//	               GitHub Actions schedule meant for 11:00 UTC that fired
//	               anywhere from 02:00 to 20:00 UTC, and only critical checks
//	               ever alerted, to a webhook that was never set.)

// The clocks of the outside sources: the job that reads one runs on it, or the beat sent
// to the flows once they do (tick.go).
const (
	scheduleClock     = "0 12 * * 1"  // Mondays 12:00 UTC = 8 AM EDT / 7 AM EST
	profilesClock     = "55 10 * * *" // 10:55 UTC, daily: who plays where, before the preseason snapshot
	availabilityClock = "*/2 * * * *" // every even minute; a source is read only when it is due
	newsClock         = "*/5 * * * *" // every 5 minutes
)

// newsTimeout bounds a news tick, its request included: under the 5-minute
// schedule, so a tick never runs into the next.
const newsTimeout = 4 * time.Minute

// liveQuietEvery is how often live-stats asks while the data-platform answers
// that no game is on: its cadence before the 5 s tick. The window opens 15 min
// before the first tip, so a 15 s look still finds every game before it starts,
// and the hours before and after the games report (nba.cron_job_runs) and read
// the scoreboard on a day without games no more often than they did.
const liveQuietEvery = 15 * time.Second

// nightPricesTimeout bounds the call that keeps the night's prices, retries
// included: the engine's next rerun waits for it, and the app reads the engine.
const nightPricesTimeout = 15 * time.Second

// engineInputs are the event kinds the pricing engine reruns on: every write to
// a table it reads (the triggers in backend migration 0066), each final box
// score the live-stats run writes into the game log (box_scores.stored,
// recorded in its write), and the night's game logs (game_logs.stored, from the
// post-game batch that stores them).
var engineInputs = []string{
	"game_logs.stored",
	"verdict.changed",
	"note.changed",
	"schedule.changed",
	"player_team.changed",
	"projections.stored",
	"box_scores.stored",
}

// enginePokes are the ones of them the clock pokes the engine's object with, once
// the game nights are the flows': the writes no flow makes. The night's game logs, its
// final box scores and the day turning reach that object from the flows themselves.
var enginePokes = []string{
	"verdict.changed",
	"note.changed",
	"schedule.changed",
	"player_team.changed",
	"projections.stored",
}

// preGameDue start the pre-game job: each team's next pre-game time
// ({"teams":[id]}; data-platform sets it, backend migration 0073 sets it now on a
// settings change), and a change to the schedule, which looks at every team.
var preGameDue = []string{"pre_game.due", "schedule.changed"}

// preGameBatch is the most teams one pre-game call takes: each is a backend call
// or two that reads ESPN (and may write), a second apart.
const preGameBatch = 8

// preGameTimeout bounds one pre-game call: the endpoint answers once the teams
// named are done, both automations on each.
const preGameTimeout = 4 * time.Minute

// postGameLooks start the post-game job: live stats calling the night final
// (slate.final) and the next look each look sets (post_game.due). Both name the
// night ({"dates":["2026-03-05"]}); the endpoint looks at each night named.
var postGameLooks = []string{"slate.final", "post_game.due"}

// morningBuildDue is the morning build's own next time, set by the endpoint
// (a wait, a retry) and by the post-game batch that stores the game logs.
var morningBuildDue = []string{"daily_rankings.due"}

// dayTurnET is 3 AM ET, when the fantasy day turns. Clocks that follow it are
// written in New York time so daylight saving moves them with it.
const dayTurnET = "CRON_TZ=America/New_York "

// newsToRead are the items the news reader reads, recorded by the news feed
// with them (backend migration 0075; news.stored, every item, before it).
var newsToRead = []string{"news.to_read"}

// dimeInputs are Dime's own kinds (backend migration 0075): news about a player
// on a roster a team listens on, of the kinds Dime reacts to (dime.news
// {items}), and the changes of a verdict.reaction about such players
// (dime.verdicts {players, changes}).
var dimeInputs = []string{"dime.news", "dime.verdicts"}

// preseasonDue and playoffsDue are the calendar jobs' own next looks, set by
// their endpoints (data-platform's services/calendar_looks.py).
var preseasonDue = []string{"preseason_market.due"}
var playoffsDue = []string{"playoffs.due"}

// lateScratches are the availability run's own record of the verdict changes a
// late scratch answers (recorded with ops.emit_event in its write).
var lateScratches = []string{"verdict.reaction"}

// boardsStored are the morning's boards written to nba.daily_rankings (0067).
var boardsStored = []string{"boards.stored"}

// checkinsDue start Dime's check-in schedule (backend migration 0070): a
// switched-on team's next look ({"teams":[id]}), a running check-in's stale time
// ({"checkins":[id]}), and a change to the schedule (every team's next look is
// written again).
var checkinsDue = []string{"checkin.due", "checkin.stale", "schedule.changed"}

// dimeTimeout bounds the call that starts Dime's check-ins: it answers once the
// turns are started, which run on in the backend.
const dimeTimeout = 45 * time.Second

// retentionTimeout bounds the daily question-retention sweep (one UPDATE).
const retentionTimeout = 90 * time.Second

// qualityTimeout bounds the morning check's request: the data platform answers
// once its ~45 SQL checks are done, a few seconds on a normal morning.
const qualityTimeout = 2 * time.Minute

// lateScratchTimeout bounds one late-scratch call: each change reads (and at act
// may write) the board of every team at notify or act, a minute at worst each.
const lateScratchTimeout = 10 * time.Minute

// Targets are the services other than the data-platform that jobs call. A nil
// target leaves its jobs out, and their events wait in ops.events.
type Targets struct {
	Features *pipeline.Client // the features service (the pricing engine)
	API      *pipeline.Client // the backend API
	// Live gets each live-stats answer: its sheet is for the live wire
	// (internal/wire's Forwarder), the games whose plays are due for the plays
	// reader (PlaysReader), and where the night stands for the night's object in
	// the flows (internal/ingress's Nights). Nil: the answers go nowhere.
	Live func(answer string)
	// Flows is Restate's ingress, once the game nights are the flows': the jobs in
	// theirs aren't registered, and engine-rerun pokes the engine's object there. Nil:
	// the clock runs them all.
	Flows *ingress.Client
	// Sources (SOURCES_IN_FLOWS, with Flows): the outside sources are the flows' too, so
	// live-stats and a beat for each source are all that is registered.
	Sources bool
}

// theirs are the jobs that are the flows' once Targets.Flows is set: each one's
// work is an object's there (internal/flows), which times it itself.
var theirs = []string{
	"post-game", // Night
	// Morning, the analyst its last step
	"daily-rankings",
	"analyst",
	// Calendar
	"playoffs",
	"preseason-market",
	"data-quality",
	"question-retention",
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
	// Each live run's answer carries the night as the run left it, which the
	// live wire streams to browsers, names the games whose plays are due, and says
	// where the night stands, which the flows hear.
	live := trigger("live-stats", dataplatform.TriggerLiveStatsPath())
	live.Then = targets.Live
	// With no game on, the 5 s tick goes back to every 15 s (liveQuietEvery).
	live.Quiet = pipeline.Quiet
	live.QuietEvery = liveQuietEvery

	liveStats := scheduler.JobDef{
		Name:        "live-stats",
		Schedule:    "*/5 * 16-23,0-7 * * *",
		WithSeconds: true,
		Singleton:   true,
		Task:        live,
		Rest:        live.Resting,
	}
	if targets.Sources {
		return append([]scheduler.JobDef{liveStats}, sourceBeats(targets.Flows, rep, log)...)
	}

	news := trigger("news", "/v1/internal/pipelines/news")
	news.Client = client.WithRequestTimeout(newsTimeout)
	news.CheckStatus = true

	// The pre-game endpoint answers once the teams named are done.
	preGame := trigger("pre-game", "/v1/internal/pipelines/pre-game")
	preGame.Client = client.WithRequestTimeout(preGameTimeout)

	defs := []scheduler.JobDef{
		{
			Name:      "pre-game",
			On:        preGameDue, // each team's own next time; no clock
			Batch:     preGameBatch,
			Singleton: true,
			Timeout:   preGameTimeout + time.Minute,
			Task:      preGame,
		},
		liveStats,
		{
			Name:      "post-game",
			On:        postGameLooks, // the night's final, then each look's own next time; no clock
			Singleton: true,
			Timeout:   5 * time.Minute,
			Task:      trigger("post-game", "/v1/internal/pipelines/post-game"),
		},
		{
			Name:      "schedule-sync",
			Schedule:  scheduleClock,
			Singleton: true,
			Timeout:   5 * time.Minute,
			Task:      trigger("schedule-sync", "/v1/internal/pipelines/game-start-times?source=cdn"),
		},
		{
			Name:      "playoffs",
			On:        playoffsDue, // postseason mornings at 06:00 UTC; the endpoint sets each next look
			Singleton: true,
			Timeout:   5 * time.Minute,
			Task:      trigger("playoffs", "/v1/internal/pipelines/playoffs"),
		},
		{
			Name:      "preseason-market",
			On:        preseasonDue, // 11:00 UTC each day of Aug 15–Oct 31; the endpoint sets each next look
			Singleton: true,
			Timeout:   5 * time.Minute,
			Task:      trigger("preseason-market", "/v1/internal/pipelines/preseason-market"),
		},
		{
			Name:      "player-profiles",
			Schedule:  profilesClock,
			Singleton: true,
			Timeout:   5 * time.Minute,
			Task:      trigger("player-profiles", "/v1/internal/pipelines/player-profiles"),
		},
		{
			Name:      "availability",
			Schedule:  availabilityClock, // the endpoint no-ops unless a source is due
			Singleton: true,
			Timeout:   2 * time.Minute,
			Task:      trigger("availability", "/v1/internal/pipelines/availability"),
		},
		{
			Name:      "news",
			Schedule:  newsClock, // the endpoint answers when the tick's reads are stored
			Singleton: true,
			Timeout:   newsTimeout,
			Task:      news,
		},
		{
			Name:      "daily-rankings",
			Schedule:  dayTurnET + "15 3 * * *", // 3:15 AM ET; later tries are its own due times
			On:        morningBuildDue,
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
	// The morning check answers once its checks are done; what failed is the data
	// platform's to alert on, so a run that checked is a success.
	quality := trigger("data-quality", "/v1/internal/quality/run?triggered_by=gofer")
	quality.Client = client.WithRequestTimeout(qualityTimeout)
	defs = append(defs,
		scheduler.JobDef{
			Name:      "news-claims",
			On:        newsToRead,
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
		scheduler.JobDef{
			Name:      "data-quality",
			Schedule:  dayTurnET + "0 7 * * *", // 7:00 AM ET: last night is due
			Singleton: true,
			Timeout:   qualityTimeout + time.Minute,
			Task:      quality,
		},
	)

	if targets.API != nil {
		// The backend's jobs: the clock calls the backend straight. Dime's
		// check-ins run on their rows' due events; the retention sweep is a daily
		// clock. The scheduled pickups, the stream lanes and what users ask Dime
		// to do at a time aren't jobs: they are durable flows (internal/flows).
		api := func(name, endpoint string, timeout time.Duration) *task.TriggerTask {
			t := trigger(name, endpoint)
			t.Client = targets.API.WithRequestTimeout(timeout)
			return t
		}
		defs = append(defs,
			scheduler.JobDef{
				Name:      "dime-checkins",
				On:        checkinsDue, // each team's next look, each running check-in's stale time; no clock
				Singleton: true,
				Timeout:   2 * time.Minute,
				Task:      api("dime-checkins", "/v1/internal/jobs/checkins/run", dimeTimeout),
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
				On:        dimeInputs,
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

	switch {
	case targets.Flows != nil:
		defs = slices.DeleteFunc(defs, func(def scheduler.JobDef) bool { return slices.Contains(theirs, def.Name) })
		defs = append(defs, scheduler.JobDef{
			Name:      "engine-rerun",
			On:        enginePokes, // the day turning is the flows' too
			Singleton: true,
			Timeout:   time.Minute,
			Task: enginePoke{flows: targets.Flows, name: "engine-rerun", rep: rep,
				log: log.With().Str("job", "engine-rerun").Logger()},
		})
	case targets.Features != nil:
		rerun := trigger("engine-rerun", "/v1/rerun")
		rerun.Client = targets.Features
		// New prices are an event of their own: the data-platform keeps what
		// they say of tonight's games, until each tips off.
		priced := &task.FollowedTask{
			First:         rerun,
			Follow:        trigger("night-prices", "/v1/internal/night-prices"),
			When:          pipeline.NewPrices,
			FollowTimeout: nightPricesTimeout,
			RestUntil:     pipeline.RestUntil,
		}
		defs = append(defs, scheduler.JobDef{
			Name:      "engine-rerun",
			Schedule:  dayTurnET + "5 3 * * *", // the day turning: 3:05 AM ET
			On:        engineInputs,
			Singleton: true,
			Timeout:   2 * time.Minute,
			Task:      priced,
		})
	}
	return defs
}
