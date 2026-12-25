package notify

import (
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPushAlone(t *testing.T) {
	w := newWorld(t)
	sent, err := w.send(alert(WayPush))
	if err != nil || sent != (Sent{Devices: 2}) {
		t.Fatalf("%+v, %v", sent, err)
	}
	if len(w.pushes) != 2 || len(w.emails) != 0 {
		t.Errorf("%d pushes, %d emails", len(w.pushes), len(w.emails))
	}
	if len(w.db.recorded) != 2 || !w.db.recorded[0].OK || !w.db.recorded[1].OK {
		t.Errorf("recorded %+v", w.db.recorded)
	}
}

func TestAPushThatNoDeviceTakesGoesByEmail(t *testing.T) {
	for name, change := range map[string]func(*world){
		"no devices":       func(w *world) { w.set(func(who *Person) { who.Devices = nil }) },
		"every one gone":   func(w *world) { w.push = http.StatusGone },
		"the service down": func(w *world) { w.push = http.StatusInternalServerError },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			change(w)
			sent, err := w.send(alert(WayPush))
			if err != nil || sent != (Sent{Email: true}) {
				t.Fatalf("%+v, %v", sent, err)
			}
			got := w.email(0)
			if got.From != "Court Vision <"+from+">" || got.To[0] != wembys || got.Subject != "Court Vision: Wembanyama is out" ||
				got.Text != "Team: Example\n\nVictor Wembanyama is out." {
				t.Errorf("%+v", got)
			}
			if w.emails[0].header.Get("Authorization") != "Bearer "+resendKey {
				t.Error("without the key")
			}
		})
	}
}

func TestOneDeviceIsEnoughForAPush(t *testing.T) {
	w := newWorld(t)
	w.set(func(who *Person) { who.Devices[0].Endpoint = "https://10.0.0.5/internal" })
	sent, err := w.send(alert(WayPush))
	if err != nil || sent != (Sent{Devices: 1}) || len(w.emails) != 0 {
		t.Fatalf("%+v, %v, %d emails", sent, err, len(w.emails))
	}
	if !w.db.recorded[0].Gone || !w.db.recorded[1].OK {
		t.Errorf("recorded %+v", w.db.recorded)
	}
}

func TestEmailAloneAndBoth(t *testing.T) {
	w := newWorld(t)
	sent, err := w.send(alert(WayEmail))
	if err != nil || sent != (Sent{Email: true}) || len(w.pushes) != 0 {
		t.Fatalf("email: %+v, %v, %d pushes", sent, err, len(w.pushes))
	}
	n := alert(WayBoth)
	n.Key = "late:2"
	sent, err = w.send(n)
	if err != nil || sent != (Sent{Devices: 2, Email: true}) || len(w.emails) != 2 {
		t.Fatalf("both: %+v, %v, %d emails", sent, err, len(w.emails))
	}
}

func TestTheUsersPick(t *testing.T) {
	for name, c := range map[string]struct {
		who  Person
		want Sent
	}{
		"nothing picked":                       {Person{}, Sent{Email: true}},
		"the account's one choice":             {Person{Delivery: "both"}, Sent{Devices: 2, Email: true}},
		"a choice there isn't":                 {Person{Delivery: "off"}, Sent{Email: true}},
		"the account's pick before that":       {Person{Delivery: "both", Picks: map[string]string{"late_scratch": "push"}}, Sent{Devices: 2}},
		"another kind's pick":                  {Person{Picks: map[string]string{"auto_lineup": "push"}}, Sent{Email: true}},
		"the team's pick before the account's": {Person{Picks: map[string]string{"late_scratch": "off"}, TeamPicks: map[string]string{"late_scratch": "push"}}, Sent{Devices: 2}},
		"off for the team":                     {Person{Delivery: "both", TeamPicks: map[string]string{"late_scratch": "off"}}, Sent{Off: true}},
		"a pick from a later version":          {Person{Delivery: "push", TeamPicks: map[string]string{"late_scratch": "pigeon"}}, Sent{Devices: 2}},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.set(func(who *Person) {
				c.who.Address, c.who.Devices = who.Address, who.Devices
				*who = c.who
			})
			sent, err := w.send(ofKind(KindLateScratch))
			if err != nil || sent != c.want {
				t.Fatalf("%+v, %v", sent, err)
			}
			if len(w.pushes) != sent.Devices || len(w.emails) != map[bool]int{true: 1}[sent.Email] {
				t.Errorf("%d pushes, %d emails", len(w.pushes), len(w.emails))
			}
		})
	}
}

func TestATeamsOwnAddressGoesFirst(t *testing.T) {
	w := newWorld(t)
	w.set(func(who *Person) { who.TeamsOwn = "coach@example.com" })
	if _, err := w.send(ofKind(KindLateScratch)); err != nil {
		t.Fatal(err)
	}
	if to := w.email(0).To[0]; to != "coach@example.com" {
		t.Errorf("sent to %s", to)
	}
}

