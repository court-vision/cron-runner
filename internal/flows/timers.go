package flows

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/court-vision/typestry/go/backend"
	restate "github.com/restatedev/sdk-go"
	"github.com/rs/zerolog"
)

// Timers sets every object's timer again from the database. What a flow holds is
// Restate's own copy of what the rows say, so it can always be read back: the
// backend lists what is waiting and for when, and each object is sent its time,
// which it keeps unless it already holds one as soon (timer.Time).
//
// The service asks for it each time it starts. So a pickup, lane or ask stored
// some other way (before it was a flow, by a hand-made change to its row) or
// lost with Restate's storage is timed again by the next deploy at the latest,
// and at once by calling Timers/rows/restore in Restate's UI. It is the only
// handler besides the commands that the ingress may call, and it needs no
// signature: it only ever makes the timers what the database says they are.
//
// A backend that doesn't have the route yet (this service deploys first) or is
// down is asked again later, like any look. The list is read twice, five minutes
// apart: during the backend's own deploy the old container can store a row after
// the first one is read.
type Timers struct {
	Backend *Backend
	Retry   Retry         // after a list the backend didn't answer (zero: 10 s doubling to 5 minutes)
	Again   time.Duration // how long after the first list the second is read (zero: 5 minutes)
}

// TimersObject has one key, for the one list there is.
const (
	TimersObject   = "Timers"
	timersKey      = "rows"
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
			"key "+timersKey+" to do it now."),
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
	list, unread := once(ctx, "timers", t.Backend.ReadTimers)
	if unread != nil {
		return restate.Void{}, t.timer().next(ctx, nil, unread)
	}
	for _, due := range list.Timers {
		switch due.Object {
		case backend.TimedObjectPickup, backend.TimedObjectLane, backend.TimedObjectAsk:
			sendTime(ctx, string(due.Object), due.Key, due.DueAt)
		default:
			ctx.Log().Error("the backend lists a timer for an object this build doesn't have", "object", due.Object, "key", due.Key)
		}
	}
	ctx.Log().Info("timers read back from the database", "timers", len(list.Timers))
	if left <= 1 {
		return restate.Void{}, t.timer().arm(ctx, nil)
	}
	restate.Clear(ctx, missedKey)
	restate.Set(ctx, passesKey, left-1)
	return restate.Void{}, t.in(ctx, cmp.Or(t.Again, 5*time.Minute))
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

// AskToRestore calls Timers/rows/restore through Restate's ingress: the last
// step of starting, once Restate lists this build. It gives up after a few
// tries; what a flow already holds isn't touched by that.
func AskToRestore(ctx context.Context, ingress string, log zerolog.Logger) bool {
	client := &http.Client{Timeout: 10 * time.Second}
	url := strings.TrimRight(ingress, "/") + "/" + TimersObject + "/" + timersKey + "/" + restoreHandler + "/send"
	wait := time.Second
	for attempt := 1; attempt <= 6; attempt++ {
		err := func() error {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(nil))
			if err != nil {
				return err
			}
			resp, err := client.Do(req)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
			if resp.StatusCode >= 300 {
				return fmt.Errorf("ingress answered %d: %.300s", resp.StatusCode, raw)
			}
			return nil
		}()
		if err == nil {
			log.Info().Int("attempt", attempt).Msg("timers asked for")
			return true
		}
		log.Warn().Err(err).Int("attempt", attempt).Msg("asking for the timers: retry")
		select {
		case <-ctx.Done():
			return false
		case <-time.After(wait):
		}
		wait *= 2
	}
	log.Error().Msg("the timers were not asked for: rows stored outside the flows stay untimed until the next start")
	return false
}
