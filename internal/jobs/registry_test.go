package jobs

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gofer/internal/config"
	"gofer/internal/ingress"
	"gofer/internal/pipeline"
	"gofer/internal/reporter"
	"gofer/internal/scheduler"
	"gofer/internal/task"

	"github.com/court-vision/typestry/go/dataplatform"
	"github.com/go-co-op/gocron/v2"
	"github.com/rs/zerolog"
)

// testRegistry builds the registry the same way cmd/clock does, with a client
// that never leaves the process (nothing is triggered — only definitions are
// inspected).
func testRegistry(t *testing.T) []scheduler.JobDef {
	t.Helper()
	return registryWith(t, nil)
}

// registryWith is testRegistry with the durable flows' address (nil: none).
func registryWith(t *testing.T, flows *ingress.Client) []scheduler.JobDef {
	t.Helper()
	log := zerolog.New(io.Discard)
	cfg := &config.Config{
		DataPlatformURL: "http://data.test",
		PipelineAuth:    "test-token",
		MaxRetries:      0,
		InitialBackoff:  time.Millisecond,
		MaxBackoff:      time.Millisecond,
		BackoffFactor:   1,
		RequestTimeout:  time.Second,
	}
	client := pipeline.NewClient(cfg, log)
	rep := reporter.New(cfg.DataPlatformURL, cfg.PipelineAuth, log)
	return RegisterAll(client, Targets{
		Features: client.WithTarget("http://features.test/", "features-token"),
		API:      client.WithTarget("http://api.test/", "test-token"),
		Flows:    flows,
	}, rep, log)
}

// expected mirrors the registry one-for-one. Update it deliberately when a
// schedule changes — the point of this table is to make such edits visible.
var expected = []struct {
	name        string
	schedule    string
	withSeconds bool
	singleton   bool
	timeout     time.Duration
	endpoint    string
}{
	{"pre-game", "", false, true, 5 * time.Minute, "/v1/internal/pipelines/pre-game"},
	{"live-stats", "*/5 * 16-23,0-7 * * *", true, true, 0, "/v1/internal/pipelines/live-stats"},
	{"post-game", "", false, true, 5 * time.Minute, "/v1/internal/pipelines/post-game"},
	{"schedule-sync", "0 12 * * 1", false, true, 5 * time.Minute, "/v1/internal/pipelines/game-start-times?source=cdn"},
	{"playoffs", "", false, true, 5 * time.Minute, "/v1/internal/pipelines/playoffs"},
	{"preseason-market", "", false, true, 5 * time.Minute, "/v1/internal/pipelines/preseason-market"},
	{"player-profiles", "55 10 * * *", false, true, 5 * time.Minute, "/v1/internal/pipelines/player-profiles"},
	{"availability", "*/2 * * * *", false, true, 2 * time.Minute, "/v1/internal/pipelines/availability"},
	{"news", "*/5 * * * *", false, true, 4 * time.Minute, "/v1/internal/pipelines/news"},
	{"daily-rankings", "CRON_TZ=America/New_York 15 3 * * *", false, true, 5 * time.Minute, "/v1/internal/pipelines/daily-rankings"},
	{"news-claims", "", false, true, 5 * time.Minute, "/v1/internal/pipelines/news-claims"},
	{"analyst", "30 10,15 * * *", false, true, 2 * time.Minute, "/v1/internal/pipelines/analyst?if_due=true"},
	{"data-quality", "CRON_TZ=America/New_York 0 7 * * *", false, true, 3 * time.Minute, "/v1/internal/quality/run?triggered_by=gofer"},
	{"dime-checkins", "", false, true, 2 * time.Minute, "/v1/internal/jobs/checkins/run"},
	{"question-retention", "20 9 * * *", false, true, 2 * time.Minute, "/v1/internal/jobs/ai/questions/redact"},
	{"dime-events", "", false, true, 2 * time.Minute, "/v1/internal/jobs/events/dime"},
	{"late-scratch", "", false, true, 10 * time.Minute, "/v1/internal/jobs/events/late-scratch"},
	{"engine-rerun", "CRON_TZ=America/New_York 5 3 * * *", false, true, 2 * time.Minute, "/v1/rerun"},
}

