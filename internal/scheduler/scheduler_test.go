package scheduler

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

// recordTask counts its runs, and how many went on at once.
type recordTask struct {
	mu           sync.Mutex
	runs         int
	active, most int
	block        chan struct{} // when set, a run waits on it
	err          error
}

func (r *recordTask) Name() string { return "record" }

func (r *recordTask) Run(context.Context) error {
	r.mu.Lock()
	r.runs++
	r.active++
	r.most = max(r.most, r.active)
	block := r.block
	r.mu.Unlock()
	if block != nil {
		<-block
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.active--
	return r.err
}

func (r *recordTask) ran() int { r.mu.Lock(); defer r.mu.Unlock(); return r.runs }

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// A singleton's ticks are passed over while a run is going, which the status shows; how
// each run turned out is recorded once it ends.
func TestARunIsRecordedAndNeverOverlapsItself(t *testing.T) {
	s := New(zerolog.New(io.Discard))
	rt := &recordTask{block: make(chan struct{}), err: errors.New("boom")}
	if err := s.Register(JobDef{Name: "news", Schedule: "* * * * * *", WithSeconds: true, Singleton: true, Task: rt}); err != nil {
		t.Fatal(err)
	}
	if st := s.Statuses()[0]; st.LastResult != "never" || st.LastRun != nil {
		t.Errorf("before its first tick, status = %+v", st)
	}
	s.Start()
	defer func() { _ = s.Shutdown(context.Background()) }()
	waitFor(t, "the first run", func() bool { return rt.ran() == 1 })
	time.Sleep(1200 * time.Millisecond) // a tick comes while it goes on
	if st := s.Statuses()[0]; rt.ran() != 1 || st.LastResult != "running" || st.RunCount != 0 || st.NextRun == nil {
		t.Errorf("while it runs: %d runs, status %+v", rt.ran(), st)
	}
	rt.block <- struct{}{}
	waitFor(t, "the failure recorded", func() bool { return s.Statuses()[0].RunCount == 1 })
	if st := s.Statuses()[0]; st.RecentRuns[0].Result != "failure" || st.RecentRuns[0].Duration < time.Second || st.LastRun == nil ||
		(st.LastResult == "failure" && st.LastError != "boom") { // unless the next run has begun
		t.Errorf("status after a failure = %+v", st)
	}
	rt.mu.Lock()
	rt.err = nil
	rt.mu.Unlock()
	close(rt.block) // later ticks run straight through
	waitFor(t, "a success recorded", func() bool { st := s.Statuses()[0]; return st.LastResult == "success" && st.LastError == "" })
	if rt.most != 1 {
		t.Errorf("%d runs at once", rt.most)
	}
}

// A run is given the job's timeout, and none is started for a schedule that can't be read.
func TestARunIsBoundedAndASchedulesMistakeIsRefused(t *testing.T) {
	s := New(zerolog.New(io.Discard))
	for _, schedule := range []string{"", "every day", "* * * * * *"} { // the last has seconds it didn't say it has
		if err := s.Register(JobDef{Name: "bad", Schedule: schedule, Task: &recordTask{}}); err == nil {
			t.Errorf("schedule %q accepted", schedule)
		}
	}
	bounded := boundedTask{ended: make(chan error, 10)}
	if err := s.Register(JobDef{Name: "hung", Schedule: "* * * * * *", WithSeconds: true, Timeout: 50 * time.Millisecond, Task: bounded}); err != nil {
		t.Fatal(err)
	}
	s.Start()
	defer func() { _ = s.Shutdown(context.Background()) }()
	select {
	case err := <-bounded.ended:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("ended with %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a hung run was never cancelled")
	}
}

type boundedTask struct{ ended chan error }

func (boundedTask) Name() string { return "bounded" }

func (b boundedTask) Run(ctx context.Context) error {
	<-ctx.Done()
	b.ended <- ctx.Err()
	return ctx.Err()
}

// A tick that Rest passes over is neither run nor recorded; once Rest says
// no, the ticks run and are recorded as any job's are.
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
	if got := rt.ran(); got != 0 {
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
	if rt.ran() == 0 || st.RunCount == 0 || st.RecentRuns[0].Result != "success" {
		t.Errorf("after the rest, status = %+v; want a recorded run", st)
	}
}
