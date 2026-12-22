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
// that ended clears the object. An attempt the backend doesn't answer (down, or
// refusing the call) is timed again for later, 30 seconds out and doubling to an
// hour, as long as it keeps failing: a pickup on Restate has no other clock, so
// its timer is never dropped while the row may still be pending. The backend
// settles a row past its deadline at the first attempt it answers.
//
// cancel is a command too: the backend's cancel route marks the row, and the
// object cancels the timer it kept, by the invocation id it saved, so nothing
// fires for a cancelled pickup.
//
// Restate's ingress takes calls from anything on the private network, so the two
// commands run only when the backend signed them (command.go); fire is private
// to Restate. Restate signs what it sends to this service in turn (request
// identity), so a call that skips Restate is refused too.
//
// One handler runs at a time per pickup (a Virtual Object), so a cancel waits
// for an attempt that is running and never races it. That is also why fire
// makes one call and never retries it in place: every wait between tries is a
// delayed message, so the object is free for a cancel the moment a call ends.
//
// Deploys: most handlers last seconds to a few minutes, but schedule's write
// can retry for up to six hours, so an invocation can outlive a deploy. Each
// build registers again at the same address (force), and Restate retries an
// invocation at its deployment's address, so an unfinished one replays its
// journal on the new build. Hence the rule: a change to the order, names or
// inputs of a handler's steps (its Runs, sends, state calls) is a new handler
// under a new name (fire_v2), with the old one kept until nothing in flight
// uses it.
//
// The commands, the steps' answers and the steps' routes are the backend's
// contract: its own models, which the type registry (court-vision/archetype) turns
// into the Go package this imports. An answer goes back to the backend as the
// struct reads it, so a field added to one arrives once go.mod pins a contract
// that has it. A message only gains fields that may be missing, so one an older
// build journaled still reads.
package flows

import (
	"cmp"
	"errors"
	"slices"
	"time"

	"github.com/court-vision/archetype/go/backend"
	restate "github.com/restatedev/sdk-go"
)

// fireHandler is the timer, which only the object calls. The other handlers are
// the commands the backend sends.
const fireHandler = "fire"

// PickupHandlers is every handler the object serves; registration waits until
// Restate lists them all.
var PickupHandlers = append(slices.Clone(backend.PickupCommands), fireHandler)

// State keys.
const (
	timerKey   = "timer"   // the invocation id of the pending fire
	dueKey     = "due_at"  // when it fires, for anyone reading the object's state in the UI
	missedKey  = "missed"  // attempts in a row the backend didn't answer (cleared by one it answers)
	stoppedKey = "stopped" // an operator cancelled the running fire: nothing is timed (see the README)
)

