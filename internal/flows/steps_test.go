package flows

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	restate "github.com/restatedev/sdk-go"
)

const wemby = 5104157 // Victor Wembanyama's ESPN id

func scheduleCmd(team int, in time.Duration) SchedulePickup {
	addTeam := "SA"
	return SchedulePickup{UserID: 11, TeamID: team, AddPlayerID: wemby, AddName: "Victor Wembanyama", AddTeam: &addTeam,
		ScoringPeriodID: 62, NBADate: "2026-12-22", NotBeforeAt: time.Now().UTC().Add(in)}
}

func TestAStepSendsTheTokenAndReadsTheAnswer(t *testing.T) {
	fake := newFakeBackend("tok")
	srv := httptest.NewServer(fake)
	defer srv.Close()
	b := NewBackend(srv.URL+"/", "tok")

	got, err := b.WritePickup(context.Background(), "41", scheduleCmd(21, time.Hour))
	if err != nil || got.Outcome != Stored || got.Pickup["id"] != "41" || got.DueAt == nil {
		t.Fatalf("write = %+v, %v", got, err)
	}
	got, err = b.CancelPickup(context.Background(), "41", 99)
	if err != nil || got.Outcome != "not_found" || got.DueAt != nil {
		t.Fatalf("another team's cancel = %+v, %v", got, err)
	}
	got, err = b.AttemptPickup(context.Background(), "41")
	if err != nil || got.Outcome != "waiting" {
		t.Fatalf("attempt before it is due = %+v, %v", got, err)
	}
	if calls := fake.callsFor("41"); len(calls) != 3 {
		t.Fatalf("calls = %v", calls)
	}
}

func TestTheCommandIsSentInTheBackendsFieldNames(t *testing.T) {
	raw, _ := json.Marshal(scheduleCmd(21, time.Hour))
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	for _, key := range []string{"user_id", "team_id", "add_player_id", "add_name", "add_team", "scoring_period_id",
		"nba_date", "not_before_at", "made_by_autopilot"} {
		if _, ok := m[key]; !ok {
			t.Errorf("missing %s in %s", key, raw)
		}
	}
	for _, key := range []string{"drop_player_id", "deadline_at"} {
		if _, ok := m[key]; ok {
			t.Errorf("%s sent though unset: the backend's default should hold", key)
		}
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
