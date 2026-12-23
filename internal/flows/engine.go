package flows

import (
	"slices"
	"time"

	"gofer/internal/ingress"

	"github.com/court-vision/typestry/go/dataplatform"
	restate "github.com/restatedev/sdk-go"
)

// Engine has the pricing engine price again when something it reads has changed.
// It has one key, for the one league there is.
//
// poke says that something changed: a night's box scores (Night), a look that moved
// what the engine reads (looker), or a write to our own tables that the clock heard
// of (a verdict, a note, the schedule). Pokes that come close together are one run:
// the first sets a timer about two seconds out, and the ones after it find it set.
// One that comes while a run is going sets a timer for another, since that run may
// have read its tables already.
//
// When the engine published new prices the same run has the data platform keep what
// they say of tonight's games, until every game of the day has begun: its answer
// then says when the next day starts, and it isn't asked before that.
type Engine struct {
	Features     *Features
	DataPlatform *DataPlatform
	Retry        Retry // after a rerun the engine didn't answer
}

const (
	restKey    = "rest_until"    // no night prices to keep before then
	pokeSettle = 2 * time.Second // how long after a poke the engine runs
)

// EngineHandlers is every handler the object serves.
var EngineHandlers = append(slices.Clone(dataplatform.EngineCommands), fireHandler)

func (e Engine) timer() timer { return timer{object: dataplatform.EngineObject, retry: e.Retry} }

// poke tells the engine's object that something the engine reads has changed.
func poke(ctx restate.Context, why string) {
	restate.ObjectSend(ctx, dataplatform.EngineObject, ingress.EngineKey, dataplatform.EnginePokeCommand).Send(dataplatform.Poke{Why: why})
}

// Definition is what the flows service serves.
func (e Engine) Definition() restate.ServiceDefinition {
	return restate.NewObject(dataplatform.EngineObject,
		restate.WithDocumentation("The pricing engine's reruns, under the key "+ingress.EngineKey+": pokes that come close "+
			"together are one run. Poke it by hand to have it price again."),
		persistent,
	).
		Handler(dataplatform.EnginePokeCommand, restate.NewObjectHandler(e.Poke)).
		Handler(fireHandler, restate.NewObjectHandler(e.Fire, restate.WithIngressPrivate(true),
			restate.WithInactivityTimeout(quickTimeout+4*pricesTimeout)))
}

// Poke times a run, unless one as soon is timed already, and answers when it is.
//
// It takes one from anybody, unsigned: all a poke can do is have the engine read
// what our own tables say. There is one key, so that every poke meets the same timer.
func (e Engine) Poke(ctx restate.ObjectContext, said dataplatform.Poke) (dataplatform.Taken, error) {
	if key := restate.Key(ctx); key != ingress.EngineKey {
		return dataplatform.Taken{}, restate.TerminalErrorf("there is no engine %q, only %q", key, ingress.EngineKey)
	}
	at, err := restate.Run(ctx, func(restate.RunContext) (time.Time, error) {
		// To the second, as the object keeps it: the next poke then compares with the time itself.
		return time.Now().Add(pokeSettle).Round(time.Second), nil
	}, restate.WithName("at"))
	if err != nil {
		return dataplatform.Taken{}, err
	}
	due, failed := e.timer().hold(ctx, at)
	if failed != nil {
		return dataplatform.Taken{}, failed
	}
	ctx.Log().Info("poked", "why", said.Why, "due_at", due.UTC().Format(time.RFC3339))
	return dataplatform.Taken{DueAt: &due}, nil
}

// Fire has the engine price again, and the night's new prices kept.
func (e Engine) Fire(ctx restate.ObjectContext, _ restate.Void) (restate.Void, error) {
	if mine, err := e.timer().took(ctx); err != nil || !mine {
		return restate.Void{}, err
	}
	rest, err := restate.Get[*time.Time](ctx, restKey)
	if err != nil {
		return restate.Void{}, err
	}
	ran, unanswered := once(ctx, "rerun", e.Features.Rerun)
	if unanswered == nil && ran.NewPrices {
		rest, unanswered = e.keepPrices(ctx, rest)
	}
	// The next run is the next poke's: nothing is left to time, unless this one wasn't answered.
	if err := e.timer().next(ctx, nil, unanswered); err != nil {
		return restate.Void{}, err
	}
	if rest != nil { // timing nothing cleared the object
		restate.Set(ctx, restKey, *rest)
	}
	return restate.Void{}, nil
}

// keepPrices has the data platform keep the night's new prices, and answers until
// when there are none to keep. A call that fails is given up on after three tries:
// the engine has its new prices either way, and the next ones are kept again. The only
// error it returns is Restate's own: the run was cancelled, say.
func (e Engine) keepPrices(ctx restate.ObjectContext, rest *time.Time) (*time.Time, error) {
	if rest != nil {
		now, err := restate.Run(ctx, func(restate.RunContext) (time.Time, error) { return time.Now(), nil }, restate.WithName("now"))
		if err != nil || now.Before(*rest) {
			return rest, err
		}
	}
	kept, err := restate.Run(ctx, func(rc restate.RunContext) (dataplatform.NightPricesKept, error) {
		return e.DataPlatform.KeepNightPrices(rc)
	}, restate.WithName("night_prices"), restate.WithMaxRetryAttempts(3), restate.WithInitialRetryInterval(500*time.Millisecond),
		restate.WithRetryIntervalFactor(2))
	if cancelled(err) {
		return rest, err
	}
	if err != nil {
		ctx.Log().Error("the night's prices weren't kept", "error", err.Error())
		return rest, nil
	}
	return kept.RestUntil, nil
}