// requestTimeouts are the jobs whose requests may run longer than REQUEST_TIMEOUT
// (a second in these tests): endpoints that answer only when their work is done.
var requestTimeouts = map[string]time.Duration{
	"pre-game":           4 * time.Minute,
	"news":               4 * time.Minute,
	"news-claims":        4 * time.Minute,
	"dime-checkins":      45 * time.Second,
	"question-retention": 90 * time.Second,
	"late-scratch":       9 * time.Minute,
	"data-quality":       2 * time.Minute,
}

// checked are the jobs whose 2xx answer still fails when its body says status "error".
var checked = map[string]bool{"news": true, "news-claims": true}

// bases are the jobs that call a service other than the data-platform.
var bases = map[string]string{
	"engine-rerun":       "http://features.test",
	"dime-checkins":      "http://api.test",
	"question-retention": "http://api.test",
	"dime-events":        "http://api.test",
	"late-scratch":       "http://api.test",
}

func TestRegisterAllDefinitions(t *testing.T) {
	defs := testRegistry(t)
	if len(defs) != len(expected) {
		t.Fatalf("expected %d jobs, got %d", len(expected), len(defs))
	}

	seen := make(map[string]bool, len(defs))
	for i, want := range expected {
		got := defs[i]
		if got.Name != want.name {
			t.Errorf("job %d: name = %q, want %q", i, got.Name, want.name)
		}
		if seen[got.Name] {
			t.Errorf("duplicate job name %q", got.Name)
		}
		seen[got.Name] = true

		if got.Schedule != want.schedule {
			t.Errorf("%s: schedule = %q, want %q", want.name, got.Schedule, want.schedule)
		}
		if got.WithSeconds != want.withSeconds {
			t.Errorf("%s: withSeconds = %v, want %v", want.name, got.WithSeconds, want.withSeconds)
		}
		if got.Singleton != want.singleton {
			t.Errorf("%s: singleton = %v, want %v", want.name, got.Singleton, want.singleton)
		}
		if got.Timeout != want.timeout {
			t.Errorf("%s: timeout = %v, want %v", want.name, got.Timeout, want.timeout)
		}

		tt, ok := got.Task.(*task.TriggerTask)
		if followed, is := got.Task.(*task.FollowedTask); is {
			tt, ok = followed.First, true
		}
		if !ok {
			t.Errorf("%s: task is %T, want a trigger", want.name, got.Task)
			continue
		}
		if tt.Endpoint != want.endpoint {
			t.Errorf("%s: endpoint = %q, want %q", want.name, tt.Endpoint, want.endpoint)
		}
		if tt.ReportName() != want.name {
			t.Errorf("%s: reports to job-runs as %q, want the job name", want.name, tt.ReportName())
		}
		if tt.Client == nil || tt.Reporter == nil {
			t.Errorf("%s: client/reporter not wired", want.name)
			continue
		}
		// Most jobs use REQUEST_TIMEOUT (a second here) and trust a 2xx
		wantRequest, wantCheck := time.Second, checked[want.name]
		if d, ok := requestTimeouts[want.name]; ok {
			wantRequest = d
		}
		// The engine's rerun goes to the features service, Dime's events and the
		// late-scratch swap to the backend API, every other job to the data-platform.
		wantBase := "http://data.test"
		if b, ok := bases[want.name]; ok {
			wantBase = b
		}
		if got := tt.Client.BaseURL(); got != wantBase {
			t.Errorf("%s: sends to %q, want %q", want.name, got, wantBase)
		}
		if got := tt.Client.RequestTimeout(); got != wantRequest {
			t.Errorf("%s: request timeout = %v, want %v", want.name, got, wantRequest)
		}
		if tt.CheckStatus != wantCheck {
			t.Errorf("%s: CheckStatus = %v, want %v", want.name, tt.CheckStatus, wantCheck)
		}
	}
}

// TestRegisterAllSchedulesParse registers every definition into a real
// Scheduler. gocron validates the crontab (with the right seconds flag) inside
// NewJob, so a bad expression surfaces here instead of at boot.
func TestRegisterAllSchedulesParse(t *testing.T) {
	sched := scheduler.New(zerolog.New(io.Discard))
	for _, def := range testRegistry(t) {
		if err := sched.Register(def); err != nil {
			t.Errorf("%s: register failed for %q: %v", def.Name, def.Schedule, err)
		}
	}
}

