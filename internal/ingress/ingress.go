// Package ingress sends messages to the durable flows (internal/flows) through
// Restate's ingress, and signs the ones that need it. It is apart from the flows
// so that the clock, which only sends, isn't built with Restate's SDK.
package ingress

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// CommandHeader carries the sender's signature on a command (a pickup's
// schedule, a night's state). Restate's ingress has no authentication of its own, and
// anything on the private network can reach it, so a handler a command starts runs
// only for one our own services signed: they hold the pipeline token, which the
// flows service also holds for its step calls. Restate keeps the headers with the
// invocation, so a replay checks the same signature again.
const CommandHeader = "x-cv-command"

// SignCommand is the signature sent in CommandHeader: "v1=" and the hex
// HMAC-SHA256, keyed by the pipeline token, of "{object}/{key}/{handler}" and a
// newline, then the body exactly as sent. Bound to the key and handler, a
// signature can't be moved to another pickup, another object or another command.
func SignCommand(token, object, key, handler string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write([]byte(object + "/" + key + "/" + handler + "\n"))
	mac.Write(body)
	return "v1=" + hex.EncodeToString(mac.Sum(nil))
}

// EngineKey is the one key of the pricing engine's object: there is one league to price.
const EngineKey = "nba"

// The outside sources, by the key each has in the flows (the Source object). The clock
// has a beat for each.
const (
	SourceAvailability = "availability" // who is out: the injury lists, and the box scores before a tip
	SourceNews         = "news"         // the news feeds
	SourceProfiles     = "profiles"     // which NBA team each player is on
	SourceSchedule     = "schedule"     // tip times, moved and postponed games
)

// Sources are all of them.
var Sources = []string{SourceAvailability, SourceNews, SourceProfiles, SourceSchedule}

// sendTimeout bounds one message's trip: Restate answers once it has stored it,
// a few milliseconds when well, and the handler runs afterwards.
const sendTimeout = 5 * time.Second

// Client sends messages to the flows' objects.
type Client struct {
	url   string
	token string
	http  *http.Client
}

// New sends through the ingress at baseURL, signing with token, the pipeline's.
func New(baseURL, token string) *Client {
	return &Client{url: strings.TrimRight(baseURL, "/"), token: token, http: &http.Client{Timeout: sendTimeout}}
}

// Message is one message to an object: which handler of which key, and the body
// it takes (nil: none).
type Message struct {
	Object  string
	Key     string
	Handler string
	Body    any
	// Once, when set, is the message's idempotency key: Restate takes one message
	// per key and answers a repeat as it did the first.
	Once string
}

// Send hands the message to Restate and comes back once Restate has stored it:
// from then on it is run, however long that takes. Every message is signed; a
// handler that doesn't ask for it ignores that.
func (c *Client) Send(ctx context.Context, m Message) error {
	var body []byte
	if m.Body != nil {
		raw, err := json.Marshal(m.Body)
		if err != nil {
			return err
		}
		body = raw
	}
	to := c.url + "/" + m.Object + "/" + url.PathEscape(m.Key) + "/" + m.Handler + "/send"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, to, bytes.NewReader(body))
	if err != nil {
		return err
	}
	if body != nil { // a handler that takes nothing refuses a content type
		req.Header.Set("Content-Type", "application/json")
	}
	if m.Once != "" {
		req.Header.Set("idempotency-key", m.Once)
	}
	req.Header.Set(CommandHeader, SignCommand(c.token, m.Object, m.Key, m.Handler, body))
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	said, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("restate answered %d: %s", resp.StatusCode, strings.TrimSpace(string(said)))
	}
	return nil
}
