package flows

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gofer/internal/ingress"
	"gofer/internal/reporter"

	"github.com/court-vision/typestry/go/backend"
	"github.com/court-vision/typestry/go/dataplatform"
	restate "github.com/restatedev/sdk-go"
	"github.com/rs/zerolog"
)

const wemby = 5104157 // Victor Wembanyama's ESPN id

func scheduleCmd(team backend.TeamID, in time.Duration) backend.SchedulePickup {
	addTeam := "SA"
	return backend.SchedulePickup{UserID: 11, TeamID: team, AddPlayerID: wemby, AddName: "Victor Wembanyama", AddTeam: &addTeam,
		ScoringPeriodID: 62, NBADate: "2026-12-22", NotBeforeAt: time.Now().UTC().Add(in)}
}

func TestAStepSendsTheTokenAndReadsTheAnswer(t *testing.T) {
	fake := newFakeBackend("tok")
	srv := httptest.NewServer(fake)
	defer srv.Close()
	b := NewBackend(srv.URL+"/", "tok", nil)

	got, err := b.WritePickup(context.Background(), "41", scheduleCmd(21, time.Hour))
	if err != nil || got.Outcome != backend.PickupOutcomeStored || rowOf(got).ID != "41" || got.DueAt == nil {
		t.Fatalf("write = %+v, %v", got, err)
	}
	got, err = b.CancelPickup(context.Background(), "41", backend.CancelPickup{TeamID: 99})
	if err != nil || got.Outcome != backend.PickupOutcomeNotFound || got.DueAt != nil {
		t.Fatalf("another team's cancel = %+v, %v", got, err)
	}
	got, err = b.AttemptPickup(context.Background(), "41")
	if err != nil || got.Outcome != backend.PickupOutcomeWaiting {
		t.Fatalf("attempt before it is due = %+v, %v", got, err)
	}
	if calls := fake.callsFor("41"); len(calls) != 3 {
		t.Fatalf("calls = %v", calls)
	}
}

// Each object serves every command our services send it, and what the flows send
// each other: no more and no fewer, since registration waits for exactly these.
// Without the data platform's and the engine's addresses the game nights' four aren't
// there, nor is their list of timers asked for. The sources' four come with
// SOURCES_IN_FLOWS on top of those, and the leagues with LEAGUES_IN_FLOWS.
func TestTheObjectsServeTheirCommands(t *testing.T) {
	cfg := Config{BackendURL: "http://backend", Token: "tok"}
	team := []string{"Account", "Ask", "Lane", "Pickup", "Timers"}
	for _, c := range []struct {
		platform, features string
		sources, leagues   bool
		want               []string
		lists              []string
	}{
		{"", "", false, false, team, []string{"rows"}},
		{"http://data", "", true, true, team, []string{"rows"}},
		{"", "http://features", true, true, team, []string{"rows"}},
		{"http://data", "http://features", false, false, []string{"Account", "Ask", "Calendar", "Engine", "Lane", "Morning", "Night", "Pickup", "Timers"},
			[]string{"rows", "game-nights"}},
		{"http://data", "http://features", false, true, []string{"Account", "Ask", "Calendar", "Engine", "Lane", "League", "Morning", "Night", "Pickup",
			"Timers"}, []string{"rows", "game-nights"}},
		{"http://data", "http://features", true, false, []string{"Account", "Ask", "Calendar", "Engine", "Lane", "LateScratch", "Morning", "NewsReader",
			"Night", "Pickup", "Source", "Team", "Timers"}, []string{"rows", "game-nights"}},
	} {
		cfg.DataPlatformURL, cfg.FeaturesURL, cfg.Sources, cfg.Leagues = c.platform, c.features, c.sources, c.leagues
		services := Connect(cfg, zerolog.Nop())
		if got := slices.Sorted(maps.Keys(services.Handlers())); !slices.Equal(got, c.want) {
			t.Fatalf("%+v: registers %v, want %v", c, got, c.want)
		}
		var served []string
		for _, def := range services.Objects() {
			served = append(served, def.Name())
			handlers := slices.Sorted(maps.Keys(def.Handlers()))
			if want := services.Handlers()[def.Name()]; !slices.Equal(handlers, slices.Sorted(slices.Values(want))) {
				t.Fatalf("%s serves %v, want %v", def.Name(), handlers, want)
			}
		}
		if slices.Sort(served); !slices.Equal(served, c.want) {
			t.Fatalf("%+v: serves %v, want %v", c, served, c.want)
		}
		if got := services.TimerLists(); !slices.Equal(got, c.lists) {
			t.Fatalf("%+v: restores %v, want %v", c, got, c.lists)
		}
	}
}