// TestScheduleNextFire pins the UTC semantics of each expression using the
// same parser gocron uses at runtime. Instants sit on window edges so an
// off-by-one-hour edit fails loudly.
func TestScheduleNextFire(t *testing.T) {
	byName := make(map[string]scheduler.JobDef)
	for _, def := range testRegistry(t) {
		byName[def.Name] = def
	}
	utc := func(y int, m time.Month, d, hh, mm, ss int) time.Time {
		return time.Date(y, m, d, hh, mm, ss, 0, time.UTC)
	}

	cases := []struct {
		job  string
		from time.Time
		want time.Time
	}{
		// live-stats: 5-second cadence (resting to 15 s with no game on), off 08:00–15:59 UTC.
		{"live-stats", utc(2026, time.November, 1, 16, 0, 0), utc(2026, time.November, 1, 16, 0, 5)},
		{"live-stats", utc(2026, time.November, 1, 16, 0, 5), utc(2026, time.November, 1, 16, 0, 10)},
		{"live-stats", utc(2026, time.November, 1, 23, 59, 55), utc(2026, time.November, 2, 0, 0, 0)},
		{"live-stats", utc(2026, time.November, 1, 7, 59, 50), utc(2026, time.November, 1, 7, 59, 55)},
		{"live-stats", utc(2026, time.November, 1, 7, 59, 55), utc(2026, time.November, 1, 16, 0, 0)},
		// schedule-sync: Mondays 12:00 UTC (2026-08-31 is a Monday).
		{"schedule-sync", utc(2026, time.August, 25, 0, 0, 0), utc(2026, time.August, 31, 12, 0, 0)},
		{"schedule-sync", utc(2026, time.August, 31, 12, 0, 0), utc(2026, time.September, 7, 12, 0, 0)},
		// player-profiles: once a day at 10:55 UTC, before the preseason snapshot's 11:00 look.
		{"player-profiles", utc(2026, time.August, 15, 10, 0, 0), utc(2026, time.August, 15, 10, 55, 0)},
		{"player-profiles", utc(2026, time.August, 15, 10, 55, 0), utc(2026, time.August, 16, 10, 55, 0)},
		// availability: even minutes only, all day (the endpoint's slots count on it).
		{"availability", utc(2026, time.November, 1, 12, 0, 0), utc(2026, time.November, 1, 12, 2, 0)},
		{"availability", utc(2026, time.November, 1, 12, 1, 0), utc(2026, time.November, 1, 12, 2, 0)},
		{"availability", utc(2026, time.November, 1, 23, 58, 30), utc(2026, time.November, 2, 0, 0, 0)},
		// news: on every fifth minute, all day (the data-platform counts its ticks in 5-minute slots).
		{"news", utc(2026, time.November, 1, 12, 0, 0), utc(2026, time.November, 1, 12, 5, 0)},
		{"news", utc(2026, time.November, 1, 12, 7, 30), utc(2026, time.November, 1, 12, 10, 0)},
		{"news", utc(2026, time.November, 1, 23, 58, 0), utc(2026, time.November, 2, 0, 0, 0)},
		// daily-rankings: 3:15 AM ET whatever the offset (08:15 UTC in EST, 07:15 UTC
		// in EDT); its later tries are its own due events.
		{"daily-rankings", utc(2026, time.December, 9, 8, 0, 0), utc(2026, time.December, 9, 8, 15, 0)},
		{"daily-rankings", utc(2026, time.December, 9, 8, 15, 0), utc(2026, time.December, 10, 8, 15, 0)},
		{"daily-rankings", utc(2027, time.March, 13, 8, 15, 0), utc(2027, time.March, 14, 7, 15, 0)},     // spring forward
		{"daily-rankings", utc(2026, time.October, 31, 7, 15, 0), utc(2026, time.November, 1, 8, 15, 0)}, // fall back
		// engine-rerun: the day turning, 3:05 AM ET.
		{"engine-rerun", utc(2026, time.December, 9, 7, 5, 0), utc(2026, time.December, 9, 8, 5, 0)},
		{"engine-rerun", utc(2026, time.December, 9, 8, 5, 0), utc(2026, time.December, 10, 8, 5, 0)},
		{"engine-rerun", utc(2027, time.April, 1, 6, 0, 0), utc(2027, time.April, 1, 7, 5, 0)},
		// analyst: its event is boards.stored; the clock ticks at 10:30 and 15:30 UTC start a run a failed one left due.
		{"analyst", utc(2026, time.December, 10, 10, 0, 0), utc(2026, time.December, 10, 10, 30, 0)},
		{"analyst", utc(2026, time.December, 10, 10, 30, 0), utc(2026, time.December, 10, 15, 30, 0)},
		{"analyst", utc(2026, time.December, 10, 15, 30, 0), utc(2026, time.December, 11, 10, 30, 0)},
		// data-quality: 7:00 AM ET whatever the offset (12:00 UTC in EST, 11:00 UTC in EDT).
		{"data-quality", utc(2026, time.December, 20, 5, 0, 0), utc(2026, time.December, 20, 12, 0, 0)},
		{"data-quality", utc(2026, time.December, 20, 12, 0, 0), utc(2026, time.December, 21, 12, 0, 0)},
		{"data-quality", utc(2027, time.March, 14, 6, 0, 0), utc(2027, time.March, 14, 11, 0, 0)}, // spring forward
		// question-retention: once a day at 09:20 UTC.
		{"question-retention", utc(2026, time.December, 11, 9, 0, 0), utc(2026, time.December, 11, 9, 20, 0)},
		{"question-retention", utc(2026, time.December, 11, 9, 20, 0), utc(2026, time.December, 12, 9, 20, 0)},
	}

	for _, c := range cases {
		def, ok := byName[c.job]
		if !ok {
			t.Fatalf("job %q not in registry", c.job)
		}
		cron := gocron.NewDefaultCron(def.WithSeconds)
		if err := cron.IsValid(def.Schedule, time.UTC, c.from); err != nil {
			t.Fatalf("%s: %q invalid: %v", c.job, def.Schedule, err)
		}
		if got := cron.Next(c.from); !got.Equal(c.want) {
			t.Errorf("%s: next after %s = %s, want %s", c.job, c.from.Format(time.RFC3339), got.Format(time.RFC3339), c.want.Format(time.RFC3339))
		}
	}
}

