package jobs

import (
	"context"
	"slices"
	"strings"
	"time"

	"gofer/internal/ingress"
	"gofer/internal/reporter"
	"gofer/internal/task"

	"github.com/court-vision/typestry/go/dataplatform"
	"github.com/rs/zerolog"
)

// enginePoke is the engine-rerun job once the flows have the game nights: it tells
// the pricing engine's object there which kinds of write came, and the object has the
// engine price again, tries it again if it is down, and reports the run under this job's name.
//
// So a poke Restate took is a success that isn't reported here. One it didn't take
// is, as the rerun that didn't happen, and its events are sent again in a minute, like
// any job's. It carries no idempotency key: a poke too many is a rerun that finds
// nothing moved, while a key made of the events would drop one whose events
// only look like the last one's.
type enginePoke struct {
	flows *ingress.Client
	name  string
	log   zerolog.Logger
	rep   *reporter.Reporter
}

func (p enginePoke) Name() string { return "poke:" + p.name }

func (p enginePoke) Run(ctx context.Context) error {
	events := task.EventsFrom(ctx)
	var kinds []string
	for _, e := range events {
		kinds = append(kinds, e.Kind)
	}
	slices.Sort(kinds)
	why := strings.Join(slices.Compact(kinds), ", ")

	start := time.Now()
	err := p.flows.Send(ctx, ingress.Message{Object: dataplatform.EngineObject, Key: ingress.EngineKey,
		Handler: dataplatform.EnginePokeCommand, Body: dataplatform.Poke{Why: why}})
	took := time.Since(start)
	if err != nil {
		p.log.Error().Err(err).Str("why", why).Int("events", len(events)).Dur("duration", took).Msg("poke_failed")
		said := err.Error()
		p.rep.Report(p.name, start, start.Add(took), took.Milliseconds(), "failure", nil, 1, &said, "", len(events) == 0)
		return err
	}
	p.log.Info().Str("why", why).Int("events", len(events)).Dur("duration", took).Msg("poke_sent")
	return nil
}
