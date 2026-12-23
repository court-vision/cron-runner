package wire

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/court-vision/typestry/go/dataplatform"
	"github.com/rs/zerolog"
)

// forwardTimeout bounds one trip to the wire (it is one hop on Railway's
// private network, a few milliseconds when well).
const forwardTimeout = 5 * time.Second

// Forwarder runs in the clock: it takes each answer that has something for the
// wire, keeps what is to be sent, and sends it on. The jobs never wait for the
// wire: the Offers only hold it, and Run sends it.
//
// The sheet is the whole night, so when the wire is slow or down a newer one
// replaces one not yet sent, and the next run's answer brings the night again.
// The plays are changes, so they queue in order, and one that did not get
// through goes again with the next plays or the next live run (a change already
// taken is ignored by its revision). The queue is bounded: past it the oldest go,
// which leaves a gap in the game's revisions, and whoever follows it reads it
// again. The two are sent beside each other, so slow plays hold up no sheet.
type Forwarder struct {
	client *http.Client
	token  string
	log    zerolog.Logger

	mu      sync.Mutex
	pending *dataplatform.LiveSheet
	plays   []dataplatform.PlaysChange

	toSheet, toPlays *route
}

// maxQueuedPlays bounds the changes that wait for the wire: a few minutes of a
// full night's.
const maxQueuedPlays = 200

// route is one of the wire's paths, and how sending to it is going.
type route struct {
	url      string
	name     string
	wake     chan struct{}
	failures int // in a row; logged with each failure, and when one ends them
}

func (r *route) nudge() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// NewForwarder sends to baseURL's POST /v1/sheet and POST /v1/plays with token.
func NewForwarder(baseURL, token string, log zerolog.Logger) *Forwarder {
	base := strings.TrimRight(baseURL, "/")
	return &Forwarder{
		client:  &http.Client{Timeout: forwardTimeout},
		token:   token,
		log:     log.With().Str("component", "live-wire").Logger(),
		toSheet: &route{url: base + "/v1/sheet", name: "sheet", wake: make(chan struct{}, 1)},
		toPlays: &route{url: base + "/v1/plays", name: "plays", wake: make(chan struct{}, 1)},
	}
}

// Offer takes a live-stats answer. Its sheet, if it has one (a skipped run has
// none, nor one that could not read it back), replaces any not yet sent.
func (f *Forwarder) Offer(answer string) {
	var got dataplatform.LiveStatsResponse
	if !f.read(answer, &got) || got.Data.Sheet == nil {
		return
	}
	f.mu.Lock()
	f.pending = got.Data.Sheet
	waiting := len(f.plays) > 0
	f.mu.Unlock()
	f.toSheet.nudge()
	if waiting {
		f.toPlays.nudge()
	}
}

// OfferPlays takes a live-plays answer. What it changed goes behind any change
// not yet sent.
func (f *Forwarder) OfferPlays(answer string) {
	var got dataplatform.LivePlaysResponse
	if !f.read(answer, &got) || len(got.Data.Changes) == 0 {
		return
	}
	f.mu.Lock()
	f.queue(got.Data.Changes)
	f.mu.Unlock()
	f.toPlays.nudge()
}

func (f *Forwarder) read(answer string, into any) bool {
	if err := json.Unmarshal([]byte(answer), into); err != nil {
		f.log.Warn().Err(err).Str("event", "live_wire_answer_unread").Msg("live_wire_answer_unread")
		return false
	}
	return true
}

// queue puts changes behind those that wait. The caller holds mu.
func (f *Forwarder) queue(changes []dataplatform.PlaysChange) {
	f.plays = append(f.plays, changes...)
	if over := len(f.plays) - maxQueuedPlays; over > 0 {
		f.plays = slices.Clone(f.plays[over:])
	}
}

// Run sends what is offered until ctx ends.
func (f *Forwarder) Run(ctx context.Context) {
	var both sync.WaitGroup
	both.Go(func() { f.on(ctx, f.toSheet, f.sendSheet) })
	both.Go(func() { f.on(ctx, f.toPlays, f.sendPlays) })
	both.Wait()
}

// on calls send each time the route is nudged, until ctx ends.
func (f *Forwarder) on(ctx context.Context, to *route, send func(context.Context)) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-to.wake:
			send(ctx)
		}
	}
}

func (f *Forwarder) sendSheet(ctx context.Context) {
	f.mu.Lock()
	sheet := f.pending
	f.pending = nil
	f.mu.Unlock()
	if sheet != nil {
		f.send(ctx, f.toSheet, sheet)
	}
}

// sendPlays sends what waits, one game's change a request: a game's first
// change is every play so far, and a full night of those at once is more than
// the wire takes.
func (f *Forwarder) sendPlays(ctx context.Context) {
	f.mu.Lock()
	changes := f.plays
	f.plays = nil
	f.mu.Unlock()
	for i, change := range changes {
		err := f.send(ctx, f.toPlays, PlaysChanges{Changes: []dataplatform.PlaysChange{change}})
		if err != nil && !errors.As(err, new(refused)) { // one the wire looked at and refused would be refused again
			f.mu.Lock()
			newer := f.plays
			f.plays = nil
			f.queue(append(changes[i:len(changes):len(changes)], newer...))
			f.mu.Unlock()
			return
		}
	}
}

func (f *Forwarder) send(ctx context.Context, to *route, what any) error {
	body, _ := json.Marshal(what)
	start := time.Now()
	err := f.post(ctx, to.url, body)
	took := time.Since(start)
	if err != nil {
		to.failures++
		f.log.Warn().Err(err).
			Str("event", "live_wire_forward_failed").
			Str("what", to.name).
			Int("failures", to.failures).
			Dur("duration", took).
			Msg("live_wire_forward_failed")
		return err
	}
	if to.failures > 0 {
		f.log.Info().
			Str("event", "live_wire_forward_back").
			Str("what", to.name).
			Int("after_failures", to.failures).
			Msg("live_wire_forward_back")
		to.failures = 0
	}
	f.log.Debug().
		Str("event", "live_wire_forwarded").
		Str("what", to.name).
		Int("bytes", len(body)).
		Dur("duration", took).
		Msg("live_wire_forwarded")
	return nil
}

// refused is the wire's no to what was sent, as opposed to a wire that is down.
type refused struct{ error }

func (f *Forwarder) post(ctx context.Context, url string, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+f.token)
	resp, err := f.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	said, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	err = fmt.Errorf("wire answered %d: %s", resp.StatusCode, strings.TrimSpace(string(said)))
	if resp.StatusCode < 500 {
		return refused{err}
	}
	return err
}
