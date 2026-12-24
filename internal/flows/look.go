package flows

import (
	"context"
	"time"

	"github.com/court-vision/typestry/go/dataplatform"
	restate "github.com/restatedev/sdk-go"
)

// looker is what Night, Morning, Calendar, Source, NewsReader and League share: an object whose
// timer has the data platform look at what is due now, one thing a look. The answer
// says when the object looks next (now, while there is more, so each thing done is a
// step of its own) and what follows from it for the other objects (Serving.follow).
// The object works none of that out: the data platform does, from its own tables.
type looker struct {
	timer   timer
	call    func(ctx context.Context, key string, look dataplatform.Look) (dataplatform.LookAnswer, error)
	serving Serving
	// marks: the object keeps the mark each answer gives it, for the next look. A source's
	// says how far it has passed on what it stored.
	marks bool
	// opens: the object is told until when somebody has it open, and the look hears of it.
	opens bool
}

const markKey = "mark" // the data platform's own words, kept unread

// lookHandlers are the handlers each of them has.
var lookHandlers = []string{fireHandler, timeHandler}

// lookOptions are its fire's: only the flows send it, and Restate leaves it be
// for as long as the look's one call may take. (Restate takes back a handler
// that has said nothing for a minute, unless told otherwise.)
func lookOptions(limit time.Duration) []restate.HandlerOption {
	return []restate.HandlerOption{restate.WithIngressPrivate(true), restate.WithInactivityTimeout(limit + time.Minute)}
}

// look does one look, with ask what the object keeps for it, and has what follows from
// it done. The caller times the object's own next look after that.
func (l looker) look(ctx restate.ObjectContext, ask dataplatform.Look) (dataplatform.LookAnswer, error) {
	key := restate.Key(ctx)
	due, err := restate.Get[string](ctx, dueKey) // still what the timer that just fired was set for
	if err != nil {
		return dataplatform.LookAnswer{}, err
	}
	if at, err := time.Parse(time.RFC3339, due); err == nil {
		ask.DueAt = &at
	}
	answer, unanswered := once(ctx, "look", func(rc context.Context) (dataplatform.LookAnswer, error) { return l.call(rc, key, ask) })
	if unanswered != nil {
		return answer, unanswered
	}
	next := "nothing left to look at"
	if answer.DueAt != nil {
		next = answer.DueAt.UTC().Format(time.RFC3339)
	}
	ctx.Log().Info("looked", "object", l.timer.object, "key", key, "did", answer.Did, "next", next, "reprice", answer.Reprice)
	l.serving.follow(ctx, l.timer.object, answer)
	return answer, nil
}

// fire is the whole of an object that keeps nothing between looks but its timer and
// what the next look is told (a morning, a job of the calendar, a source, a league).
func (l looker) fire(ctx restate.ObjectContext, _ restate.Void) (restate.Void, error) {
	_, err := l.run(ctx)
	return restate.Void{}, err
}

// run is fire, and says whether it looked and was answered.
func (l looker) run(ctx restate.ObjectContext) (answered bool, err error) {
	if mine, err := l.timer.took(ctx); err != nil || !mine {
		return false, err
	}
	var mark *string
	if l.marks {
		if mark, err = restate.Get[*string](ctx, markKey); err != nil {
			return false, err
		}
	}
	ask := dataplatform.Look{Mark: mark}
	if l.opens {
		if ask.OpenUntil, err = restate.Get[*time.Time](ctx, openKey); err != nil {
			return false, err
		}
	}
	answer, unanswered := l.look(ctx, ask)
	if err := l.timer.next(ctx, answer.DueAt, unanswered); err != nil || unanswered != nil {
		return false, err // one that wasn't answered is timed again, with the mark as it was
	}
	if answer.Mark != nil {
		mark = answer.Mark
	}
	if l.marks && mark != nil { // also when it stands: nothing left to time cleared the object
		restate.Set(ctx, markKey, *mark)
	}
	return true, nil
}
