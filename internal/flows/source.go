package flows

import (
	"slices"
	"time"

	"gofer/internal/ingress"

	"github.com/court-vision/typestry/go/dataplatform"
	restate "github.com/restatedev/sdk-go"
)

// Source is an outside source that can't tell us when it changes (the injury
// lists, the news feeds, who plays where, the schedule), keyed by its name.
//
// tick is the clock's beat for it, and the only thing the clock does about it. The
// look it sets off has the data platform read what is due and store it, and answers
// with everything stored since the object's mark, whoever stored it: whether the engine
// prices again, the late scratches (LateScratch), and what Dime hears (Team). So what
// follows from a change follows from this one place, and an answer that is lost loses
// nothing: the next one starts from the same mark.
//
// Beats that come while a look is running are one look after it.
type Source struct {
	DataPlatform *DataPlatform
	Serving      Serving
	Retry        Retry // after a look the data platform didn't answer (zero: 2 minutes doubling to 15)
}

// The first retry is as far out as the shortest beat, so a source read every two
// minutes is asked no more often for being unanswered, and the ones read once a day or a
// week don't wait for their next beat.
const (
	sourceRetryFirst = 2 * time.Minute
	sourceRetryMax   = 15 * time.Minute
)

// beatRetention is how long Restate keeps the journals of a source's calls once they
// are done: about two thousand a day, whose runs the data platform has a row for.
const beatRetention = 3 * time.Hour

// SourceHandlers is every handler the object serves.
var SourceHandlers = append(slices.Clone(dataplatform.SourceCommands), lookHandlers...)

func (s Source) timer() timer {
	retry := s.Retry
	if retry == (Retry{}) {
		retry = Retry{First: sourceRetryFirst, Max: sourceRetryMax}
	}
	return timer{object: dataplatform.SourceObject, retry: retry}
}

// Definition is what the flows service serves.
func (s Source) Definition() restate.ServiceDefinition {
	look := looker{timer: s.timer(), call: s.DataPlatform.LookAtSource, serving: s.Serving, marks: true}
	return restate.NewObject(dataplatform.SourceObject,
		restate.WithDocumentation("An outside source, keyed by its name: reads it on the clock's beat, and passes on what "+
			"has changed since the mark."),
		persistent, restate.WithJournalRetention(beatRetention),
	).
		Handler(dataplatform.SourceTickCommand, restate.NewObjectHandler(s.Tick)).
		Handler(fireHandler, restate.NewObjectHandler(look.fire, lookOptions(sourceTimeout)...)).
		Handler(timeHandler, restate.NewObjectHandler(look.timer.Time, restate.WithIngressPrivate(true)))
}

// Tick has the source read now. It has to be signed: a read is a call of somebody
// else's service, and one asked for too often is one that shuts us out.
func (s Source) Tick(ctx restate.ObjectContext, beat dataplatform.Tick) (dataplatform.Taken, error) {
	if err := checkCommand(ctx, s.DataPlatform.Token, dataplatform.SourceObject, dataplatform.SourceTickCommand); err != nil {
		return dataplatform.Taken{}, err
	}
	if key := restate.Key(ctx); !slices.Contains(ingress.Sources, key) {
		return dataplatform.Taken{}, restate.TerminalErrorf("there is no source %q, only %q", key, ingress.Sources)
	}
	due, err := s.timer().hold(ctx, beat.At)
	if err != nil {
		return dataplatform.Taken{}, err
	}
	return dataplatform.Taken{DueAt: &due}, nil
}
