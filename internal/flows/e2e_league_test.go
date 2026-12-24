package flows

// A league end to end (e2e_test.go starts Restate and serves it).

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/court-vision/typestry/go/backend"
	"github.com/court-vision/typestry/go/dataplatform"
)

func leagueEndToEnd(t *testing.T, platform *fakeBackend) {
	key := newID()
	path := dataplatform.LookAtLeaguePath(key)
	state := func() map[string]string { return stateOf(t, backend.LeagueObject, key) }
	looks := func() []dataplatform.Look { return bodies[dataplatform.Look](t, platform, path) }
	open := func(until time.Time) backend.Told {
		return callOn[backend.Told](t, backend.LeagueObject, key, backend.LeagueOpenCommand, backend.OpenLeague{Until: until}, "")
	}

	// A word that was long in coming: one look, and the next is a while off
	platform.answers(path, dataplatform.LookAnswer{Did: "version 1", DueAt: soon(time.Hour), Mark: text("m1")})
	open(time.Now().Add(-time.Second))
	waitUntil(t, "timed for an hour from now", func() bool { s := state(); return s["mark"] == `"m1"` && dueIn(s) > 50*time.Minute })
	if got := looks(); len(got) != 1 || got[0].Mark != nil {
		t.Fatalf("looked with %+v", got)
	}

	// Somebody opens it: a look now, and as soon again as the data platform says
	until := time.Now().UTC().Add(time.Minute).Truncate(time.Millisecond)
	platform.answers(path, dataplatform.LookAnswer{Did: "nothing has changed", DueAt: soon(time.Second)}, http.StatusBadGateway,
		dataplatform.LookAnswer{Did: "version 2", DueAt: soon(2 * time.Second), Mark: text("m2")},
		dataplatform.LookAnswer{Did: "nothing has changed", DueAt: soon(time.Hour)})
	if told := open(until); told.DueAt == nil || time.Since(*told.DueAt) > 10*time.Second {
		t.Fatalf("told = %+v", told)
	}
	// Said again while it holds: it holds longer, and sets off no look of its own. An earlier time changes nothing
	longer := until.Add(time.Minute)
	for _, again := range []time.Time{longer, until} {
		if told := open(again); told.DueAt != nil {
			t.Fatalf("a word said again set off a look: %+v", told)
		}
	}
	waitUntil(t, "three looks and the retry of one", func() bool { return len(looks()) == 4 && dueIn(state()) > 50*time.Minute })
	got := looks()
	if !got[0].OpenUntil.Equal(until) || *got[0].Mark != "m1" || !got[3].OpenUntil.Equal(longer) || *got[3].Mark != "m2" {
		t.Fatalf("looked with %+v", got)
	}
	time.Sleep(time.Second)
	if n := len(looks()); n != 4 {
		t.Fatalf("%d looks", n)
	}

	// A look an operator cancels leaves the league stopped. The next word times it again, though the last still holds
	key = newID()
	path = dataplatform.LookAtLeaguePath(key)
	hang, answer := held(t)
	platform.answers(path, dataplatform.LookAnswer{Did: "version 1", DueAt: soon(5 * time.Second)}, after{hang, http.StatusServiceUnavailable})
	open(until)
	var next string
	waitUntil(t, "the next look timed", func() bool { s := state(); next = strings.Trim(s["timer"], `"`); return dueIn(s) > time.Second })
	waitUntil(t, "it running", func() bool { return len(looks()) == 2 })
	cancelInvocation(t, next)
	time.Sleep(time.Second) // the cancel reaches the look before its call answers
	answer()
	waitUntil(t, "the league stopped", func() bool { return state()["stopped"] == "true" })

	// One there is nothing left to ask about holds nothing
	platform.answers(path, dataplatform.LookAnswer{Did: "no league of ours this season"})
	if told := open(longer); told.DueAt == nil {
		t.Fatal("a stopped league wasn't timed again")
	}
	waitUntil(t, "nothing held", func() bool { return len(looks()) == 1 && len(state()) == 0 })

	raw, _ := json.Marshal(backend.OpenLeague{Until: until})
	if status, out := sendTo(t, backend.LeagueObject, key, backend.LeagueOpenCommand, raw, "", ""); status != http.StatusUnauthorized {
		t.Fatalf("unsigned: %d %s", status, out)
	}
}
