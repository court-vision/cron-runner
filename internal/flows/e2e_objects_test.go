package flows

// The Lane, Ask and Timers objects end to end (e2e_test.go starts Restate and
// serves them). The backend's answers are scripted per route: what each object
// does follows from what a step says is due.

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strconv"
	"testing"
	"time"

	"gofer/internal/ingress"

	"github.com/court-vision/typestry/go/backend"
	"github.com/rs/zerolog"
)

func soon(in time.Duration) *time.Time {
	at := time.Now().UTC().Add(in)
	return &at
}

func laneAnswer(outcome backend.LaneOutcome, due *time.Time, timed []backend.PickupTimer, dropped ...backend.PickupID) backend.LaneAnswer {
	return backend.LaneAnswer{Outcome: outcome, Lane: json.RawMessage(`{"id":1,"value":40.50}`), DueAt: due, Timed: timed, Dropped: dropped}
}

func startCmd(team backend.TeamID) backend.StartLane {
	return backend.StartLane{LaneID: 1, UserID: 11, TeamID: team, HolderPlayerID: 4594268, HolderName: "Anthony Edwards",
		StartPeriod: 64, StartDate: "2026-12-23", EndPeriod: 70, EndDate: "2026-12-29", FirstDecisionAt: time.Now().UTC(),
		Notify: backend.LaneNotifyEmail, Projection: json.RawMessage(`{"gain":4.0}`), Others: []backend.LanePlan{},
		GoodUntil: time.Now().UTC().Add(13 * time.Second)}
}

// dueIn is how far off the time in an object's state is (0: it has none).
func dueIn(state map[string]string) time.Duration {
	at, err := time.Parse(`"`+time.RFC3339+`"`, state["due_at"])
	if err != nil || state["timer"] == "" {
		return 0
	}
	return time.Until(at)
}

func teamID() (string, backend.TeamID) {
	key := newID()
	id, _ := strconv.Atoi(key)
	return key, backend.TeamID(id)
}

