package wire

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

func answer(sheet string) string {
	return `{"status":"success","message":"ok","data":{"pipeline_name":"live_game_stats","status":"success","games_total":2,"sheet":` + sheet + `}}`
}

// on is an empty night's sheet, as the wire gets it.
func on(date string) string {
	return `{"game_date":"` + date + `","written_at":null,"games":[],"lines":[]}`
}

func TestAnAnswerWithoutASheetOffersNothing(t *testing.T) {
	var logs bytes.Buffer
	f := NewForwarder("http://wire", token, zerolog.New(&logs))
	for _, a := range []string{
		answer("null"),
		`{"status":"success","message":"Games haven't started yet.","data":{"pipeline_name":"live_game_stats","status":"skipped","quiet":true}}`,
		`{"status":"success","data":null}`,
	} {
		if f.Offer(a); f.pending != nil || logs.Len() != 0 {
			t.Errorf("Offer(%q) holds %+v, logged %s", a, f.pending, &logs)
		}
	}
	// One that can't be read says so: its sheet is lost.
	for _, a := range []string{`not json`, ``, answer(`{"game_date":20261211}`)} {
		logs.Reset()
		if f.Offer(a); f.pending != nil || !strings.Contains(logs.String(), "live_wire_answer_unread") {
			t.Errorf("Offer(%q) holds %+v, logged %s", a, f.pending, &logs)
		}
	}
}

func TestTheForwarderSendsTheLatestSheet(t *testing.T) {
	var mu sync.Mutex
	var got []string
	release := make(chan struct{})
	first := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/sheet" || r.Header.Get("Authorization") != "Bearer "+token ||
			r.Header.Get("Content-Type") != "application/json" {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, string(b))
		hold := first
		first = false
		mu.Unlock()
		if hold {
			<-release // the wire is slow on the first sheet
		}
		w.Write([]byte(`{"kind":"snapshot"}`))
	}))
	defer srv.Close()

	f := NewForwarder(srv.URL+"/", token, zerolog.New(io.Discard))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go f.Run(ctx)

	f.Offer(answer(on("2026-12-11")))
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(got) == 1 })
	// While the wire holds the first, two more runs answer: only the newer goes.
	f.Offer(answer(on("2026-12-12")))
	f.Offer(`{"status":"success","data":{"status":"skipped"}}`) // a skip holds no sheet and changes nothing
	f.Offer(answer(on("2026-12-13")))
	close(release)
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(got) == 2 })
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(got, " ") != on("2026-12-11")+" "+on("2026-12-13") {
		t.Fatalf("sent %q", got)
	}
}

func TestAWireDownIsLoggedNotQueued(t *testing.T) {
	var mu sync.Mutex
	down := true
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if down {
			http.Error(w, "starting", http.StatusServiceUnavailable)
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

	f.Offer(answer(on("2026-12-11")))
	waitFor(t, func() bool { return strings.Contains(logs.String(), "live_wire_forward_failed") })
	if !strings.Contains(logs.String(), "wire answered 503") || !strings.Contains(logs.String(), `"failures":1`) {
		t.Fatalf("failure log: %s", logs.String())
	}
	mu.Lock()
	down = false
	mu.Unlock()
	f.Offer(answer(on("2026-12-12")))
	waitFor(t, func() bool { return strings.Contains(logs.String(), "live_wire_forward_back") })
	mu.Lock()
	defer mu.Unlock()
	if calls != 2 {
		t.Fatalf("a failed sheet was sent again: %d calls", calls)
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if ok() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out")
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
