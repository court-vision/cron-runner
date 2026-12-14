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
	deleted int
}

func newMemStore() *memStore { return &memStore{handled: map[string]map[int64]bool{}} }

func (m *memStore) add(kind string) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := m.nextID()
	m.events = append(m.events, task.Event{ID: id, Kind: kind, At: time.Now()})
	return id
}

func (m *memStore) nextID() int64 {
	var max int64
	for _, e := range m.events {
		if e.ID > max {
			max = e.ID
		}
	}
	return max + 1 + int64(m.deleted)
}

// addDue writes a due event for the time in `in` from now (ops.emit_due).
func (m *memStore) addDue(kind string, in time.Duration) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := m.nextID()
	due := time.Now().Add(in)
	m.events = append(m.events, task.Event{ID: id, Kind: kind, At: time.Now(), DueAt: &due})
	return id
}

// remove deletes an event (ops.cancel_due, or emit_due replacing it).
func (m *memStore) remove(id int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, e := range m.events {
		if e.ID == id {
			m.events = append(m.events[:i], m.events[i+1:]...)
			m.deleted++
			return
		}
	}
}

func (m *memStore) takes(kinds []string, kind string) bool {
	for _, k := range kinds {
		if k == kind {
			return true
		}
	}
	return false
}

func (m *memStore) Unhandled(_ context.Context, job string, kinds []string, maxAge time.Duration, limit int) ([]task.Event, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reads++
	var out []task.Event
	for _, e := range m.events {
		if m.handled[job][e.ID] || !m.takes(kinds, e.Kind) {
			continue
		}
		if e.DueAt != nil && e.DueAt.After(time.Now()) {
			continue // not due yet
		}
		if e.DueAt == nil && time.Since(e.At) > maxAge {
			continue
		}
		out = append(out, e)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i].DueAt, out[j].DueAt
		switch {
		case a == nil || b == nil:
			return a == nil && b != nil
		case !a.Equal(*b):
			return a.Before(*b)
		}
		return out[i].ID < out[j].ID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *memStore) NextDue(_ context.Context, job string, kinds []string) (time.Duration, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var next *time.Time
	for _, e := range m.events {
		if e.DueAt == nil || m.handled[job][e.ID] || !m.takes(kinds, e.Kind) {
			continue
		}
		if next == nil || e.DueAt.Before(*next) {
			next = e.DueAt
		}
	}
	if next == nil {
		return 0, false, nil
	}
	return time.Until(*next), true, nil
}

func (m *memStore) MarkHandled(_ context.Context, job string, ids []int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.handled[job] == nil {
		m.handled[job] = map[int64]bool{}
	}
	exists := map[int64]bool{}
	for _, e := range m.events {
		exists[e.ID] = true
	}
	for _, id := range ids {
		if exists[id] { // as the Postgres store: an event gone meanwhile is not marked
			m.handled[job][id] = true
		}
	}
	return nil
}

func (m *memStore) Prune(context.Context, time.Duration) (int64, error) { return 0, nil }

// fakeRunner records each call's event ids per job.
type fakeRunner struct {
	mu      sync.Mutex
	calls   map[string][][]int64
	fail    map[string]bool
	hold    chan struct{}      // when set, each call waits on it
	started chan struct{}      // when set, each call says so before waiting on hold
	during  func([]task.Event) // when set, runs inside each call (the endpoint's own writes)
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
	if f.during != nil {
		f.during(events)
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

func (f *fakeRunner) setFail(job string, fail bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail[job] = fail
}

func (f *fakeRunner) callsOf(job string) [][]int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]int64(nil), f.calls[job]...)
}

// holdForTests is the hold the hold tests use: far longer than the sleeps they make inside it,
// so a slow scheduler can't end it early.
const holdForTests = 400 * time.Millisecond