// How fire times the next try after an attempt the backend didn't answer, when
// the Pickup leaves them zero.
const (
	defaultRetryFirst  = 30 * time.Second // this far out ...
	defaultRetryMax    = time.Hour        // ... doubling each time up to this
	retryDoublingLimit = 8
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

// The write doesn't give up on a person's clock: retry with backoff up to a
// minute apart, for six hours (by then the pickup's day has nearly always
// passed; a failed invocation shows in Restate's UI). A write that got in is
// always timed this way, however its answers went; the desk waits only so long
// (the backend's RESTATE_TIMEOUT_SECONDS) and then settles the pickup in the
// database itself, so a write that lands after that finds a cancelled row and
// times nothing. Nothing else waits on a pickup whose write hasn't got in: a
// cancel from the desk finds the settled row in the database, not here.
func writeRetry() []restate.RunOption {
	return []restate.RunOption{
		restate.WithInitialRetryInterval(time.Second),
		restate.WithMaxRetryInterval(time.Minute),
		restate.WithRetryIntervalFactor(2),
		restate.WithMaxRetryDuration(6 * time.Hour),
	}
}

// Pickup is the object's handlers, over the backend's step routes. The retry
// fields are for tests; zero means the defaults above.
type Pickup struct {
	Backend *Backend

	RetryFirst time.Duration // after a failed attempt the next try is timed this far out
	RetryMax   time.Duration // doubling each time it fails again, up to this
}

// retryAfter is how far out the next try is timed after missed attempts in a
// row that the backend didn't answer.
func (p Pickup) retryAfter(missed int) time.Duration {
	first, most := cmp.Or(p.RetryFirst, defaultRetryFirst), cmp.Or(p.RetryMax, defaultRetryMax)
	return min(first<<min(missed, retryDoublingLimit), most)
}

// Definition is what the flows service serves: schedule, cancel and the
// private fire (only the object sends it, never the ingress).
func (p Pickup) Definition() restate.ServiceDefinition {
	return restate.NewObject(backend.PickupObject,
		restate.WithDocumentation("A scheduled pickup, keyed by its id in usr.scheduled_pickups: stores it, "+
			"makes it at its time, retries it, and cancels it."),
	).
		Handler(backend.PickupScheduleCommand, restate.NewObjectHandler(p.Schedule)).
		Handler(backend.PickupCancelCommand, restate.NewObjectHandler(p.Cancel)).
		Handler(fireHandler, restate.NewObjectHandler(p.Fire, restate.WithIngressPrivate(true)))
}

// Schedule stores the pickup and times its first attempt. It answers the stored
// row (outcome stored; a row that isn't pending, as the backend's settled one, is
// not timed), duplicate when that player already has a pending pickup on the
// team, or conflict when the id is another pickup's (nothing stored or timed).
func (p Pickup) Schedule(ctx restate.ObjectContext, cmd backend.SchedulePickup) (backend.PickupAnswer, error) {
	if err := checkCommand(ctx, p.Backend.Token, backend.PickupScheduleCommand); err != nil {
		return backend.PickupAnswer{}, err
	}
	id := restate.Key(ctx)
	answer, err := restate.Run(ctx, func(rc restate.RunContext) (backend.PickupAnswer, error) {
		return p.Backend.WritePickup(rc, id, cmd)
	}, append(writeRetry(), restate.WithName("write"))...)
	if err != nil {
		return backend.PickupAnswer{}, err
	}
	if answer.Outcome == backend.PickupOutcomeStored {
		if err := arm(ctx, answer.DueAt); err != nil {
			return backend.PickupAnswer{}, err
		}
	}
	return answer, nil
}

// Cancel cancels the pickup. It answers cancelled, not_pending, in_progress (an
// attempt's write is out with no answer yet: it can't be called back) or
// not_found (not this team's, which leaves the object as it is).
func (p Pickup) Cancel(ctx restate.ObjectContext, cmd backend.CancelPickup) (backend.PickupAnswer, error) {
	if err := checkCommand(ctx, p.Backend.Token, backend.PickupCancelCommand); err != nil {
		return backend.PickupAnswer{}, err
	}
	id := restate.Key(ctx)
	answer, err := restate.Run(ctx, func(rc restate.RunContext) (backend.PickupAnswer, error) {
		return p.Backend.CancelPickup(rc, id, cmd)
	}, append(commandRetry(), restate.WithName("cancel"))...)
	if err != nil {
		return backend.PickupAnswer{}, err
	}
	if answer.Outcome == backend.PickupOutcomeCancelled || answer.Outcome == backend.PickupOutcomeNotPending {
		if err := arm(ctx, nil); err != nil {
			return backend.PickupAnswer{}, err
		}
	}
	return answer, nil
}

// Fire is the timer: make one attempt, and time the next one while the pickup
// is pending. The attempt is one call: one that fails (the backend down, or
// refusing the call: a token mismatch mid-deploy) is timed again for later
// rather than retried in place or dropped, so the object is free for a cancel
// meanwhile and the pickup settles once the backend answers.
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
	answer, err := restate.Run(ctx, func(rc restate.RunContext) (backend.PickupAnswer, error) {
		got, err := p.Backend.AttemptPickup(rc, id)
		if err != nil {
			// A refusal is treated like any failure (a plain error, code 500
			// once the one try is spent): the object times the next try itself.
			return backend.PickupAnswer{}, errors.New(err.Error())
		}
		return got, nil
	}, restate.WithMaxRetryAttempts(1), restate.WithName("attempt"))
	if err != nil {
		if cancelled(err) {
			// An operator cancelled this fire in Restate's UI: leave it stopped, and say so in the
			// state rather than show a due time nothing will keep. The row is still pending in the
			// backend; the README says how to hand it back to the event bus.
			restate.Clear(ctx, dueKey)
			restate.Clear(ctx, missedKey)
			restate.Set(ctx, stoppedKey, true)
			ctx.Log().Warn("pickup fire cancelled by an operator; nothing is timed", "pickup", id)
			return restate.Void{}, err
		}
		return restate.Void{}, p.missed(ctx, err)
	}
	restate.Clear(ctx, missedKey)
	return restate.Void{}, arm(ctx, answer.DueAt)
}

// missed times the next try after an attempt the backend didn't answer, further
// out each time in a row.
func (p Pickup) missed(ctx restate.ObjectContext, cause error) error {
	n, err := restate.Get[int](ctx, missedKey)
	if err != nil {
		return err
	}
	wait := p.retryAfter(n)
	// Journaled, so a replay times the same try and stores the same due_at.
	at, err := restate.Run(ctx, func(restate.RunContext) (time.Time, error) {
		return time.Now().Add(wait), nil
	}, restate.WithName("retry_at"))
	if err != nil {
		return err
	}
	restate.Set(ctx, missedKey, n+1)
	ctx.Log().Error("pickup attempt failed; trying again later",
		"pickup", restate.Key(ctx), "missed", n+1, "retry_at", at.UTC().Format(time.RFC3339), "error", cause.Error())
	return arm(ctx, &at)
}

// cancelled says whether err is Restate cancelling the running invocation
// (code 409). The attempt's own failures never carry that code: they reach the
// object as plain errors, and its one try spent ends them with code 500.
func cancelled(err error) bool {
	te := restate.AsTerminalError(err)
	return te != nil && te.Code() == 409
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
	fire := restate.ObjectSend(ctx, backend.PickupObject, restate.Key(ctx), fireHandler).
		Send(restate.Void{}, restate.WithDelay(delay))
	restate.Set(ctx, timerKey, fire.GetInvocationId())
	restate.Set(ctx, dueKey, dueAt.UTC().Format(time.RFC3339))
	return nil
}
