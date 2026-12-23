package flows

import (
	"context"
	"slices"

	"github.com/court-vision/typestry/go/dataplatform"
	restate "github.com/restatedev/sdk-go"
)

// NewsReader has a model read what the stored news says about a player's next game,
// under the one key nba. The news source gives it its time when it stored something to
// read; a look that leaves work (its cap, its time) says when to go on, and one that wrote
// a claim has the availability source look, which passes the changed verdict on.
type NewsReader struct {
	DataPlatform *DataPlatform
	Serving      Serving
	Retry        Retry // after a look the data platform didn't answer
}

// NewsReaderObject has no command: only the other flows send it its time.
const NewsReaderObject = string(dataplatform.TimedObjectNewsReader)

// NewsReaderHandlers is every handler the object serves.
var NewsReaderHandlers = slices.Clone(lookHandlers)

// Definition is what the flows service serves.
func (n NewsReader) Definition() restate.ServiceDefinition {
	look := looker{timer: timer{object: NewsReaderObject, retry: n.Retry}, serving: n.Serving, marks: true,
		call: func(ctx context.Context, _ string, look dataplatform.Look) (dataplatform.LookAnswer, error) {
			return n.DataPlatform.LookAtUnreadNews(ctx, look)
		}}
	return restate.NewObject(NewsReaderObject,
		restate.WithDocumentation("What the stored news says about a player's next game, read by a model, under the key nba."),
		persistent,
	).
		Handler(fireHandler, restate.NewObjectHandler(look.fire, lookOptions(newsTimeout)...)).
		Handler(timeHandler, restate.NewObjectHandler(look.timer.Time, restate.WithIngressPrivate(true)))
}
