package jobs

import (
	"context"
	"time"

	"gofer/internal/ingress"
	"gofer/internal/reporter"
	"gofer/internal/scheduler"

	"github.com/court-vision/typestry/go/dataplatform"
	"github.com/rs/zerolog"
)

// sourceTick is the clock's beat for an outside source once the sources are the
// flows': it tells the source's object that the time has come, and the object has the
// source read, reads it again when that wasn't answered, passes on what changed, and
// reports each read under this job's name.
//
// So a beat Restate took is a success that isn't reported here, and that doesn't ping the
// heartbeat: the read's own report does, from the flows. One it doesn't take is sent
// again until the job's timeout, further apart each time, since the next beat of the
// daily and the weekly source is a long way off. One that never got in is reported, as the
// read that didn't happen.
type sourceTick struct {
	flows  *ingress.Client
	source string // the object's key (ingress.Sources)
	name   string
	log    zerolog.Logger
	rep    *reporter.Reporter
	retry  time.Duration // before the second try; it doubles, to a minute (zero: 2 s)
}

func (t sourceTick) Name() string { return "tick:" + t.source }

func (t sourceTick) Run(ctx context.Context) error {
	start := time.Now()
	beat := ingress.Message{Object: dataplatform.SourceObject, Key: t.source, Handler: dataplatform.SourceTickCommand,
		Body: dataplatform.Tick{At: start.UTC()}}
	wait := t.retry
	if wait == 0 {
		wait = 2 * time.Second
	}
	for tries := 1; ; tries++ {
		err := t.flows.Send(ctx, beat)
		if err == nil {
			t.log.Info().Int("tries", tries).Dur("duration", time.Since(start)).Msg("tick_sent")
			return nil
		}
		t.log.Warn().Err(err).Int("tries", tries).Msg("tick_not_taken")
		select {
		case <-time.After(wait):
			wait = min(wait*2, time.Minute)
			continue
		case <-ctx.Done():
		}
		took, said := time.Since(start), err.Error()
		t.log.Error().Err(err).Int("tries", tries).Dur("duration", took).Msg("tick_failed")
		t.rep.Report(t.name, start, start.Add(took), took.Milliseconds(), "failure", nil, tries, &said, "", true)
		return err
	}
}

// sourceBeats are the four clocks for the outside sources, each on its job's schedule and
// under its job's name. A beat goes on being sent for its timeout: nearly to the next
// one of a source read every few minutes, and an hour for the other two.
func sourceBeats(flows *ingress.Client, rep *reporter.Reporter, log zerolog.Logger) []scheduler.JobDef {
	beat := func(name, source, schedule string, timeout time.Duration) scheduler.JobDef {
		return scheduler.JobDef{
			Name:      name,
			Schedule:  schedule,
			Singleton: true,
			Timeout:   timeout,
			Task:      sourceTick{flows: flows, source: source, name: name, rep: rep, log: log.With().Str("job", name).Logger()},
		}
	}
	return []scheduler.JobDef{
		beat("schedule-sync", ingress.SourceSchedule, scheduleClock, time.Hour),
		beat("player-profiles", ingress.SourceProfiles, profilesClock, time.Hour),
		beat("availability", ingress.SourceAvailability, availabilityClock, 90*time.Second),
		beat("news", ingress.SourceNews, newsClock, 4*time.Minute),
	}
}
