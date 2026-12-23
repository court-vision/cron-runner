package flows

import (
	"context"

	"github.com/court-vision/typestry/go/backend"
	restate "github.com/restatedev/sdk-go"
)

// LateScratch is one player on one night, keyed by the date and his id
// (2026-12-25-1641705): the swap his changed verdict calls for, on every team that wants one.
//
// changed tells it of a change (Serving.follow). It keeps the newest, so a player ruled
// out and back in while the backend is busy is answered once, for what holds. fire
// has the backend answer it: on each team the swap made or suggested, and its owner told. A
// team that couldn't be answered yet has the same change asked for again when the
// answer says; anything else ends it. Which changes were answered is the backend's to
// know, in its own tables, so one that comes twice is answered once.
type LateScratch struct {
	Backend *Backend
	Retry   Retry // after an answer that didn't come
}

const (
	LateScratchObject = "LateScratch"
	changedHandler    = "changed" // told by a source's look that the verdict changed
	changeKey         = "change"  // the newest change, not yet answered
)

// LateScratchHandlers is every handler the object serves.
var LateScratchHandlers = []string{changedHandler, fireHandler}

func (l LateScratch) timer() timer { return timer{object: LateScratchObject, retry: l.Retry} }

// Definition is what the flows service serves.
func (l LateScratch) Definition() restate.ServiceDefinition {
	return restate.NewObject(LateScratchObject,
		restate.WithDocumentation("A player whose verdict changed before his game, keyed by the night and his NBA id: the swap "+
			"it calls for, on every team that wants one."),
		persistent,
	).
		Handler(changedHandler, restate.NewObjectHandler(l.Changed, restate.WithIngressPrivate(true))).
		Handler(fireHandler, restate.NewObjectHandler(l.Fire, lookOptions(scratchTimeout)...))
}

// Changed keeps the change and has it answered now, unless a newer one is held.
func (l LateScratch) Changed(ctx restate.ObjectContext, change backend.ScratchedPlayer) (restate.Void, error) {
	held, err := restate.Get[*backend.ScratchedPlayer](ctx, changeKey)
	if err != nil {
		return restate.Void{}, err
	}
	if held != nil && !change.ChangedAt.After(held.ChangedAt) {
		return restate.Void{}, nil // an older one, or the same again: what is held stands, and is timed
	}
	restate.Set(ctx, changeKey, change)
	_, untimed := l.timer().now(ctx)
	return restate.Void{}, untimed
}

// Fire has the change answered.
func (l LateScratch) Fire(ctx restate.ObjectContext, _ restate.Void) (restate.Void, error) {
	if mine, err := l.timer().took(ctx); err != nil || !mine {
		return restate.Void{}, err
	}
	change, err := restate.Get[*backend.ScratchedPlayer](ctx, changeKey)
	if err != nil {
		return restate.Void{}, err
	}
	if change == nil {
		return restate.Void{}, l.timer().arm(ctx, nil)
	}
	answer, unanswered := once(ctx, "answer", func(rc context.Context) (backend.ScratchAnswer, error) {
		return l.Backend.AnswerLateScratch(rc, *change)
	})
	if unanswered == nil {
		ctx.Log().Info("late scratch answered", "key", restate.Key(ctx), "verdict", change.Verdict, "outcome", answer.Outcome,
			"teams", answer.Teams, "applied", answer.Applied, "emailed", answer.Emailed)
	}
	// Answered with nothing to come back for clears the object, the change with it.
	return restate.Void{}, l.timer().next(ctx, answer.DueAt, unanswered)
}
