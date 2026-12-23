package flows

import (
	"context"
	"fmt"
	"slices"

	"github.com/court-vision/typestry/go/backend"
	"github.com/court-vision/typestry/go/dataplatform"
	restate "github.com/restatedev/sdk-go"
)

// Calendar is a job that comes round by the calendar, keyed by its name. Each look
// runs the job and says when it comes round next: tomorrow, or for one that has
// a season (the playoffs, the draft market) the day that season opens, so none
// is called to find that it has nothing to do.
//
// The jobs are the data platform's: day-turn (the fantasy day turning at 3 AM ET:
// the engine prices the new day, whose morning and night get their times),
// data-quality, preseason-market, playoffs, and pre-game, which comes round when the
// next team's daily actions or lineup alert falls due. One is the backend's,
// question-retention, which redacts its questions' old texts. A job added to the data
// platform's needs nothing here: its first time comes with the timers read at
// startup (timers.go).
//
// look is the backend's word that something a job rests on has changed (a team was
// added, which pre-game doesn't know yet), so it looks now.
//
// Once a day has turned, the timers are read back from the database, as they are when
// this service starts: a row whose word got lost, or that was changed by hand, waits for
// that at most.
//
// pre-game is served with the sources (Serving), after the object itself. Without them the
// clock runs it, and a time that was held for it before is let go when it comes.
type Calendar struct {
	DataPlatform *DataPlatform
	Backend      *Backend
	Serving      Serving
	Retry        Retry // after a look that wasn't answered
}

const (
	dayTurnJob   = "day-turn"
	preGameJob   = "pre-game"
	retentionJob = "question-retention" // the backend's
)

// CalendarHandlers is every handler the object serves.
var CalendarHandlers = append(slices.Clone(backend.CalendarCommands), lookHandlers...)

func (c Calendar) timer() timer { return timer{object: backend.CalendarObject, retry: c.Retry} }

// Definition is what the flows service serves.
func (c Calendar) Definition() restate.ServiceDefinition {
	return restate.NewObject(backend.CalendarObject,
		restate.WithDocumentation("A job that comes round by the calendar, keyed by its name: runs it at its time, and "+
			"times the next."),
		persistent,
	).
		Handler(backend.CalendarLookCommand, restate.NewObjectHandler(c.Look)).
		Handler(fireHandler, restate.NewObjectHandler(c.Fire, lookOptions(calendarTimeout)...)).
		Handler(timeHandler, restate.NewObjectHandler(c.timer().Time, restate.WithIngressPrivate(true)))
}

// Look has the job look now rather than at the timer's time.
func (c Calendar) Look(ctx restate.ObjectContext, why backend.Look) (backend.Told, error) {
	if err := checkCommand(ctx, c.Backend.Token, backend.CalendarObject, backend.CalendarLookCommand); err != nil {
		return backend.Told{}, err
	}
	if served, _ := c.Serving.takes(backend.CalendarObject, restate.Key(ctx)); !served {
		return backend.Told{}, nil // the clock runs it
	}
	return c.timer().told(ctx, why)
}

// Fire runs the job, and times the next.
func (c Calendar) Fire(ctx restate.ObjectContext, _ restate.Void) (restate.Void, error) {
	if restate.Key(ctx) == preGameJob {
		if served, err := c.stillServed(ctx); err != nil || !served {
			return restate.Void{}, err
		}
	}
	answered, err := looker{timer: c.timer(), call: c.run, serving: c.Serving, marks: true}.run(ctx)
	if err != nil || !answered || restate.Key(ctx) != dayTurnJob {
		return restate.Void{}, err
	}
	for _, list := range []string{rowsKey, gameNightsKey} {
		restate.ObjectSend(ctx, TimersObject, list, restoreHandler).Send(restate.Void{})
	}
	return restate.Void{}, nil
}

// stillServed says whether pre-game is run here, and has the object forget it when it
// isn't: the timer was set before the sources went back to the clock. Journaled, so that a
// look which that setting changes under goes on as it began.
func (c Calendar) stillServed(ctx restate.ObjectContext) (bool, error) {
	served, err := restate.Run(ctx, func(restate.RunContext) (bool, error) {
		served, _ := c.Serving.takes(backend.CalendarObject, preGameJob)
		return served, nil
	}, restate.WithName("served"))
	if err != nil || served {
		return served, err
	}
	if mine, err := c.timer().took(ctx); err != nil || !mine {
		return false, err // another timer is held, whose own fire does this
	}
	restate.ClearAll(ctx)
	ctx.Log().Info("let go of a timer: the clock runs this job", "object", backend.CalendarObject, "key", preGameJob)
	return false, nil
}

// run calls the service whose job it is.
func (c Calendar) run(ctx context.Context, job string, look dataplatform.Look) (dataplatform.LookAnswer, error) {
	if job != retentionJob {
		return c.DataPlatform.LookAtCalendar(ctx, job, look)
	}
	swept, err := c.Backend.RedactOldQuestions(ctx)
	if err != nil {
		return dataplatform.LookAnswer{}, err
	}
	return dataplatform.LookAnswer{Did: fmt.Sprintf("%d old questions redacted", swept.Redacted), DueAt: &swept.DueAt}, nil
}
