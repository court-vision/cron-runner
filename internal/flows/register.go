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

	"github.com/rs/zerolog"
)

// Register tells Restate where this service is, once, when it starts.
//
// Restate discovers a deployment's objects and handlers by calling it, so
// registering has to happen after the server listens: a task started at
// startup that ends when Restate has taken this build's handlers, or gives up
// after a few minutes. It is not a loop over work; it runs once per process.
//
// Railway replaces the service in place, at the same private address, and for
// a few seconds during a deploy that address can still reach the old
// container. So the registration is checked: Restate's answer must list every
// handler this build serves, or it waits and registers again. Restate pins a
// running invocation to the deployment it started on; registering the same
// address again (force) moves new invocations to this build.
type Register struct {
	AdminURL string              // Restate's admin API, e.g. http://restate.railway.internal:9070
	SelfURL  string              // this service, as Restate reaches it
	Want     map[string][]string // {object: its handlers}, as this build serves them
	HTTP     *http.Client
	Log      zerolog.Logger
	First    time.Duration // let the server start listening
	Every    time.Duration
	Attempts int
}

// Run registers, and reports whether Restate took this build's handlers.
func (r Register) Run(ctx context.Context) bool {
	if r.AdminURL == "" || r.SelfURL == "" {
		r.Log.Info().Msg("restate registration skipped: no admin or self address")
		return false
	}
	client := r.HTTP
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	wait := r.First
	for attempt := 1; attempt <= r.Attempts; attempt++ {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(wait):
		}
		wait = r.Every
		id, err := r.once(ctx, client)
		if err == nil {
			r.Log.Info().Str("deployment", id).Int("attempt", attempt).Msg("restate registered")
			return true
		}
		r.Log.Warn().Err(err).Int("attempt", attempt).Msg("restate registration retry")
	}
	r.Log.Error().Int("attempts", r.Attempts).Msg("restate registration failed")
	return false
}

func (r Register) once(ctx context.Context, client *http.Client) (string, error) {
	body, _ := json.Marshal(map[string]any{"uri": r.SelfURL, "force": true})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(r.AdminURL, "/")+"/deployments", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("admin answered %d: %.300s", resp.StatusCode, raw)
	}
	var answer struct {
		ID       string `json:"id"`
		Services []struct {
			Name     string `json:"name"`
			Handlers []struct {
				Name string `json:"name"`
			} `json:"handlers"`
		} `json:"services"`
	}
	if err := json.Unmarshal(raw, &answer); err != nil {
		return "", fmt.Errorf("admin answer unreadable: %w", err)
	}
	got := map[string]map[string]bool{}
	for _, s := range answer.Services {
		got[s.Name] = map[string]bool{}
		for _, h := range s.Handlers {
			got[s.Name][h.Name] = true
		}
	}
	for name, handlers := range r.Want {
		for _, h := range handlers {
			if !got[name][h] {
				return "", fmt.Errorf("the address answered without %s.%s (an older build?)", name, h)
			}
		}
	}
	return answer.ID, nil
}
