package ingress

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/court-vision/typestry/go/dataplatform"
	"github.com/google/uuid"
	"github.com/rs/zerolog"
)

// Nights runs in the clock: it takes each live-stats answer and tells the
// night's object in the flows where the night stands (every game final or not,
// when box scores last went into the game log), which starts the post-game work.
//
// What it sends is a state, not a change: it is sent for as long as it differs from
// the last one Restate took, and one that Restate didn't take is kept and sent again
// until it does, also once the answers have gone on to the next night. A clock that
// starts anew has nothing to compare with and sends the state once more, which
// changes nothing there.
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
	pending map[string]*dataplatform.NightState // by night: the state Restate hasn't taken yet
	taken   string                              // the last state Restate took, as sent
	wake    chan struct{}

	failures int           // in a row; logged with each failure, and when one ends them
	retry    time.Duration // how long after a failure what is left is sent again, unless an answer comes first
}

// NewNights sends through client.
func NewNights(client *Client, log zerolog.Logger) *Nights {
	return &Nights{client: client, run: uuid.NewString()[:8], log: log.With().Str("component", "nights").Logger(),
		pending: map[string]*dataplatform.NightState{}, wake: make(chan struct{}, 1), retry: 30 * time.Second}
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
		delete(n.pending, night.Night)
		return
	}
	n.pending[night.Night] = night
	select {
	case n.wake <- struct{}{}:
	default:
	}
}

// Run sends states as they come until ctx ends.
func (n *Nights) Run(ctx context.Context) {
	var again <-chan time.Time // while something is left that Restate didn't take
	for {
		select {
		case <-ctx.Done():
			return
		case <-n.wake:
		case <-again:
		}
		again = nil
		if !n.sendAll(ctx) {
			again = time.After(n.retry)
		}
	}
}

// sendAll sends what waits, the oldest night first, and says whether Restate took it all.
func (n *Nights) sendAll(ctx context.Context) bool {
	n.mu.Lock()
	waiting := maps.Clone(n.pending)
	n.mu.Unlock()
	for _, date := range slices.Sorted(maps.Keys(waiting)) {
		if !n.send(ctx, waiting[date]) {
			return false
		}
	}
	return true
}

func (n *Nights) send(ctx context.Context, night *dataplatform.NightState) bool {
	state := written(night)
	sum := sha256.Sum256([]byte(state))
	err := n.client.Send(ctx, Message{Object: dataplatform.NightObject, Key: night.Night, Handler: dataplatform.NightStateCommand,
		Body: night, Once: "night-" + night.Night + "-" + n.run + "-" + hex.EncodeToString(sum[:16])})
	if err != nil {
		n.failures++
		n.log.Warn().Err(err).
			Str("event", "night_send_failed").
			Str("night", night.Night).
			Int("failures", n.failures).
			Msg("night_send_failed")
		return false
	}
	n.mu.Lock()
	n.taken = state
	if now := n.pending[night.Night]; now != nil && written(now) == state { // else a newer one came while it was on its way
		delete(n.pending, night.Night)
	}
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
	return true
}

// written is the state as it is sent, which is what tells two apart.
func written(night *dataplatform.NightState) string {
	raw, _ := json.Marshal(night)
	return string(raw)
}
