package flows

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"gofer/internal/reporter"

	"github.com/court-vision/typestry/go/backend"
	restate "github.com/restatedev/sdk-go"
)

// How long a step's one call may take.
const (
	quickTimeout   = 30 * time.Second // a write to the database, or a read of it
	attemptTimeout = time.Minute      // an attempt reads ESPN's board, sends the write and reads the board again
	decideTimeout  = 4 * time.Minute  // a team's decisions read its board and pool, plan the week and store the switches
	runTimeout     = 2 * time.Minute  // starting asks: each check-in is claimed and begun, not waited for
	sweepTimeout   = 90 * time.Second // the daily sweep of old question texts, one update

	nightTimeout    = 10 * time.Minute // a look at a night runs one post-game pipeline
	calendarTimeout = 10 * time.Minute // a look at a job of the calendar runs it
	morningTimeout  = 17 * time.Minute // a look at a morning runs one of its steps: the analyst's may take 15 minutes
	pricesTimeout   = 10 * time.Second // keeping the night's prices: the engine's next rerun waits for it
	sourceTimeout   = 5 * time.Minute  // a read of an outside source, its slowest (sourceRuns has each one's own)
	newsTimeout     = 4 * time.Minute  // a read of the feeds; the news reader's run, a few requests to an outside model
	scratchTimeout  = 9 * time.Minute  // a late scratch reads, and may write, the board of every team that wants it
	teamTimeout     = 2 * time.Minute  // a look at a team Dime runs: a check-in is begun, not waited for
	leagueTimeout   = 2 * time.Minute  // a look at a league: half a second as a rule, unless ESPN keeps us waiting
)

// client calls one of the services the flows drive: its step routes (POST, at the
// contract's paths), with a token. A step is one call: the object journals its answer,
// so a replay never calls again, and a failed call is retried by Restate under the
// step's retry options, or timed again for later by the object.
type client struct {
	BaseURL string
	Token   string
	HTTP    *http.Client

	reports *reporter.Reporter // nil: calls aren't reported
	job     string             // the job a call is reported as ("": it isn't)
	clocks  bool               // the call is what a clock's beat asked for, so its report pings the heartbeat
}

func newClient(baseURL, token string, reports *reporter.Reporter) client {
	return client{BaseURL: strings.TrimRight(baseURL, "/"), Token: token, HTTP: &http.Client{}, reports: reports}
}

// as is the client for a call that is a run of a job: the data platform hears how
// it went, as it hears of the clock's (nba.cron_job_runs, whose streaks of failures
// alert). Reports are sent as each call ends and nothing waits for them. They
// aren't journaled, so a replay, which makes no call, reports nothing.
func (c client) as(job string) client {
	c.job = job
	return c
}

// onTheClock is as for a job that a clock's beat sets off. The clock only hands it over, so
// the outside monitor hears that it is done from here (Config.HeartbeatURL).
func (c client) onTheClock(job string) client {
	c = c.as(job)
	c.clocks = true
	return c
}

// post sends one step and reads the answer in its envelope.
func post[A any](ctx context.Context, c client, limit time.Duration, route string, body any) (A, error) {
	var none A
	var envelope struct {
		Data *A `json:"data"`
	}
	_, err := c.send(ctx, limit, route, body, func(raw []byte) error {
		if err := json.Unmarshal(raw, &envelope); err != nil || envelope.Data == nil {
			return fmt.Errorf("unreadable answer: %.300s", raw)
		}
		return nil
	})
	if err != nil {
		return none, err
	}
	return *envelope.Data, nil
}

// send makes the call, reports it if it is a job's, and returns the answer as it
// came. read (nil: any answer will do) makes sense of the answer first: one it can't
// is a call that failed, in the report as well. A refusal the route made (a 4xx other than 408/429: a bad token, a body
// it can't read) is terminal, since sending it again changes nothing; anything
// else is an error for Restate to retry.
func (c client) send(ctx context.Context, limit time.Duration, route string, body any, read func([]byte) error) ([]byte, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, restate.ToTerminalError(err)
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+route, bytes.NewReader(payload))
	if err != nil {
		return nil, restate.ToTerminalError(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.Token)
	start := time.Now()
	status, raw, err := c.do(req)
	if err != nil {
		err = fmt.Errorf("%s: %w", route, err)
	} else if status >= 400 {
		err = fmt.Errorf("%s: %d %s", route, status, strings.TrimSpace(string(raw[:min(len(raw), 300)])))
	} else if read != nil {
		if err = read(raw); err != nil {
			err = fmt.Errorf("%s: %w", route, err)
		}
	}
	c.report(start, status, raw, err)
	if err != nil {
		if status >= 400 && status < 500 && status != http.StatusRequestTimeout && status != http.StatusTooManyRequests {
			return nil, restate.ToTerminalError(err, restate.WithErrorCode(restate.Code(status)))
		}
		return nil, err
	}
	return raw, nil
}

func (c client) do(req *http.Request) (int, []byte, error) {
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return 0, nil, fmt.Errorf("the answer (%d) broke off: %w", resp.StatusCode, err)
	}
	return resp.StatusCode, raw, nil
}

func (c client) report(start time.Time, status int, raw []byte, err error) {
	if c.reports == nil || c.job == "" {
		return
	}
	result, end := "success", time.Now()
	var code *int
	if status != 0 {
		code = &status
	}
	var said *string
	if err != nil {
		text := err.Error()
		result, said = "failure", &text
	}
	c.reports.Report(c.job, start, end, end.Sub(start).Milliseconds(), result, code, 1, said, string(raw), c.clocks)
}

