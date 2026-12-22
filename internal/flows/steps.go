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

	"github.com/court-vision/cv-core/go/catalog"
	restate "github.com/restatedev/sdk-go"
)

// Backend calls the backend's step routes (POST, at the catalog's paths), with
// the pipeline token. A step is one call: the object journals its answer, so a
// replay never calls again, and a failed call is retried by Restate under the
// step's retry options.
type Backend struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
}

// NewBackend returns a client with the step timeout: an attempt reads ESPN's
// board, sends the write and reads the board again, so it can take a while.
func NewBackend(baseURL, token string) *Backend {
	return &Backend{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Token:   token,
		HTTP:    &http.Client{Timeout: 60 * time.Second},
	}
}

// post sends one step. A refusal the route made (a 4xx other than 408/429:
// a bad token, a body it can't read) is terminal, since sending it again
// changes nothing; anything else is an error for Restate to retry.
func (b *Backend) post(ctx context.Context, route string, body any) (catalog.PickupAnswer, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return catalog.PickupAnswer{}, restate.ToTerminalError(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.BaseURL+route, bytes.NewReader(payload))
	if err != nil {
		return catalog.PickupAnswer{}, restate.ToTerminalError(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+b.Token)
	resp, err := b.HTTP.Do(req)
	if err != nil {
		return catalog.PickupAnswer{}, fmt.Errorf("%s: %w", route, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 400 {
		err := fmt.Errorf("%s: %d %s", route, resp.StatusCode, strings.TrimSpace(string(raw[:min(len(raw), 300)])))
		if resp.StatusCode < 500 && resp.StatusCode != http.StatusRequestTimeout && resp.StatusCode != http.StatusTooManyRequests {
			return catalog.PickupAnswer{}, restate.ToTerminalError(err, restate.WithErrorCode(restate.Code(resp.StatusCode)))
		}
		return catalog.PickupAnswer{}, err
	}
	var envelope struct {
		Data *catalog.PickupAnswer `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil || envelope.Data == nil {
		return catalog.PickupAnswer{}, fmt.Errorf("%s: unreadable answer: %.300s", route, raw)
	}
	return *envelope.Data, nil
}

// WritePickup stores the checked row under its id (an upsert).
func (b *Backend) WritePickup(ctx context.Context, pickupID string, cmd catalog.SchedulePickup) (catalog.PickupAnswer, error) {
	return b.post(ctx, catalog.PickupWritePath(pickupID), cmd)
}

// CancelPickup cancels the row, if it is the team's and pending.
func (b *Backend) CancelPickup(ctx context.Context, pickupID string, cmd catalog.CancelPickup) (catalog.PickupAnswer, error) {
	return b.post(ctx, catalog.PickupCancelPath(pickupID), cmd)
}

// AttemptPickup makes one attempt, as the executor makes one.
func (b *Backend) AttemptPickup(ctx context.Context, pickupID string) (catalog.PickupAnswer, error) {
	return b.post(ctx, catalog.PickupAttemptPath(pickupID), struct{}{})
}
