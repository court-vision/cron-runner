package flows

import (
	"context"
	"slices"
	"strconv"
	"time"

	"github.com/court-vision/typestry/go/backend"
	restate "github.com/restatedev/sdk-go"
)

// Lane is a team's stream lanes, keyed by the team: its due decisions are made
// together (they share the week's adds), so they share one timer.
//
// start and change are the desk's commands: the step stores the lane or changes
// it, and answers when the team's next decision is due. fire makes the decisions
// that are due. A decision that switches players stores a pickup, which has a
// Pickup object of its own, so every answer lists the pickups the team's lanes
// have waiting and each is sent its time; the ones a pause or a stop called off
// are told to let go.
//
// Every answer is the whole of what the team has waiting, as the database has
// it, so whichever step ran last leaves the right timers, and one that ran twice
// leaves the same.
type Lane struct {
	Backend *Backend
	Retry   Retry // after a look the backend didn't answer
}

// LaneHandlers is every handler the object serves.
var LaneHandlers = append(slices.Clone(backend.LaneCommands), fireHandler, timeHandler)

func (l Lane) timer() timer { return timer{object: backend.LaneObject, retry: l.Retry} }

// Definition is what the flows service serves.
func (l Lane) Definition() restate.ServiceDefinition {
	return restate.NewObject(backend.LaneObject,
		restate.WithDocumentation("A team's stream lanes, keyed by its id in usr.teams: starts, pauses, resumes and "+
			"stops them, and makes their decisions when they are due."),
		persistent,
	).
		Handler(backend.LaneStartCommand, restate.NewObjectHandler(l.Start)).
		Handler(backend.LaneChangeCommand, restate.NewObjectHandler(l.Change)).
		Handler(fireHandler, restate.NewObjectHandler(l.Fire, restate.WithIngressPrivate(true),
			restate.WithInactivityTimeout(decideTimeout+time.Minute))).
		Handler(timeHandler, restate.NewObjectHandler(l.timer().Time, restate.WithIngressPrivate(true)))
}

// Start stores the lane and times the team's next decision.
func (l Lane) Start(ctx restate.ObjectContext, cmd backend.StartLane) (backend.LaneAnswer, error) {
	if err := checkCommand(ctx, l.Backend.Token, backend.LaneObject, backend.LaneStartCommand); err != nil {
		return backend.LaneAnswer{}, err
	}
	team := restate.Key(ctx)
	return l.done(ctx)(command(ctx, l.timer(), "start", func(rc context.Context) (backend.LaneAnswer, error) {
		return l.Backend.StartLane(rc, team, cmd)
	}, laneDue))
}

// Change pauses, resumes or stops a lane, or changes where its owner hears of
// it, and times what is left.
func (l Lane) Change(ctx restate.ObjectContext, cmd backend.ChangeLane) (backend.LaneAnswer, error) {
	if err := checkCommand(ctx, l.Backend.Token, backend.LaneObject, backend.LaneChangeCommand); err != nil {
		return backend.LaneAnswer{}, err
	}
	team := restate.Key(ctx)
	return l.done(ctx)(command(ctx, l.timer(), "change", func(rc context.Context) (backend.LaneAnswer, error) {
		return l.Backend.ChangeLane(rc, team, cmd)
	}, laneDue))
}

// Fire makes the team's due decisions, and times the next.
func (l Lane) Fire(ctx restate.ObjectContext, _ restate.Void) (restate.Void, error) {
	if mine, err := l.timer().took(ctx); err != nil || !mine {
		return restate.Void{}, err
	}
	team := restate.Key(ctx)
	answer, err := once(ctx, "decide", func(rc context.Context) (backend.LaneAnswer, error) {
		return l.Backend.DecideLanes(rc, team)
	})
	timePickups(ctx, answer)
	return restate.Void{}, l.timer().next(ctx, answer.DueAt, err)
}

func laneDue(a backend.LaneAnswer) *time.Time { return a.DueAt }

// done passes a command's answer on once its pickups have been told their times.
func (l Lane) done(ctx restate.ObjectContext) func(backend.LaneAnswer, error) (backend.LaneAnswer, error) {
	return func(answer backend.LaneAnswer, err error) (backend.LaneAnswer, error) {
		if err != nil {
			return backend.LaneAnswer{}, err
		}
		timePickups(ctx, answer)
		return answer, nil
	}
}

// timePickups sends each pickup the team's lanes have waiting its time, and tells
// the ones just called off to let go of theirs.
func timePickups(ctx restate.ObjectContext, answer backend.LaneAnswer) {
	for _, p := range answer.Timed {
		sendTime(ctx, backend.PickupObject, strconv.Itoa(int(p.PickupID)), p.DueAt)
	}
	for _, id := range answer.Dropped {
		restate.ObjectSend(ctx, backend.PickupObject, strconv.Itoa(int(id)), dropHandler).Send(restate.Void{})
	}
}
