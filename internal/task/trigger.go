package task

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"gofer/internal/pipeline"
	"gofer/internal/reporter"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
)

// TriggerTask posts to an endpoint once and returns.
// Retries are handled by the pipeline client.
// If Reporter is set, an execution report is pushed to the data-platform after each run.
//
// Every run gets a fresh correlation id. It travels to the data-platform as
// X-Correlation-ID (echoed on its http_request log line) and is logged here on
// trigger_succeeded / trigger_failed, so one id joins a clock run to the
// request it produced downstream.
type TriggerTask struct {
	Client   *pipeline.Client
	Endpoint string // path, plus optional query string, appended to the client's base URL
	JobName  string // optional; job_name sent in run reports. Defaults to Endpoint's last path segment.
	Log      zerolog.Logger
	Reporter *reporter.Reporter // optional; nil = no push reporting
	// CheckStatus also fails a 2xx answer whose body says status "error" (a
	// pipeline endpoint that ran its pipeline and reports how it went).
	CheckStatus bool
	// Then, when set, gets the answer of each run that succeeded (the
	// live-stats job hands it to the live wire). It must return at once: the
	// run waits for it.
	Then func(answer string)
	// Quiet, when set, reads each answer that succeeded for "nothing to do
	// yet" (the live-stats route's data.quiet: no game is on). The job then
	// rests: Resting passes over its ticks until QuietEvery after that run
	// started, so a job on a short tick asks as often as it needs to only
	// while there is something to read.
	Quiet      func(answer string) bool
	QuietEvery time.Duration

	quietAt atomic.Int64 // start of the last run that answered quiet (unix ns); 0 = it didn't
}

// restSlack is how much sooner than QuietEvery a tick may come and still run:
// the clock's ticks land a few milliseconds either side of their second, so a
// tick due exactly QuietEvery after a quiet run must not be passed over.
const restSlack = time.Second

// Resting says whether a tick at now is passed over: the last run answered
// quiet less than QuietEvery ago. The scheduler then neither runs nor records
// the tick (scheduler.JobDef.Rest). A run that failed, or answered anything
// else, ends the rest.
func (t *TriggerTask) Resting(now time.Time) bool {
	at := t.quietAt.Load()
	return t.Quiet != nil && at != 0 && now.Sub(time.Unix(0, at)) < t.QuietEvery-restSlack
}

func (t *TriggerTask) Name() string { return "trigger:" + t.Endpoint }

// ReportName is the job_name sent to the data-platform's /v1/internal/cron/job-runs.
func (t *TriggerTask) ReportName() string {
	if t.JobName != "" {
		return t.JobName
	}
	return jobNameFromEndpoint(t.Endpoint)
}

func (t *TriggerTask) Run(ctx context.Context) error {
	_, err := t.run(ctx, nil)
	return err
}

// RunWith is Run with a request body of the caller's: a call that says what it
// asks for (the games whose plays are due).
func (t *TriggerTask) RunWith(ctx context.Context, body []byte) error {
	_, err := t.run(ctx, body)
	return err
}

// run is RunWith, and hands back the answer of a run that succeeded.
func (t *TriggerTask) run(ctx context.Context, body []byte) (string, error) {
	cid := uuid.NewString()
	log := t.Log.With().Str("correlation_id", cid).Logger()

	// An event run sends the events that started it; a clock run sends no body.
	events := EventsFrom(ctx)
	if len(events) > 0 {
		b, err := EventBody(events)
		if err != nil {
			return "", fmt.Errorf("encode events: %w", err)
		}
		body = b
		log = log.With().Int("events", len(events)).Int64("first_event", events[0].ID).Logger()
	}

	triggeredAt := time.Now()
	result := t.Client.PostEndpoint(ctx, t.Endpoint, cid, body)
	if t.CheckStatus && result.Success {
		if err := pipeline.ReportedError(result.ResponseBody); err != nil {
			result.Success, result.Error = false, err
		}
	}
	completedAt := time.Now()
	durationMs := completedAt.Sub(triggeredAt).Milliseconds()
	if t.Quiet != nil {
		if result.Success && t.Quiet(result.ResponseBody) {
			t.quietAt.Store(triggeredAt.UnixNano())
		} else {
			t.quietAt.Store(0)
		}
	}

	if t.Reporter != nil {
		var httpStatus *int
		if result.StatusCode != 0 {
			s := result.StatusCode
			httpStatus = &s
		}
		var errMsg *string
		if result.Error != nil {
			s := result.Error.Error()
			errMsg = &s
		}
		res := "success"
		if !result.Success {
			res = "failure"
		}
		t.Reporter.Report(
			t.ReportName(),
			triggeredAt,
			completedAt,
			durationMs,
			res,
			httpStatus,
			result.Attempts,
			errMsg,
			result.ResponseBody,
			len(events) == 0, // a clock tick (or a run by hand): only these ping the heartbeat
		)
	}

	if !result.Success {
		log.Error().
			Err(result.Error).
			Int("attempts", result.Attempts).
			Int("status_code", result.StatusCode).
			Dur("duration", result.Duration).
			Msg("trigger_failed")
		return "", fmt.Errorf("trigger failed after %d attempts: %w", result.Attempts, result.Error)
	}
	log.Info().
		Int("attempts", result.Attempts).
		Int("status_code", result.StatusCode).
		Dur("duration", result.Duration).
		Msg("trigger_succeeded")
	if t.Then != nil {
		t.Then(result.ResponseBody)
	}
	return result.ResponseBody, nil
}

// jobNameFromEndpoint extracts a short job name from the endpoint path,
// ignoring any query string, fragment or trailing slash.
//
//	"/v1/internal/pipelines/pre-game"                    → "pre-game"
//	"/v1/internal/pipelines/game-start-times?source=cdn" → "game-start-times"
func jobNameFromEndpoint(endpoint string) string {
	path := endpoint
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		path = path[:i]
	}
	path = strings.TrimRight(path, "/")
	if i := strings.LastIndex(path, "/"); i >= 0 {
		return path[i+1:]
	}
	return path
}
