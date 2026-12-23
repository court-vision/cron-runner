package task

import (
	"context"
	"sync/atomic"
	"time"
)

// FollowedTask is a trigger whose answer can be an event of its own: when When
// says so, Follow runs next, in the same run of the job (the pricing engine has
// published new prices, and the data-platform keeps the night's).
//
// The job is First's. A Follow that fails is logged and reported under its own
// name, and does not fail the run: the events that started it are handled, and
// sending them again would find nothing new to follow.
type FollowedTask struct {
	First  *TriggerTask
	Follow *TriggerTask
	When   func(answer string) bool
	// FollowTimeout bounds Follow, its retries included, so that a service that
	// is down holds up the job's next run no longer than this.
	FollowTimeout time.Duration
	// RestUntil, when set, reads each answer of Follow for the time before
	// which it has nothing to do (zero: none). Follow is passed over until then.
	RestUntil func(answer string) time.Time

	restUntil atomic.Int64 // unix ns; 0 = not resting
}

func (t *FollowedTask) Name() string { return t.First.Name() }

func (t *FollowedTask) Run(ctx context.Context) error {
	answer, err := t.First.run(ctx, nil)
	if err != nil {
		return err
	}
	if !t.When(answer) || time.Now().UnixNano() < t.restUntil.Load() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, t.FollowTimeout)
	defer cancel()
	followed, err := t.Follow.run(ctx, nil)
	if err != nil {
		return nil // logged and reported by its own run
	}
	if t.RestUntil != nil {
		until := t.RestUntil(followed)
		if until.IsZero() {
			t.restUntil.Store(0)
		} else {
			t.restUntil.Store(until.UnixNano())
		}
	}
	return nil
}