// A time for an object goes where that object is served, and one that isn't there because of a
// setting is told apart from one this build has never heard of.
func TestATimeGoesToWhatIsServed(t *testing.T) {
	off, nights, sources, all := Serving{}, Serving{GameNights: true}, Serving{GameNights: true, Sources: true},
		Serving{GameNights: true, Sources: true, Leagues: true}
	for _, c := range []struct {
		object, key string
		by          []Serving // who takes it
		unknown     bool
	}{
		{"Pickup", "41", []Serving{off, nights, sources, all}, false},
		{"Lane", "21", []Serving{off, nights, sources, all}, false},
		{"Ask", "21", []Serving{off, nights, sources, all}, false},
		{"Night", "2026-12-25", []Serving{nights, sources, all}, false},
		{"Morning", "2026-12-25", []Serving{nights, sources, all}, false},
		{"Calendar", "day-turn", []Serving{nights, sources, all}, false},
		{"Calendar", "question-retention", []Serving{nights, sources, all}, false},
		{"Calendar", "pre-game", []Serving{sources, all}, false},
		{"Source", "availability", []Serving{sources, all}, false},
		{"NewsReader", "nba", []Serving{sources, all}, false},
		{"Team", "21", []Serving{sources, all}, false},
		{"League", "3", []Serving{all}, false},
		{"Season", "2027", nil, true},
	} {
		for _, serving := range []Serving{off, nights, sources, all} {
			served, known := serving.takes(c.object, c.key)
			if served != slices.Contains(c.by, serving) || known == c.unknown {
				t.Errorf("%s %s with %+v: served %v, known %v", c.object, c.key, serving, served, known)
			}
		}
	}
}