// eventJobs mirrors the registry's On lists: which jobs events start, and on
// which kinds (ops.events.kind, written by the triggers in backend migrations).
var eventJobs = map[string][]string{
	"pre-game":         {"pre_game.due", "schedule.changed"},
	"post-game":        {"slate.final", "post_game.due"},
	"daily-rankings":   {"daily_rankings.due"},
	"dime-checkins":    {"checkin.due", "checkin.stale", "schedule.changed"},
	"news-claims":      {"news.to_read"},
	"analyst":          {"boards.stored"},
	"dime-events":      {"dime.news", "dime.verdicts"},
	"playoffs":         {"playoffs.due"},
	"preseason-market": {"preseason_market.due"},
	"late-scratch":     {"verdict.reaction"},
	"engine-rerun": {
		"game_logs.stored", "verdict.changed", "note.changed",
		"schedule.changed", "player_team.changed", "projections.stored", "box_scores.stored",
	},
}

func TestEventJobs(t *testing.T) {
	for _, def := range testRegistry(t) {
		want := eventJobs[def.Name]
		if strings.Join(def.On, ",") != strings.Join(want, ",") {
			t.Errorf("%s: On = %v, want %v", def.Name, def.On, want)
		}
		if def.Schedule == "" && len(def.On) == 0 {
			t.Errorf("%s: neither a clock nor events start it", def.Name)
		}
	}
	sched := scheduler.New(zerolog.New(io.Discard))
	for _, def := range testRegistry(t) {
		if err := sched.Register(def); err != nil {
			t.Fatal(err)
		}
	}
	if got := sched.EventJobs(); len(got) != len(eventJobs) {
		t.Errorf("scheduler's event jobs = %v, want %v", got, eventJobs)
	}
	// Each pre-game team is a backend call or two: eight teams a call.
	if got := sched.EventBatches(); len(got) != 1 || got["pre-game"] != 8 {
		t.Errorf("event batches = %v, want pre-game 8", got)
	}
}

