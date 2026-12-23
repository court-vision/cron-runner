package flows

import (
	"context"
	"fmt"
	"slices"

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
// data-quality, preseason-market and playoffs. One is the backend's,
// question-retention, which redacts its questions' old texts. A job added to the data
// platform's needs nothing here: its first time comes with the timers read at
// startup (timers.go).
type Calendar struct {
	DataPlatform *DataPlatform
	Backend      *Backend
	Retry        Retry // after a look that wasn't answered
}

const (
	CalendarObject = string(dataplatform.TimedObjectCalendar)
	retentionJob   = "question-retention" // the backend's
)

// CalendarHandlers is every handler the object serves.
var CalendarHandlers = slices.Clone(lookHandlers)

// Definition is what the flows service serves.
func (c Calendar) Definition() restate.ServiceDefinition {
	look := looker{timer{object: CalendarObject, retry: c.Retry}, c.run}
	return restate.NewObject(CalendarObject,
		restate.WithDocumentation("A job that comes round by the calendar, keyed by its name: runs it at its time, and "+
			"times the next."),
		persistent,
	).
		Handler(fireHandler, restate.NewObjectHandler(look.fire, lookOptions(calendarTimeout)...)).
		Handler(timeHandler, restate.NewObjectHandler(look.timer.Time, restate.WithIngressPrivate(true)))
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
