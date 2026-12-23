// Package flows holds the durable flows that run on Restate (Backboard row
// restate-flows): a team's (the Pickup, Lane and Ask objects), a game night's
// (Night, Morning, Calendar and Engine), the outside sources and what follows from
// them (Source, NewsReader, LateScratch and Team), a user's settings (Account), and
// Timers, which sets their timers again from the database.
//
// A pickup is a command. The backend checks it against the board and the pool,
// takes an id from the table's sequence, and calls Pickup/{id}/schedule through
// Restate's ingress, waiting for the answer. The object's first step stores the
// row (the backend's write route, an upsert by that id), and its next line sends
// fire to itself, delayed to the row's first attempt. Nothing else knows when
// that is: no trigger, no due event, no clock. A pickup a stream lane decided on
// is stored by the lane's step, and the lane's flow sends the object its time
// (lane.go).
//
// fire asks the backend to make one attempt. A row that is still pending after
// it (ESPN busy, a waiver period, the day before's first tip not reached) answers
// when it is due next, and the object sends fire to itself again for then. A row
// that ended clears the object. An attempt the backend doesn't answer (down, or
// refusing the call) is timed again for later, 30 seconds out and doubling to five
// minutes, as long as it keeps failing: a pickup has no other clock, so its timer is
// never dropped while the row may still be pending. The backend settles a row past
// its deadline at the first attempt it answers.
//
// cancel is a command too: the backend's cancel route marks the row, and the
// object cancels the timer it kept, by the invocation id it saved, so nothing
// fires for a cancelled pickup.
//
// A game night is a chain of looks. The clock says where the night stands, from
// each live-stats answer; its last final starts the Night's timer (night.go), and
// from there each look has the data platform do one thing and answers when the next
// is, whether the pricing engine should price again (engine.go) and which other
// objects now have a time: the Morning after it (morning.go). What comes round by
// the calendar is an object too (calendar.go). So each pipeline is a step that is
// tried again on its own, nothing has to notice that the one before it is done, and
// an object's state says what it waits for. The four are served once this service
// has the data platform's and the features service's addresses (Services).
//
// An outside source is read on the clock's beat (source.go), and the look that read it
// answers with everything that was stored since the last answer, by whoever: from there a
// verdict goes to its player's LateScratch (late_scratch.go) and to the teams Dime runs
// that have him (team.go), and news to the model that reads it (news_reader.go). No table's
// trigger and no event says so. These are served with SOURCES_IN_FLOWS set.
//
// Restate's ingress takes calls from anything on the private network, so the
// commands run only when one of our services signed them (command.go); the handlers
// the flows send each other are private to Restate. The two that take a call from
// anyone, Timers' restore and Engine's poke, can only have the database read again.
// Restate signs what it sends to this service in turn (request identity), so a call
// that skips Restate is refused too.
//
// One handler runs at a time per object (a Virtual Object), so a cancel waits
// for an attempt that is running and never races it. That is also why a timer's
// look makes one call and never retries it in place: every wait between tries is
// a delayed message, so the object is free for a command the moment a call ends.
//
// Deploys: most handlers last seconds to a few minutes, but a look at a morning may
// run for 17 and schedule's write can retry for up to six hours, so an invocation
// can outlive a deploy. Each build registers again at the same address (force), and
// Restate retries an invocation at its deployment's address, so an unfinished one
// replays its journal on the new build. Hence the rule: a change to the order, names
// or inputs of a handler's steps (its Runs, sends, state calls) is a new handler
// under a new name (fire_v2), with the old one kept until nothing in flight uses it.
//
// The commands, the steps' answers and the steps' routes are the backend's and the
// data platform's contracts: their own models, which the type registry
// (court-vision/typestry) turns into the Go packages this imports. An answer goes
// back to the backend as the struct reads it, so a field added to one arrives once
// go.mod pins a contract that has it. A message only gains fields that may be missing, so one an older
// build journaled still reads.
package flows

import (
	"context"
	"slices"
	"time"

	"github.com/court-vision/typestry/go/backend"
	restate "github.com/restatedev/sdk-go"
)

// PickupHandlers is every handler the object serves; registration waits until
// Restate lists them all.
var PickupHandlers = append(slices.Clone(backend.PickupCommands), fireHandler, timeHandler, dropHandler)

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

// Pickup is the object's handlers, over the backend's step routes.
type Pickup struct {
	Backend *Backend
	Retry   Retry // after an attempt the backend didn't answer
}

func (p Pickup) timer() timer { return timer{object: backend.PickupObject, retry: p.Retry} }

// Definition is what the flows service serves: the two commands, and the
// handlers only the flows send, never the ingress.
func (p Pickup) Definition() restate.ServiceDefinition {
	return restate.NewObject(backend.PickupObject,
		restate.WithDocumentation("A scheduled pickup, keyed by its id in usr.scheduled_pickups: stores it, "+
			"makes it at its time, retries it, and cancels it."),
		persistent,
	).
		Handler(backend.PickupScheduleCommand, restate.NewObjectHandler(p.Schedule)).
		Handler(backend.PickupCancelCommand, restate.NewObjectHandler(p.Cancel)).
		Handler(fireHandler, restate.NewObjectHandler(p.Fire, restate.WithIngressPrivate(true))).
		Handler(timeHandler, restate.NewObjectHandler(p.timer().Time, restate.WithIngressPrivate(true))).
		Handler(dropHandler, restate.NewObjectHandler(p.timer().Drop, restate.WithIngressPrivate(true)))
}

// Schedule stores the pickup and times its first attempt. It answers the stored
// row (outcome stored; a row that isn't pending, as the backend's settled one, is
// not timed), duplicate when that player already has a pending pickup on the
// team, or conflict when the id is another pickup's (nothing stored or timed).
func (p Pickup) Schedule(ctx restate.ObjectContext, cmd backend.SchedulePickup) (backend.PickupAnswer, error) {
	if err := checkCommand(ctx, p.Backend.Token, backend.PickupObject, backend.PickupScheduleCommand); err != nil {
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
		if err := p.timer().arm(ctx, answer.DueAt); err != nil {
			return backend.PickupAnswer{}, err
		}
	}
	return answer, nil
}

// Cancel cancels the pickup. It answers cancelled, not_pending, in_progress (an
// attempt's write is out with no answer yet: it can't be called back) or
// not_found (not this team's, which leaves the object as it is).
func (p Pickup) Cancel(ctx restate.ObjectContext, cmd backend.CancelPickup) (backend.PickupAnswer, error) {
	if err := checkCommand(ctx, p.Backend.Token, backend.PickupObject, backend.PickupCancelCommand); err != nil {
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
		if err := p.timer().arm(ctx, nil); err != nil {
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
	if mine, err := p.timer().took(ctx); err != nil || !mine {
		return restate.Void{}, err
	}
	id := restate.Key(ctx)
	answer, err := once(ctx, "attempt", func(rc context.Context) (backend.PickupAnswer, error) {
		return p.Backend.AttemptPickup(rc, id)
	})
	return restate.Void{}, p.timer().next(ctx, answer.DueAt, err)
}