// Only the engine's rerun is followed: by the data-platform keeping the night's
// prices, reported under its own name, when the answer says there are new ones.
func TestOnlyTheRerunIsFollowed(t *testing.T) {
	for _, def := range testRegistry(t) {
		followed, ok := def.Task.(*task.FollowedTask)
		if ok != (def.Name == "engine-rerun") {
			t.Errorf("%s: followed = %v", def.Name, ok)
		}
		if !ok {
			continue
		}
		next := followed.Follow
		if next.Endpoint != "/v1/internal/night-prices" || next.Client.BaseURL() != "http://data.test" ||
			next.ReportName() != "night-prices" || next.Reporter == nil {
			t.Errorf("followed by %s%s reported as %q", next.Client.BaseURL(), next.Endpoint, next.ReportName())
		}
		if followed.FollowTimeout <= 0 || followed.FollowTimeout >= def.Timeout {
			t.Errorf("follow timeout = %v, want under the job's %v", followed.FollowTimeout, def.Timeout)
		}
		if !followed.When(`{"refreshed":{"outcome":"rerun","players":3}}`) || followed.RestUntil == nil {
			t.Error("not wired to the engine's answer or to when to rest")
		}
	}
}

// With the flows' address the game nights are theirs: seven jobs aren't registered,
// engine-rerun is a poke with no clock, on the writes no flow makes, and every
// other job is as it was.
func TestTheGameNightsAreTheFlows(t *testing.T) {
	theirs := []string{"post-game", "daily-rankings", "analyst", "data-quality", "question-retention", "playoffs", "preseason-market"}
	here := map[string]scheduler.JobDef{}
	for _, def := range testRegistry(t) {
		here[def.Name] = def
	}
	defs := registryWith(t, ingress.New("http://restate.test", "test-token"))
	if len(defs) != len(expected)-len(theirs) {
		t.Fatalf("%d jobs, want %d", len(defs), len(expected)-len(theirs))
	}
	for _, def := range defs {
		if slices.Contains(theirs, def.Name) {
			t.Errorf("%s is registered here too", def.Name)
		}
		was := here[def.Name]
		if def.Name == "engine-rerun" {
			if _, ok := def.Task.(enginePoke); !ok || def.Schedule != "" || !def.Singleton || def.Timeout <= 0 {
				t.Errorf("engine-rerun = %+v", def)
			}
			if want := "verdict.changed,note.changed,schedule.changed,player_team.changed,projections.stored"; strings.Join(def.On, ",") != want {
				t.Errorf("engine-rerun: On = %v, want %s", def.On, want)
			}
			continue
		}
		if def.Schedule != was.Schedule || strings.Join(def.On, ",") != strings.Join(was.On, ",") || def.Timeout != was.Timeout ||
			def.Batch != was.Batch || def.Task.Name() != was.Task.Name() {
			t.Errorf("%s changed: %+v, was %+v", def.Name, def, was)
		}
	}

	// The engine's own address is the flows' to know
	log := zerolog.New(io.Discard)
	client := pipeline.NewClient(&config.Config{DataPlatformURL: "http://data.test", RequestTimeout: time.Second}, log)
	defs = RegisterAll(client, Targets{Flows: ingress.New("http://restate.test", "t")}, reporter.New("http://data.test", "", log), log)
	if last := defs[len(defs)-1]; last.Name != "engine-rerun" {
		t.Errorf("engine-rerun isn't registered without the features service's address: the last job is %s", last.Name)
	}
}

