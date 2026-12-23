package scheduler

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"gofer/internal/task"

	"github.com/go-co-op/gocron/v2"
	"github.com/rs/zerolog"
)

const recentRunsMax = 20

// JobDef is the declarative description of a scheduled job.
// Adding a new job means adding one JobDef to the registry — nothing else changes.
type JobDef struct {
	Name        string
	Schedule    string // cron expression; 5-field by default, 6-field if WithSeconds is true
	WithSeconds bool   // if true, Schedule's first field is seconds (e.g. "*/30 * * * * *")
	Task        task.Task
	Singleton   bool          // if true, a new run is dropped if the previous is still running
	Timeout     time.Duration // 0 = no timeout; cancels the job's context when exceeded
	// Rest, when set, is asked at each tick: true passes the tick over, so it is
	// neither run, nor counted in the job's status, nor logged. The live-stats job
	// rests while the data-platform answers that no game is on
	// (task.TriggerTask.Resting), so its short tick is short only while games are.
	Rest func(now time.Time) bool
}

// RecentRun captures basic outcome data for a single job execution.
// Stored in a bounded in-memory ring buffer per job (last recentRunsMax runs).
type RecentRun struct {
	TriggeredAt time.Time
	Duration    time.Duration
	Result      string // "success" | "failure"
}

func (r RecentRun) MarshalJSON() ([]byte, error) {
	type wire struct {
		TriggeredAt time.Time `json:"triggered_at"`
		DurationMs  int64     `json:"duration_ms"`
		Result      string    `json:"result"`
	}
	return json.Marshal(wire{
		TriggeredAt: r.TriggeredAt,
		DurationMs:  r.Duration.Milliseconds(),
		Result:      r.Result,
	})
}

// appendRun appends a run to the ring buffer, evicting the oldest if over capacity.
func appendRun(runs []RecentRun, r RecentRun) []RecentRun {
	runs = append(runs, r)
	if len(runs) > recentRunsMax {
		runs = runs[len(runs)-recentRunsMax:]
	}
	return runs
}

// JobStatus is the runtime state of a registered job, reported by GET /status.
type JobStatus struct {
	Name         string      `json:"name"`
	Schedule     string      `json:"schedule"`
	LastRun      *time.Time  `json:"last_run,omitempty"`
	NextRun      *time.Time  `json:"next_run,omitempty"`
	LastResult   string      `json:"last_result"` // "never", "running", "success", "failure"
	LastError    string      `json:"last_error,omitempty"`
	LastDuration string      `json:"last_duration,omitempty"`
	RunCount     uint64      `json:"run_count"`
	RecentRuns   []RecentRun `json:"recent_runs,omitempty"`
}

type jobState struct {
	def          JobDef
	lastRun      *time.Time
	lastResult   string
	lastError    string
	lastDuration time.Duration
	runCount     uint64
	recentRuns   []RecentRun // bounded ring, newest appended at end
}

// Scheduler wraps gocron/v2 with status tracking and structured logging.
type Scheduler struct {
	s       gocron.Scheduler
	ctx     context.Context
	cancel  context.CancelFunc
	mu      sync.RWMutex
	states  map[string]*jobState // keyed by job name
	log     zerolog.Logger
	started time.Time
}

func New(log zerolog.Logger) *Scheduler {
	s, _ := gocron.NewScheduler(gocron.WithLocation(time.UTC))
	ctx, cancel := context.WithCancel(context.Background())
	return &Scheduler{
		s:      s,
		ctx:    ctx,
		cancel: cancel,
		states: make(map[string]*jobState),
		log:    log.With().Str("component", "scheduler").Logger(),
	}
}

