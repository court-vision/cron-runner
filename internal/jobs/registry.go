package jobs

import (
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
// the season, so live-stats' window is padded by an hour to hold across the DST
// switch. When WithSeconds is true the expression has six fields and the first
// field is seconds.
//
// A clock is for an outside source only (the NBA, ESPN, the news feeds), which
// can't tell us when it changes. Everything else is a durable flow (internal/flows,
// on Restate), which holds its own times and hears of a change from whatever made it.
// A call should be one that has work (James, 2026-12-13: "there should be no concept
// of a no-op event").
//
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
//	               has no schedule of its own: no game on, no call. And it says
//	               where the night stands (data.night), which goes to the night's
//	               object in the flows whenever it reads differently
//	               (ingress.Nights).
//
// The other four are beats (tick.go): each tells its source's object in the flows
// that the time has come, and that object has the data platform read the source.
//
//	availability   Injury lists and pre-tip box scores. Every 2 minutes, all day: a
//	               look decides from the clock and the date's games which feed is due
//	               (ESPN's injury list every 10 min and every beat in the 90 min
//	               before a tip, ESPN fantasy every 15 min on a game day, each box
//	               score in the 35 min before its tip). Its slots assume even
//	               minutes, so keep */2.
//	news           ESPN's injury notes, Rotowire and a third of the ESPN per-player
//	               watch set every beat, RealGM one beat in three. Every 5 minutes,
//	               all day; the data-platform counts beats in 5-minute slots, so
//	               keep */5.
//	player-profiles  Every active player's team and profile, and a new player's row
//	               (one NBA call). Daily 10:55 UTC, before the preseason snapshot
//	               (11:00 UTC in its window): the only daily read of who plays where.
//	schedule-sync  Future games (tip-off times, moved or postponed ones) from the NBA
//	               CDN schedule feed. Mondays 12:00 UTC (8 AM EDT / 7 AM EST).
//
// The day turning, a night's post-game work, the morning's boards and every other job
// that comes round by a time are the flows' own timers.

// liveQuietEvery is how often live-stats asks while the data-platform answers
// that no game is on: its cadence before the 5 s tick. The window opens 15 min
// before the first tip, so a 15 s look still finds every game before it starts,
// and the hours before and after the games report (nba.cron_job_runs) and read
// the scoreboard on a day without games no more often than they did.
const liveQuietEvery = 15 * time.Second

// RegisterAll returns all scheduled job definitions.
// To add a new job, append a JobDef here — no other changes needed.
//
// client sends to the data-platform, and flows to the durable flows. live gets each
// live-stats answer: its sheet is for the live wire (internal/wire's Forwarder), the
// games whose plays are due for the plays reader (PlaysReader), and where the night
// stands for the night's object in the flows (internal/ingress's Nights).
func RegisterAll(client *pipeline.Client, flows *ingress.Client, live func(answer string), rep *reporter.Reporter, log zerolog.Logger) []scheduler.JobDef {
	named := func(name string) zerolog.Logger { return log.With().Str("job", name).Logger() }

	stats := &task.TriggerTask{
		Client:   client,
		Endpoint: dataplatform.TriggerLiveStatsPath(),
		JobName:  "live-stats", // also the job_name reported to /v1/internal/cron/job-runs
		Log:      named("live-stats"),
		Reporter: rep,
		Then:     live,
		// With no game on, the 5 s tick goes back to every 15 s (liveQuietEvery).
		Quiet:      pipeline.Quiet,
		QuietEvery: liveQuietEvery,
	}
	// A beat goes on being sent for its timeout: nearly to the next one of a source read
	// every few minutes, and an hour for the other two.
	beat := func(name, source, schedule string, timeout time.Duration) scheduler.JobDef {
		return scheduler.JobDef{
			Name:      name,
			Schedule:  schedule,
			Singleton: true,
			Timeout:   timeout,
			Task:      sourceTick{flows: flows, source: source, name: name, rep: rep, log: named(name)},
		}
	}

	return []scheduler.JobDef{
		{
			Name:        "live-stats",
			Schedule:    "*/5 * 16-23,0-7 * * *",
			WithSeconds: true,
			Singleton:   true,
			Task:        stats,
			Rest:        stats.Resting,
		},
		beat("schedule-sync", ingress.SourceSchedule, "0 12 * * 1", time.Hour),          // Mondays 12:00 UTC = 8 AM EDT / 7 AM EST
		beat("player-profiles", ingress.SourceProfiles, "55 10 * * *", time.Hour),       // 10:55 UTC, daily
		beat("availability", ingress.SourceAvailability, "*/2 * * * *", 90*time.Second), // every even minute
		beat("news", ingress.SourceNews, "*/5 * * * *", 4*time.Minute),                  // every 5 minutes
	}
}
