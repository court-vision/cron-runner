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

	"github.com/court-vision/typestry/go/backend"
	restate "github.com/restatedev/sdk-go"
)

// How long a step's one call may take.
const (
	quickTimeout   = 30 * time.Second // a write to the database, or a read of it
	attemptTimeout = time.Minute      // an attempt reads ESPN's board, sends the write and reads the board again
	decideTimeout  = 4 * time.Minute  // a team's decisions read its board and pool, plan the week and store the switches
	runTimeout     = 2 * time.Minute  // starting asks: each check-in is claimed and begun, not waited for
)

// Backend calls the backend's step routes (POST, at the contract's paths), with
// the pipeline token. A step is one call: the object journals its answer, so a
// replay never calls again, and a failed call is retried by Restate under the
// step's retry options, or timed again for later by the object.
type Backend struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
}

// NewBackend returns a client. Each call has its own time limit (above).
func NewBackend(baseURL, token string) *Backend {
	return &Backend{BaseURL: strings.TrimRight(baseURL, "/"), Token: token, HTTP: &http.Client{}}
}

// post sends one step and reads the answer in its envelope. A refusal the route
// made (a 4xx other than 408/429: a bad token, a body it can't read) is terminal,
// since sending it again changes nothing; anything else is an error for Restate
// to retry.
func post[A any](ctx context.Context, b *Backend, limit time.Duration, route string, body any) (A, error) {
	var none A
	payload, err := json.Marshal(body)
	if err != nil {
		return none, restate.ToTerminalError(err)
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.BaseURL+route, bytes.NewReader(payload))
	if err != nil {
		return none, restate.ToTerminalError(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+b.Token)
	resp, err := b.HTTP.Do(req)
	if err != nil {
		return none, fmt.Errorf("%s: %w", route, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode >= 400 {
		err := fmt.Errorf("%s: %d %s", route, resp.StatusCode, strings.TrimSpace(string(raw[:min(len(raw), 300)])))
		if resp.StatusCode < 500 && resp.StatusCode != http.StatusRequestTimeout && resp.StatusCode != http.StatusTooManyRequests {
			return none, restate.ToTerminalError(err, restate.WithErrorCode(restate.Code(resp.StatusCode)))
		}
		return none, err
	}
	var envelope struct {
		Data *A `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil || envelope.Data == nil {
		return none, fmt.Errorf("%s: unreadable answer: %.300s", route, raw)
	}
	return *envelope.Data, nil
}

// WritePickup stores the checked row under its id (an upsert).
func (b *Backend) WritePickup(ctx context.Context, pickupID string, cmd backend.SchedulePickup) (backend.PickupAnswer, error) {
	return post[backend.PickupAnswer](ctx, b, quickTimeout, backend.WritePickupPath(pickupID), cmd)
}

// CancelPickup cancels the row, if it is the team's and pending.
func (b *Backend) CancelPickup(ctx context.Context, pickupID string, cmd backend.CancelPickup) (backend.PickupAnswer, error) {
	return post[backend.PickupAnswer](ctx, b, quickTimeout, backend.CancelPickupPath(pickupID), cmd)
}

// AttemptPickup makes one attempt at the row, if it is due.
func (b *Backend) AttemptPickup(ctx context.Context, pickupID string) (backend.PickupAnswer, error) {
	return post[backend.PickupAnswer](ctx, b, attemptTimeout, backend.AttemptPickupPath(pickupID), struct{}{})
}

// StartLane stores the checked lane under its id (an upsert).
func (b *Backend) StartLane(ctx context.Context, teamID string, cmd backend.StartLane) (backend.LaneAnswer, error) {
	return post[backend.LaneAnswer](ctx, b, quickTimeout, backend.StartLanePath(teamID), cmd)
}

// ChangeLane pauses, resumes or stops a lane, or changes where its owner hears of it.
func (b *Backend) ChangeLane(ctx context.Context, teamID string, cmd backend.ChangeLane) (backend.LaneAnswer, error) {
	return post[backend.LaneAnswer](ctx, b, quickTimeout, backend.ChangeLanePath(teamID), cmd)
}

// DecideLanes makes the team's due decisions.
func (b *Backend) DecideLanes(ctx context.Context, teamID string) (backend.LaneAnswer, error) {
	return post[backend.LaneAnswer](ctx, b, decideTimeout, backend.DecideLanesPath(teamID), struct{}{})
}

// StoreAsk stores the checked ask under its id (an upsert).
func (b *Backend) StoreAsk(ctx context.Context, teamID string, cmd backend.ScheduleAsk) (backend.AskAnswer, error) {
	return post[backend.AskAnswer](ctx, b, quickTimeout, backend.StoreAskPath(teamID), cmd)
}

// CancelAsk calls an ask off, if it is the team's and hasn't run.
func (b *Backend) CancelAsk(ctx context.Context, teamID string, cmd backend.CancelAsk) (backend.AskAnswer, error) {
	return post[backend.AskAnswer](ctx, b, quickTimeout, backend.CancelAskPath(teamID), cmd)
}

// RunAsks starts the team's asks that are due.
func (b *Backend) RunAsks(ctx context.Context, teamID string) (backend.AskAnswer, error) {
	return post[backend.AskAnswer](ctx, b, runTimeout, backend.RunAsksPath(teamID), struct{}{})
}

// ReadTimers lists every timer the rows call for.
func (b *Backend) ReadTimers(ctx context.Context) (backend.Timers, error) {
	return post[backend.Timers](ctx, b, quickTimeout, backend.ReadTimersPath(), struct{}{})
}