// What a run of a job came to goes to the data platform under the job's name; the
// steps of a command, reading the timers and asking about a league are nobody's job.
func TestAStepThatIsAJobsRunIsReported(t *testing.T) {
	platform, others := newFakeBackend("tok"), newFakeBackend("tok")
	here, there := httptest.NewServer(platform), httptest.NewServer(others)
	defer here.Close()
	defer there.Close()
	platform.answers(jobRuns, struct{}{})
	services := Connect(Config{BackendURL: there.URL, Token: "tok", DataPlatformURL: here.URL + "/", FeaturesURL: there.URL,
		FeaturesToken: "tok"}, zerolog.Nop())
	ctx, look := context.Background(), dataplatform.Look{}

	platform.answers(dataplatform.LookAtNightPath("2026-12-22"), dataplatform.LookAnswer{Did: "stored the game logs"})
	platform.answers(dataplatform.LookAtMorningPath("2026-12-23"), http.StatusBadGateway)
	platform.answers(dataplatform.LookAtCalendarPath("playoffs"), dataplatform.LookAnswer{Did: "nothing yet"})
	platform.answers(dataplatform.KeepNightPricesPath(), dataplatform.NightPricesKept{Kept: 4})
	platform.answers(dataplatform.ReadTimersPath(), dataplatform.Timers{Timers: []dataplatform.Timer{}})
	for _, source := range ingress.Sources {
		platform.answers(dataplatform.LookAtSourcePath(source), dataplatform.LookAnswer{Did: "nothing due"})
	}
	platform.answers(dataplatform.LookAtUnreadNewsPath(), http.StatusServiceUnavailable)
	platform.answers(dataplatform.LookAtLeaguePath("3"), dataplatform.LookAnswer{Did: "nothing has changed"})
	others.answers(backend.AnswerLateScratchPath(), backend.ScratchAnswer{Outcome: backend.ScratchOutcomeAnswered})
	others.answers(backend.LookAtTeamPath("7"), backend.TeamAnswer{Did: "nothing due"})
	others.answers(backend.SaveSettingsPath("11"), backend.SettingsAnswer{Outcome: backend.SettingsOutcomeSaved})
	others.answers("/v1/rerun", bare(`{"refreshed":{"outcome":"rerun","players":3}}`))
	others.answers(backend.DecideLanesPath("7"), backend.LaneAnswer{Outcome: backend.LaneOutcomeLooked})
	others.answers(backend.RunAsksPath("7"), backend.AskAnswer{Outcome: backend.AskOutcomeLooked})
	others.answers(backend.RedactOldQuestionsPath(), backend.RetentionAnswer{Redacted: 1, DueAt: time.Now()})
	others.answers(backend.StoreAskPath("7"), backend.AskAnswer{Outcome: backend.AskOutcomeStored})

	_, _ = services.DataPlatform.LookAtNight(ctx, "2026-12-22", look)
	_, _ = services.DataPlatform.LookAtMorning(ctx, "2026-12-23", look)
	_, _ = services.DataPlatform.LookAtCalendar(ctx, "playoffs", look)
	_, _ = services.DataPlatform.KeepNightPrices(ctx)
	_, _ = services.DataPlatform.ReadTimers(ctx)
	if ran, err := services.Features.Rerun(ctx); err != nil || !ran.NewPrices {
		t.Fatalf("rerun = %+v, %v", ran, err)
	}
	_, _ = services.Backend.AttemptPickup(ctx, "41")
	_, _ = services.Backend.DecideLanes(ctx, "7")
	_, _ = services.Backend.RunAsks(ctx, "7")
	_, _ = services.Backend.RedactOldQuestions(ctx)
	_, _ = services.Backend.StoreAsk(ctx, "7", backend.ScheduleAsk{})
	for _, source := range ingress.Sources {
		if _, err := services.DataPlatform.LookAtSource(ctx, source, look); err != nil {
			t.Fatal(err)
		}
	}
	_, _ = services.DataPlatform.LookAtUnreadNews(ctx, look)
	if _, err := services.DataPlatform.LookAtLeague(ctx, "3", look); err != nil {
		t.Fatal(err)
	}
	_, _ = services.Backend.AnswerLateScratch(ctx, backend.ScratchedPlayer{})
	_, _ = services.Backend.LookAtTeam(ctx, "7", backend.LookAtTeam{})
	if _, err := services.Backend.SaveSettings(ctx, "11", backend.SaveSettings{GoodUntil: time.Now().Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}

	want := map[string]string{"post-game": "success 200", "daily-rankings": "failure 502", "playoffs": "success 200",
		"night-prices": "success 200", "engine-rerun": "success 200", "scheduled-pickups": "success 200", "stream-lanes": "success 200",
		"dime-asks": "success 200", "question-retention": "success 200", "availability": "success 200", "news": "success 200",
		"player-profiles": "success 200", "schedule-sync": "success 200", "news-claims": "failure 503", "late-scratch": "success 200",
		"dime-checkins": "success 200"}
	var got map[string]string
	for range 100 {
		if got = reported(t, platform); len(got) == len(want) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !maps.Equal(got, want) {
		t.Fatalf("reported %v\nwant %v", got, want)
	}
	time.Sleep(50 * time.Millisecond)
	if n := len(platform.askedOf(jobRuns)); n != len(want) {
		t.Fatalf("%d reports, want %d", n, len(want))
	}
}

// An answer that can't be read is a run that failed: tried again by the flow, and
// reported as one, or a job that never gets an answer would look well.
func TestAnAnswerThatCantBeReadIsAFailedRun(t *testing.T) {
	platform := newFakeBackend("tok")
	srv := httptest.NewServer(platform)
	defer srv.Close()
	services := Connect(Config{BackendURL: srv.URL, Token: "tok", DataPlatformURL: srv.URL, FeaturesURL: srv.URL, FeaturesToken: "tok"}, zerolog.Nop())
	platform.answers(jobRuns, struct{}{})
	platform.answers(dataplatform.LookAtNightPath("2026-12-22"), nil) // {"data": null}
	platform.answers(dataplatform.LookAtMorningPath("2026-12-23"), bare("<html>"))
	platform.answers("/v1/rerun", cutOff(`{"refreshed":`))

	if _, err := services.DataPlatform.LookAtNight(t.Context(), "2026-12-22", dataplatform.Look{}); err == nil || restate.IsTerminalError(err) {
		t.Fatalf("no data = %v", err)
	}
	if _, err := services.DataPlatform.LookAtMorning(t.Context(), "2026-12-23", dataplatform.Look{}); err == nil || restate.IsTerminalError(err) {
		t.Fatalf("not json = %v", err)
	}
	if _, err := services.Features.Rerun(t.Context()); err == nil || restate.IsTerminalError(err) {
		t.Fatalf("an answer cut off = %v", err)
	}
	want := map[string]string{"post-game": "failure 200", "daily-rankings": "failure 200", "engine-rerun": "failure 0"}
	waitUntil(t, "the reports", func() bool { return len(reported(t, platform)) == len(want) })
	if got := reported(t, platform); !maps.Equal(got, want) {
		t.Fatalf("reported %v, want %v", got, want)
	}
}

// monitored answers for the outside monitor's host, and passes everything else on.
type monitored struct {
	pings atomic.Int32
	next  http.RoundTripper
}

func (m *monitored) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != "uptime.test" {
		return m.next.RoundTrip(r)
	}
	m.pings.Add(1)
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Header: http.Header{}, Request: r}, nil
}

