package events

import (
	"context"
	"errors"
	"io"
	"sort"
	"sync"
	"testing"
	"time"

	"cron-runner/internal/task"

	"github.com/rs/zerolog"
)

// memStore is ops.events in memory.
type memStore struct {
	mu      sync.Mutex
	events  []task.Event
	handled map[string]map[int64]bool
	reads   int
}

func newMemStore() *memStore { return &memStore{handled: map[string]map[int64]bool{}} }

func (m *memStore) add(kind string) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := int64(len(m.events) + 1)
	m.events = append(m.events, task.Event{ID: id, Kind: kind, At: time.Now()})
	return id
}

func (m *memStore) Unhandled(_ context.Context, job string, kinds []string, maxAge time.Duration, limit int) ([]task.Event, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reads++
	var out []task.Event
	for _, e := range m.events {
		if m.handled[job][e.ID] || time.Since(e.At) > maxAge {
			continue
		}
		for _, k := range kinds {
			if e.Kind == k {
				out = append(out, e)
			}
		}
		if len(out) == limit {
			break
		}
	}
	return out, nil
}

func (m *memStore) MarkHandled(_ context.Context, job string, ids []int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.handled[job] == nil {
		m.handled[job] = map[int64]bool{}
	}
	for _, id := range ids {
		m.handled[job][id] = true
	}
	return nil
}

func (m *memStore) Prune(context.Context, time.Duration) (int64, error) { return 0, nil }

// fakeRunner records each call's event ids per job.
type fakeRunner struct {
	mu      sync.Mutex
	calls   map[string][][]int64
	fail    map[string]bool
	hold    chan struct{} // when set, each call waits on it
	started chan struct{} // when set, each call says so before waiting on hold
}

func newFakeRunner() *fakeRunner {
	return &fakeRunner{calls: map[string][][]int64{}, fail: map[string]bool{}}
}

func (f *fakeRunner) RunEvents(job string, events []task.Event) error {
	if f.started != nil {
		f.started <- struct{}{}
	}
	if f.hold != nil {
		<-f.hold
	}
	ids := make([]int64, len(events))
	for i, e := range events {
		ids[i] = e.ID
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[job] = append(f.calls[job], ids)
	if f.fail[job] {
		return errors.New("endpoint down")
	}
	return nil
}

func (f *fakeRunner) callsOf(job string) [][]int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]int64(nil), f.calls[job]...)
}

func newTestDispatcher(store Store, runner Runner, jobs map[string][]string) *Dispatcher {
	d := NewDispatcher(store, runner, jobs, zerolog.New(io.Discard))
	d.join = 20 * time.Millisecond
	return d
}

func TestABurstOfWritesIsOneCall(t *testing.T) {
	store, runner := newMemStore(), newFakeRunner()
	d := newTestDispatcher(store, runner, map[string][]string{"daily-rankings": {"post_game.finished"}})
	ctx := context.Background()

	for i := 0; i < 5; i++ {
		store.add("post_game.finished")
		d.Notified(ctx, "post_game.finished")
	}
	d.Wait()

	calls := runner.callsOf("daily-rankings")
	if len(calls) != 1 || len(calls[0]) != 5 {
		t.Fatalf("calls = %v, want one call with 5 events", calls)
	}

	// Handled: the backstop sends nothing again
	d.FlushAll(ctx)
	if got := runner.callsOf("daily-rankings"); len(got) != 1 {
		t.Errorf("calls after backstop = %v, want still 1", got)
	}
}

func TestKindsNoJobTakesAreIgnored(t *testing.T) {
	store, runner := newMemStore(), newFakeRunner()
	d := newTestDispatcher(store, runner, map[string][]string{"daily-rankings": {"post_game.finished"}})
	store.add("pre_game.finished")
	if d.Takes("pre_game.finished") {
		t.Error("Takes a kind no job takes")
	}
	d.Notified(context.Background(), "pre_game.finished")
	d.Wait()
	d.FlushAll(context.Background())
	if len(runner.callsOf("daily-rankings")) != 0 || store.reads != 1 {
		t.Errorf("calls = %v, reads = %d; want none and the one backstop read", runner.calls, store.reads)
	}
}

