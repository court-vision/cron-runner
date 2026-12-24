package flows

import (
	"slices"
	"time"

	"github.com/court-vision/typestry/go/backend"
	restate "github.com/restatedev/sdk-go"
)

// League is a fantasy league that somebody here has a team in, keyed by its id. ESPN
// can't tell us when a league changes, so the object holds when it is next asked.
//
// open is the backend's word that somebody has the league open, good until the time it
// gives and said again while they do. The first one has the league looked at now; one
// that comes while the last still holds only makes it hold longer, unless an operator
// has cancelled a look since: then nothing is timed, and the word times it again.
//
// The look has the data platform ask ESPN whether anything has changed, store what has,
// and answer with when to ask again: in seconds while the league is open, and otherwise
// in minutes. How often is the data platform's to say. A league nobody has opened yet is
// timed by the list the calendar reads each day (Timers).
type League struct {
	DataPlatform *DataPlatform
	Serving      Serving
	Retry        Retry // after a look the data platform didn't answer
}

const openKey = "open_until" // until when somebody has the league open, as the last word of it said

// LeagueHandlers is every handler the object serves.
var LeagueHandlers = append(slices.Clone(backend.LeagueCommands), lookHandlers...)

func (l League) timer() timer { return timer{object: backend.LeagueObject, retry: l.Retry} }

// Definition is what the flows service serves.
func (l League) Definition() restate.ServiceDefinition {
	look := looker{timer: l.timer(), call: l.DataPlatform.LookAtLeague, serving: l.Serving, marks: true, opens: true}
	return restate.NewObject(backend.LeagueObject,
		restate.WithDocumentation("A fantasy league, keyed by its id: asks ESPN whether it has changed, every few seconds "+
			"while somebody has it open, and keeps our copy of it."),
		persistent, restate.WithJournalRetention(beatRetention),
	).
		Handler(backend.LeagueOpenCommand, restate.NewObjectHandler(l.Open)).
		Handler(fireHandler, restate.NewObjectHandler(look.fire, lookOptions(leagueTimeout)...)).
		Handler(timeHandler, restate.NewObjectHandler(look.timer.Time, restate.WithIngressPrivate(true)))
}

// Open takes the word that somebody has the league open. It has to be signed, as a
// source's beat has: it sets off calls of somebody else's service.
func (l League) Open(ctx restate.ObjectContext, said backend.OpenLeague) (backend.Told, error) {
	if err := checkCommand(ctx, l.DataPlatform.Token, backend.LeagueObject, backend.LeagueOpenCommand); err != nil {
		return backend.Told{}, err
	}
	held, err := restate.Get[*time.Time](ctx, openKey)
	if err != nil {
		return backend.Told{}, err
	}
	stopped, err := restate.Get[bool](ctx, stoppedKey)
	if err != nil {
		return backend.Told{}, err
	}
	now, err := restate.Run(ctx, func(restate.RunContext) (time.Time, error) { return time.Now(), nil }, restate.WithName("at"))
	if err != nil {
		return backend.Told{}, err
	}
	if held == nil || said.Until.After(*held) {
		restate.Set(ctx, openKey, said.Until)
	}
	if held == nil || !held.After(now) || stopped {
		due, err := l.timer().hold(ctx, now)
		return backend.Told{DueAt: &due}, err
	}
	return backend.Told{}, nil // looked at every few seconds already
}