func newTestDispatcher(store Store, runner Runner, jobs map[string][]string) *Dispatcher {
	d := NewDispatcher(store, runner, jobs, zerolog.New(io.Discard))
	d.join = 20 * time.Millisecond
	d.slack = 5 * time.Millisecond
	d.retry = 80 * time.Millisecond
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

// A failed run holds the job RetryFailed: a backstop inside the hold sends it
// nothing and the event goes once the hold ends, then never again.
func TestAFailedRunIsSentAgainAfterTheHold(t *testing.T) {
	store, runner := newMemStore(), newFakeRunner()
	d := newTestDispatcher(store, runner, map[string][]string{"daily-rankings": {"post_game.finished"}})
	ctx := context.Background()
	d.retry = holdForTests
	defer func() { d.Stop(); d.Wait() }()
	runner.setFail("daily-rankings", true)

	store.add("post_game.finished")
	d.Notified(ctx, "post_game.finished")
	waitFor(t, func() bool { return len(runner.callsOf("daily-rankings")) == 1 }, "the failed call")
	start := time.Now()

	runner.setFail("daily-rankings", false)
	d.FlushAll(ctx) // the backstop, inside the hold
	if calls := runner.callsOf("daily-rankings"); len(calls) != 1 {
		t.Fatalf("calls = %v, want none during the hold", calls)
	}
	waitFor(t, func() bool { return len(runner.callsOf("daily-rankings")) == 2 }, "the call at the hold's end")
	if waited := time.Since(start); waited < holdForTests-50*time.Millisecond {
		t.Errorf("sent again after %v, want about RetryFailed", waited)
	}
	if calls := runner.callsOf("daily-rankings"); calls[1][0] != 1 {
		t.Fatalf("calls = %v, want the event sent again", calls)
	}
	d.FlushAll(ctx)
	if got := runner.callsOf("daily-rankings"); len(got) != 2 {
		t.Errorf("handled event sent a third time: %v", got)
	}
}

// Notifies during a hold (an endpoint down while writes keep coming) make no
// calls: the job is called once when the hold ends, with everything.
func TestNotifiesDuringAHoldWaitForItsEnd(t *testing.T) {
	store, runner := newMemStore(), newFakeRunner()
	d := newTestDispatcher(store, runner, pickupsJob)
	ctx := context.Background()
	d.retry = holdForTests
	defer func() { d.Stop(); d.Wait() }()
	runner.setFail("scheduled-pickups", true)

	store.addDue("pickup.due", -time.Second)
	d.FlushAll(ctx)
	start := time.Now()
	for i := 0; i < 3; i++ {
		store.addDue("pickup.due", -time.Second)
		d.Notified(ctx, "pickup.due")
		time.Sleep(25 * time.Millisecond) // past the join: each notify's flush runs
	}
	if calls := runner.callsOf("scheduled-pickups"); len(calls) != 1 {
		t.Fatalf("calls = %v, want only the failed one during the hold", calls)
	}
	runner.setFail("scheduled-pickups", false)
	waitFor(t, func() bool { return len(runner.callsOf("scheduled-pickups")) == 2 }, "the call at the hold's end")
	if waited := time.Since(start); waited < holdForTests-50*time.Millisecond {
		t.Errorf("called again after %v, want about RetryFailed", waited)
	}
	if calls := runner.callsOf("scheduled-pickups"); len(calls[1]) != 4 {
		t.Errorf("calls = %v, want all 4 events in the call after the hold", calls)
	}
}

// A notify while a call is going that then fails is not run straight after it:
// it waits for the hold's end like any other.
func TestAFlushAskedDuringAFailedCallWaitsForTheHold(t *testing.T) {
	store, runner := newMemStore(), newFakeRunner()
	d := newTestDispatcher(store, runner, map[string][]string{"engine": {"verdicts.changed"}})
	ctx := context.Background()
	d.retry = holdForTests
	defer func() { d.Stop(); d.Wait() }()
	runner.setFail("engine", true)
	runner.hold = make(chan struct{})
	runner.started = make(chan struct{}, 2)

	store.add("verdicts.changed")
	d.Notified(ctx, "verdicts.changed")
	signal(t, runner.started, "the first call")
	store.add("verdicts.changed")
	d.Notified(ctx, "verdicts.changed")
	time.Sleep(40 * time.Millisecond) // its flush finds the first still going
	release(t, runner.hold, "the first call (fails)")
	start := time.Now()

	time.Sleep(30 * time.Millisecond)
	if calls := runner.callsOf("engine"); len(calls) != 1 {
		t.Fatalf("calls = %v, want no call straight after the failure", calls)
	}
	runner.setFail("engine", false)
	signal(t, runner.started, "the call at the hold's end")
	release(t, runner.hold, "the call at the hold's end")
	if waited := time.Since(start); waited < holdForTests-50*time.Millisecond {
		t.Errorf("called again after %v, want about RetryFailed", waited)
	}
	waitFor(t, func() bool { return len(runner.callsOf("engine")) == 2 }, "the second call")
	if calls := runner.callsOf("engine"); len(calls[1]) != 2 {
		t.Errorf("calls = %v, want both events after the hold", calls)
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

// ---- due events (backend migration 0069) ----

var pickupsJob = map[string][]string{"scheduled-pickups": {"pickup.due", "lane.due"}}

// A due event waits for its time, then goes out once, with no notify at that time.
func TestADueEventIsSentWhenItFallsDue(t *testing.T) {
	store, runner := newMemStore(), newFakeRunner()
	d := newTestDispatcher(store, runner, pickupsJob)
	ctx := context.Background()
	defer func() { d.Stop(); d.Wait() }()

	id := store.addDue("pickup.due", 150*time.Millisecond)
	d.Notified(ctx, "pickup.due") // the write's notify: a read, no call yet
	waitFor(t, func() bool { _, ok := d.NextDue()["scheduled-pickups"]; return ok }, "the job's due timer")
	if calls := runner.callsOf("scheduled-pickups"); len(calls) != 0 {
		t.Fatalf("sent before it was due: %v", calls)
	}
	waitFor(t, func() bool { return len(runner.callsOf("scheduled-pickups")) == 1 }, "the due call")
	if calls := runner.callsOf("scheduled-pickups"); calls[0][0] != id {
		t.Fatalf("calls = %v", calls)
	}
	time.Sleep(50 * time.Millisecond)
	d.FlushAll(ctx)
	if calls := runner.callsOf("scheduled-pickups"); len(calls) != 1 {
		t.Errorf("handled due event sent again: %v", calls)
	}
	if _, ok := d.NextDue()["scheduled-pickups"]; ok {
		t.Error("a timer is left with nothing due")
	}
}

// A row's time moving replaces its event: the timer follows the new one.
func TestAReplacedDueEventMovesTheTimer(t *testing.T) {
	store, runner := newMemStore(), newFakeRunner()
	d := newTestDispatcher(store, runner, pickupsJob)
	ctx := context.Background()
	defer func() { d.Stop(); d.Wait() }()

	first := store.addDue("pickup.due", time.Hour)
	d.FlushAll(ctx)
	far := d.NextDue()["scheduled-pickups"]
	if time.Until(far) < 59*time.Minute {
		t.Fatalf("timer at %v, want an hour out", far)
	}
	store.remove(first)
	second := store.addDue("pickup.due", 30*time.Millisecond)
	d.Notified(ctx, "pickup.due")
	waitFor(t, func() bool { return len(runner.callsOf("scheduled-pickups")) == 1 }, "the moved event's call")
	if calls := runner.callsOf("scheduled-pickups"); calls[0][0] != second {
		t.Fatalf("calls = %v, want the new event alone", calls)
	}
}

// A burst of due rows goes out the job's batch at a time, and what one flush
// leaves (maxRounds) goes a moment later, not at the backstop.
func TestDueEventsGoOutABatchAtATime(t *testing.T) {
	store, runner := newMemStore(), newFakeRunner()
	d := newTestDispatcher(store, runner, pickupsJob)
	d.SetBatches(map[string]int{"scheduled-pickups": 2})
	ctx := context.Background()
	defer func() { d.Stop(); d.Wait() }()

	for i := 0; i < 2*maxRounds+3; i++ {
		store.addDue("pickup.due", -time.Minute)
	}
	d.FlushAll(ctx)
	if calls := runner.callsOf("scheduled-pickups"); len(calls) != maxRounds {
		t.Fatalf("first flush made %d calls, want %d", len(calls), maxRounds)
	}
	waitFor(t, func() bool { return len(runner.callsOf("scheduled-pickups")) == maxRounds+2 }, "the rest")
	for i, c := range runner.callsOf("scheduled-pickups") {
		if want := 2; i == maxRounds+1 {
			want = 1
			if len(c) != want {
				t.Errorf("call %d carried %d, want %d", i, len(c), want)
			}
		} else if len(c) != want {
			t.Errorf("call %d carried %d, want %d", i, len(c), want)
		}
	}
}

// A failed call leaves its due events, sent again RetryFailed later.
func TestAFailedDueCallIsRetriedSoon(t *testing.T) {
	store, runner := newMemStore(), newFakeRunner()
	d := newTestDispatcher(store, runner, pickupsJob)
	ctx := context.Background()
	defer func() { d.Stop(); d.Wait() }()
	runner.setFail("scheduled-pickups", true)

	store.addDue("lane.due", -time.Second)
	d.FlushAll(ctx)
	start := time.Now()
	if calls := runner.callsOf("scheduled-pickups"); len(calls) != 1 {
		t.Fatalf("calls = %v, want the failed one", calls)
	}
	runner.setFail("scheduled-pickups", false)
	waitFor(t, func() bool { return len(runner.callsOf("scheduled-pickups")) == 2 }, "the retry")
	if waited := time.Since(start); waited < 60*time.Millisecond {
		t.Errorf("retried after %v, want about RetryFailed", waited)
	}
}

// The run's own write replaces the event that started it (a claim's lease): the
// mark skips it and the rest of the batch is still marked.
func TestAnEventReplacedDuringItsCallIsNotMarked(t *testing.T) {
	store, runner := newMemStore(), newFakeRunner()
	d := newTestDispatcher(store, runner, pickupsJob)
	ctx := context.Background()
	defer func() { d.Stop(); d.Wait() }()

	claimed := store.addDue("pickup.due", -time.Second)
	other := store.addDue("pickup.due", -time.Second)
	var lease int64
	runner.during = func([]task.Event) {
		if lease == 0 {
			store.remove(claimed)
			lease = store.addDue("pickup.due", time.Hour)
		}
	}
	d.FlushAll(ctx)
	if calls := runner.callsOf("scheduled-pickups"); len(calls) != 1 || len(calls[0]) != 2 {
		t.Fatalf("calls = %v", calls)
	}
	if !store.handled["scheduled-pickups"][other] || store.handled["scheduled-pickups"][claimed] {
		t.Errorf("handled = %v", store.handled)
	}
	if at := d.NextDue()["scheduled-pickups"]; time.Until(at) < 59*time.Minute {
		t.Errorf("timer at %v, want the lease's end", at)
	}
}

// A due event is sent however late (a day overdue still settles), unlike a plain one.
func TestAnOverdueEventIsStillSent(t *testing.T) {
	store, runner := newMemStore(), newFakeRunner()
	d := newTestDispatcher(store, runner, pickupsJob)
	defer func() { d.Stop(); d.Wait() }()
	store.addDue("pickup.due", -CatchUp-time.Hour)
	d.FlushAll(context.Background())
	if calls := runner.callsOf("scheduled-pickups"); len(calls) != 1 {
		t.Errorf("calls = %v, want the overdue event", calls)
	}
}

// Stop cancels a timer set far ahead, so Wait returns at shutdown.
func TestStopCancelsDueTimers(t *testing.T) {
	store, runner := newMemStore(), newFakeRunner()
	d := newTestDispatcher(store, runner, pickupsJob)
	store.addDue("pickup.due", 24*time.Hour)
	d.FlushAll(context.Background())
	if len(d.NextDue()) != 1 {
		t.Fatal("no timer set")
	}
	d.Stop()
	done := make(chan struct{})
	go func() { d.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Wait blocked on a cancelled timer")
	}
	d.FlushAll(context.Background())
	if len(d.NextDue()) != 0 {
		t.Error("a timer set after Stop")
	}
}
