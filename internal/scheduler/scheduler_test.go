package scheduler

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"cron-runner/internal/task"

	"github.com/rs/zerolog"
)

type recordTask struct {
	mu     sync.Mutex
	runs   [][]task.Event
	block  chan struct{} // when set, a run waits on it
	err    error
	active int
	most   int
}

func (r *recordTask) Name() string { return "record" }

func (r *recordTask) Run(ctx context.Context) error {
	r.mu.Lock()
	r.active++
	if r.active > r.most {
		r.most = r.active
	}
	r.runs = append(r.runs, task.EventsFrom(ctx))
	block := r.block
	r.mu.Unlock()
	if block != nil {
		<-block
	}
	r.mu.Lock()
	r.active--
	r.mu.Unlock()
	return r.err
}

func TestRunEventsPassesTheEventsAndRecordsTheRun(t *testing.T) {
	s := New(zerolog.New(io.Discard))
	rt := &recordTask{}
	if err := s.Register(JobDef{Name: "build", Schedule: "0 10 * * *", On: []string{"post_game.finished"}, Task: rt, Singleton: true}); err != nil {
		t.Fatal(err)
	}
	events := []task.Event{{ID: 1, Kind: "post_game.finished"}, {ID: 2, Kind: "post_game.finished"}}
	if err := s.RunEvents("build", events); err != nil {
		t.Fatal(err)
	}
	if len(rt.runs) != 1 || len(rt.runs[0]) != 2 || rt.runs[0][1].ID != 2 {
		t.Fatalf("runs = %+v", rt.runs)
	}
	st := s.Statuses()[0]
	if st.LastResult != "success" || st.RunCount != 1 || len(st.RecentRuns) != 1 || st.RecentRuns[0].Trigger != TriggerEvent {
		t.Errorf("status = %+v", st)
	}
	if len(st.On) != 1 || st.On[0] != "post_game.finished" {
		t.Errorf("status On = %v", st.On)
	}

	rt.err = errors.New("boom")
	if err := s.RunEvents("build", events); err == nil {
		t.Error("a failed run returned no error")
	}
	if st := s.Statuses()[0]; st.LastResult != "failure" || st.LastError != "boom" {
		t.Errorf("status after failure = %+v", st)
	}
}

func TestRunEventsRefusesClockOnlyAndUnknownJobs(t *testing.T) {
	s := New(zerolog.New(io.Discard))
	if err := s.Register(JobDef{Name: "tick", Schedule: "* * * * *", Task: &recordTask{}}); err != nil {
		t.Fatal(err)
	}
	if err := s.RunEvents("tick", nil); err == nil {
		t.Error("a clock-only job took events")
	}
	if err := s.RunEvents("nope", nil); err == nil {
		t.Error("an unknown job took events")
	}
	if err := s.Register(JobDef{Name: "nothing", Task: &recordTask{}}); err == nil {
		t.Error("a job with neither clock nor events registered")
	}
}

// Event runs of one job never overlap: the second waits for the first.
func TestEventRunsOfAJobDoNotOverlap(t *testing.T) {
	s := New(zerolog.New(io.Discard))
	rt := &recordTask{block: make(chan struct{})}
	if err := s.Register(JobDef{Name: "engine", On: []string{"verdicts.changed"}, Task: rt}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _ = s.RunEvents("engine", []task.Event{{ID: 1}}) }()
	}
	time.Sleep(50 * time.Millisecond)
	for i := 0; i < 3; i++ {
		rt.block <- struct{}{}
	}
	wg.Wait()
	if rt.most != 1 || len(rt.runs) != 3 {
		t.Errorf("most at once = %d, runs = %d; want 1 and 3", rt.most, len(rt.runs))
	}
	if st := s.Statuses()[0]; st.Schedule != "" || st.NextRun != nil || st.RunCount != 3 {
		t.Errorf("event-only status = %+v", st)
	}
}

