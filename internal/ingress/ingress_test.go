package ingress

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

const token = "test-token"

// The backend signs a command the same way (services/flows_client.py `sign`, whose
// test checks this same vector).
func TestSignCommandMatchesTheBackend(t *testing.T) {
	got := SignCommand("test-token", "Pickup", "9", "schedule", []byte(`{"team_id":21}`))
	if want := "v1=03903f207ee5db7781af610ab5a164328a66a9777e9ab93fc6b4ed8c490729b7"; got != want {
		t.Fatalf("signature = %s, want %s", got, want)
	}
}

// restate stands in for the ingress: it takes messages, or refuses them with the
// status it is given.
type restate struct {
	*httptest.Server
	mu     sync.Mutex
	refuse int
	hold   chan struct{} // when set, a message waits for it
	got    []*http.Request
	bodies []string
}

func newRestate(t *testing.T) *restate {
	r := &restate{}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.got, r.bodies = append(r.got, req), append(r.bodies, string(body))
		refuse, hold := r.refuse, r.hold
		r.mu.Unlock()
		if hold != nil {
			<-hold
		}
		if refuse != 0 {
			http.Error(w, `{"message":"service 'Night' not found"}`, refuse)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"invocationId":"inv_1","status":"Accepted"}`))
	}))
	t.Cleanup(r.Close)
	return r
}

func (r *restate) set(refuse int, hold chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refuse, r.hold = refuse, hold
}

func (r *restate) sent() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.bodies...)
}

func (r *restate) keys() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var keys []string
	for _, req := range r.got {
		keys = append(keys, req.Header.Get("idempotency-key"))
	}
	return keys
}

func TestAMessageIsSignedAndSentOneWay(t *testing.T) {
	r := newRestate(t)
	c := New(r.URL+"/", token)
	body := map[string]string{"why": "note.changed"}
	if err := c.Send(context.Background(), Message{Object: "Engine", Key: EngineKey, Handler: "poke", Body: body, Once: "k1"}); err != nil {
		t.Fatal(err)
	}
	if err := c.Send(context.Background(), Message{Object: "Timers", Key: "rows", Handler: "restore"}); err != nil {
		t.Fatal(err)
	}
	poke, restore := r.got[0], r.got[1]
	if poke.Method != http.MethodPost || poke.URL.Path != "/Engine/nba/poke/send" || r.bodies[0] != `{"why":"note.changed"}` ||
		poke.Header.Get("Content-Type") != "application/json" || poke.Header.Get("idempotency-key") != "k1" ||
		poke.Header.Get(CommandHeader) != SignCommand(token, "Engine", "nba", "poke", []byte(r.bodies[0])) {
		t.Fatalf("sent %s %s %v %s", poke.Method, poke.URL, poke.Header, r.bodies[0])
	}
	// Restate refuses a content type on a handler that takes nothing
	if restore.URL.Path != "/Timers/rows/restore/send" || r.bodies[1] != "" || restore.Header.Get("Content-Type") != "" ||
		restore.Header.Get("idempotency-key") != "" {
		t.Fatalf("sent %s %v %q", restore.URL, restore.Header, r.bodies[1])
	}
	r.set(http.StatusNotFound, nil)
	if err := c.Send(context.Background(), Message{Object: "Night", Key: "2026-12-22", Handler: "state"}); err == nil ||
		!strings.Contains(err.Error(), "restate answered 404") {
		t.Fatalf("a refusal = %v", err)
	}
}

// liveStats is a live-stats answer with the night it leaves ("null": none).
func liveStats(night string) string {
	return `{"status":"success","message":"ok","data":{"pipeline_name":"live_game_stats","status":"success","night":` + night + `}}`
}

const (
	on     = `{"night":"2026-12-22","final":false}`
	scored = `{"night":"2026-12-22","final":false,"lines_at":"2026-12-23T03:10:00.25Z"}`
	final  = `{"night":"2026-12-22","final":true,"lines_at":"2026-12-23T05:40:00Z"}`
)

func startNights(t *testing.T, r *restate, logs io.Writer) *Nights {
	n := NewNights(New(r.URL, token), zerolog.New(logs))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go n.Run(ctx)
	return n
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 400 {
		if ok() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestANightIsSentWhenItReadsDifferently(t *testing.T) {
	r := newRestate(t)
	n := startNights(t, r, io.Discard)
	taken := func(state string) func() bool {
		return func() bool { n.mu.Lock(); defer n.mu.Unlock(); return n.taken == state }
	}
	for _, state := range []string{on, on, scored, scored, final, final, final} {
		n.Offer(liveStats(state))
		waitFor(t, state, taken(state))
	}
	time.Sleep(30 * time.Millisecond)
	if got := r.sent(); len(got) != 3 || got[0] != on || got[1] != scored || got[2] != final {
		t.Fatalf("sent %q", got)
	}
	req := r.got[2]
	if req.URL.Path != "/Night/2026-12-22/state/send" ||
		req.Header.Get(CommandHeader) != SignCommand(token, "Night", "2026-12-22", "state", []byte(final)) {
		t.Fatalf("sent to %s, signed %s", req.URL.Path, req.Header.Get(CommandHeader))
	}
	keys := r.keys()
	if keys[0] == "" || keys[0] == keys[1] || keys[1] == keys[2] {
		t.Fatalf("idempotency keys %q", keys)
	}

	// Another clock says it once more, under a key of its own: a refusal the first one got isn't its answer too
	again := startNights(t, r, io.Discard)
	again.Offer(liveStats(final))
	waitFor(t, "the new clock's state", func() bool { return len(r.sent()) == 4 })
	if keys := r.keys(); keys[3] == keys[2] {
		t.Fatalf("a new clock's key is the old one's: %s", keys[3])
	}
}

func TestANightRestateDidntTakeIsSentUntilItDoes(t *testing.T) {
	r := newRestate(t)
	r.set(http.StatusServiceUnavailable, nil)
	n := NewNights(New(r.URL, token), zerolog.Nop())
	n.retry = 20 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go n.Run(ctx)
	n.Offer(liveStats(final))
	waitFor(t, "the first tries", func() bool { return len(r.sent()) >= 2 })
	// The answers go on to the next night, then say nothing of any
	next := `{"night":"2026-12-23","final":false}`
	n.Offer(liveStats(next))
	n.Offer(liveStats("null"))
	r.set(0, nil)
	waitFor(t, "both taken", func() bool { n.mu.Lock(); defer n.mu.Unlock(); return len(n.pending) == 0 })
	if got := r.sent(); got[len(got)-2] != final || got[len(got)-1] != next {
		t.Fatalf("sent %q", got)
	}
	time.Sleep(50 * time.Millisecond)
	if tries := len(r.sent()); tries != len(r.keys()) || n.failures != 0 {
		t.Fatalf("still sending: %d, %d failures", tries, n.failures)
	}
}

func TestANightRestateDidntTakeGoesWithTheNextAnswer(t *testing.T) {
	r := newRestate(t)
	r.set(http.StatusServiceUnavailable, nil)
	var logs safeBuffer
	n := startNights(t, r, &logs)
	n.Offer(liveStats(final))
	waitFor(t, "the failure", func() bool { return strings.Contains(logs.String(), `"failures":1`) })
	if len(r.sent()) != 1 {
		t.Fatalf("sent %d times with no new answer", len(r.sent()))
	}
	r.set(0, nil)
	n.Offer(liveStats(final))
	waitFor(t, "the state taken", func() bool { return strings.Contains(logs.String(), `"after_failures":1`) })
	n.Offer(liveStats(final))
	time.Sleep(30 * time.Millisecond)
	keys := r.keys()
	if len(keys) != 2 || keys[0] != keys[1] {
		t.Fatalf("the same state sent again is the same message: keys %q", keys)
	}
}

// The live-stats job hands its answer over and goes on, however slow Restate is;
// what it says meanwhile replaces what waits.
func TestTheJobNeverWaitsForRestate(t *testing.T) {
	r := newRestate(t)
	hold := make(chan struct{})
	r.set(0, hold)
	n := startNights(t, r, io.Discard)
	n.Offer(liveStats(on))
	waitFor(t, "the first on its way", func() bool { return len(r.sent()) == 1 })
	start := time.Now()
	for _, state := range []string{on, scored, final} {
		n.Offer(liveStats(state))
	}
	if waited := time.Since(start); waited > time.Second {
		t.Fatalf("the job waited %s", waited)
	}
	close(hold)
	waitFor(t, "the newest", func() bool { return len(r.sent()) == 2 })
	time.Sleep(30 * time.Millisecond)
	if got := r.sent(); len(got) != 2 || got[1] != final {
		t.Fatalf("sent %q", got)
	}
}

func TestAnAnswerWithoutANightSendsNothing(t *testing.T) {
	r := newRestate(t)
	var logs bytes.Buffer
	n := NewNights(New(r.URL, token), zerolog.New(&logs))
	for _, answer := range []string{liveStats("null"), `{"status":"success","data":{"status":"skipped","quiet":true}}`} {
		if n.Offer(answer); len(n.pending) != 0 || logs.Len() != 0 {
			t.Fatalf("%s: holds %+v, logged %s", answer, n.pending, &logs)
		}
	}
	if n.Offer(`not json`); len(n.pending) != 0 || !strings.Contains(logs.String(), "night_answer_unread") {
		t.Fatalf("holds %+v, logged %s", n.pending, &logs)
	}
}

type safeBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *safeBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
