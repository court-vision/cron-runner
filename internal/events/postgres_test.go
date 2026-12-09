package events

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"
)

// TestListenerAgainstPostgres runs the listener on a real database that has the
// backend's migrations applied (0066: ops.events and the pipeline_batches
// trigger). Set CRON_RUNNER_TEST_DATABASE_URL to run it; it is skipped otherwise.
// It truncates ops.events and ops.events_handled.
func TestListenerAgainstPostgres(t *testing.T) {
	url := os.Getenv("CRON_RUNNER_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("CRON_RUNNER_TEST_DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	db, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close(context.Background())
	if _, err := db.Exec(ctx, "TRUNCATE ops.events, ops.events_handled RESTART IDENTITY"); err != nil {
		t.Fatal(err)
	}
	// An event written while nobody listened: caught up at connect.
	if _, err := db.Exec(ctx, `SELECT ops.emit_event('post_game.finished', '{"dates": ["2026-12-07"]}')`); err != nil {
		t.Fatal(err)
	}

	store, err := NewPGStore(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	runner := newFakeRunner()
	d := NewDispatcher(store, runner, map[string][]string{"daily-rankings": {"post_game.finished"}}, zerolog.New(io.Discard))
	d.join = 50 * time.Millisecond
	l := NewListener(url, d, store, zerolog.New(io.Discard))
	lctx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { l.Run(lctx); close(done) }()
	defer func() { stop(); <-done }()

	waitFor(t, func() bool { return len(runner.callsOf("daily-rankings")) == 1 }, "catch-up call")
	if !l.Status().Connected {
		t.Error("status not connected")
	}

	// A post-game batch that finishes: the trigger's event, notified, sent once.
	var batch string
	err = db.QueryRow(ctx, `INSERT INTO nba.pipeline_batches (id, category, nba_date, triggered_at, decision, reason, forced, pipelines, alerted)
		VALUES (gen_random_uuid(), 'post_game', '2026-12-08', now(), 'dispatched', 'due', false, '{}', false) RETURNING id::text`).Scan(&batch)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Exec(context.Background(), "DELETE FROM nba.pipeline_batches WHERE id = $1", batch)
	if _, err := db.Exec(ctx, "UPDATE nba.pipeline_batches SET completed_at = now() WHERE id = $1", batch); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(runner.callsOf("daily-rankings")) == 2 }, "notified call")

	calls := runner.callsOf("daily-rankings")
	if len(calls[0]) != 1 || calls[0][0] != 1 || len(calls[1]) != 1 || calls[1][0] != 2 {
		t.Fatalf("calls = %v, want [[1] [2]]", calls)
	}
	// The dispatcher marks a call's events handled after the call returns.
	waitFor(t, func() bool {
		left, err := store.Unhandled(ctx, "daily-rankings", []string{"post_game.finished"}, CatchUp, Batch)
		return err == nil && len(left) == 0
	}, "both events handled")
	// What the endpoint was sent: the trigger's keys
	var keys []byte
	if err := db.QueryRow(ctx, "SELECT keys FROM ops.events WHERE id = 2").Scan(&keys); err != nil {
		t.Fatal(err)
	}
	var k struct {
		Dates   []string `json:"dates"`
		Batches []string `json:"batches"`
	}
	if err := json.Unmarshal(keys, &k); err != nil || len(k.Dates) != 1 || k.Dates[0] != "2026-12-08" || k.Batches[0] != batch {
		t.Errorf("keys = %s", keys)
	}

	// Another job is still owed both: handled is per job.
	other, err := store.Unhandled(ctx, "engine", []string{"post_game.finished"}, CatchUp, Batch)
	if err != nil || len(other) != 2 {
		t.Errorf("engine's unhandled = %v (%v), want both events", other, err)
	}
	if n, err := store.Prune(ctx, Retention); err != nil || n != 0 {
		t.Errorf("prune of fresh events = %d (%v)", n, err)
	}
}

func waitFor(t *testing.T, ok func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
