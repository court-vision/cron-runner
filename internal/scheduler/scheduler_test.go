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
