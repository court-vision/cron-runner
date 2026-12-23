package flows

import (
	"cmp"
	"context"
	"slices"
	"time"

	"gofer/internal/ingress"

	"github.com/court-vision/typestry/go/backend"
	restate "github.com/restatedev/sdk-go"
	"github.com/rs/zerolog"
)

// Timers sets every object's timer again from the database. What a flow holds is
// Restate's own copy of what the rows say, so it can always be read back: the
// service whose rows they are lists what is waiting and for when, and each object is
// sent its time, which it keeps unless it already holds one as soon (timer.Time).
// There is a list for each: the backend's under the key rows (pickups, lanes, asks and
// its job of the calendar), the data platform's under game-nights (nights, mornings
// and the calendar).
//
// The service asks for it each time it starts. So a pickup, lane or ask stored
// some other way (before it was a flow, by a hand-made change to its row) or
// lost with Restate's storage is timed again by the next deploy at the latest,
// and at once by calling Timers/rows/restore in Restate's UI. It may be called by
// anyone on the private network, unsigned: it only ever makes the timers what the
// database says they are.
//
// A service that doesn't have the route yet (this one deploys first) or is
// down is asked again later, like any look. The list is read twice, five minutes
// apart: during the backend's own deploy the old container can store a row after
// the first one is read.
type Timers struct {
	Backend      *Backend
	DataPlatform *DataPlatform // nil: this service has no game nights
	Retry        Retry         // after a list that wasn't answered (zero: 10 s doubling to 5 minutes)
	Again        time.Duration // how long after the first list the second is read (zero: 5 minutes)
}

// TimersObject has a key for each list.
const (
	TimersObject   = "Timers"
	rowsKey        = "rows"        // the backend's
	gameNightsKey  = "game-nights" // the data platform's
	restoreHandler = "restore"
	passesKey      = "passes" // how many lists are left to read
)

// TimersHandlers is every handler the object serves.
var TimersHandlers = []string{restoreHandler, fireHandler}

func (t Timers) timer() timer {
	return timer{object: TimersObject, retry: Retry{First: cmp.Or(t.Retry.First, 10*time.Second),
		Max: cmp.Or(t.Retry.Max, 5*time.Minute)}}
}

// Definition is what the flows service serves.
func (t Timers) Definition() restate.ServiceDefinition {
	return restate.NewObject(TimersObject,
		restate.WithDocumentation("Sets every timer the database's rows call for that isn't held. Call restore on the "+
			"key "+rowsKey+" (the backend's) or "+gameNightsKey+" (the data platform's) to do it now."),
		persistent,
	).
		Handler(restoreHandler, restate.NewObjectHandler(t.Restore)).
		Handler(fireHandler, restate.NewObjectHandler(t.Fire, restate.WithIngressPrivate(true)))
}

// Restore starts reading the list, over again if it was waiting for something.
func (t Timers) Restore(ctx restate.ObjectContext, _ restate.Void) (restate.Void, error) {
	restate.Clear(ctx, missedKey)
	restate.Set(ctx, passesKey, 2)
	return restate.Void{}, t.in(ctx, 0)
}

// Fire reads the list once and sends each object its time.
func (t Timers) Fire(ctx restate.ObjectContext, _ restate.Void) (restate.Void, error) {
	if mine, err := t.timer().took(ctx); err != nil || !mine {
		return restate.Void{}, err
	}
	left, err := restate.Get[int](ctx, passesKey)
	if err != nil {
		return restate.Void{}, err
	}
	restore := t.rows
	if restate.Key(ctx) == gameNightsKey {
		restore = t.gameNights
	}
	timers, unread := restore(ctx)
	if unread != nil {
		return restate.Void{}, t.timer().next(ctx, nil, unread)
	}
	ctx.Log().Info("timers read back from the database", "list", restate.Key(ctx), "timers", timers)
	if left <= 1 {
		return restate.Void{}, t.timer().arm(ctx, nil)
	}
	restate.Clear(ctx, missedKey)
	restate.Set(ctx, passesKey, left-1)
	return restate.Void{}, t.in(ctx, cmp.Or(t.Again, 5*time.Minute))
}

// rows reads the backend's list, sends each object its time, and says how many there were.
func (t Timers) rows(ctx restate.ObjectContext) (int, error) {
	list, err := once(ctx, "timers", t.Backend.ReadTimers)
	if err != nil {
		return 0, err
	}
	served := []backend.TimedObject{backend.TimedObjectPickup, backend.TimedObjectLane, backend.TimedObjectAsk}
	if t.DataPlatform != nil {
		served = append(served, backend.TimedObjectCalendar)
	}
	for _, due := range list.Timers {
		if !slices.Contains(served, due.Object) {
			ctx.Log().Error("the backend lists a timer for an object this service doesn't have", "object", due.Object, "key", due.Key)
			continue
		}
		sendTime(ctx, string(due.Object), due.Key, due.DueAt)
	}
	return len(list.Timers), nil
}

// gameNights is rows for the data platform's list.
func (t Timers) gameNights(ctx restate.ObjectContext) (int, error) {
	if t.DataPlatform == nil {
		ctx.Log().Error("asked for the game nights' timers, which this service doesn't hold: it has no address for the data platform")
		return 0, nil
	}
	list, err := once(ctx, "timers", t.DataPlatform.ReadTimers)
	if err != nil {
		return 0, err
	}
	sendTimes(ctx, list.Timers)
	return len(list.Timers), nil
}

// in times the next list that long from now.
func (t Timers) in(ctx restate.ObjectContext, wait time.Duration) error {
	at, err := restate.Run(ctx, func(restate.RunContext) (time.Time, error) {
		return time.Now().Add(wait), nil
	}, restate.WithName("at"))
	if err != nil {
		return err
	}
	return t.timer().arm(ctx, &at)
}

// AskToRestore calls restore on the key of each list through Restate's ingress: the
// last step of starting, once Restate lists this build. A list nobody could be asked
// for is asked for until ctx ends: what the clock used to run by itself has no other
// first time. What a flow already holds isn't touched by that.
func AskToRestore(ctx context.Context, to *ingress.Client, lists []string, log zerolog.Logger) bool {
	all := true
	for _, list := range lists {
		all = askFor(ctx, to, list, log.With().Str("list", list).Logger()) && all
	}
	return all
}

func askFor(ctx context.Context, to *ingress.Client, list string, log zerolog.Logger) bool {
	wait := time.Second
	for attempt := 1; ; attempt++ {
		err := to.Send(ctx, ingress.Message{Object: TimersObject, Key: list, Handler: restoreHandler})
		if err == nil {
			log.Info().Int("attempt", attempt).Msg("timers asked for")
			return true
		}
		said := log.Warn()
		if attempt >= 6 {
			said = log.Error() // a minute of it: what was stored outside the flows is untimed until this gets in
		}
		said.Err(err).Int("attempt", attempt).Msg("asking for the timers: retry")
		select {
		case <-ctx.Done():
			return false
		case <-time.After(wait):
		}
		wait = min(wait*2, time.Minute)
	}
}
