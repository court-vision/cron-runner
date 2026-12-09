package task

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"cron-runner/internal/config"
	"cron-runner/internal/pipeline"

	"github.com/rs/zerolog"
)

// An event run sends its events in the body, every attempt; a clock run sends none.
func TestEventRunSendsItsEventsOnEveryAttempt(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		requests++
		n := requests
		mu.Unlock()
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable) // retried
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	cfg := &config.Config{
		BackendURL: srv.URL, PipelineAuth: "t", MaxRetries: 2,
		InitialBackoff: time.Millisecond, MaxBackoff: time.Millisecond, BackoffFactor: 1, RequestTimeout: time.Second,
	}
	tt := &TriggerTask{Client: pipeline.NewClient(cfg, zerolog.New(io.Discard)), Endpoint: "/x", Log: zerolog.New(io.Discard)}

	events := []Event{{ID: 7, Kind: "post_game.finished", Keys: json.RawMessage(`{"dates":["2026-12-08"]}`),
		At: time.Date(2026, 12, 9, 8, 50, 0, 0, time.UTC)}}
	if err := tt.Run(WithEvents(context.Background(), events)); err != nil {
		t.Fatal(err)
	}
	if len(bodies) != 2 {
		t.Fatalf("attempts = %d, want 2", len(bodies))
	}
	for i, b := range bodies {
		var got struct {
			Trigger string  `json:"trigger"`
			Events  []Event `json:"events"`
		}
		if err := json.Unmarshal([]byte(b), &got); err != nil {
			t.Fatalf("attempt %d body %q: %v", i+1, b, err)
		}
		if got.Trigger != "event" || len(got.Events) != 1 || got.Events[0].ID != 7 ||
			got.Events[0].Kind != "post_game.finished" || string(got.Events[0].Keys) != `{"dates":["2026-12-08"]}` {
			t.Errorf("attempt %d body = %s", i+1, b)
		}
	}

	bodies = nil
	if err := tt.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(bodies) != 1 || bodies[0] != "" {
		t.Errorf("clock run bodies = %q, want one empty body", bodies)
	}
}
