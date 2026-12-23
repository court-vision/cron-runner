package wire

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/court-vision/typestry/go/dataplatform"
	"github.com/rs/zerolog"
)

// changeOf is one change to a game's plays, as the data-platform answers it.
func changeOf(game, rev string) string {
	return `{"game_id":"` + game + `","game_date":"2026-12-11","rev":` + rev + `,"final":false,"plays":[` +
		`{"play_id":7,"position":70000,"period":1,"clock":"PT11M02.00S","kind":"2pt","team":"SAS","player_id":1641705,` +
		`"player":"V. Wembanyama","words":"makes alley-oop dunk","note":"2 pts, S. Castle assist","made":true,"points":2,` +
		`"home_score":2,"away_score":0,"players":[1641705,1642264],"happened_at":null}],"gone":[4]}`
}

func playsBody(changes ...string) string { return `{"changes":[` + strings.Join(changes, ",") + `]}` }

func playsAnswer(changes ...string) string {
	return `{"status":"success","message":"ok","data":{"changes":[` + strings.Join(changes, ",") + `],"unread":[]}}`
}

func topics(t *testing.T, raw string) Topics {
	t.Helper()
	got, err := ParseTopics(raw)
	if err != nil {
		t.Fatalf("ParseTopics(%q): %v", raw, err)
	}
	return got
}

func TestTopics(t *testing.T) {
	for raw, want := range map[string]struct {
		sheet, wemby, other bool
	}{
		"":                             {true, false, false},
		"sheet":                        {true, false, false},
		"plays":                        {false, true, true},
		"plays:0022600400":             {false, true, false},
		"sheet, plays:0022600400":      {true, true, false},
		"sheet,plays":                  {true, true, true},
		"plays:0022600400,plays":       {false, true, true},
		"plays:0022600401,sheet,sheet": {true, false, true},
	} {
		got := topics(t, raw)
		if got.sheet() != want.sheet || got.playsOf("0022600400") != want.wemby || got.playsOf("0022600401") != want.other {
			t.Errorf("ParseTopics(%q) = %+v, want %+v", raw, got, want)
		}
	}
	for _, raw := range []string{
		"scores", "sheet:0022600400", "plays:", "plays:SAS", "plays:002260040", "sheet,",
		strings.Repeat("sheet,", maxTopics) + "sheet",
	} {
		if got, err := ParseTopics(raw); err == nil {
			t.Errorf("ParseTopics(%q) = %+v, want an error", raw, got)
		}
	}
}

func TestEachStreamGetsWhatItAskedFor(t *testing.T) {
	h := NewHub(10, 10, 8)
	publish(t, h, night)
	open := func(raw string) (*stream, []byte) {
		st, first, err := h.join("1.2.3.4", topics(t, raw))
		if err != nil {
			t.Fatal(err)
		}
		return st, first
	}
	sheet, first := open("sheet")
	if first == nil {
		t.Fatal("a sheet stream starts from the held sheet")
	}
	every, first := open("plays")
	if first != nil {
		t.Fatalf("a plays stream was sent the sheet: %q", first)
	}
	one, _ := open("plays:0022600400")
	both, _ := open("sheet,plays:0022600401")

	changes, err := ParsePlays([]byte(playsBody(changeOf("0022600400", "3"), changeOf("0022600401", "9"), changeOf("0022600400", "4"))))
	if err != nil {
		t.Fatal(err)
	}
	// every takes three, one takes two, both takes one.
	if p := h.PublishPlays(changes); p.Sent != 6 || p.Bytes == 0 {
		t.Fatalf("published %+v", p)
	}
	revs := func(st *stream) string {
		var got []string
		for _, f := range queued(st) {
			head, body, _ := strings.Cut(f, "\ndata: ")
			var c dataplatform.PlaysChange
			if !strings.HasSuffix(head, "\nevent: plays") || !strings.HasSuffix(body, "\n\n") ||
				strings.Count(f, "\n") != 4 || json.Unmarshal([]byte(body), &c) != nil {
				t.Fatalf("not a plays event: %q", f)
			}
			if len(c.Plays) != 1 || c.Plays[0].Words != "makes alley-oop dunk" || len(c.Plays[0].Players) != 2 || len(c.Gone) != 1 {
				t.Fatalf("the change lost something on the way: %+v", c)
			}
			b, _ := json.Marshal(c.Rev)
			got = append(got, string(c.GameID[8:])+":"+string(b))
		}
		return strings.Join(got, " ")
	}
	for name, tt := range map[string]struct {
		st   *stream
		want string
	}{
		"sheet": {sheet, ""}, "every game": {every, "00:3 01:9 00:4"}, "one game": {one, "00:3 00:4"}, "both": {both, "01:9"},
	} {
		if got := revs(tt.st); got != tt.want {
			t.Errorf("%s: got %q, want %q", name, got, tt.want)
		}
	}

	// The next sheet goes only to those who take it.
	p := publish(t, h, strings.Replace(night, `"fpts": 41`, `"fpts": 52`, 1))
	if p.Streams != 2 || len(queued(sheet)) != 1 || len(queued(both)) != 1 || queued(every) != nil || queued(one) != nil {
		t.Fatalf("a sheet went to the wrong streams: %+v", p)
	}
	if s := h.Status(); s.Plays != 3 || s.Published != 2 {
		t.Fatalf("status: %+v", s)
	}
}