// Register adds a job to the scheduler. Must be called before Start.
func (s *Scheduler) Register(def JobDef) error {
	s.mu.Lock()
	s.states[def.Name] = &jobState{def: def, lastResult: "never"}
	s.mu.Unlock()

	opts := []gocron.JobOption{gocron.WithName(def.Name)}
	if def.Singleton {
		opts = append(opts, gocron.WithSingletonMode(gocron.LimitModeReschedule))
	}
	_, err := s.s.NewJob(
		gocron.CronJob(def.Schedule, def.WithSeconds),
		gocron.NewTask(func() { s.run(def) }),
		opts...,
	)
	if err != nil {
		return err
	}

	s.log.Info().
		Str("job", def.Name).
		Str("schedule", def.Schedule).
		Bool("singleton", def.Singleton).
		Dur("timeout", def.Timeout).
		Msg("job_registered")

	return nil
}

// run is one tick of the job, unless it rests.
func (s *Scheduler) run(def JobDef) {
	if def.Rest != nil && def.Rest(time.Now()) {
		return
	}
	// Derived from the scheduler's context, so that s.cancel() (called on shutdown)
	// reaches every running task.
	ctx := s.ctx
	if def.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(s.ctx, def.Timeout)
		defer cancel()
	}

	start := time.Now()
	s.mu.Lock()
	s.states[def.Name].lastResult = "running"
	s.mu.Unlock()
	s.log.Info().Str("job", def.Name).Msg("job_started")
	s.finish(def.Name, start, def.Task.Run(ctx))
}

// finish records how a run that began at start turned out.
func (s *Scheduler) finish(name string, start time.Time, err error) {
	now := time.Now()
	result, said := "success", ""
	if err != nil {
		result, said = "failure", err.Error()
	}
	s.mu.Lock()
	st := s.states[name]
	st.lastRun, st.lastDuration, st.lastResult, st.lastError = &now, now.Sub(start), result, said
	st.runCount++
	st.recentRuns = appendRun(st.recentRuns, RecentRun{TriggeredAt: start, Duration: st.lastDuration, Result: result})
	s.mu.Unlock()
	if err != nil {
		s.log.Error().Str("job", name).Err(err).Msg("job_failed")
		return
	}
	s.log.Info().Str("job", name).Msg("job_completed")
}

// Start begins the scheduler. Non-blocking.
func (s *Scheduler) Start() {
	s.started = time.Now()
	s.s.Start()
	s.log.Info().Msg("scheduler_started")
}

// Shutdown cancels all running tasks and waits for them to complete.
// ctx controls how long to wait before giving up on the drain.
func (s *Scheduler) Shutdown(ctx context.Context) error {
	s.log.Info().Msg("scheduler_shutting_down")
	// Cancel the scheduler context first — this signals all running tasks to stop.
	s.cancel()

	done := make(chan error, 1)
	go func() { done <- s.s.Shutdown() }()
	select {
	case err := <-done:
		s.log.Info().Msg("scheduler_stopped")
		return err
	case <-ctx.Done():
		s.log.Warn().Msg("scheduler_drain_timeout_exceeded")
		return ctx.Err()
	}
}

// Statuses returns the current runtime state of all registered jobs.
func (s *Scheduler) Statuses() []JobStatus {
	// Build next-run map from gocron.
	nextRuns := make(map[string]time.Time)
	for _, j := range s.s.Jobs() {
		if nr, err := j.NextRun(); err == nil && !nr.IsZero() {
			nextRuns[j.Name()] = nr
		}
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	statuses := make([]JobStatus, 0, len(s.states))
	for _, st := range s.states {
		js := JobStatus{
			Name:       st.def.Name,
			Schedule:   st.def.Schedule,
			LastRun:    st.lastRun,
			LastResult: st.lastResult,
			LastError:  st.lastError,
			RunCount:   st.runCount,
			RecentRuns: st.recentRuns,
		}
		if st.lastDuration > 0 {
			js.LastDuration = st.lastDuration.Round(time.Millisecond).String()
		}
		if nr, ok := nextRuns[st.def.Name]; ok {
			js.NextRun = &nr
		}
		statuses = append(statuses, js)
	}

	return statuses
}

// JobCount returns the number of registered jobs.
func (s *Scheduler) JobCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.states)
}

// Uptime returns a human-readable uptime string.
func (s *Scheduler) Uptime() string {
	if s.started.IsZero() {
		return "not started"
	}
	return time.Since(s.started).Round(time.Second).String()
}
