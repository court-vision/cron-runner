package task

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"gofer/internal/config"
	"gofer/internal/pipeline"

	"github.com/rs/zerolog"
)

// services answers /rerun and /prices with what the test sets, and notes the calls.
type services struct {
	mu            sync.Mutex
	rerun, prices http.HandlerFunc
	calls         []string
}

func (s *services) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.calls = append(s.calls, r.URL.Path)
	handler := s.rerun
	if r.URL.Path == "/prices" {
		handler = s.prices
	}
	s.mu.Unlock()
	handler(w, r)
}

// took is the calls since the last time it was asked.
func (s *services) took() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	calls := strings.Join(s.calls, " ")
	s.calls = nil
	return calls
}

func says(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func newFollowed(t *testing.T, s *services) *FollowedTask {
	t.Helper()
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	log := zerolog.New(io.Discard)
	client := pipeline.NewClient(&config.Config{
		DataPlatformURL: srv.URL, InitialBackoff: time.Millisecond, MaxBackoff: time.Millisecond, BackoffFactor: 1,
		RequestTimeout: 5 * time.Second,
	}, log)
	return &FollowedTask{
		First:         &TriggerTask{Client: client, Endpoint: "/rerun", Log: log},
		Follow:        &TriggerTask{Client: client, Endpoint: "/prices", Log: log},
		When:          pipeline.NewPrices,
		FollowTimeout: time.Second,
		RestUntil:     pipeline.RestUntil,
	}
}

const (
	published = `{"refreshed":{"outcome":"rerun","players":12}}`
	unchanged = `{"refreshed":{"outcome":"unchanged"}}`
	kept      = `{"status":"success","data":{"kept":3,"rest_until":null}}`
)

func TestAnAnswerWithNewsIsFollowed(t *testing.T) {
	s := &services{rerun: says(200, published), prices: says(200, kept)}
	followed := newFollowed(t, s)
	for _, c := range []struct {
		name   string
		rerun  http.HandlerFunc
		want   string
		failed bool
	}{
		{"new prices", says(200, published), "/rerun /prices", false},
		{"nothing moved", says(200, unchanged), "/rerun", false},
		{"the first call failed", says(404, published), "/rerun", true},
		{"new prices again", says(200, published), "/rerun /prices", false},
	} {
		s.rerun = c.rerun
		if err := followed.Run(context.Background()); (err != nil) != c.failed {
			t.Errorf("%s: err = %v", c.name, err)
		}
		if got := s.took(); got != c.want {
			t.Errorf("%s: called %q, want %q", c.name, got, c.want)
		}
	}
}

func TestTheFollowUpRestsUntilItsAnswerSays(t *testing.T) {
	s := &services{rerun: says(200, published)}
	followed := newFollowed(t, s)
	until := func(at time.Time) http.HandlerFunc {
		return says(200, fmt.Sprintf(`{"data":{"rest_until":%q}}`, at.UTC().Format(time.RFC3339Nano)))
	}
	run := func() string {
		t.Helper()
		if err := followed.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		return s.took()
	}

	s.prices = until(time.Now().Add(time.Hour))
	if got := run(); got != "/rerun /prices" {
		t.Fatalf("called %q", got)
	}
	if got := run(); got != "/rerun" {
		t.Errorf("at rest: called %q, want the rerun alone", got)
	}
	// The time comes, and an answer that names none ends the rest
	followed.restUntil.Store(time.Now().Add(-time.Second).UnixNano())
	s.prices = says(200, kept)
	for range 2 {
		if got := run(); got != "/rerun /prices" {
			t.Errorf("rested: called %q", got)
		}
	}
}

// A follow-up that fails, or hangs, is its own failure: the run's events are
// handled, and the next run doesn't wait for it.
func TestAFollowUpThatFailsDoesNotFailTheRun(t *testing.T) {
	s := &services{rerun: says(200, published), prices: says(503, "no")}
	followed := newFollowed(t, s)
	if err := followed.Run(context.Background()); err != nil {
		t.Fatalf("a refused follow-up failed the run: %v", err)
	}

	release := make(chan struct{})
	defer close(release)
	s.prices = func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}
	followed.FollowTimeout = 50 * time.Millisecond
	started := time.Now()
	if err := followed.Run(context.Background()); err != nil {
		t.Fatalf("a hung follow-up failed the run: %v", err)
	}
	if took := time.Since(started); took > 2*time.Second {
		t.Errorf("waited %v for a follow-up bounded at 50 ms", took)
	}
}
