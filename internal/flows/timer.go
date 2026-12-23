package flows

import (
	"cmp"
	"context"
	"errors"
	"time"

	"github.com/court-vision/typestry/go/backend"
	restate "github.com/restatedev/sdk-go"
)

// The handlers every object that waits for a time has besides its commands.
// They are private to Restate: only the flows themselves send them.
const (
	fireHandler = "fire" // the timer itself: do what is due
	timeHandler = "time" // told a time by another flow: hold a timer for it, unless a sooner one is held
	dropHandler = "drop" // told by another flow that nothing is left to time
)

// State keys.
const (
	timerKey   = "timer"   // the invocation id of the pending fire
	dueKey     = "due_at"  // when it fires, for anyone reading the object's state in the UI
	missedKey  = "missed"  // looks in a row that weren't answered (cleared by one that is)
	stoppedKey = "stopped" // an operator cancelled the running fire: nothing is timed (see the README)
)

// Retry is how the next look is timed after one that wasn't answered: First
// out, doubling each time in a row up to Max. Zero means the defaults below.
type Retry struct {
	First time.Duration
	Max   time.Duration
}

const (
	defaultRetryFirst  = 30 * time.Second
	defaultRetryMax    = 5 * time.Minute // what waits here is wanted before a tip-off, or within the hour
	retryDoublingLimit = 8
)

// after is how far out the next look is timed after missed ones in a row.
func (r Retry) after(missed int) time.Duration {
	first, most := cmp.Or(r.First, defaultRetryFirst), cmp.Or(r.Max, defaultRetryMax)
	return min(first<<min(missed, retryDoublingLimit), most)
}

// Due is what time takes: when the object's next look is due, as the database
// has it.
type Due struct {
	DueAt time.Time `json:"due_at"`
}

// timer is what every object that waits for a time shares: one pending fire, a
// delayed message the object sends itself, kept by its invocation id so a later
// step can cancel it. A look that fails is timed again for later rather than
// retried in place, so the object is free for a command the moment a call ends,
// and its timer is never lost while something may still be due.
//
// The order and names of the journaled steps here are part of every handler that
// uses them, so the rule on changing a handler's steps (pickup.go) covers them.
type timer struct {
	object string
	retry  Retry
}

// took says whether the running fire is the timer the object holds, and lets go
// of it. One that isn't was replaced or cancelled as it came due.
func (t timer) took(ctx restate.ObjectContext) (bool, error) {
	held, err := restate.Get[string](ctx, timerKey)
	if err != nil || held != ctx.Request().ID {
		return false, err
	}
	restate.Clear(ctx, timerKey)
	return true, nil
}

// once makes one call of a step. A refusal is treated like any failure (a plain
// error, code 500 once the one try is spent): the object times the next look
// itself.
func once[A any](ctx restate.ObjectContext, step string, call func(context.Context) (A, error)) (A, error) {
	return restate.Run(ctx, func(rc restate.RunContext) (A, error) {
		got, err := call(rc)
		if err != nil {
			var none A
			return none, errors.New(err.Error())
		}
		return got, nil
	}, restate.WithMaxRetryAttempts(1), restate.WithName(step))
}

// next times what follows a look: at dueAt when it was answered (nothing when
// there is nothing left), and later when it wasn't.
func (t timer) next(ctx restate.ObjectContext, dueAt *time.Time, err error) error {
	if err == nil {
		restate.Clear(ctx, missedKey)
		return t.arm(ctx, dueAt)
	}
	if cancelled(err) {
		// An operator cancelled this fire in Restate's UI: leave it stopped, and say so in the
		// state rather than show a due time nothing will keep. What it was for is still in the
		// database; the README says how it is timed again.
		restate.Clear(ctx, dueKey)
		restate.Clear(ctx, missedKey)
		restate.Set(ctx, stoppedKey, true)
		ctx.Log().Warn("fire cancelled by an operator; nothing is timed", "object", t.object, "key", restate.Key(ctx))
		return err
	}
	return t.missed(ctx, err)
}

// missed times the next look after one that wasn't answered, further out each
// time in a row.
func (t timer) missed(ctx restate.ObjectContext, cause error) error {
	n, err := restate.Get[int](ctx, missedKey)
	if err != nil {
		return err
	}
	wait := t.retry.after(n)
	// Journaled, so a replay times the same try and stores the same due_at.
	at, err := restate.Run(ctx, func(restate.RunContext) (time.Time, error) {
		return time.Now().Add(wait), nil
	}, restate.WithName("retry_at"))
	if err != nil {
		return err
	}
	restate.Set(ctx, missedKey, n+1)
	ctx.Log().Error("no answer; trying again later", "object", t.object, "key", restate.Key(ctx),
		"missed", n+1, "retry_at", at.UTC().Format(time.RFC3339), "error", cause.Error())
	return t.arm(ctx, &at)
}