// The outside monitor hears of a source that was read, once the data platform has the
// report of it: the clock's beat is behind it. A read that failed, and work that no beat
// asked for, are reported and no more.
func TestASourceThatWasReadPingsTheHeartbeat(t *testing.T) {
	monitor := &monitored{next: http.DefaultTransport}
	http.DefaultTransport = monitor
	t.Cleanup(func() { http.DefaultTransport = monitor.next })
	platform := newFakeBackend("tok")
	srv := httptest.NewServer(platform)
	defer srv.Close()
	cfg := Config{BackendURL: srv.URL, Token: "tok", DataPlatformURL: srv.URL, FeaturesURL: srv.URL, FeaturesToken: "tok", Sources: true,
		HeartbeatURL: "https://uptime.test/ping/secret"}
	platform.answers(jobRuns, struct{}{})
	platform.answers(dataplatform.LookAtNightPath("2026-12-22"), dataplatform.LookAnswer{Did: "stored the game logs"})
	news, availability := dataplatform.LookAtSourcePath(ingress.SourceNews), dataplatform.LookAtSourcePath(ingress.SourceAvailability)
	platform.answers(news, http.StatusBadGateway)
	platform.answers(availability, dataplatform.LookAnswer{Did: "nothing due"})
	runs := func() int { return len(platform.askedOf(jobRuns)) }

	services := Connect(cfg, zerolog.Nop())
	_, _ = services.DataPlatform.LookAtNight(t.Context(), "2026-12-22", dataplatform.Look{})
	_, _ = services.DataPlatform.LookAtSource(t.Context(), ingress.SourceNews, dataplatform.Look{})
	waitUntil(t, "both reported", func() bool { return runs() == 2 })
	time.Sleep(50 * time.Millisecond)
	if n := monitor.pings.Load(); n != 0 {
		t.Fatalf("%d pings, want none", n)
	}
	_, _ = services.DataPlatform.LookAtSource(t.Context(), ingress.SourceAvailability, dataplatform.Look{})
	waitUntil(t, "the monitor pinged", func() bool { return monitor.pings.Load() == 1 })

	var logs bytes.Buffer
	cfg.HeartbeatURL = "http://uptime.test/ping/secret" // the URL is a credential
	services = Connect(cfg, zerolog.New(&logs))
	_, _ = services.DataPlatform.LookAtSource(t.Context(), ingress.SourceAvailability, dataplatform.Look{})
	waitUntil(t, "that one reported", func() bool { return runs() == 4 })
	time.Sleep(50 * time.Millisecond)
	if n := monitor.pings.Load(); n != 1 || !strings.Contains(logs.String(), "heartbeat_off") || strings.Contains(logs.String(), "secret") {
		t.Fatalf("%d pings, log %q", n, logs.String())
	}
}