func TestPlaysReachAnOpenStreamAndOnlyTheClockSendsThem(t *testing.T) {
	w := newWire(t, nil)
	send := func(auth, body string) (int, string) {
		req, _ := http.NewRequest(http.MethodPost, w.srv.URL+"/v1/plays", strings.NewReader(body))
		req.Header.Set("Authorization", auth)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	_, r := w.openOn(t, "?topics=plays:0022600400", "https://www.courtvision.dev")
	if e, _ := r.next(t); e.retry != "2000" {
		t.Fatalf("retry: %+v", e)
	}
	if code, _ := send("Bearer nope", playsBody(changeOf("0022600400", "1"))); code != http.StatusUnauthorized {
		t.Fatalf("a stranger's plays: %d", code)
	}
	for name, body := range map[string]string{
		"not json": `{`, "no game": playsBody(`{"rev":1}`), "no rev": playsBody(`{"game_id":"0022600400"}`),
	} {
		if code, _ := send("Bearer "+token, body); code != http.StatusBadRequest {
			t.Errorf("%s: %d", name, code)
		}
	}
	code, answer := send("Bearer "+token, playsBody(changeOf("0022600400", "1")))
	if code != http.StatusOK || !strings.Contains(answer, `"sent":1`) {
		t.Fatalf("plays: %d %s", code, answer)
	}
	if e, _ := r.next(t); e.name != "plays" || !strings.Contains(e.data, `"rev":1`) {
		t.Fatalf("plays event: %+v", e)
	}
	if !strings.Contains(w.logs.String(), `"event":"wire_plays_published"`) {
		t.Fatalf("log: %s", w.logs)
	}
	if resp, _ := w.openOn(t, "?topics=scores", ""); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("an unknown topic: %d", resp.StatusCode)
	}
}

// playsWire stands in for the wire: it notes the revisions sent, holds the
// first plays until release is closed, and answers the plays with status.
type playsWire struct {
	mu      sync.Mutex
	sheets  []string
	revs    []int
	status  int
	release chan struct{}
}

func (p *playsWire) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	p.mu.Lock()
	if r.URL.Path == "/v1/sheet" {
		p.sheets = append(p.sheets, string(b))
		p.mu.Unlock()
		return
	}
	changes, err := ParsePlays(b)
	if err != nil || len(changes) != 1 {
		p.mu.Unlock()
		http.Error(w, "one change a request", http.StatusTeapot)
		return
	}
	p.revs = append(p.revs, changes[0].Rev)
	first, status := len(p.revs) == 1, p.status
	p.mu.Unlock()
	if first && p.release != nil {
		<-p.release
	}
	w.WriteHeader(status)
}

func (p *playsWire) answers(status int) { p.mu.Lock(); defer p.mu.Unlock(); p.status = status }

func (p *playsWire) sent() (sheets []string, revs []int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.sheets), slices.Clone(p.revs)
}

