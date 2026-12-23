package flows

import (
	"context"
	"slices"
	"time"

	"github.com/court-vision/typestry/go/dataplatform"
	restate "github.com/restatedev/sdk-go"
)

// looker is what Night, Morning and Calendar share: an object whose timer has the
// data platform look at what is due now, one thing a look. The answer says when
// the object looks next (now, while there is more, so each thing done is a step of
// its own), whether what the pricing engine reads has moved, and the times it sets
// for other objects. The object works none of that out: the data platform does,
// from its own tables.
type looker struct {
	timer timer
	call  func(ctx context.Context, key string, look dataplatform.Look) (dataplatform.LookAnswer, error)
}

// lookHandlers are the handlers each of them has.
var lookHandlers = []string{fireHandler, timeHandler}

// lookOptions are its fire's: only the flows send it, and Restate leaves it be
// for as long as the look's one call may take. (Restate takes back a handler
// that has said nothing for a minute, unless told otherwise.)
func lookOptions(limit time.Duration) []restate.HandlerOption {
	return []restate.HandlerOption{restate.WithIngressPrivate(true), restate.WithInactivityTimeout(limit + time.Minute)}
}

// look does one look and what follows from it for the other objects: the engine
// is poked, and each time the answer sets is sent on. The caller times the
// object's own next look after that.
func (l looker) look(ctx restate.ObjectContext, night *dataplatform.NightMemory) (dataplatform.LookAnswer, error) {
	key, ask := restate.Key(ctx), dataplatform.Look{Night: night}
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
	if answer.Reprice {
		poke(ctx, l.timer.object+" "+key+": "+answer.Did)
	}
	sendTimes(ctx, answer.Timed)
	return answer, nil
}

// fire is the whole of an object that keeps nothing between looks but its timer
// (a morning, a job of the calendar).
func (l looker) fire(ctx restate.ObjectContext, _ restate.Void) (restate.Void, error) {
	if mine, err := l.timer.took(ctx); err != nil || !mine {
		return restate.Void{}, err
	}
	answer, err := l.look(ctx, nil)
	return restate.Void{}, l.timer.next(ctx, answer.DueAt, err)
}

// gameNightObjects are the objects the data platform may give a time.
var gameNightObjects = []dataplatform.TimedObject{dataplatform.TimedObjectNight, dataplatform.TimedObjectMorning, dataplatform.TimedObjectCalendar}

// sendTimes sends each object named its time.
func sendTimes(ctx restate.ObjectContext, timed []dataplatform.Timer) {
	for _, due := range timed {
		if !slices.Contains(gameNightObjects, due.Object) {
			ctx.Log().Error("the data platform set a time for an object this build doesn't have", "object", due.Object, "key", due.Key)
			continue
		}
		sendTime(ctx, string(due.Object), due.Key, due.DueAt)
	}
}
