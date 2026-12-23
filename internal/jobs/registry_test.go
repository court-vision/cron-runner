package jobs

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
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

// testRegistry builds the registry the same way cmd/clock does, with clients
// that never leave the process (nothing is triggered — only definitions are
// inspected). live gets the live-stats answers.
func testRegistry(live func(string)) []scheduler.JobDef {
	log := zerolog.New(io.Discard)
	cfg := &config.Config{DataPlatformURL: "http://data.test", PipelineAuth: "test-token", RequestTimeout: time.Second}
	return RegisterAll(pipeline.NewClient(cfg, log), ingress.New("http://restate.test", "test-token"), live,
		reporter.New(cfg.DataPlatformURL, cfg.PipelineAuth, log), log)
}

// expected mirrors the registry one-for-one. Update it deliberately when a
// schedule changes — the point of this table is to make such edits visible.
var expected = []struct {
	name        string
	schedule    string
	withSeconds bool
	timeout     time.Duration
	task        string
}{
	{"live-stats", "*/5 * 16-23,0-7 * * *", true, 0, "trigger:/v1/internal/pipelines/live-stats"},
	{"schedule-sync", "0 12 * * 1", false, time.Hour, "tick:schedule"},
	{"player-profiles", "55 10 * * *", false, time.Hour, "tick:profiles"},
	{"availability", "*/2 * * * *", false, 90 * time.Second, "tick:availability"},
	{"news", "*/5 * * * *", false, 4 * time.Minute, "tick:news"},
}

// Each definition is registered into a real Scheduler too. gocron validates the
// crontab (with the right seconds flag) inside NewJob, so a bad expression surfaces
// here instead of at boot.
func TestRegisterAllDefinitions(t *testing.T) {
	defs := testRegistry(nil)
	if len(defs) != len(expected) {
		t.Fatalf("expected %d jobs, got %d", len(expected), len(defs))
	}
	sched := scheduler.New(zerolog.New(io.Discard))
	var beats []string
	for i, want := range expected {
		got := defs[i]
		if got.Name != want.name || got.Schedule != want.schedule || got.WithSeconds != want.withSeconds || !got.Singleton ||
			got.Timeout != want.timeout || got.Task.Name() != want.task {
			t.Errorf("job %d = %+v (%s), want %+v", i, got, got.Task.Name(), want)
		}
		switch job := got.Task.(type) {
		case *task.TriggerTask:
			if job.ReportName() != want.name || job.Client == nil || job.Reporter == nil {
				t.Errorf("%s: reports as %q, with client %v and reporter %v", want.name, job.ReportName(), job.Client, job.Reporter)
			}
		case sourceTick:
			beats = append(beats, job.source)
			if job.name != want.name || job.flows == nil || job.rep == nil {
				t.Errorf("%s: %+v", want.name, job)
			}
		default:
			t.Errorf("%s: task is %T", want.name, got.Task)
		}
		if err := sched.Register(got); err != nil {
			t.Errorf("%s: register failed for %q: %v", got.Name, got.Schedule, err)
		}
	}
	if slices.Sort(beats); !slices.Equal(beats, slices.Sorted(slices.Values(ingress.Sources))) {
		t.Errorf("beats for %v, want one for each of %v", beats, ingress.Sources)
	}
}

// TestScheduleNextFire pins the UTC semantics of each expression using the
// same parser gocron uses at runtime. Instants sit on window edges so an
// off-by-one-hour edit fails loudly.
func TestScheduleNextFire(t *testing.T) {
	byName := make(map[string]scheduler.JobDef)
	for _, def := range testRegistry(nil) {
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

// Each live-stats answer goes on (to the live wire, the plays reader and the night's
// object), and the job rests on a quiet one: every 15 s with no game on, every 5 s
// while one is. No other job rests.
func TestLiveStatsAnswersAreHandedOnAndRestIt(t *testing.T) {
	var got []string
	for _, def := range testRegistry(func(a string) { got = append(got, a) }) {
		if def.Name != "live-stats" {
			if def.Rest != nil {
				t.Errorf("%s rests", def.Name)
			}
			continue
		}
		stats := def.Task.(*task.TriggerTask)
		if stats.Then("answer"); !slices.Equal(got, []string{"answer"}) {
			t.Errorf("handed on %q", got)
		}
		if def.Rest == nil || stats.Quiet == nil || stats.QuietEvery != 15*time.Second {
			t.Fatalf("live-stats: Rest set %v, quiet every %v; want a rest of 15 s on a quiet answer", def.Rest != nil, stats.QuietEvery)
		}
		// Rest is the task's own: a task that has not answered quiet does not rest.
		if def.Rest(time.Now()) {
			t.Error("live-stats rests before any answer")
		}
	}
}