func startForwarder(t *testing.T, wire http.Handler, log io.Writer) *Forwarder {
	t.Helper()
	srv := httptest.NewServer(wire)
	t.Cleanup(srv.Close)
	f := NewForwarder(srv.URL, token, zerolog.New(log))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go f.Run(ctx)
	return f
}

// Plays queue in order, a game's change at a time, and slow ones hold up no sheet.
func TestPlaysWaitInOrderAndHoldUpNoSheet(t *testing.T) {
	wire := &playsWire{status: 200, release: make(chan struct{})}
	f := startForwarder(t, wire, io.Discard)

	f.OfferPlays(playsAnswer(changeOf("0022600400", "5")))
	waitFor(t, func() bool { _, revs := wire.sent(); return len(revs) == 1 })
	for _, day := range []string{"2026-12-11", "2026-12-12"} {
		f.Offer(answer(on(day)))
		waitFor(t, func() bool { sheets, _ := wire.sent(); return slices.Contains(sheets, on(day)) })
	}
	f.OfferPlays(playsAnswer()) // nothing changed: nothing to send
	f.OfferPlays(playsAnswer(changeOf("0022600401", "2"), changeOf("0022600400", "6")))
	f.OfferPlays(playsAnswer(changeOf("0022600400", "7")))
	close(wire.release)
	waitFor(t, func() bool { _, revs := wire.sent(); return slices.Equal(revs, []int{5, 2, 6, 7}) })
}

// A change the wire did not get, a game's last one say, goes again with the
// next live run's sheet, ahead of what came after it. One it refuses does not:
// it would be refused again, and hold up the rest.
func TestPlaysThatDidNotGetThroughGoAgain(t *testing.T) {
	wire := &playsWire{status: 503}
	f := startForwarder(t, wire, io.Discard)

	f.OfferPlays(playsAnswer(changeOf("0022600400", "8"), changeOf("0022600400", "9")))
	waitFor(t, func() bool {
		_, revs := wire.sent()
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(revs) == 1 && len(f.plays) == 2 // tried once, and both wait again
	})
	wire.answers(200)
	f.Offer(answer(on("2026-12-11")))
	waitFor(t, func() bool { _, revs := wire.sent(); return slices.Equal(revs, []int{8, 8, 9}) })

	wire.answers(400)
	f.OfferPlays(playsAnswer(changeOf("0022600400", "10"), changeOf("0022600400", "11")))
	waitFor(t, func() bool { _, revs := wire.sent(); return slices.Equal(revs, []int{8, 8, 9, 10, 11}) })
	f.Offer(answer(on("2026-12-12")))
	time.Sleep(30 * time.Millisecond)
	if _, revs := wire.sent(); len(revs) != 5 {
		t.Fatalf("a refused change went again: %v", revs)
	}
}

func TestTheQueueOfPlaysIsBounded(t *testing.T) {
	f := NewForwarder("http://wire", token, zerolog.New(io.Discard)) // not running: nothing leaves the queue
	for i := range maxQueuedPlays + 3 {
		f.OfferPlays(playsAnswer(changeOf("0022600400", strconv.Itoa(i+1))))
	}
	if len(f.plays) != maxQueuedPlays || f.plays[0].Rev != 4 {
		t.Fatalf("%d wait, the oldest at %d", len(f.plays), f.plays[0].Rev)
	}
}

// A wire that can't take plays (an older build has no such path) leaves the
// sheet's own count of failures alone.
func TestARefusedPlaysPostIsNotTheSheets(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/plays" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	var logs safeBuffer
	f := NewForwarder(srv.URL, token, zerolog.New(&logs))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go f.Run(ctx)
	for _, rev := range []string{"1", "2"} {
		f.OfferPlays(playsAnswer(changeOf("0022600400", rev)))
		waitFor(t, func() bool { return strings.Contains(logs.String(), `"what":"plays","failures":`+rev) })
		f.Offer(answer(on("2026-12-11")))
		waitFor(t, func() bool { return strings.Count(logs.String(), `"live_wire_forwarded"`) >= 2 })
		if strings.Contains(logs.String(), "live_wire_forward_back") {
			t.Fatalf("a sheet that went ended the plays' failures: %s", logs.String())
		}
	}
}
