package flows

import (
	"context"
	"slices"

	"github.com/court-vision/typestry/go/backend"
	restate "github.com/restatedev/sdk-go"
)

// Team is a team Dime runs, keyed by its id: its check-ins, and what came in about its
// players.
//
// Its timer is the next check-in, or the time a running one is given up on. hear adds what
// a source found (a verdict changed, news) to what the team has heard, and has it looked at
// now. look is the backend's word that the team's check-in has ended, so that what came in
// meanwhile can be answered. fire has the backend look: it records what the team heard,
// starts the check-in that is due, which goes on by itself, and answers when to look next.
// What was heard is let go of once a look that carried it was answered.
type Team struct {
	Backend *Backend
	Retry   Retry // after a look the backend didn't answer
}

const (
	hearHandler = "hear"  // told by a source's look what came in about the team's players
	heardKey    = "heard" // all of it since the last look that was answered
)

// TeamHandlers is every handler the object serves.
var TeamHandlers = append(slices.Clone(backend.TeamCommands), hearHandler, fireHandler, timeHandler)

func (t Team) timer() timer { return timer{object: backend.TeamObject, retry: t.Retry} }

// Definition is what the flows service serves.
func (t Team) Definition() restate.ServiceDefinition {
	return restate.NewObject(backend.TeamObject,
		restate.WithDocumentation("A team Dime runs, keyed by its id in usr.teams: starts its check-ins at their times, and "+
			"passes on what came in about its players."),
		persistent,
	).
		Handler(backend.TeamLookCommand, restate.NewObjectHandler(t.Look)).
		Handler(hearHandler, restate.NewObjectHandler(t.Hear, restate.WithIngressPrivate(true))).
		Handler(fireHandler, restate.NewObjectHandler(t.Fire, lookOptions(teamTimeout)...)).
		Handler(timeHandler, restate.NewObjectHandler(t.timer().Time, restate.WithIngressPrivate(true)))
}

// Look has the team looked at now rather than at the timer's time.
func (t Team) Look(ctx restate.ObjectContext, why backend.Look) (backend.Told, error) {
	if err := checkCommand(ctx, t.Backend.Token, backend.TeamObject, backend.TeamLookCommand); err != nil {
		return backend.Told{}, err
	}
	return t.timer().told(ctx, why)
}

// Hear adds what came in to what the team has heard, and has it looked at now.
func (t Team) Hear(ctx restate.ObjectContext, said backend.LookAtTeam) (restate.Void, error) {
	heard, err := t.heard(ctx)
	if err != nil {
		return restate.Void{}, err
	}
	restate.Set(ctx, heardKey, backend.LookAtTeam{Verdicts: union(heard.Verdicts, said.Verdicts), News: union(heard.News, said.News)})
	_, err = t.timer().now(ctx)
	return restate.Void{}, err
}

// Fire looks at the team with all it has heard, and times the next look.
func (t Team) Fire(ctx restate.ObjectContext, _ restate.Void) (restate.Void, error) {
	if mine, err := t.timer().took(ctx); err != nil || !mine {
		return restate.Void{}, err
	}
	heard, err := t.heard(ctx)
	if err != nil {
		return restate.Void{}, err
	}
	team := restate.Key(ctx)
	answer, unanswered := once(ctx, "look", func(rc context.Context) (backend.TeamAnswer, error) { return t.Backend.LookAtTeam(rc, team, heard) })
	if unanswered == nil {
		// Whatever came in during the call waits behind this one (one handler at a time), so nothing unsent goes with it.
		restate.Clear(ctx, heardKey)
		ctx.Log().Info("looked at a team", "key", team, "did", answer.Did, "verdicts", len(heard.Verdicts), "news", len(heard.News))
	}
	return restate.Void{}, t.timer().next(ctx, answer.DueAt, unanswered)
}

// heard is what the team has heard since the last look that was answered. Its lists are
// never nil, which the backend's step would refuse.
func (t Team) heard(ctx restate.ObjectContext) (backend.LookAtTeam, error) {
	heard, err := restate.Get[*backend.LookAtTeam](ctx, heardKey)
	if err != nil || heard == nil {
		return backend.LookAtTeam{Verdicts: []backend.VerdictKey{}, News: []backend.NewsItemID{}}, err
	}
	return *heard, nil
}

// union is what a has and then what only b has, in the order they came.
func union[T comparable](a, b []T) []T {
	all := append(make([]T, 0, len(a)+len(b)), a...)
	for _, one := range b {
		if !slices.Contains(all, one) {
			all = append(all, one)
		}
	}
	return all
}