// A clock tick of a job that also takes events waits behind an event run, and
// the status follows the run that is going: once the event run ends and the
// tick's run starts, the job shows running, not the event run's success.
func TestAClockTickBehindAnEventRunShowsItsOwnRun(t *testing.T) {
	s := New(zerolog.New(io.Discard))
	rt := &recordTask{block: make(chan struct{})}
	def := JobDef{Name: "build", Schedule: "* * * * * *", WithSeconds: true, Singleton: true,
		On: []string{"post_game.finished"}, Task: rt}
	if err := s.Register(def); err != nil {
		t.Fatal(err)
	}
	status := func() JobStatus { return s.Statuses()[0] }
	runs := func() int { rt.mu.Lock(); defer rt.mu.Unlock(); return len(rt.runs) }
	wait := func(ok func() bool, what string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !ok() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	eventDone := make(chan error, 1)
	go func() { eventDone <- s.RunEvents("build", []task.Event{{ID: 1}}) }()
	wait(func() bool { return runs() == 1 }, "the event run")
	s.Start()
	defer func() { _ = s.Shutdown(context.Background()) }()
	time.Sleep(1200 * time.Millisecond) // a tick has fired and waits for the slot

	rt.block <- struct{}{} // the event run ends
	if err := <-eventDone; err != nil {
		t.Fatal(err)
	}
	wait(func() bool { return runs() == 2 }, "the clock run")
	if st := status(); st.LastResult != "running" {
		t.Errorf("while the clock run goes, last_result = %q, want running", st.LastResult)
	}
	rt.block <- struct{}{} // the clock run ends
	wait(func() bool { return status().LastResult == "success" && status().RunCount == 2 }, "the clock run recorded")
	if got := status().RecentRuns; len(got) != 2 || got[0].Trigger != TriggerEvent || got[1].Trigger != TriggerClock {
		t.Errorf("recent runs = %+v, want an event run then a clock run", got)
	}
	close(rt.block) // later ticks run straight through
}

// A clock tick that gives up waiting behind an event run is skipped: the
// status stays the event run's, which is still going.
func TestASkippedTickLeavesTheEventRunsStatus(t *testing.T) {
	s := New(zerolog.New(io.Discard))
	rt := &recordTask{block: make(chan struct{})}
	def := JobDef{Name: "build", Schedule: "* * * * * *", WithSeconds: true, Singleton: true,
		Timeout: 200 * time.Millisecond, On: []string{"post_game.finished"}, Task: rt}
	if err := s.Register(def); err != nil {
		t.Fatal(err)
	}
	eventDone := make(chan error, 1)
	go func() { eventDone <- s.RunEvents("build", []task.Event{{ID: 1}}) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		rt.mu.Lock()
		n := len(rt.runs)
		rt.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the event run")
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.Start()
	defer func() { _ = s.Shutdown(context.Background()) }()
	time.Sleep(1500 * time.Millisecond) // a tick fired, waited 200 ms and gave up

	st := s.Statuses()[0]
	if st.LastResult != "running" || st.RunCount != 0 {
		t.Errorf("while the event run goes: last_result = %q, runs = %d; want running and 0", st.LastResult, st.RunCount)
	}
	close(rt.block) // the event run ends; later ticks run straight through
	if err := <-eventDone; err != nil {
		t.Fatal(err)
	}
}

// A tick that Rest passes over is neither run nor recorded; once Rest says
// no, the ticks run and are recorded as any clock-only job's are.
func TestARestingTickIsPassedOver(t *testing.T) {
	s := New(zerolog.New(io.Discard))
	rt := &recordTask{}
	var mu sync.Mutex
	resting := true
	asked := 0
	def := JobDef{Name: "live-stats", Schedule: "* * * * * *", WithSeconds: true, Singleton: true, Task: rt,
		Rest: func(time.Time) bool { mu.Lock(); defer mu.Unlock(); asked++; return resting }}
	if err := s.Register(def); err != nil {
		t.Fatal(err)
	}
	runs := func() int { rt.mu.Lock(); defer rt.mu.Unlock(); return len(rt.runs) }
	s.Start()
	defer func() { _ = s.Shutdown(context.Background()) }()

	time.Sleep(2200 * time.Millisecond) // two ticks or so, both resting
	mu.Lock()
	n := asked
	mu.Unlock()
	if n == 0 {
		t.Fatal("Rest was never asked")
	}
	// Still resting while these are read, so no tick can slip in between.
	if got := runs(); got != 0 {
		t.Errorf("%d runs while resting, want 0", got)
	}
	if st := s.Statuses()[0]; st.RunCount != 0 || st.LastResult != "never" || st.LastRun != nil {
		t.Errorf("while resting, status = %+v; want no run recorded", st)
	}
	mu.Lock()
	resting = false
	mu.Unlock()

	// Wait for a finished run. A later tick may already be marked running,
	// so judge the finished run by its own record, not last_result.
	var st JobStatus
	deadline := time.Now().Add(5 * time.Second)
	for st = s.Statuses()[0]; len(st.RecentRuns) == 0; st = s.Statuses()[0] {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for a tick to run once the rest ended")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if runs() == 0 || st.RunCount == 0 || st.RecentRuns[0].Result != "success" || st.RecentRuns[0].Trigger != TriggerClock {
		t.Errorf("after the rest, status = %+v; want a recorded clock run", st)
	}
}
