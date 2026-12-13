package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"cron-runner/internal/task"

	"github.com/go-co-op/gocron/v2"
	"github.com/google/uuid"
	"github.com/rs/zerolog"
)

const recentRunsMax = 20

// JobDef is the declarative description of a scheduled job.
// Adding a new job means adding one JobDef to the registry — nothing else changes.
type JobDef struct {
	Name        string
	Schedule    string // cron expression; 5-field by default, 6-field if WithSeconds is true; "" = events only
	WithSeconds bool   // if true, Schedule's first field is seconds (e.g. "*/30 * * * * *")
	// On lists the event kinds (ops.events.kind) that also start the job. The
	// events listener (internal/events) runs it through RunEvents with the
	// events in its request body. A job with On never runs twice at once:
	// a clock tick that meets an event run waits for it, and the other way round.
	On []string
	// Batch is the most events one event run carries (0: the listener's
	// default, 200). A job whose every event is real work keeps it small.
	Batch     int
	Task      task.Task
	Singleton bool          // if true, a new run is dropped if the previous is still running
	Timeout   time.Duration // 0 = no timeout; cancels the job's context when exceeded
	// Rest, when set, is asked at each clock tick: true passes the tick over,
	// so it is neither run, nor counted in the job's status, nor logged. The
	// live-stats job rests while the data-platform answers that no game is on
	// (task.TriggerTask.Resting), so its short tick is short only while games
	// are. Event runs never rest.
	Rest func(now time.Time) bool
}

// RecentRun captures basic outcome data for a single job execution.
// Stored in a bounded in-memory ring buffer per job (last recentRunsMax runs).
type RecentRun struct {
	TriggeredAt time.Time
	Duration    time.Duration
	Result      string // "success" | "failure"
	Trigger     string // "clock" | "event"
}

func (r RecentRun) MarshalJSON() ([]byte, error) {
	type wire struct {
		TriggeredAt time.Time `json:"triggered_at"`
		DurationMs  int64     `json:"duration_ms"`
		Result      string    `json:"result"`
		Trigger     string    `json:"trigger"`
	}
	return json.Marshal(wire{
		TriggeredAt: r.TriggeredAt,
		DurationMs:  r.Duration.Milliseconds(),
		Result:      r.Result,
		Trigger:     r.Trigger,
	})
}

const (
	TriggerClock = "clock"
	TriggerEvent = "event"
)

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
	On           []string    `json:"on,omitempty"`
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
	sem          chan struct{} // one run at a time across clock and events; nil for clock-only jobs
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
	running map[string]time.Time // job name → start time (empty if not running)
	log     zerolog.Logger
	started time.Time
}

func New(log zerolog.Logger) *Scheduler {
	s, _ := gocron.NewScheduler(gocron.WithLocation(time.UTC))
	ctx, cancel := context.WithCancel(context.Background())
	return &Scheduler{
		s:       s,
		ctx:     ctx,
		cancel:  cancel,
		states:  make(map[string]*jobState),
		running: make(map[string]time.Time),
		log:     log.With().Str("component", "scheduler").Logger(),
	}
}

// Register adds a job to the scheduler. Must be called before Start.
func (s *Scheduler) Register(def JobDef) error {
	if def.Schedule == "" && len(def.On) == 0 {
		return fmt.Errorf("job %s has neither a schedule nor events", def.Name)
	}
	state := &jobState{
		def:        def,
		lastResult: "never",
	}
	if len(def.On) > 0 {
		state.sem = make(chan struct{}, 1)
	}

	s.mu.Lock()
	s.states[def.Name] = state
	s.mu.Unlock()

	if def.Schedule == "" {
		s.log.Info().Str("job", def.Name).Strs("on", def.On).Msg("job_registered")
		return nil
	}

	opts := []gocron.JobOption{gocron.WithName(def.Name)}
	// gocron reports a run's start before the task can say it rests, so a job
	// that rests records its own runs, as one that takes events does.
	selfRecorded := state.sem != nil || def.Rest != nil
	if !selfRecorded {
		// A clock-only job: gocron reports its start and end. A job that also
		// takes events records its clock runs inside the slot it shares with its
		// event runs (below), so neither overwrites the other's status.
		opts = append(opts, gocron.WithEventListeners(
			gocron.BeforeJobRuns(func(jobID uuid.UUID, jobName string) {
				s.begin(jobName)
			}),
			gocron.AfterJobRuns(func(jobID uuid.UUID, jobName string) {
				s.end(jobName, TriggerClock, nil)
			}),
			gocron.AfterJobRunsWithError(func(jobID uuid.UUID, jobName string, err error) {
				s.end(jobName, TriggerClock, err)
			}),
		))
	}

	if def.Singleton {
		opts = append(opts, gocron.WithSingletonMode(gocron.LimitModeReschedule))
	}

	// Capture def for the closure.
	jobDef := def

	_, err := s.s.NewJob(
		gocron.CronJob(jobDef.Schedule, jobDef.WithSeconds),
		gocron.NewTask(func() error {
			// Build a run context derived from the scheduler's context so that
			// s.cancel() (called on shutdown) propagates to all running tasks.
			runCtx := s.ctx
			if jobDef.Timeout > 0 {
				var cancel context.CancelFunc
				runCtx, cancel = context.WithTimeout(s.ctx, jobDef.Timeout)
				defer cancel()
			}
			if jobDef.Rest != nil && jobDef.Rest(time.Now()) {
				return nil
			}
			if !selfRecorded {
				return jobDef.Task.Run(runCtx)
			}
			if state.sem == nil {
				start := time.Now()
				s.markRunning(jobDef.Name, TriggerClock)
				err := jobDef.Task.Run(runCtx)
				s.finish(jobDef.Name, TriggerClock, start, err)
				return err
			}
			// The job also takes events: wait for an event run of it that is
			// going, inside this tick's timeout, and record the run in the slot.
			select {
			case state.sem <- struct{}{}:
			case <-runCtx.Done():
				// The event run held the job past this tick's timeout (or the
				// scheduler is stopping): the tick is skipped, as a singleton tick
				// is, and the status stays the event run's, which is still going.
				err := fmt.Errorf("waited for an event run: %w", runCtx.Err())
				s.log.Warn().Str("job", jobDef.Name).Err(err).Msg("job_tick_skipped")
				return err
			}
			defer func() { <-state.sem }()
			start := time.Now()
			s.markRunning(jobDef.Name, TriggerClock)
			err := jobDef.Task.Run(runCtx)
			s.finish(jobDef.Name, TriggerClock, start, err)
			return err
		}),
		opts...,
	)
	if err != nil {
		return err
	}

	s.log.Info().
		Str("job", def.Name).
		Str("schedule", def.Schedule).
		Strs("on", def.On).
		Bool("singleton", def.Singleton).
		Dur("timeout", def.Timeout).
		Msg("job_registered")

	return nil
}

