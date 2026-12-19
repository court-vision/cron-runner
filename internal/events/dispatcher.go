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
// leaves them, and the backstop sends them again. Endpoints answer an event
// they already acted on with nothing done, so one sent twice costs a check. Events past the
// catch-up window (24 h) are not sent, and those past 14 days are deleted
// once a day.
//
// Due events (backend migration 0069) carry the time they are for: a pending
// scheduled pickup is due at its attempt time, a stream lane at its next
// decision. One is held until that time passes by the database's clock, then
// sent like any other, however late. After every flush the dispatcher asks
// when the job's next due event falls and sets a timer for a second after it
// (one per job, replaced each time), so a row's own time is the trigger and
// nothing polls for it. A row holds one unhandled due event: the trigger
// replaces it when the row's time moves, so a timer can wake for an event that
// has gone, which costs a read. On connect and on the backstop every job is
// flushed, which sets its timer again (a restart loses none).
//
// After a failed flush the job is held RetryFailed: a notify, the backstop or
// a connect inside the hold sends it nothing and sets its timer for the hold's
// end instead, so a failing endpoint is called once a minute at most, however
// many writes or due times fall meanwhile, and nothing asked for is dropped.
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
	// arriving while it runs); the backstop picks up anything left, or, for
	// due events, the job's timer a second later.
	maxRounds = 5
	// DueSlack is how long after an event's due time the job is sent it: the
	// endpoint checks the time with its own clock, which may be a little behind.
	DueSlack = time.Second
	// RetryFailed is how long a job whose flush failed is held: nothing is
	// sent to it until then, whatever asks for a flush.
	RetryFailed = time.Minute
)

// outcome is how a flush ended.
type outcome int

const (
	drained outcome = iota // nothing left to send
	failed                 // a read, a call or a mark failed: what is left waits
	capped                 // maxRounds calls made, maybe more to send
)

// Store reads and marks ops.events.
type Store interface {
	// Unhandled returns up to limit events of the kinds that job has not
	// handled and that are due: one with a due time once it has passed,
	// however long ago; one without while newer than maxAge. Soonest first.
	Unhandled(ctx context.Context, job string, kinds []string, maxAge time.Duration, limit int) ([]task.Event, error)
	// NextDue returns how long until the next due event of the kinds that job
	// has not handled (zero or less when one is due now), by the clock
	// Unhandled compares with, and false when there is none.
	NextDue(ctx context.Context, job string, kinds []string) (time.Duration, bool, error)
	// MarkHandled records that job handled the events (those that still exist).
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

	jobs    map[string][]string // job → kinds it takes
	byKind  map[string][]string // kind → jobs that take it
	batches map[string]int      // job → most events a call carries, when not Batch
	join    time.Duration
	slack   time.Duration // DueSlack
	retry   time.Duration // RetryFailed

	mu       sync.Mutex
	waiting  map[string]bool      // a join timer is set for the job
	flushing map[string]bool      // a flush of the job is going
	again    map[string]bool      // asked to flush while one was going
	held     map[string]time.Time // the job's last flush failed: send it nothing before this
	due      map[string]*dueTimer
	stopped  bool // Stop was called: no more due timers
	wg       sync.WaitGroup
}

// dueTimer wakes a job when its next due event falls.
type dueTimer struct {
	t  *time.Timer
	at time.Time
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
		batches:  make(map[string]int),
		join:     Join,
		slack:    DueSlack,
		retry:    RetryFailed,
		waiting:  make(map[string]bool),
		flushing: make(map[string]bool),
		again:    make(map[string]bool),
		held:     make(map[string]time.Time),
		due:      make(map[string]*dueTimer),
	}
}

// SetBatches sets the most events one call carries, by job (JobDef.Batch); a
// job not named, or named with 0, gets Batch. Call it before the listener runs.
func (d *Dispatcher) SetBatches(batches map[string]int) {
	for job, n := range batches {
		if n > 0 {
			d.batches[job] = n
		}
	}
}

func (d *Dispatcher) batchOf(job string) int {
	if n := d.batches[job]; n > 0 {
		return n
	}
	return Batch
}