// cancelled says whether err is Restate cancelling the running invocation
// (code 409). A look's own failures never carry that code: they reach the
// object as plain errors, and its one try spent ends them with code 500.
func cancelled(err error) bool {
	te := restate.AsTerminalError(err)
	return te != nil && te.Code() == 409
}

// arm cancels the timer the object holds, if any, then sends fire to itself for
// dueAt, or clears the object when there is nothing left to time.
func (t timer) arm(ctx restate.ObjectContext, dueAt *time.Time) error {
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
	fire := restate.ObjectSend(ctx, t.object, restate.Key(ctx), fireHandler).
		Send(restate.Void{}, restate.WithDelay(delay))
	restate.Set(ctx, timerKey, fire.GetInvocationId())
	restate.Set(ctx, dueKey, dueAt.UTC().Format(time.RFC3339))
	return nil
}

// Time holds a timer for the time given, unless the object already holds one as
// soon as that. It is how a flow that isn't the row's own passes a time on: a lane's step
// for the pickups it stored, a night's last look for the morning after it, and the
// timers read back from the database when the service starts (timers.go).
func (t timer) Time(ctx restate.ObjectContext, due Due) (restate.Void, error) {
	_, err := t.hold(ctx, due.DueAt)
	return restate.Void{}, err
}

// hold is Time, and says when the timer it leaves is due. A held timer whose time
// has passed doesn't count: its fire came due and is gone (cancelled by hand, say),
// or is waiting behind this very call, and then the new one takes its place.
func (t timer) hold(ctx restate.ObjectContext, dueAt time.Time) (time.Time, error) {
	held, err := restate.Get[string](ctx, timerKey)
	if err != nil {
		return dueAt, err
	}
	at, err := restate.Get[string](ctx, dueKey)
	if err != nil {
		return dueAt, err
	}
	now, err := restate.Run(ctx, func(restate.RunContext) (time.Time, error) {
		return time.Now(), nil
	}, restate.WithName("now"))
	if err != nil {
		return dueAt, err
	}
	if held != "" {
		if when, err := time.Parse(time.RFC3339, at); err == nil && when.After(now) && !dueAt.Before(when) {
			return when, nil
		}
	}
	restate.Clear(ctx, stoppedKey)
	return dueAt, t.arm(ctx, &dueAt)
}

// now has the object look at once, and says when that is.
func (t timer) now(ctx restate.ObjectContext) (time.Time, error) {
	at, err := restate.Run(ctx, func(restate.RunContext) (time.Time, error) { return time.Now(), nil }, restate.WithName("at"))
	if err != nil {
		return at, err
	}
	return t.hold(ctx, at)
}

// told is a word from the backend that something has changed: the object looks at once.
func (t timer) told(ctx restate.ObjectContext, why backend.Look) (backend.Told, error) {
	due, err := t.now(ctx)
	if err != nil {
		return backend.Told{}, err
	}
	ctx.Log().Info("asked to look", "object", t.object, "key", restate.Key(ctx), "why", why.Why)
	return backend.Told{DueAt: &due}, nil
}

// Drop lets go of the timer: the row it was for has ended.
func (t timer) Drop(ctx restate.ObjectContext, _ restate.Void) (restate.Void, error) {
	return restate.Void{}, t.arm(ctx, nil)
}

// command makes the one step of a command on a team's rows (a lane's, an ask's)
// and answers what it said, with next left to time what the answer says.
//
// A person waits on it for about fifteen seconds (the backend's
// RESTATE_TIMEOUT_SECONDS), and each such command says until when it is good, so
// the step is retried for that long and no longer: past it, the step would only
// say late. When no answer came at all, whether the step got in isn't known, so
// the object looks again soon and is told then what is waiting.
func command[A any](ctx restate.ObjectContext, t timer, step string, call func(context.Context) (A, error),
	next func(A) *time.Time) (A, error) {
	answer, err := restate.Run(ctx, func(rc restate.RunContext) (A, error) { return call(rc) },
		restate.WithInitialRetryInterval(200*time.Millisecond), restate.WithRetryIntervalFactor(2),
		restate.WithMaxRetryInterval(3*time.Second), restate.WithMaxRetryDuration(12*time.Second), restate.WithName(step))
	if err != nil {
		if !cancelled(err) {
			if later := t.missed(ctx, err); later != nil {
				return answer, later
			}
		}
		return answer, err
	}
	restate.Clear(ctx, missedKey)
	restate.Clear(ctx, stoppedKey)
	return answer, t.arm(ctx, next(answer))
}

// sendTime tells another object when it is due (Time).
func sendTime(ctx restate.Context, object, key string, at time.Time) {
	restate.ObjectSend(ctx, object, key, timeHandler).Send(Due{DueAt: at})
}
