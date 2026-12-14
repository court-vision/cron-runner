package events

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"
)

// Listener holds the LISTEN connection and the backstop tick.
type Listener struct {
	url   string
	d     *Dispatcher
	store Store
	log   zerolog.Logger

	backstop  time.Duration
	retryWait time.Duration

	mu         sync.Mutex
	connected  bool
	since      *time.Time
	lastNotify *time.Time
	notifies   uint64
	lastError  string
	lastPrune  time.Time
}

// NewListener builds the listener for databaseURL.
func NewListener(databaseURL string, d *Dispatcher, store Store, log zerolog.Logger) *Listener {
	return &Listener{
		url:       databaseURL,
		d:         d,
		store:     store,
		log:       log.With().Str("component", "events").Logger(),
		backstop:  Backstop,
		retryWait: 5 * time.Second,
	}
}

// Status is the listener's state, shown on GET /status.
type Status struct {
	Connected  bool       `json:"connected"`
	Since      *time.Time `json:"since,omitempty"`
	LastNotify *time.Time `json:"last_notify,omitempty"`
	Notifies   uint64     `json:"notifies"`
	LastError  string     `json:"last_error,omitempty"`
	Jobs       []string   `json:"jobs"`
	// NextDue is when each job with a due event waiting is woken for it.
	NextDue map[string]time.Time `json:"next_due,omitempty"`
}

// Status reports the listener's state.
func (l *Listener) Status() Status {
	l.mu.Lock()
	defer l.mu.Unlock()
	jobs := make([]string, 0, len(l.d.jobs))
	for job := range l.d.jobs {
		jobs = append(jobs, job)
	}
	return Status{
		Connected:  l.connected,
		Since:      l.since,
		LastNotify: l.lastNotify,
		Notifies:   l.notifies,
		LastError:  l.lastError,
		Jobs:       jobs,
		NextDue:    l.d.NextDue(),
	}
}

// Run listens until ctx is cancelled: it reconnects after a lost connection
// and catches every event job up each time it connects. The backstop tick runs
// beside it, connected or not. It returns once every flush it started (catch-up,
// backstop, join and due timers) has ended, so a run cut short by shutdown still
// gets the drain window to finish; due timers not yet fired are cancelled.
func (l *Listener) Run(ctx context.Context) {
	backstopDone := make(chan struct{})
	go func() {
		defer close(backstopDone)
		l.runBackstop(ctx)
	}()
	for ctx.Err() == nil {
		err := l.listen(ctx)
		if ctx.Err() != nil {
			break
		}
		l.setDisconnected(err)
		l.log.Warn().Err(err).Dur("retry_in", l.retryWait).Msg("events_listen_lost")
		select {
		case <-ctx.Done():
		case <-time.After(l.retryWait):
		}
	}
	<-backstopDone
	l.d.Stop()
	l.d.Wait()
	l.log.Info().Msg("events_listener_stopped")
}

func (l *Listener) listen(ctx context.Context) error {
	conn, err := pgx.Connect(ctx, l.url)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())

	if _, err := conn.Exec(ctx, "LISTEN "+Channel); err != nil {
		return err
	}
	l.setConnected()
	l.log.Info().Str("channel", Channel).Int("jobs", len(l.d.jobs)).Msg("events_listening")

	// Catch up on what was written while nobody listened. Notifies that arrive
	// meanwhile wait in the connection until the loop below reads them.
	l.d.Go(func() { l.d.FlushAll(ctx) })

	for {
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		var payload struct {
			ID   int64  `json:"id"`
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal([]byte(n.Payload), &payload); err != nil {
			l.log.Warn().Str("payload", n.Payload).Err(err).Msg("events_bad_payload")
			continue
		}
		l.noteNotify()
		if !l.d.Takes(payload.Kind) {
			continue
		}
		l.log.Debug().Int64("event", payload.ID).Str("kind", payload.Kind).Msg("events_notified")
		l.d.Notified(ctx, payload.Kind)
	}
}

// runBackstop sends every event job what it has not handled, every backstop
// period, and deletes events past retention once a day.
func (l *Listener) runBackstop(ctx context.Context) {
	t := time.NewTicker(l.backstop)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		l.d.FlushAll(ctx)
		if time.Since(l.lastPrune) >= 24*time.Hour {
			n, err := l.store.Prune(ctx, Retention)
			if err != nil {
				l.log.Warn().Err(err).Msg("events_prune_failed")
				continue
			}
			l.lastPrune = time.Now()
			l.log.Info().Int64("deleted", n).Msg("events_pruned")
		}
	}
}

func (l *Listener) setConnected() {
	now := time.Now()
	l.mu.Lock()
	l.connected, l.since, l.lastError = true, &now, ""
	l.mu.Unlock()
}

func (l *Listener) setDisconnected(err error) {
	l.mu.Lock()
	l.connected, l.since = false, nil
	if err != nil {
		l.lastError = err.Error()
	}
	l.mu.Unlock()
}

func (l *Listener) noteNotify() {
	now := time.Now()
	l.mu.Lock()
	l.lastNotify = &now
	l.notifies++
	l.mu.Unlock()
}