func laneEndToEnd(t *testing.T, fake *fakeBackend) {
	state := func(key string) map[string]string { return stateOf(t, backend.LaneObject, key) }

	t.Run("started, decided at its time, its pickup timed and made", func(t *testing.T) {
		key, team := teamID()
		pickup := newID()
		number, _ := strconv.Atoi(pickup)
		pickupDue := time.Now().Add(3 * time.Second)
		// The decision's step stored the pickup: the Pickup object hears of it from the lane's flow.
		fake.store(pickup, int(team), pickupDue)
		timed := []backend.PickupTimer{{PickupID: backend.PickupID(number), DueAt: pickupDue}}
		fake.answers(backend.StartLanePath(key), laneAnswer(backend.LaneOutcomeStored, soon(time.Second), nil))
		fake.answers(backend.DecideLanesPath(key), laneAnswer(backend.LaneOutcomeLooked, soon(time.Hour), timed))

		got := callOn[backend.LaneAnswer](t, backend.LaneObject, key, backend.LaneStartCommand, startCmd(team), "lane-"+key)
		if got.Outcome != backend.LaneOutcomeStored || string(got.Lane) != `{"id":1,"value":40.50}` {
			t.Fatalf("start = %+v (the lane passed on as it came: %s)", got, got.Lane)
		}
		waitUntil(t, "the decision made", func() bool { return len(fake.askedOf(backend.DecideLanesPath(key))) == 1 })
		waitUntil(t, "the pickup made at its time", func() bool { return fake.status(pickup) == "executed" })
		if got := fake.callsFor(pickup); !reflect.DeepEqual(got, []string{"attempt"}) {
			t.Fatalf("the pickup's calls = %v", got)
		}
		waitUntil(t, "the next decision timed", func() bool { return state(key)["timer"] != "" })
		if at, _ := time.Parse(`"`+time.RFC3339+`"`, state(key)["due_at"]); time.Until(at) < 50*time.Minute {
			t.Fatalf("due_at = %s", state(key)["due_at"])
		}
	})

	t.Run("a pause lets go of its pickup's timer and of the lane's", func(t *testing.T) {
		key, team := teamID()
		pickup := newID()
		number, _ := strconv.Atoi(pickup)
		fake.store(pickup, int(team), time.Now().Add(time.Hour))
		fake.answers(backend.StartLanePath(key), laneAnswer(backend.LaneOutcomeStored, soon(time.Hour),
			[]backend.PickupTimer{{PickupID: backend.PickupID(number), DueAt: *soon(time.Hour)}}))
		fake.answers(backend.ChangeLanePath(key), laneAnswer(backend.LaneOutcomeChanged, nil, nil, backend.PickupID(number)))
		callOn[backend.LaneAnswer](t, backend.LaneObject, key, backend.LaneStartCommand, startCmd(team), "")
		waitUntil(t, "both timers held", func() bool { return state(key)["timer"] != "" && hasTimer(t, pickup) })
		paused := backend.LaneStatusPaused
		got := callOn[backend.LaneAnswer](t, backend.LaneObject, key, backend.LaneChangeCommand,
			backend.ChangeLane{LaneID: 1, TeamID: team, Status: &paused, GoodUntil: *soon(13 * time.Second)}, "")
		if got.Outcome != backend.LaneOutcomeChanged {
			t.Fatalf("change = %+v", got)
		}
		waitUntil(t, "both objects cleared", func() bool { return len(state(key)) == 0 && len(objectState(t, pickup)) == 0 })
	})

	t.Run("a start the backend never answered is looked at again", func(t *testing.T) {
		key, team := teamID()
		fake.answers(backend.StartLanePath(key), http.StatusUnprocessableEntity) // terminal: not tried twice
		fake.answers(backend.DecideLanesPath(key), http.StatusBadGateway, laneAnswer(backend.LaneOutcomeLooked, nil, nil))
		raw, _ := json.Marshal(startCmd(team))
		status, out := sendTo(t, backend.LaneObject, key, backend.LaneStartCommand, raw, "",
			ingress.SignCommand(testToken, backend.LaneObject, key, backend.LaneStartCommand, raw))
		if status == http.StatusOK {
			t.Fatalf("start = %d %s", status, out)
		}
		// Whether the step got in isn't known, so the object looks: once refused, then answered
		waitUntil(t, "two looks", func() bool { return len(fake.askedOf(backend.DecideLanesPath(key))) == 2 })
		waitUntil(t, "the object cleared", func() bool { return len(state(key)) == 0 })
		if got := fake.askedOf(backend.StartLanePath(key)); len(got) != 1 {
			t.Fatalf("the refused start was sent %d times", len(got))
		}
	})

	t.Run("a signature for another object is refused", func(t *testing.T) {
		key, team := teamID()
		raw, _ := json.Marshal(startCmd(team))
		status, _ := sendTo(t, backend.LaneObject, key, backend.LaneStartCommand, raw, "",
			ingress.SignCommand(testToken, backend.AskObject, key, backend.LaneStartCommand, raw))
		if status == http.StatusOK {
			t.Fatal("accepted")
		}
	})
}

func askEndToEnd(t *testing.T, fake *fakeBackend) {
	key, team := teamID()
	answer := func(outcome backend.AskOutcome, due *time.Time) backend.AskAnswer {
		return backend.AskAnswer{Outcome: outcome, DueAt: due}
	}
	state := func() map[string]string { return stateOf(t, backend.AskObject, key) }

	// Stored, due in a second; the look finds a check-in running, so it waits an hour for its end
	fake.answers(backend.StoreAskPath(key), http.StatusBadGateway, answer(backend.AskOutcomeStored, soon(2*time.Second)))
	fake.answers(backend.RunAsksPath(key), answer(backend.AskOutcomeLooked, soon(time.Hour)), answer(backend.AskOutcomeLooked, nil))
	cmd := backend.ScheduleAsk{AskID: 5, UserID: 11, TeamID: team, ConversationID: 7, What: "Start Wemby if he plays",
		DueAt: *soon(2 * time.Second), GoodUntil: *soon(13 * time.Second)}
	got := callOn[backend.AskAnswer](t, backend.AskObject, key, backend.AskScheduleCommand, cmd, "ask-"+key)
	if got.Outcome != backend.AskOutcomeStored || len(fake.askedOf(backend.StoreAskPath(key))) != 2 {
		t.Fatalf("schedule = %+v after %d tries", got, len(fake.askedOf(backend.StoreAskPath(key))))
	}
	waitUntil(t, "the look at its time", func() bool { return len(fake.askedOf(backend.RunAsksPath(key))) == 1 })
	waitUntil(t, "the wait for the check-in", func() bool { return state()["timer"] != "" })

	// The check-in ends: the backend says look, one way
	raw, _ := json.Marshal(backend.Look{Why: "check-in 3 ended"})
	status, out := sendTo(t, backend.AskObject, key, backend.AskLookCommand+"/send", raw, "look-3",
		ingress.SignCommand(testToken, backend.AskObject, key, backend.AskLookCommand, raw))
	if status >= 300 {
		t.Fatalf("look = %d %s", status, out)
	}
	waitUntil(t, "the second look", func() bool { return len(fake.askedOf(backend.RunAsksPath(key))) == 2 })
	waitUntil(t, "the object cleared", func() bool { return len(state()) == 0 })

	fake.answers(backend.CancelAskPath(key), answer(backend.AskOutcomeCancelled, soon(time.Hour)))
	if got := callOn[backend.AskAnswer](t, backend.AskObject, key, backend.AskCancelCommand, backend.CancelAsk{AskID: 6}, ""); got.Outcome != backend.AskOutcomeCancelled {
		t.Fatalf("cancel = %+v", got)
	}
	waitUntil(t, "the asks left timed", func() bool { return state()["timer"] != "" })
}