// NextDue reports when each job's timer wakes it for its next due event.
func (d *Dispatcher) NextDue() map[string]time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make(map[string]time.Time, len(d.due))
	for job, t := range d.due {
		out[job] = t.at
	}
	return out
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
// event written during a run is not left for the backstop. One asked for while
// the job is held after a failure runs when the hold ends.
func (d *Dispatcher) Flush(ctx context.Context, job string) {
	d.mu.Lock()
	if d.flushing[job] {
		d.again[job] = true
		d.mu.Unlock()
		return
	}
	if until, ok := d.held[job]; ok {
		if left := time.Until(until); left > 0 {
			if dt := d.due[job]; dt == nil || dt.at.After(until) {
				d.setTimer(ctx, job, left, true)
			}
			d.mu.Unlock()
			d.log.Debug().Str("job", job).Dur("left", left).Msg("events_held")
			return
		}
		delete(d.held, job)
	}
	d.flushing[job] = true
	d.mu.Unlock()

	for {
		out := d.flushOnce(ctx, job)
		wait, ok := d.nextWait(ctx, job, out)

		d.mu.Lock()
		if out == failed {
			d.held[job] = time.Now().Add(d.retry)
			if d.again[job] && (!ok || wait > d.retry) {
				// Asked for during the failed run: it runs when the hold ends.
				wait, ok = d.retry, true
			}
		}
		if out == failed || !d.again[job] || ctx.Err() != nil {
			d.flushing[job] = false
			d.again[job] = false
			d.setTimer(ctx, job, wait, ok)
			d.mu.Unlock()
			return
		}
		d.again[job] = false
		d.mu.Unlock()
	}
}

// nextWait is how long until the job should be flushed for its next due event
// (DueSlack after it, and not before the hold's end after a failure), and false
// when it has none or that can't be read (the backstop and the next connect
// flush it).
func (d *Dispatcher) nextWait(ctx context.Context, job string, out outcome) (time.Duration, bool) {
	if ctx.Err() != nil {
		return 0, false
	}
	next, ok, err := d.store.NextDue(ctx, job, d.jobs[job])
	if err != nil {
		d.log.Warn().Err(err).Str("job", job).Msg("events_next_due_failed")
		return 0, false
	}
	if !ok {
		return 0, false
	}
	if next < 0 {
		next = 0
	}
	wait := next + d.slack
	if out == failed && wait < d.retry {
		wait = d.retry
	}
	return wait, true
}

// setTimer replaces the job's due timer with one that flushes it after wait
// (none when ok is false). Called with d.mu held.
func (d *Dispatcher) setTimer(ctx context.Context, job string, wait time.Duration, ok bool) {
	if old := d.due[job]; old != nil {
		if old.t.Stop() {
			d.wg.Done()
		}
		delete(d.due, job)
	}
	if !ok || d.stopped || ctx.Err() != nil {
		return
	}
	dt := &dueTimer{at: time.Now().Add(wait)}
	d.wg.Add(1)
	dt.t = time.AfterFunc(wait, func() {
		defer d.wg.Done()
		d.mu.Lock()
		if d.due[job] == dt {
			delete(d.due, job)
		}
		d.mu.Unlock()
		if ctx.Err() == nil {
			d.Flush(ctx, job)
		}
	})
	d.due[job] = dt
}

// Stop cancels every due timer and sets no more: call it before Wait at
// shutdown, so Wait does not wait for a timer set hours ahead. A flush a timer
// already started is waited for.
func (d *Dispatcher) Stop() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stopped = true
	for job, dt := range d.due {
		if dt.t.Stop() {
			d.wg.Done()
		}
		delete(d.due, job)
	}
}

func (d *Dispatcher) flushOnce(ctx context.Context, job string) outcome {
	kinds := d.jobs[job]
	batch := d.batchOf(job)
	log := d.log.With().Str("job", job).Logger()
	for round := 0; round < maxRounds; round++ {
		if ctx.Err() != nil {
			return failed
		}
		events, err := d.store.Unhandled(ctx, job, kinds, CatchUp, batch)
		if err != nil {
			log.Warn().Err(err).Msg("events_read_failed")
			return failed
		}
		if len(events) == 0 {
			return drained
		}
		ids := make([]int64, len(events))
		for i, e := range events {
			ids[i] = e.ID
		}
		log.Info().Int("events", len(events)).Int64("first_event", ids[0]).Str("kind", events[0].Kind).Msg("events_sent")
		if err := d.runner.RunEvents(job, events); err != nil {
			// Left unhandled and the job held RetryFailed: due events go again at
			// the hold's end, others at the backstop or the next notify after it.
			log.Warn().Err(err).Int("events", len(events)).Msg("events_run_failed")
			return failed
		}
		if err := d.store.MarkHandled(ctx, job, ids); err != nil {
			log.Warn().Err(err).Int("events", len(events)).Msg("events_mark_failed")
			return failed
		}
		if len(events) < batch {
			return drained
		}
	}
	log.Warn().Int("rounds", maxRounds).Msg("events_flush_capped")
	return capped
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