// begin records that a clock run of the job started (gocron's BeforeJobRuns).
func (s *Scheduler) begin(jobName string) {
	s.mu.Lock()
	s.running[jobName] = time.Now()
	s.mu.Unlock()
	s.markRunning(jobName, TriggerClock)
}

// end records how a clock run of the job turned out (gocron's AfterJobRuns*).
func (s *Scheduler) end(jobName, trigger string, err error) {
	s.mu.Lock()
	startTime := s.running[jobName]
	delete(s.running, jobName)
	s.mu.Unlock()
	s.finish(jobName, trigger, startTime, err)
}

func (s *Scheduler) markRunning(jobName, trigger string) {
	s.mu.Lock()
	if st, ok := s.states[jobName]; ok {
		st.lastResult = "running"
	}
	s.mu.Unlock()
	s.log.Info().Str("job", jobName).Str("trigger", trigger).Msg("job_started")
}

// finish records a run that started at startTime. Clock runs of clock-only jobs
// keep their start in s.running (gocron reports start and end separately); runs
// of a job that takes events, clock or event, hold theirs and are recorded inside
// the job's slot, so one never overwrites the status of another still going.
func (s *Scheduler) finish(jobName, trigger string, startTime time.Time, err error) {
	now := time.Now()
	s.mu.Lock()
	dur := now.Sub(startTime)
	result := "success"
	if err != nil {
		result = "failure"
	}
	if st, ok := s.states[jobName]; ok {
		st.lastResult = result
		st.lastRun = &now
		st.lastError = ""
		if err != nil {
			st.lastError = err.Error()
		}
		st.lastDuration = dur
		st.runCount++
		st.recentRuns = appendRun(st.recentRuns, RecentRun{
			TriggeredAt: startTime,
			Duration:    dur,
			Result:      result,
			Trigger:     trigger,
		})
	}
	s.mu.Unlock()
	if err != nil {
		s.log.Error().Str("job", jobName).Str("trigger", trigger).Err(err).Msg("job_failed")
		return
	}
	s.log.Info().Str("job", jobName).Str("trigger", trigger).Msg("job_completed")
}

// RunEvents runs the job now for the events that started it, with the events in
// its request body, and returns how the run went. It waits for a run of the job
// that is already going (clock or events), and is bounded by the job's timeout
// once it starts. An unknown job, or one that takes no events, is an error.
func (s *Scheduler) RunEvents(name string, events []task.Event) error {
	s.mu.RLock()
	st, ok := s.states[name]
	s.mu.RUnlock()
	if !ok || st.sem == nil {
		return fmt.Errorf("job %s takes no events", name)
	}

	select {
	case st.sem <- struct{}{}:
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
	defer func() { <-st.sem }()

	runCtx := s.ctx
	if st.def.Timeout > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(s.ctx, st.def.Timeout)
		defer cancel()
	}

	start := time.Now()
	s.markRunning(name, TriggerEvent)
	err := st.def.Task.Run(task.WithEvents(runCtx, events))
	s.finish(name, TriggerEvent, start, err)
	return err
}

// EventJobs maps each job that takes events to the kinds it takes.
func (s *Scheduler) EventJobs() map[string][]string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string][]string)
	for name, st := range s.states {
		if len(st.def.On) > 0 {
			out[name] = append([]string(nil), st.def.On...)
		}
	}
	return out
}

// EventBatches maps each job that takes events and sets Batch to it.
func (s *Scheduler) EventBatches() map[string]int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]int)
	for name, st := range s.states {
		if len(st.def.On) > 0 && st.def.Batch > 0 {
			out[name] = st.def.Batch
		}
	}
	return out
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
			On:         st.def.On,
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
