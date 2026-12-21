// Package flows holds the durable flows that run on Restate (Backboard row
// restate-flows). Step 1, the pilot: the Pickup object.
//
// A pickup is a command. The backend checks it against the board and the pool,
// takes an id from the table's sequence, and calls Pickup/{id}/schedule through
// Restate's ingress, waiting for the answer. The object's first step stores the
// row (the backend's write route, an upsert by that id), and its next line sends
// fire to itself, delayed to the row's first attempt. Nothing else knows when
// that is: no trigger, no due event, no clock.
//
// fire asks the backend to make one attempt. A row that is still pending after
// it (ESPN busy, a waiver period, the day before's first tip not reached) answers
// when it is due next, and the object sends fire to itself again for then. A row
// that ended clears the object.
//
// cancel is a command too: the backend's cancel route marks the row, and the
// object cancels the timer it kept, by the invocation id it saved, so nothing
// fires for a cancelled pickup.
//
// One handler runs at a time per pickup (a Virtual Object), so a cancel waits
// for an attempt that is running and never races it. Handlers last seconds and
// all waiting is a delayed message, so a deploy of this service only ever runs
// whole handlers.
package flows

import (
	"time"

	restate "github.com/restatedev/sdk-go"
)

// PickupName is the object's name in Restate (and in the backend's ingress calls).
const PickupName = "Pickup"

// State keys.
const (
	timerKey = "timer"  // the invocation id of the pending fire
	dueKey   = "due_at" // when it fires, for anyone reading the object's state in the UI
)

// A person waits on a cancel: three tries, then the error goes back to the desk.
// A cancel that got in but lost its answer is still safe: the timer it didn't
// drop fires, finds the row cancelled, and ends.
func commandRetry() []restate.RunOption {
	return []restate.RunOption{
		restate.WithMaxRetryAttempts(3),
		restate.WithInitialRetryInterval(200 * time.Millisecond),
		restate.WithRetryIntervalFactor(2),
	}
}

// The write and the attempts don't give up on a person's clock: retry with
// backoff up to a minute apart, for six hours (by then the pickup's day has
// nearly always passed; a failed invocation shows in Restate's UI). A write that
// got in is always timed this way, however its answers went; the desk waits only
// so long (the backend's RESTATE_TIMEOUT_SECONDS) and then settles the pickup in
// the database itself, so a write that lands after that finds a cancelled row
// and times nothing.
func backgroundRetry() []restate.RunOption {
	return []restate.RunOption{
		restate.WithInitialRetryInterval(time.Second),
		restate.WithMaxRetryInterval(time.Minute),
		restate.WithRetryIntervalFactor(2),
		restate.WithMaxRetryDuration(6 * time.Hour),
	}
}

// Pickup is the object's handlers, over the backend's step routes.
type Pickup struct {
	Backend *Backend
}

// Definition is what the flows service serves: schedule, cancel and the
// private fire (only the object sends it, never the ingress).
func (p Pickup) Definition() restate.ServiceDefinition {
	return restate.NewObject(PickupName,
		restate.WithDocumentation("A scheduled pickup, keyed by its id in usr.scheduled_pickups: stores it, "+
			"makes it at its time, retries it, and cancels it."),
	).
		Handler("schedule", restate.NewObjectHandler(p.Schedule)).
		Handler("cancel", restate.NewObjectHandler(p.Cancel)).
		Handler("fire", restate.NewObjectHandler(p.Fire, restate.WithIngressPrivate(true)))
}

// Schedule stores the pickup and times its first attempt. It answers the stored
// row (outcome stored; a row that isn't pending, as the backend's settled one, is
// not timed), duplicate when that player already has a pending pickup on the
// team, or conflict when the id is another pickup's (nothing stored or timed).
func (p Pickup) Schedule(ctx restate.ObjectContext, cmd SchedulePickup) (StepAnswer, error) {
	id := restate.Key(ctx)
	answer, err := restate.Run(ctx, func(rc restate.RunContext) (StepAnswer, error) {
		return p.Backend.WritePickup(rc, id, cmd)
	}, append(backgroundRetry(), restate.WithName("write"))...)
	if err != nil {
		return StepAnswer{}, err
	}
	if answer.Outcome == Stored {
		if err := arm(ctx, answer.DueAt); err != nil {
			return StepAnswer{}, err
		}
	}
	return answer, nil
}

// Cancel cancels the pickup. It answers cancelled, not_pending, in_progress (an
// attempt's write is out with no answer yet: it can't be called back) or
// not_found (not this team's, which leaves the object as it is).
func (p Pickup) Cancel(ctx restate.ObjectContext, cmd CancelPickup) (StepAnswer, error) {
	id := restate.Key(ctx)
	answer, err := restate.Run(ctx, func(rc restate.RunContext) (StepAnswer, error) {
		return p.Backend.CancelPickup(rc, id, cmd.TeamID)
	}, append(commandRetry(), restate.WithName("cancel"))...)
	if err != nil {
		return StepAnswer{}, err
	}
	if answer.Outcome == Cancelled || answer.Outcome == NotPending {
		if err := arm(ctx, nil); err != nil {
			return StepAnswer{}, err
		}
	}
	return answer, nil
}

// Fire is the timer: make one attempt, and time the next one while the pickup
// is pending.
func (p Pickup) Fire(ctx restate.ObjectContext, _ restate.Void) (restate.Void, error) {
	held, err := restate.Get[string](ctx, timerKey)
	if err != nil {
		return restate.Void{}, err
	}
	if held != ctx.Request().ID {
		return restate.Void{}, nil // a timer a cancel replaced as it came due: not this object's any more
	}
	restate.Clear(ctx, timerKey)
	id := restate.Key(ctx)
	answer, err := restate.Run(ctx, func(rc restate.RunContext) (StepAnswer, error) {
		return p.Backend.AttemptPickup(rc, id)
	}, append(backgroundRetry(), restate.WithName("attempt"))...)
	if err != nil {
		return restate.Void{}, err
	}
	return restate.Void{}, arm(ctx, answer.DueAt)
}

// arm cancels the timer the object holds, if any, then sends fire to itself for
// dueAt, or clears the object when there is nothing left to time.
func arm(ctx restate.ObjectContext, dueAt *time.Time) error {
	old, err := restate.Get[string](ctx, timerKey)
	if err != nil {
		return err
	}
	if old != "" {
		restate.CancelInvocation(ctx, old)
	}
	if dueAt == nil {
		restate.ClearAll(ctx)
		return nil
	}
	// The SDK stamps a delayed send with the wall clock plus the delay when it
	// records the send (a replay of a recorded send keeps the first stamp), so the
	// delay is measured from the wall clock here too: the timer is due at dueAt
	// even when the handler resumes long after it started. One that is already
	// due is sent at once.
	delay := max(time.Until(*dueAt), 0)
	fire := restate.ObjectSend(ctx, PickupName, restate.Key(ctx), "fire").Send(restate.Void{}, restate.WithDelay(delay))
	restate.Set(ctx, timerKey, fire.GetInvocationId())
	restate.Set(ctx, dueKey, dueAt.UTC().Format(time.RFC3339))
	return nil
}
