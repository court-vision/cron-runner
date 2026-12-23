package flows

import (
	"slices"

	"github.com/court-vision/typestry/go/dataplatform"
	restate "github.com/restatedev/sdk-go"
)

// Morning is one day's rankings, keyed by the date: the live projection and the
// boards built on it, the scores of the nights since, and the analyst's run, each a
// look of its own.
//
// Nothing outside the flows starts it. The fantasy day turning gives the new day its
// time (the calendar's day-turn), and the look that stores a night's game logs brings
// it forward, since that is what the morning waits for. A morning still without its
// logs answers when it goes ahead with what there is.
type Morning struct {
	DataPlatform *DataPlatform
	Serving      Serving
	Retry        Retry // after a look the data platform didn't answer
}

// MorningObject has no command: only the other flows send it its time.
const MorningObject = string(dataplatform.TimedObjectMorning)

// MorningHandlers is every handler the object serves.
var MorningHandlers = slices.Clone(lookHandlers)

// Definition is what the flows service serves.
func (m Morning) Definition() restate.ServiceDefinition {
	look := looker{timer: timer{object: MorningObject, retry: m.Retry}, call: m.DataPlatform.LookAtMorning, serving: m.Serving}
	return restate.NewObject(MorningObject,
		restate.WithDocumentation("A day's rankings, keyed by the date: the projection and the boards, the scores of the "+
			"nights since, then the analyst, one a look."),
		persistent,
	).
		Handler(fireHandler, restate.NewObjectHandler(look.fire, lookOptions(morningTimeout)...)).
		Handler(timeHandler, restate.NewObjectHandler(look.timer.Time, restate.WithIngressPrivate(true)))
}