func TestAskedAgainItArrivesOnce(t *testing.T) {
	w := newWorld(t)
	first, err := w.send(alert(WayBoth))
	if err != nil {
		t.Fatal(err)
	}
	changed := alert(WayBoth)
	changed.Body = "It has happened 3 times by now."
	again, err := w.send(changed)
	if err != nil || again != first {
		t.Fatalf("%+v, %v", again, err)
	}
	if len(w.pushes) != 2 || len(w.emails) != 1 {
		t.Errorf("%d pushes to 2 devices, %d emails", len(w.pushes), len(w.emails))
	}

	// The key is one user's, so somebody else is told too
	w.db.users[2] = Person{Address: "chet@example.com"}
	other := alert(WayBoth)
	other.UserID = 2
	if sent, err := w.send(other); err != nil || sent != (Sent{Email: true}) || len(w.emails) != 2 {
		t.Errorf("to another user: %+v, %v", sent, err)
	}

	// A day later it is a new one
	w.sender.once.now = func() time.Time { return time.Now().Add(keepFor) }
	if _, err := w.send(alert(WayPush)); err != nil || len(w.pushes) != 4 {
		t.Errorf("a day later: %d pushes, %v", len(w.pushes), err)
	}
	if len(w.sender.once.seen) != 1 {
		t.Errorf("%d keys remembered", len(w.sender.once.seen))
	}
}

func TestAskedAgainAfterARestartTheEmailArrivesOnce(t *testing.T) {
	w := newWorld(t)
	if _, err := w.send(alert(WayBoth)); err != nil {
		t.Fatal(err)
	}
	w.restart(t)
	changed := alert(WayBoth)
	changed.Body = "It has happened 3 times by now."
	sent, err := w.send(changed)
	if err != nil || !sent.Email || len(w.emails) != 1 {
		t.Fatalf("%+v, %v, %d emails", sent, err, len(w.emails))
	}
	// The push goes again, and replaces the first by its tag
	if a, b := w.phone.open(t, w.pushTo(w.phone, 0)), w.phone.open(t, w.pushTo(w.phone, 1)); a["tag"] == "" || a["tag"] != b["tag"] {
		t.Errorf("tags %q and %q", a["tag"], b["tag"])
	}
}

// pushTo is the body of the i-th push to a device.
func (w *world) pushTo(b browser, i int) []byte {
	for _, p := range w.pushes {
		if p.url == b.Endpoint {
			if i == 0 {
				return p.body
			}
			i--
		}
	}
	w.t.Fatalf("not pushed to %s that often", b.Endpoint)
	return nil
}

func TestTwoAsksAtOnceSendOnce(t *testing.T) {
	w := newWorld(t)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if sent, err := w.send(alert(WayBoth)); err != nil || sent != (Sent{Devices: 2, Email: true}) {
				t.Errorf("%+v, %v", sent, err)
			}
		})
	}
	wg.Wait()
	if len(w.pushes) != 2 || len(w.emails) != 1 {
		t.Errorf("%d pushes to 2 devices, %d emails", len(w.pushes), len(w.emails))
	}
}

func TestAnEmailThatFailsIsAFailureAndOnlyItIsSentAgain(t *testing.T) {
	w := newWorld(t)
	w.mail, w.name = http.StatusTooManyRequests, "rate_limit_exceeded"
	_, err := w.send(alert(WayBoth))
	if !errors.Is(err, ErrNotSent) || !strings.Contains(err.Error(), "429 rate_limit_exceeded") || strings.Contains(err.Error(), wembys) {
		t.Fatalf("%v", err)
	}
	w.mail = http.StatusOK
	sent, err := w.send(alert(WayBoth))
	if err != nil || sent != (Sent{Devices: 2, Email: true}) {
		t.Fatalf("%+v, %v", sent, err)
	}
	if len(w.pushes) != 2 || len(w.emails) != 1 {
		t.Errorf("%d pushes to 2 devices, %d emails", len(w.pushes), len(w.emails))
	}
}

func TestTheEmailThatIsOwedGoesWhateverThePickIsByThen(t *testing.T) {
	for _, now := range []string{"push", "off"} {
		w := newWorld(t)
		pick := func(way string) {
			w.set(func(who *Person) { who.Picks = map[string]string{string(KindDimePaused): way} })
		}
		pick("both")
		w.mail = http.StatusTooManyRequests
		if _, err := w.send(ofKind(KindDimePaused)); !errors.Is(err, ErrNotSent) {
			t.Fatalf("%s: %v", now, err)
		}
		w.mail = http.StatusOK
		pick(now)
		sent, err := w.send(ofKind(KindDimePaused))
		if err != nil || sent != (Sent{Devices: 2, Email: true}) || len(w.pushes) != 2 || len(w.emails) != 1 {
			t.Errorf("%s: %+v, %v, %d pushes, %d emails", now, sent, err, len(w.pushes), len(w.emails))
		}
	}
}

