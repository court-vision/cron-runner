package ingress

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sync"

	"github.com/court-vision/typestry/go/dataplatform"
	"github.com/google/uuid"
	"github.com/rs/zerolog"
)

// Nights runs in the clock: it takes each live-stats answer and tells the
// night's object in the flows where the night stands (every game final or not,
// when box scores last went into the game log), which starts the post-game work.
//
// What it sends is a state, not a change, so nothing is lost with a message:
// each answer brings the state again, and it is sent for as long as it differs
// from the last one Restate took. A clock that starts anew has nothing to compare
// with and sends the state once more, which changes nothing there.
//
// The live-stats job never waits for it (as with the live wire's Forwarder):
// Offer holds the state, and Run sends it.
type Nights struct {
	client *Client
	// run is this process, in every idempotency key: a state sent twice by one clock
	// is one message, while a clock started again gets its own (Restate answers a
	// repeated key as it did the first, a refusal included, for a day).
	run string
	log zerolog.Logger

	mu      sync.Mutex
	pending *dataplatform.NightState
	taken   string // the last state Restate took, as sent
	wake    chan struct{}

	failures int // in a row; logged with each failure, and when one ends them
}

// NewNights sends through client.
func NewNights(client *Client, log zerolog.Logger) *Nights {
	return &Nights{client: client, run: uuid.NewString()[:8], log: log.With().Str("component", "nights").Logger(),
		wake: make(chan struct{}, 1)}
}

// Offer takes a live-stats answer. The night it carries, if any, is sent unless
// Restate has it already.
func (n *Nights) Offer(answer string) {
	var got dataplatform.LiveStatsResponse
	if err := json.Unmarshal([]byte(answer), &got); err != nil {
		n.log.Warn().Err(err).Str("event", "night_answer_unread").Msg("night_answer_unread")
		return
	}
	night := got.Data.Night
	if night == nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if written(night) == n.taken {
		n.pending = nil
		return
	}
	n.pending = night
	select {
	case n.wake <- struct{}{}:
	default:
	}
}

// Run sends states as they come until ctx ends.
func (n *Nights) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-n.wake:
		}
		n.mu.Lock()
		night := n.pending
		n.pending = nil
		if night != nil && written(night) == n.taken { // offered again while it was on its way
			night = nil
		}
		n.mu.Unlock()
		if night != nil {
			n.send(ctx, night)
		}
	}
}

func (n *Nights) send(ctx context.Context, night *dataplatform.NightState) {
	state := written(night)
	sum := sha256.Sum256([]byte(state))
	err := n.client.Send(ctx, Message{Object: dataplatform.NightObject, Key: night.Night, Handler: dataplatform.NightStateCommand,
		Body: night, Once: "night-" + night.Night + "-" + n.run + "-" + hex.EncodeToString(sum[:16])})
	if err != nil {
		n.failures++ // the next answer brings the state again
		n.log.Warn().Err(err).
			Str("event", "night_send_failed").
			Str("night", night.Night).
			Int("failures", n.failures).
			Msg("night_send_failed")
		return
	}
	n.mu.Lock()
	n.taken = state
	n.mu.Unlock()
	log := n.log.Info().Str("event", "night_sent").Str("night", night.Night).Bool("final", night.Final)
	if night.LinesAt != nil {
		log = log.Time("lines_at", *night.LinesAt)
	}
	if n.failures > 0 {
		log = log.Int("after_failures", n.failures)
		n.failures = 0
	}
	log.Msg("night_sent")
}

// written is the state as it is sent, which is what tells two apart.
func written(night *dataplatform.NightState) string {
	raw, _ := json.Marshal(night)
	return string(raw)
}