// With the sources the flows' too, the clock is live-stats and a beat for each source, on
// the schedule and under the name of the job that read it, and no job takes an event.
func TestTheSourcesAreTheFlows(t *testing.T) {
	was := map[string]scheduler.JobDef{}
	for _, def := range testRegistry(t) {
		was[def.Name] = def
	}
	log := zerolog.New(io.Discard)
	client := pipeline.NewClient(&config.Config{DataPlatformURL: "http://data.test", RequestTimeout: time.Second}, log)
	defs := RegisterAll(client, Targets{Features: client.WithTarget("http://features.test", "t"), API: client.WithTarget("http://api.test", "t"),
		Flows: ingress.New("http://restate.test", "t"), Sources: true, Live: func(string) {}}, reporter.New("http://data.test", "", log), log)
	beats := map[string]string{"availability": "tick:availability", "news": "tick:news", "player-profiles": "tick:profiles", "schedule-sync": "tick:schedule"}
	sched := scheduler.New(log)
	if len(defs) != 1+len(beats) || len(beats) != len(ingress.Sources) {
		t.Fatalf("%d jobs", len(defs))
	}
	for _, def := range defs {
		before := was[def.Name]
		if def.Schedule != before.Schedule || def.WithSeconds != before.WithSeconds || !def.Singleton || len(def.On) != 0 {
			t.Errorf("%s = %+v, was %+v", def.Name, def, before)
		}
		if def.Name == "live-stats" {
			if live := def.Task.(*task.TriggerTask); live.Then == nil || def.Rest == nil || live.Name() != before.Task.Name() {
				t.Errorf("live-stats = %+v", def)
			}
		} else if def.Task.Name() != beats[def.Name] || def.Timeout <= 0 {
			t.Errorf("%s: %s with %s", def.Name, def.Task.Name(), def.Timeout)
		}
		if err := sched.Register(def); err != nil {
			t.Error(err)
		}
	}
	if events := sched.EventJobs(); len(events) != 0 {
		t.Errorf("jobs that take events: %v", events)
	}
}

// A beat is sent until Restate takes it, with the time it was for. The read it sets off
// is the flows' to report; a beat that never got in is reported here.
func TestABeat(t *testing.T) {
	var mu sync.Mutex
	refusals, sent := 2, []dataplatform.Tick{}
	restate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path != "/Source/profiles/tick/send" || r.Header.Get(ingress.CommandHeader) !=
			ingress.SignCommand("test-token", dataplatform.SourceObject, "profiles", dataplatform.SourceTickCommand, body) {
			t.Errorf("sent %s %v %s", r.URL, r.Header, body)
		}
		var beat dataplatform.Tick
		if err := json.Unmarshal(body, &beat); err != nil {
			t.Error(err)
		}
		sent = append(sent, beat)
		if refusals > 0 {
			refusals--
			http.Error(w, "no such service", http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer restate.Close()
	reports := make(chan reporter.RunReport, 10)
	platform := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var run reporter.RunReport
		_ = json.NewDecoder(r.Body).Decode(&run)
		reports <- run
	}))
	defer platform.Close()
	beat := sourceTick{flows: ingress.New(restate.URL, "test-token"), source: ingress.SourceProfiles, name: "player-profiles", log: zerolog.Nop(),
		rep: reporter.New(platform.URL, "test-token", zerolog.Nop()), retry: time.Millisecond}

	if err := beat.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 3 || time.Since(sent[0].At) > time.Minute || !sent[2].At.Equal(sent[0].At) {
		t.Fatalf("sent %v, want one beat three times", sent)
	}
	mu.Lock()
	refusals = 1000
	mu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if err := beat.Run(ctx); err == nil {
		t.Fatal("a beat nobody took is a success")
	}
	select {
	case run := <-reports: // the first one reported, so the beat that got in wasn't
		if run.JobName != "player-profiles" || run.Result != "failure" || run.Attempts < 2 || run.ErrorMessage == nil {
			t.Fatalf("reported %+v", run)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("not reported")
	}
}

// A poke names the kinds of write that came. The run it starts is the flows' to
// report; one Restate didn't take is reported here, and fails the job, so that its
// events are sent again.
func TestAnEnginePoke(t *testing.T) {
	var mu sync.Mutex
	status := http.StatusAccepted
	var pokes, reports []string
	restate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		pokes = append(pokes, r.URL.Path+" "+string(body)+r.Header.Get("idempotency-key"))
		w.WriteHeader(status)
	}))
	defer restate.Close()
	platform := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var run reporter.RunReport
		_ = json.NewDecoder(r.Body).Decode(&run)
		mu.Lock()
		defer mu.Unlock()
		reports = append(reports, run.JobName+" "+run.Result)
	}))
	defer platform.Close()
	poke := enginePoke{flows: ingress.New(restate.URL, "test-token"), name: "engine-rerun", log: zerolog.Nop(),
		rep: reporter.New(platform.URL, "test-token", zerolog.Nop())}

	ctx := task.WithEvents(context.Background(), []task.Event{{ID: 1, Kind: "verdict.changed"}, {ID: 2, Kind: "note.changed"}, {ID: 3, Kind: "verdict.changed"}})
	if err := poke.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if len(pokes) != 1 || pokes[0] != `/Engine/nba/poke/send {"why":"note.changed, verdict.changed"}` {
		t.Fatalf("sent %q", pokes)
	}
	mu.Lock()
	status = http.StatusBadGateway
	mu.Unlock()
	if err := poke.Run(ctx); err == nil {
		t.Fatal("a poke Restate refused is a success")
	}
	for range 200 {
		mu.Lock()
		got := len(reports)
		mu.Unlock()
		if got > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(reports) != 1 || reports[0] != "engine-rerun failure" {
		t.Fatalf("reported %q", reports)
	}
}

