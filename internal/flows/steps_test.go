package flows

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/court-vision/typestry/go/backend"
	restate "github.com/restatedev/sdk-go"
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
	b := NewBackend(srv.URL+"/", "tok")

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

// Each object serves every command the backend sends it, and what the flows send
// each other: no more and no fewer, since registration waits for exactly these.
func TestTheObjectsServeTheBackendsCommands(t *testing.T) {
	objects := Objects(NewBackend("http://backend", "tok"))
	if len(objects) != len(Handlers()) {
		t.Fatalf("%d objects served, %d registered", len(objects), len(Handlers()))
	}
	for _, def := range objects {
		served := slices.Sorted(maps.Keys(def.Handlers()))
		if want := Handlers()[def.Name()]; !slices.Equal(served, slices.Sorted(slices.Values(want))) {
			t.Fatalf("%s serves %v, want %v", def.Name(), served, want)
		}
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
	b := NewBackend(srv.URL, "wrong")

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
	if _, err := NewBackend(srv.URL, "t").AttemptPickup(context.Background(), "41"); err == nil || restate.IsTerminalError(err) {
		t.Fatalf("got %v", err)
	}
}
