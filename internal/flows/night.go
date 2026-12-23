package flows

import (
	"slices"
	"time"

	"github.com/court-vision/typestry/go/dataplatform"
	restate "github.com/restatedev/sdk-go"
)

// Night is one game night, keyed by its date: from its last final to the night
// closed, its post-game pipelines in turn.
//
// state is the clock's command, sent from each live-stats answer that reads
// differently from the last one it got in. It says where the night stands: a final
// box score's lines newly in the game log have the pricing engine price again, and
// every game final starts the looks. A state sent again changes nothing, however
// late: the night keeps what it has been told, also once it is closed.
//
// fire has the data platform look: it runs the next pipeline that is due (or says
// when one is: ESPN's scoring period, the hour the NBA's advanced stats are in), a
// failed one is timed again, and the look that finds them all done, or the window
// over, closes the night. What a look has to know of the ones before it is the
// night's memory, which the data platform writes and the object keeps.
type Night struct {
	DataPlatform *DataPlatform
	Serving      Serving
	Retry        Retry // after a look the data platform didn't answer
}

// State keys of a night.
const (
	memoryKey = "memory"   // the data platform's own notes on the night (NightMemory)
	linesKey  = "lines_at" // the newest box score lines the engine has been poked for
	closedKey = "closed"   // the last look found nothing left to come back for
)

// NightHandlers is every handler the object serves.
var NightHandlers = append(slices.Clone(dataplatform.NightCommands), lookHandlers...)

func (n Night) timer() timer { return timer{object: dataplatform.NightObject, retry: n.Retry} }

// Definition is what the flows service serves.
func (n Night) Definition() restate.ServiceDefinition {
	return restate.NewObject(dataplatform.NightObject,
		restate.WithDocumentation("A game night, keyed by its date: once live stats has every game final, runs the "+
			"post-game pipelines one after another until the night is closed."),
		persistent,
	).
		Handler(dataplatform.NightStateCommand, restate.NewObjectHandler(n.State)).
		Handler(fireHandler, restate.NewObjectHandler(n.Fire, lookOptions(nightTimeout)...)).
		Handler(timeHandler, restate.NewObjectHandler(n.timer().Time, restate.WithIngressPrivate(true)))
}

// State takes where the night stands. It has to be signed, unlike a poke of the
// engine: a night called final too soon would have its game logs read, and its
// matchups settled, while games are still on.
func (n Night) State(ctx restate.ObjectContext, said dataplatform.NightState) (dataplatform.Taken, error) {
	if err := checkCommand(ctx, n.DataPlatform.Token, dataplatform.NightObject, dataplatform.NightStateCommand); err != nil {
		return dataplatform.Taken{}, err
	}
	memory, err := restate.Get[dataplatform.NightMemory](ctx, memoryKey)
	if err != nil {
		return dataplatform.Taken{}, err
	}
	lines, err := restate.Get[*time.Time](ctx, linesKey)
	if err != nil {
		return dataplatform.Taken{}, err
	}
	stored := said.LinesAt != nil && (lines == nil || said.LinesAt.After(*lines))
	final := said.Final && !memory.Final
	if !stored && !final {
		return dataplatform.Taken{}, nil
	}
	now, err := restate.Run(ctx, func(restate.RunContext) (time.Time, error) { return time.Now(), nil }, restate.WithName("now"))
	if err != nil {
		return dataplatform.Taken{}, err
	}
	if stored {
		restate.Set(ctx, linesKey, *said.LinesAt)
		poke(ctx, "a final box score of "+restate.Key(ctx))
	}
	if final {
		memory.Final = true
		restate.Set(ctx, memoryKey, memory)
		restate.Clear(ctx, stoppedKey)
		ctx.Log().Info("every game is final", "night", restate.Key(ctx))
		if err := n.timer().arm(ctx, &now); err != nil {
			return dataplatform.Taken{}, err
		}
	}
	return dataplatform.Taken{DueAt: &now}, nil
}

// Fire is one look at the night.
func (n Night) Fire(ctx restate.ObjectContext, _ restate.Void) (restate.Void, error) {
	if mine, err := n.timer().took(ctx); err != nil || !mine {
		return restate.Void{}, err
	}
	memory, err := restate.Get[*dataplatform.NightMemory](ctx, memoryKey)
	if err != nil {
		return restate.Void{}, err
	}
	lines, err := restate.Get[*time.Time](ctx, linesKey)
	if err != nil {
		return restate.Void{}, err
	}
	answer, unanswered := looker{timer: n.timer(), call: n.DataPlatform.LookAtNight, serving: n.Serving}.
		look(ctx, dataplatform.Look{Night: memory})
	if err := n.timer().next(ctx, answer.DueAt, unanswered); err != nil {
		return restate.Void{}, err
	}
	if unanswered != nil {
		return restate.Void{}, nil // timed again for later, with the memory as it was
	}
	if answer.Night != nil {
		memory = answer.Night
	}
	if memory != nil {
		restate.Set(ctx, memoryKey, *memory)
	}
	if answer.DueAt != nil {
		restate.Clear(ctx, closedKey)
		return restate.Void{}, nil
	}
	// Closed, which cleared the object. What it was told stays, a few words a night,
	// so that a clock that starts again and sends the last state finds it known.
	if lines != nil {
		restate.Set(ctx, linesKey, *lines)
	}
	restate.Set(ctx, closedKey, true)
	return restate.Void{}, nil
}