// Backend is the backend's step routes, with the pipeline token.
type Backend struct{ client }

// NewBackend returns a client. Each call has its own time limit (above). reports,
// when not nil, hears of the calls that are a job's run.
func NewBackend(baseURL, token string, reports *reporter.Reporter) *Backend {
	return &Backend{newClient(baseURL, token, reports)}
}

// WritePickup stores the checked row under its id (an upsert).
func (b *Backend) WritePickup(ctx context.Context, pickupID string, cmd backend.SchedulePickup) (backend.PickupAnswer, error) {
	return post[backend.PickupAnswer](ctx, b.client, quickTimeout, backend.WritePickupPath(pickupID), cmd)
}

// CancelPickup cancels the row, if it is the team's and pending.
func (b *Backend) CancelPickup(ctx context.Context, pickupID string, cmd backend.CancelPickup) (backend.PickupAnswer, error) {
	return post[backend.PickupAnswer](ctx, b.client, quickTimeout, backend.CancelPickupPath(pickupID), cmd)
}

// AttemptPickup makes one attempt at the row, if it is due.
func (b *Backend) AttemptPickup(ctx context.Context, pickupID string) (backend.PickupAnswer, error) {
	return post[backend.PickupAnswer](ctx, b.as("scheduled-pickups"), attemptTimeout, backend.AttemptPickupPath(pickupID), struct{}{})
}

// StartLane stores the checked lane under its id (an upsert).
func (b *Backend) StartLane(ctx context.Context, teamID string, cmd backend.StartLane) (backend.LaneAnswer, error) {
	return post[backend.LaneAnswer](ctx, b.client, quickTimeout, backend.StartLanePath(teamID), cmd)
}

// ChangeLane pauses, resumes or stops a lane, or changes where its owner hears of it.
func (b *Backend) ChangeLane(ctx context.Context, teamID string, cmd backend.ChangeLane) (backend.LaneAnswer, error) {
	return post[backend.LaneAnswer](ctx, b.client, quickTimeout, backend.ChangeLanePath(teamID), cmd)
}

// DecideLanes makes the team's due decisions.
func (b *Backend) DecideLanes(ctx context.Context, teamID string) (backend.LaneAnswer, error) {
	return post[backend.LaneAnswer](ctx, b.as("stream-lanes"), decideTimeout, backend.DecideLanesPath(teamID), struct{}{})
}

// StoreAsk stores the checked ask under its id (an upsert).
func (b *Backend) StoreAsk(ctx context.Context, teamID string, cmd backend.ScheduleAsk) (backend.AskAnswer, error) {
	return post[backend.AskAnswer](ctx, b.client, quickTimeout, backend.StoreAskPath(teamID), cmd)
}

// CancelAsk calls an ask off, if it is the team's and hasn't run.
func (b *Backend) CancelAsk(ctx context.Context, teamID string, cmd backend.CancelAsk) (backend.AskAnswer, error) {
	return post[backend.AskAnswer](ctx, b.client, quickTimeout, backend.CancelAskPath(teamID), cmd)
}

// RunAsks starts the team's asks that are due.
func (b *Backend) RunAsks(ctx context.Context, teamID string) (backend.AskAnswer, error) {
	return post[backend.AskAnswer](ctx, b.as("dime-asks"), runTimeout, backend.RunAsksPath(teamID), struct{}{})
}

// ReadTimers lists every timer the rows call for.
func (b *Backend) ReadTimers(ctx context.Context) (backend.Timers, error) {
	return post[backend.Timers](ctx, b.client, quickTimeout, backend.ReadTimersPath(), struct{}{})
}

// AnswerLateScratch makes, or suggests, the swap a changed verdict calls for.
func (b *Backend) AnswerLateScratch(ctx context.Context, change backend.ScratchedPlayer) (backend.ScratchAnswer, error) {
	return post[backend.ScratchAnswer](ctx, b.as("late-scratch"), scratchTimeout, backend.AnswerLateScratchPath(), change)
}

// LookAtTeam records what a team heard and starts its check-in, if one is due.
func (b *Backend) LookAtTeam(ctx context.Context, teamID string, heard backend.LookAtTeam) (backend.TeamAnswer, error) {
	return post[backend.TeamAnswer](ctx, b.as("dime-checkins"), teamTimeout, backend.LookAtTeamPath(teamID), heard)
}

// SaveSettings stores what a user saved. Its caller waits a little past the time the
// save is good until, so the call is given that long and a second for its answer.
func (b *Backend) SaveSettings(ctx context.Context, userID string, cmd backend.SaveSettings) (backend.SettingsAnswer, error) {
	limit := min(time.Until(cmd.GoodUntil)+time.Second, quickTimeout)
	return post[backend.SettingsAnswer](ctx, b.client, limit, backend.SaveSettingsPath(userID), cmd)
}

// RedactOldQuestions runs the daily sweep of old question texts.
func (b *Backend) RedactOldQuestions(ctx context.Context) (backend.RetentionAnswer, error) {
	return post[backend.RetentionAnswer](ctx, b.as(retentionJob), sweepTimeout, backend.RedactOldQuestionsPath(), struct{}{})
}
