package task

import (
	"context"
	"encoding/json"
	"time"
)

// Event is one row of ops.events: a write to our own tables that a job reacts to.
// Kind names what happened ("post_game.finished"); Keys holds what it touched, as
// the trigger wrote it (arrays such as dates, players, teams). A due event (a
// row's own time, backend migration 0069: "pickup.due") carries DueAt and is
// sent once that time has passed.
type Event struct {
	ID    int64           `json:"id"`
	Kind  string          `json:"kind"`
	Keys  json.RawMessage `json:"keys"`
	At    time.Time       `json:"at"`
	DueAt *time.Time      `json:"due_at,omitempty"`
}

type eventsKey struct{}

// WithEvents marks a run as started by events: a TriggerTask run under this
// context sends them in its request body.
func WithEvents(ctx context.Context, events []Event) context.Context {
	return context.WithValue(ctx, eventsKey{}, events)
}

// EventsFrom returns the events that started this run, or nil for a clock run.
func EventsFrom(ctx context.Context) []Event {
	events, _ := ctx.Value(eventsKey{}).([]Event)
	return events
}

// eventBody is what an endpoint receives on an event run. Endpoints stay
// self-gating, so one that has no use for the events can ignore the body.
type eventBody struct {
	Trigger string  `json:"trigger"`
	Events  []Event `json:"events"`
}

// EventBody is the JSON request body for an event run.
func EventBody(events []Event) ([]byte, error) {
	return json.Marshal(eventBody{Trigger: "event", Events: events})
}
