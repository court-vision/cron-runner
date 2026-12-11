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

	"github.com/rs/zerolog"
)

// forwardTimeout bounds one sheet's trip to the wire (it is one hop on
// Railway's private network, a few milliseconds when well).
const forwardTimeout = 5 * time.Second

// Forwarder runs in cron-runner: it takes each live-stats answer, keeps the
// sheet it carries, and sends it on to the wire. The live-stats job never
// waits for the wire: Offer only holds the sheet, and Run sends it. When the
// wire is slow or down, a newer sheet replaces one not yet sent, and the next
// run's answer brings the night again, so nothing is sent twice or queued.
type Forwarder struct {
	url    string
	token  string
	client *http.Client
	log    zerolog.Logger

	mu      sync.Mutex
	pending []byte
	wake    chan struct{}

	failures int // in a row; logged with each failure, and when one ends them
}

// NewForwarder sends sheets to baseURL's POST /v1/sheet with token.
func NewForwarder(baseURL, token string, log zerolog.Logger) *Forwarder {
	return &Forwarder{
		url:    strings.TrimRight(baseURL, "/") + "/v1/sheet",
		token:  token,
		client: &http.Client{Timeout: forwardTimeout},
		log:    log.With().Str("component", "live-wire").Logger(),
		wake:   make(chan struct{}, 1),
	}
}

// SheetOf is the sheet in a live-stats answer (its data.sheet), or nil when
// the answer has none: a skipped run, or a sheet the run could not read.
func SheetOf(answer string) []byte {
	var env struct {
		Data struct {
			Sheet json.RawMessage `json:"sheet"`
		} `json:"data"`
	}
	if json.Unmarshal([]byte(answer), &env) != nil {
		return nil
	}
	if s := bytes.TrimSpace(env.Data.Sheet); len(s) > 0 && !bytes.Equal(s, []byte("null")) {
		return s
	}
	return nil
}

// Offer takes a live-stats answer. Its sheet, if it has one, replaces any not
// yet sent.
func (f *Forwarder) Offer(answer string) {
	sheet := SheetOf(answer)
	if sheet == nil {
		return
	}
	f.mu.Lock()
	f.pending = sheet
	f.mu.Unlock()
	select {
	case f.wake <- struct{}{}:
	default:
	}
}

// Run sends sheets as they come until ctx ends.
func (f *Forwarder) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-f.wake:
		}
		f.mu.Lock()
		sheet := f.pending
		f.pending = nil
		f.mu.Unlock()
		if sheet != nil {
			f.send(ctx, sheet)
		}
	}
}

func (f *Forwarder) send(ctx context.Context, sheet []byte) {
	start := time.Now()
	err := f.post(ctx, sheet)
	took := time.Since(start)
	if err != nil {
		f.failures++
		f.log.Warn().Err(err).
			Str("event", "live_wire_forward_failed").
			Int("failures", f.failures).
			Dur("duration", took).
			Msg("live_wire_forward_failed")
		return
	}
	if f.failures > 0 {
		f.log.Info().
			Str("event", "live_wire_forward_back").
			Int("after_failures", f.failures).
			Msg("live_wire_forward_back")
		f.failures = 0
	}
	f.log.Debug().
		Str("event", "live_wire_forwarded").
		Int("bytes", len(sheet)).
		Dur("duration", took).
		Msg("live_wire_forwarded")
}

func (f *Forwarder) post(ctx context.Context, sheet []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.url, bytes.NewReader(sheet))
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
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("wire answered %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}