func TestAnotherEmailUnderWayUnderItsKeyIsNotTakenForSent(t *testing.T) {
	w := newWorld(t)
	w.mail, w.name = http.StatusConflict, "concurrent_idempotent_requests"
	if sent, err := w.send(alert(WayEmail)); !errors.Is(err, ErrNotSent) {
		t.Fatalf("%+v, %v", sent, err)
	}
}

func TestNothingOutsideAnswers(t *testing.T) {
	w := newWorld(t)
	w.down = true
	if sent, err := w.send(alert(WayPush)); !errors.Is(err, ErrNotSent) {
		t.Fatalf("%+v, %v", sent, err)
	}
	w.down = false
	if sent, err := w.send(alert(WayPush)); err != nil || sent != (Sent{Devices: 2}) {
		t.Fatalf("once it does: %+v, %v", sent, err)
	}
}

func TestAnOwnerIsReachedWithTheDatabaseDown(t *testing.T) {
	w := newWorld(t, 1)
	w.db.down = true
	sent, err := w.send(alert(WayPush))
	if err != nil || sent != (Sent{Devices: 2}) {
		t.Fatalf("push: %+v, %v", sent, err)
	}
	if len(w.db.recorded) != 0 {
		t.Error("the rows were written to")
	}
	// They never picked, so it emails
	sent, err = w.send(func() Notification { n := ofKind(KindDimePaused); n.Key = "paused:1"; return n }())
	if err != nil || sent != (Sent{Email: true}) || w.email(0).To[0] != wembys {
		t.Fatalf("pick: %+v, %v", sent, err)
	}

	other := alert(WayPush)
	other.UserID = 2
	w.db.users[2] = Person{Address: "chet@example.com"}
	if _, err := w.send(other); !errors.Is(err, ErrUnreadable) {
		t.Errorf("anybody else: %v", err)
	}
}

func TestAnOwnersOwnPicksHoldWithTheDatabaseDown(t *testing.T) {
	w := newWorld(t, 1)
	w.set(func(who *Person) {
		who.Picks = map[string]string{string(KindDimePaused): "off"}
		who.TeamPicks, who.TeamsOwn = map[string]string{string(KindDimePaused): "push"}, "team@example.com"
	})
	if sent, err := w.send(ofKind(KindDimePaused)); err != nil || sent != (Sent{Devices: 2}) {
		t.Fatalf("the team's: %+v, %v", sent, err)
	}
	w.db.down = true
	paused, scratch := ofKind(KindDimePaused), ofKind(KindLateScratch)
	paused.Key, scratch.Key = "paused:2", "late:2"
	if sent, err := w.send(paused); err != nil || !sent.Off {
		t.Errorf("the account's, which is off: %+v, %v", sent, err)
	}
	// What was one team's isn't kept for the next
	if sent, err := w.send(scratch); err != nil || !sent.Email || w.email(0).To[0] != wembys {
		t.Errorf("%+v, %v", sent, err)
	}
}

func TestAnOwnerWhoIsNoUserAnyMoreIsForgotten(t *testing.T) {
	w := newWorld(t, 1)
	delete(w.db.users, 1)
	if _, err := w.send(alert(WayEmail)); !errors.Is(err, ErrNobody) {
		t.Fatalf("%v", err)
	}
	w.db.down = true
	if _, err := w.send(alert(WayEmail)); !errors.Is(err, ErrUnreadable) || len(w.emails) != 0 {
		t.Errorf("%v, %d emails", err, len(w.emails))
	}
}

func TestAnOwnerUnreadAtTheStartIsKnownFromTheFirstSend(t *testing.T) {
	w := newWorld(t)
	w.db.down = true
	w.restart(t, 1)
	n := alert(WayEmail)
	if _, err := w.send(n); !errors.Is(err, ErrUnreadable) {
		t.Fatalf("%v", err)
	}
	w.db.down = false
	if _, err := w.send(n); err != nil {
		t.Fatal(err)
	}
	w.db.down = true
	n.Key = "late:2"
	if sent, err := w.send(n); err != nil || !sent.Email {
		t.Fatalf("%+v, %v", sent, err)
	}
}

func TestNobody(t *testing.T) {
	w := newWorld(t, 99)
	n := alert(WayPush)
	n.UserID = 99
	if _, err := w.send(n); !errors.Is(err, ErrNobody) {
		t.Fatalf("%v", err)
	}
}

func TestASubjectIsOneLine(t *testing.T) {
	w := newWorld(t)
	n := alert(WayEmail)
	n.Title = "Out:\r\nBcc: everybody@example.com"
	if _, err := w.send(n); err != nil {
		t.Fatal(err)
	}
	if got := w.email(0).Subject; got != "Out: Bcc: everybody@example.com" {
		t.Errorf("%q", got)
	}
}