func timersEndToEnd(t *testing.T, fake *fakeBackend) {
	key, _ := teamID()
	due, held, sooner := newID(), newID(), newID()
	const team = 60
	fake.store(due, team, time.Now().Add(-time.Second))
	fake.store(held, team, time.Now().Add(2*time.Hour))
	fake.store(sooner, team, time.Now().Add(2*time.Hour))
	call(t, held, "schedule", scheduleCmd(1, 2*time.Hour), "")
	call(t, sooner, "schedule", scheduleCmd(1, 2*time.Hour), "")
	waitUntil(t, "two timers held", func() bool { return hasTimer(t, held) && hasTimer(t, sooner) })
	before, moved := objectState(t, held)["timer"], objectState(t, sooner)["timer"]

	timer := func(object backend.TimedObject, key string, in time.Duration) backend.Timer {
		return backend.Timer{Object: object, Key: key, DueAt: *soon(in)}
	}
	fake.answers(backend.DecideLanesPath(key), laneAnswer(backend.LaneOutcomeLooked, nil, nil))
	list := backend.Timers{Timers: []backend.Timer{
		timer(backend.TimedObjectPickup, due, -time.Minute), // stored without a flow, and overdue
		timer(backend.TimedObjectPickup, held, 3*time.Hour), // held already, and sooner
		timer(backend.TimedObjectPickup, sooner, time.Hour), // held, but the row says sooner now
		timer(backend.TimedObjectLane, key, time.Second),    // a lane nothing holds
		timer(backend.TimedObjectCalendar, retentionJob, 0), // the backend's own job of the calendar
	}}
	fake.answers(backend.RedactOldQuestionsPath(), http.StatusInternalServerError,
		backend.RetentionAnswer{Redacted: 3, DueAt: *soon(24 * time.Hour)})
	// The first time the backend is still the old build (404)
	fake.answers(backend.ReadTimersPath(), http.StatusNotFound, list, backend.Timers{Timers: []backend.Timer{}})
	if !AskToRestore(t.Context(), ingress.New(ingressAt, testToken), []string{rowsKey}, zerolog.Nop()) {
		t.Fatal("restore was refused")
	}
	waitUntil(t, "the overdue pickup made", func() bool { return fake.status(due) == "executed" })
	waitUntil(t, "the lane decided", func() bool { return len(fake.askedOf(backend.DecideLanesPath(key))) == 1 })
	waitUntil(t, "the moved pickup timed again", func() bool { return objectState(t, sooner)["timer"] != moved })
	if at, _ := time.Parse(`"`+time.RFC3339+`"`, objectState(t, sooner)["due_at"]); time.Until(at) > 61*time.Minute {
		t.Fatalf("due_at = %s", objectState(t, sooner)["due_at"])
	}
	if got := objectState(t, held)["timer"]; got != before {
		t.Fatalf("a timer that was right was set again: %s, was %s", got, before)
	}
	waitUntil(t, "the list read twice, and let go", func() bool {
		return len(fake.askedOf(backend.ReadTimersPath())) == 3 && len(stateOf(t, TimersObject, rowsKey)) == 0
	})
	for _, id := range []string{held, sooner} {
		call(t, id, "cancel", backend.CancelPickup{TeamID: team}, "")
	}
	// The sweep that failed was tried again, and the next is tomorrow's
	sweep := func() map[string]string { return stateOf(t, backend.CalendarObject, retentionJob) }
	waitUntil(t, "the sweep made and timed again", func() bool {
		return len(fake.askedOf(backend.RedactOldQuestionsPath())) == 2 && dueIn(sweep()) > 23*time.Hour
	})
}
