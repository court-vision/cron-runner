// Package events is cron-runner's events listener: the one place that hears
// writes to our own tables and starts the jobs that react to them.
//
// A write some job reacts to adds a row to ops.events and calls
// pg_notify('cv_events', {"id","kind"}) in its own transaction, through a
// trigger on its table (backend migration 0066). The listener holds the one
// LISTEN connection. A notify only wakes it: what each job is sent is read
// from the table, as the events of its kinds that the job has not handled
// (ops.events_handled), so a lost notify, a restart or a failed run is made
// good by the next read of the table:
//
//   - at connect (startup, and after a dropped connection), every event job;
//   - a couple of seconds after a notify of a kind a job takes, that job, so
//     a burst of writes goes out as one call;
//   - on the backstop tick (every 10 minutes), every event job.
//
// A run that succeeds marks its events handled for that job. One that fails
// leaves them, and the backstop sends them again. Endpoints are self-gating,
// so an event sent twice costs a check and nothing else. Events past the
// catch-up window (24 h) are not sent, and those past 14 days are deleted
// once a day.
package events

import (
	"context"
	"sync"
	"time"

	"cron-runner/internal/task"

	"github.com/rs/zerolog"
)

const (
	// Channel is the Postgres notify channel the triggers call.
	Channel = "cv_events"
	// Join is how long a job waits after a notify for more events, so a burst
	// of writes goes out as one call.
	Join = 2 * time.Second
	// Backstop is how often every event job is sent what it has not handled,
	// in case a notify was lost.
	Backstop = 10 * time.Minute
	// CatchUp bounds how old an unhandled event may be and still be sent.
	CatchUp = 24 * time.Hour
	// Retention is how long events are kept.
	Retention = 14 * 24 * time.Hour
	// Batch is the most events one call carries.
	Batch = 200
	// maxRounds bounds the calls one flush makes for a job (more events
	// arriving while it runs); the backstop picks up anything left.
	maxRounds = 5
)

// Store reads and marks ops.events.
type Store interface {
	// Unhandled returns up to limit events of the kinds, newer than maxAge,
	// that job has not handled, oldest first.
	Unhandled(ctx context.Context, job string, kinds []string, maxAge time.Duration, limit int) ([]task.Event, error)
	// MarkHandled records that job handled the events.
	MarkHandled(ctx context.Context, job string, ids []int64) error
	// Prune deletes events older than maxAge and returns how many.
	Prune(ctx context.Context, maxAge time.Duration) (int64, error)
}

// Runner runs a job for the events that started it (the scheduler).
type Runner interface {
	RunEvents(name string, events []task.Event) error
}

// Dispatcher routes events to the jobs that take them.
type Dispatcher struct {
	store  Store
	runner Runner
	log    zerolog.Logger

	jobs   map[string][]string // job → kinds it takes
	byKind map[string][]string // kind → jobs that take it
	join   time.Duration

	mu       sync.Mutex
	waiting  map[string]bool // a join timer is set for the job
	flushing map[string]bool // a flush of the job is going
	again    map[string]bool // asked to flush while one was going
	wg       sync.WaitGroup
}

// NewDispatcher builds a dispatcher for jobs (job name → event kinds).
func NewDispatcher(store Store, runner Runner, jobs map[string][]string, log zerolog.Logger) *Dispatcher {
	byKind := make(map[string][]string)
	for job, kinds := range jobs {
		for _, kind := range kinds {
			byKind[kind] = append(byKind[kind], job)
		}
	}
	return &Dispatcher{
		store:    store,
		runner:   runner,
		log:      log.With().Str("component", "events").Logger(),
		jobs:     jobs,
		byKind:   byKind,
		join:     Join,
		waiting:  make(map[string]bool),
		flushing: make(map[string]bool),
		again:    make(map[string]bool),
	}
}

// Takes reports whether some job takes events of this kind.
func (d *Dispatcher) Takes(kind string) bool {
	return len(d.byKind[kind]) > 0
}

// Notified handles one notify: each job that takes the kind is flushed after
// the join window (one flush for every notify inside it).
func (d *Dispatcher) Notified(ctx context.Context, kind string) {
	for _, job := range d.byKind[kind] {
		d.mu.Lock()
		if d.waiting[job] {
			d.mu.Unlock()
			continue
		}
		d.waiting[job] = true
		d.mu.Unlock()

		job := job
		d.wg.Add(1)
		time.AfterFunc(d.join, func() {
			defer d.wg.Done()
			d.mu.Lock()
			d.waiting[job] = false
			d.mu.Unlock()
			d.Flush(ctx, job)
		})
	}
}

// FlushAll sends every event job what it has not handled (connect and backstop).
func (d *Dispatcher) FlushAll(ctx context.Context) {
	var wg sync.WaitGroup
	for job := range d.jobs {
		wg.Add(1)
		go func(job string) {
			defer wg.Done()
			d.Flush(ctx, job)
		}(job)
	}
	wg.Wait()
}

// Flush sends the job the events it has not handled, a batch per call, until
// none are left, a call fails or maxRounds calls are made. A flush asked for
// while one of the same job is going runs again when that one ends, so an
// event written during a run is not left for the backstop.
func (d *Dispatcher) Flush(ctx context.Context, job string) {
	d.mu.Lock()
	if d.flushing[job] {
		d.again[job] = true
		d.mu.Unlock()
		return
	}
	d.flushing[job] = true
	d.mu.Unlock()

	for {
		d.flushOnce(ctx, job)

		d.mu.Lock()
		if !d.again[job] || ctx.Err() != nil {
			d.flushing[job] = false
			d.again[job] = false
			d.mu.Unlock()
			return
		}
		d.again[job] = false
		d.mu.Unlock()
	}
}

func (d *Dispatcher) flushOnce(ctx context.Context, job string) {
	kinds := d.jobs[job]
	log := d.log.With().Str("job", job).Logger()
	for round := 0; round < maxRounds; round++ {
		if ctx.Err() != nil {
			return
		}
		events, err := d.store.Unhandled(ctx, job, kinds, CatchUp, Batch)
		if err != nil {
			log.Warn().Err(err).Msg("events_read_failed")
			return
		}
		if len(events) == 0 {
			return
		}
		ids := make([]int64, len(events))
		for i, e := range events {
			ids[i] = e.ID
		}
		log.Info().Int("events", len(events)).Int64("first_event", ids[0]).Str("kind", events[0].Kind).Msg("events_sent")
		if err := d.runner.RunEvents(job, events); err != nil {
			// Left unhandled: the backstop sends them again.
			log.Warn().Err(err).Int("events", len(events)).Msg("events_run_failed")
			return
		}
		if err := d.store.MarkHandled(ctx, job, ids); err != nil {
			log.Warn().Err(err).Int("events", len(events)).Msg("events_mark_failed")
			return
		}
	}
	log.Warn().Int("rounds", maxRounds).Msg("events_flush_capped")
}

// Go runs f beside the caller and Wait joins it: a flush the listener starts
// (the catch-up at connect). Call it from the goroutine that later calls Wait,
// or one that ends before it.
func (d *Dispatcher) Go(f func()) {
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		f()
	}()
}

// Wait blocks until the join timers set so far have fired and their flushes
// ended, and every flush started with Go has ended.
func (d *Dispatcher) Wait() {
	d.wg.Wait()
}