// apiJobs are the jobs that call the backend API.
var apiJobs = []string{"dime-checkins", "question-retention", "dime-events", "late-scratch"}

// Without the features service's or the backend API's address their jobs are
// left out, and every other job is as before.
func TestRegisterAllWithoutTargets(t *testing.T) {
	log := zerolog.New(io.Discard)
	cfg := &config.Config{DataPlatformURL: "http://data.test", RequestTimeout: time.Second}
	client := pipeline.NewClient(cfg, log)
	rep := reporter.New(cfg.DataPlatformURL, "", log)
	for _, c := range []struct {
		targets Targets
		absent  []string
	}{
		{Targets{}, append([]string{"engine-rerun"}, apiJobs...)},
		{Targets{API: client.WithTarget("http://api.test", "t")}, []string{"engine-rerun"}},
		{Targets{Features: client.WithTarget("http://features.test", "t")}, apiJobs},
	} {
		defs := RegisterAll(client, c.targets, rep, log)
		if len(defs) != len(expected)-len(c.absent) {
			t.Fatalf("%+v: got %d jobs, want %d", c.targets, len(defs), len(expected)-len(c.absent))
		}
		for _, def := range defs {
			for _, name := range c.absent {
				if def.Name == name {
					t.Fatalf("%s registered without its service's address", name)
				}
			}
		}
	}
}

// TestOnlyLiveStatsAnswersAreHandedOn: each live-stats answer goes on (to the
// live wire, the plays reader and the night's object), and no other job's does.
func TestOnlyLiveStatsAnswersAreHandedOn(t *testing.T) {
	log := zerolog.New(io.Discard)
	cfg := &config.Config{DataPlatformURL: "http://data.test", PipelineAuth: "test-token", RequestTimeout: time.Second}
	client := pipeline.NewClient(cfg, log)
	rep := reporter.New(cfg.DataPlatformURL, cfg.PipelineAuth, log)

	var got []string
	defs := RegisterAll(client, Targets{Live: func(a string) { got = append(got, a) }}, rep, log)
	fed := 0
	for _, def := range defs {
		tt, ok := def.Task.(*task.TriggerTask)
		if !ok || tt.Then == nil {
			continue
		}
		fed++
		if def.Name != "live-stats" {
			t.Errorf("%s hands its answers on", def.Name)
		}
		tt.Then("answer")
	}
	if fed != 1 || len(got) != 1 || got[0] != "answer" {
		t.Fatalf("live-stats fed %d, got %q", fed, got)
	}

	for _, def := range RegisterAll(client, Targets{}, rep, log) {
		if tt, ok := def.Task.(*task.TriggerTask); ok && tt.Then != nil {
			t.Errorf("%s has a Then with nobody to take it", def.Name)
		}
	}
}

// TestOnlyLiveStatsRests: live-stats rests on a quiet answer (every 15 s with
// no game on, every 5 s while one is), through its own task; no other job
// rests.
func TestOnlyLiveStatsRests(t *testing.T) {
	for _, def := range testRegistry(t) {
		tt, _ := def.Task.(*task.TriggerTask)
		if def.Name != "live-stats" {
			if def.Rest != nil || (tt != nil && tt.Quiet != nil) {
				t.Errorf("%s rests", def.Name)
			}
			continue
		}
		if def.Rest == nil || tt == nil || tt.Quiet == nil || tt.QuietEvery != 15*time.Second {
			t.Fatalf("live-stats: Rest set %v, quiet every %v; want a rest of 15 s on a quiet answer", def.Rest != nil, tt.QuietEvery)
		}
		// Rest is the task's own: a task that has not answered quiet does not rest.
		if def.Rest(time.Now()) {
			t.Error("live-stats rests before any answer")
		}
	}
}
