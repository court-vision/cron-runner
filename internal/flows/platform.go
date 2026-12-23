package flows

import (
	"context"

	"gofer/internal/pipeline"
	"gofer/internal/reporter"

	"github.com/court-vision/typestry/go/dataplatform"
)

// DataPlatform is the data platform's step routes, with the pipeline token: the
// looks at a night, a morning and a job of the calendar, and what the pricing
// engine's rerun is followed by.
//
// A look does one thing and answers when the next one is. A pipeline that failed
// is an answer like any other (what failed, and when it is tried again), so a call
// that fails means the data platform itself is down or refusing it.
type DataPlatform struct{ client }

// NewDataPlatform returns a client; reports hears of each call that is a job's run.
func NewDataPlatform(baseURL, token string, reports *reporter.Reporter) *DataPlatform {
	return &DataPlatform{newClient(baseURL, token, reports)}
}

// LookAtNight runs the next post-game pipeline that is due, or says when one is.
func (d *DataPlatform) LookAtNight(ctx context.Context, night string, look dataplatform.Look) (dataplatform.LookAnswer, error) {
	return post[dataplatform.LookAnswer](ctx, d.as("post-game"), nightTimeout, dataplatform.LookAtNightPath(night), look)
}

// LookAtMorning runs the next step of the day's rankings.
func (d *DataPlatform) LookAtMorning(ctx context.Context, day string, look dataplatform.Look) (dataplatform.LookAnswer, error) {
	return post[dataplatform.LookAnswer](ctx, d.as("daily-rankings"), morningTimeout, dataplatform.LookAtMorningPath(day), look)
}

// LookAtCalendar runs a job of the calendar, which is reported under its own name.
func (d *DataPlatform) LookAtCalendar(ctx context.Context, job string, look dataplatform.Look) (dataplatform.LookAnswer, error) {
	return post[dataplatform.LookAnswer](ctx, d.as(job), calendarTimeout, dataplatform.LookAtCalendarPath(job), look)
}

// ReadTimers lists every night, morning and calendar job that has a time.
func (d *DataPlatform) ReadTimers(ctx context.Context) (dataplatform.Timers, error) {
	return post[dataplatform.Timers](ctx, d.client, quickTimeout, dataplatform.ReadTimersPath(), struct{}{})
}

// KeepNightPrices keeps what the engine's new prices say of tonight's games.
func (d *DataPlatform) KeepNightPrices(ctx context.Context) (dataplatform.NightPricesKept, error) {
	return post[dataplatform.NightPricesKept](ctx, d.as("night-prices"), pricesTimeout, dataplatform.KeepNightPricesPath(), struct{}{})
}

// Features is the features service, where the pricing engine is, with its own token.
type Features struct{ client }

// NewFeatures returns a client; reports hears of each rerun.
func NewFeatures(baseURL, token string, reports *reporter.Reporter) *Features {
	return &Features{newClient(baseURL, token, reports)}
}

// rerun is what the engine made of being asked to price again.
type rerun struct {
	NewPrices bool   `json:"new_prices"` // it published a new state; else nothing it reads had moved, or it has no database
	Said      string `json:"said"`       // its answer (the start of it), for anyone reading the journal in Restate's UI
}

// Rerun has the engine read its tables again and price from them. It answers once
// the new state is published. The answer isn't in the envelope the other
// services share, so it is read as it came.
func (f *Features) Rerun(ctx context.Context) (rerun, error) {
	raw, err := f.as("engine-rerun").send(ctx, quickTimeout, "/v1/rerun", map[string]string{"trigger": "flow"}, nil) // for its log
	if err != nil {
		return rerun{}, err
	}
	return rerun{NewPrices: pipeline.NewPrices(string(raw)), Said: string(raw[:min(len(raw), 300)])}, nil
}