const jobRuns = "/v1/internal/cron/job-runs"

// reported is each job the data platform heard of, and how its last run went.
func reported(t *testing.T, platform *fakeBackend) map[string]string {
	t.Helper()
	jobs := map[string]string{}
	for _, body := range platform.askedOf(jobRuns) {
		var run reporter.RunReport
		if err := json.Unmarshal([]byte(body), &run); err != nil {
			t.Fatal(err)
		}
		status := 0 // the call was cut off
		if run.HTTPStatus != nil {
			status = *run.HTTPStatus
		}
		jobs[run.JobName] = fmt.Sprintf("%s %d", run.Result, status)
	}
	return jobs
}

// The engine's answer isn't in the services' envelope, and only a new state is new prices.
func TestARerunsAnswer(t *testing.T) {
	engine := newFakeBackend("features")
	srv := httptest.NewServer(engine)
	defer srv.Close()
	f := NewFeatures(srv.URL, "features", nil)
	for said, prices := range map[string]bool{`{"refreshed":{"outcome":"morning"}}`: true, `{"refreshed":{"outcome":"unchanged"}}`: false,
		`{"skipped":"engine off","events":0}`: false} {
		engine.answers("/v1/rerun", bare(said))
		if ran, err := f.Rerun(context.Background()); err != nil || ran.NewPrices != prices || ran.Said != said {
			t.Fatalf("%s = %+v, %v", said, ran, err)
		}
	}
	engine.answers("/v1/rerun", http.StatusServiceUnavailable)
	if _, err := f.Rerun(context.Background()); err == nil {
		t.Fatal("an engine that can't read its tables is not a run")
	}
}

func TestTheNextLookIsFurtherOutEachTimeInARow(t *testing.T) {
	var usual Retry
	for missed, want := range map[int]time.Duration{0: 30 * time.Second, 1: time.Minute, 3: 4 * time.Minute, 4: 5 * time.Minute, 1000: 5 * time.Minute} {
		if got := usual.after(missed); got != want {
			t.Errorf("after %d missed: %s, want %s", missed, got, want)
		}
	}
	if got := (Timers{}).timer().retry.after(9); got != 5*time.Minute {
		t.Errorf("the timers' list is asked for again after %s at most", got)
	}
}

func TestARefusalIsTerminalAndAnOutageIsRetried(t *testing.T) {
	status := http.StatusUnauthorized
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"nope"}`, status)
	}))
	defer srv.Close()
	b := NewBackend(srv.URL, "wrong", nil)

	_, err := b.AttemptPickup(context.Background(), "41")
	if !restate.IsTerminalError(err) || restate.AsTerminalError(err).Code() != 401 {
		t.Fatalf("401 = %v (terminal %v)", err, restate.IsTerminalError(err))
	}
	for _, status = range []int{http.StatusInternalServerError, http.StatusBadGateway, http.StatusTooManyRequests} {
		if _, err := b.AttemptPickup(context.Background(), "41"); err == nil || restate.IsTerminalError(err) {
			t.Fatalf("%d should be retried: %v", status, err)
		}
	}
}

func TestAnUnreadableAnswerIsRetried(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":"success","data":null}`))
	}))
	defer srv.Close()
	if _, err := NewBackend(srv.URL, "t", nil).AttemptPickup(context.Background(), "41"); err == nil || restate.IsTerminalError(err) {
		t.Fatalf("got %v", err)
	}
}
