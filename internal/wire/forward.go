package wire

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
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
// The plays are changes, so they queue in order. Nothing is sent twice: plays
// lost to a wire that is down leave a gap in the game's revisions, and whoever
// follows the game reads it again.
type Forwarder struct {
	client *http.Client
	token  string
	log    zerolog.Logger

	mu      sync.Mutex
	pending *dataplatform.LiveSheet
	plays   []dataplatform.PlaysChange
	wake    chan struct{}

	toSheet, toPlays *route
}

// route is one of the wire's paths, and how sending to it is going.
type route struct {
	url      string
	name     string
	failures int // in a row; logged with each failure, and when one ends them
}

// NewForwarder sends to baseURL's POST /v1/sheet and POST /v1/plays with token.
func NewForwarder(baseURL, token string, log zerolog.Logger) *Forwarder {
	base := strings.TrimRight(baseURL, "/")
	return &Forwarder{
		client:  &http.Client{Timeout: forwardTimeout},
		token:   token,
		log:     log.With().Str("component", "live-wire").Logger(),
		wake:    make(chan struct{}, 1),
		toSheet: &route{url: base + "/v1/sheet", name: "sheet"},
		toPlays: &route{url: base + "/v1/plays", name: "plays"},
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
	f.mu.Unlock()
	f.nudge()
}

// OfferPlays takes a live-plays answer. What it changed goes behind any change
// not yet sent.
func (f *Forwarder) OfferPlays(answer string) {
	var got dataplatform.LivePlaysResponse
	if !f.read(answer, &got) || len(got.Data.Changes) == 0 {
		return
	}
	f.mu.Lock()
	f.plays = append(f.plays, got.Data.Changes...)
	f.mu.Unlock()
	f.nudge()
}

func (f *Forwarder) read(answer string, into any) bool {
	if err := json.Unmarshal([]byte(answer), into); err != nil {
		f.log.Warn().Err(err).Str("event", "live_wire_answer_unread").Msg("live_wire_answer_unread")
		return false
	}
	return true
}

func (f *Forwarder) nudge() {
	select {
	case f.wake <- struct{}{}:
	default:
	}
}

// Run sends what is offered until ctx ends.
func (f *Forwarder) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-f.wake:
		}
		f.mu.Lock()
		sheet, plays := f.pending, f.plays
		f.pending, f.plays = nil, nil
		f.mu.Unlock()
		if sheet != nil {
			f.send(ctx, f.toSheet, sheet)
		}
		if len(plays) > 0 {
			f.send(ctx, f.toPlays, PlaysChanges{Changes: plays})
		}
	}
}

func (f *Forwarder) send(ctx context.Context, to *route, what any) {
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
		return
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
}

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
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("wire answered %d: %s", resp.StatusCode, strings.TrimSpace(string(said)))
	}
	return nil
}