func TestOneEventFeedsEveryJobThatTakesIt(t *testing.T) {
	store, runner := newMemStore(), newFakeRunner()
	d := newTestDispatcher(store, runner, map[string][]string{
		"engine":        {"verdicts.changed", "post_game.finished"},
		"late-scratch":  {"verdicts.changed"},
		"daily-ranking": {"post_game.finished"},
	})
	store.add("verdicts.changed")
	d.Notified(context.Background(), "verdicts.changed")
	d.Wait()

	for _, job := range []string{"engine", "late-scratch"} {
		if calls := runner.callsOf(job); len(calls) != 1 || calls[0][0] != 1 {
			t.Errorf("%s calls = %v, want [[1]]", job, calls)
		}
	}
	if calls := runner.callsOf("daily-ranking"); len(calls) != 0 {
		t.Errorf("daily-ranking took a verdict: %v", calls)
	}
}

func TestAFailedRunIsSentAgainByTheBackstop(t *testing.T) {
	store, runner := newMemStore(), newFakeRunner()
	d := newTestDispatcher(store, runner, map[string][]string{"daily-rankings": {"post_game.finished"}})
	ctx := context.Background()
	runner.fail["daily-rankings"] = true

	store.add("post_game.finished")
	d.Notified(ctx, "post_game.finished")
	d.Wait()
	if calls := runner.callsOf("daily-rankings"); len(calls) != 1 {
		t.Fatalf("calls = %v, want 1 (failed)", calls)
	}

	runner.fail["daily-rankings"] = false
	d.FlushAll(ctx) // the backstop
	calls := runner.callsOf("daily-rankings")
	if len(calls) != 2 || calls[1][0] != 1 {
		t.Fatalf("calls = %v, want the event sent again", calls)
	}
	d.FlushAll(ctx)
	if got := runner.callsOf("daily-rankings"); len(got) != 2 {
		t.Errorf("handled event sent a third time: %v", got)
	}
}

// An event written while the job's call is going is sent right after it, not left for the backstop.
func TestAnEventDuringARunIsSentAfterIt(t *testing.T) {
	store, runner := newMemStore(), newFakeRunner()
	runner.hold = make(chan struct{})
	d := newTestDispatcher(store, runner, map[string][]string{"engine": {"verdicts.changed"}})
	ctx := context.Background()

	runner.started = make(chan struct{}, 2)

	store.add("verdicts.changed")
	d.Notified(ctx, "verdicts.changed")
	signal(t, runner.started, "the first call") // its batch is fixed: event 1 alone

	store.add("verdicts.changed")
	d.Notified(ctx, "verdicts.changed")
	time.Sleep(60 * time.Millisecond) // its flush finds the first still going

	release(t, runner.hold, "the first call")
	release(t, runner.hold, "the second call (event 2)")
	d.Wait()

	calls := runner.callsOf("engine")
	var ids []int64
	for _, c := range calls {
		ids = append(ids, c...)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	if len(calls) != 2 || len(ids) != 2 || ids[0] != 1 || ids[1] != 2 {
		t.Fatalf("calls = %v, want [[1] [2]]", calls)
	}
}

func TestOldEventsAreNotSent(t *testing.T) {
	store, runner := newMemStore(), newFakeRunner()
	d := newTestDispatcher(store, runner, map[string][]string{"daily-rankings": {"post_game.finished"}})
	store.add("post_game.finished")
	store.events[0].At = time.Now().Add(-CatchUp - time.Minute)
	d.FlushAll(context.Background())
	if calls := runner.callsOf("daily-rankings"); len(calls) != 0 {
		t.Errorf("a day-old event was sent: %v", calls)
	}
}

// signal waits for one value on ch, or fails the test after a few seconds.
func signal(t *testing.T, ch chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// release lets one held call return, or fails the test if none is waiting.
func release(t *testing.T, hold chan struct{}, what string) {
	t.Helper()
	select {
	case hold <- struct{}{}:
	case <-time.After(5 * time.Second):
		t.Fatalf("nothing waiting to release: %s", what)
	}
}

// The listener's Run returns only once a backstop flush it started has ended,
// so shutdown gives a run that is going its drain window.
func TestRunWaitsForABackstopFlush(t *testing.T) {
	store, runner := newMemStore(), newFakeRunner()
	runner.hold = make(chan struct{})
	runner.started = make(chan struct{}, 1)
	d := newTestDispatcher(store, runner, map[string][]string{"engine": {"verdict.changed"}})
	store.add("verdict.changed")

	l := NewListener("postgres://nobody@127.0.0.1:1/none?connect_timeout=1", d, store, zerolog.New(io.Discard))
	l.backstop = 20 * time.Millisecond
	l.retryWait = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { l.Run(ctx); close(done) }()

	signal(t, runner.started, "the backstop's call")
	cancel()
	select {
	case <-done:
		t.Fatal("Run returned while the backstop's call was still going")
	case <-time.After(100 * time.Millisecond):
	}
	release(t, runner.hold, "the backstop's call")
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after the call ended")
	}
}
