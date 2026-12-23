package reporter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/rs/zerolog"
)

const (
	reportTimeout      = 5 * time.Second
	reportRetryDelay   = 2 * time.Second
	reportMaxAttempts  = 2 // one retry: failure reports feed the data-platform's alert streaks
	responseSnippetMax = 300

	// heartbeatEvery is the most often the heartbeat is pinged: jobs succeed
	// every few seconds on a game night, and the monitor only needs to know
	// within minutes that they stopped.
	heartbeatEvery   = time.Minute
	heartbeatTimeout = 5 * time.Second
)

// RunReport is the payload sent to data-platform after a cron job executes.
type RunReport struct {
	JobName         string    `json:"job_name"`
	TriggeredAt     time.Time `json:"triggered_at"`
	CompletedAt     time.Time `json:"completed_at"`
	DurationMs      int64     `json:"duration_ms"`
	Result          string    `json:"result"` // "success" | "failure"
	HTTPStatus      *int      `json:"http_status,omitempty"`
	Attempts        int       `json:"attempts"`
	ErrorMessage    *string   `json:"error_message,omitempty"`
	ResponseSnippet *string   `json:"response_snippet,omitempty"`

	// FromClock: the run was a clock tick (or a run by hand), not events. Only
	// these ping the heartbeat. Not sent.
	FromClock bool `json:"-"`
}

// Reporter sends job execution reports to the data-platform after each trigger.
// All calls are fire-and-forget — failures are logged but never block job execution.
type Reporter struct {
	url        string
	token      string
	client     *http.Client
	retryDelay time.Duration
	log        zerolog.Logger

	// The heartbeat (SetHeartbeat): an outside monitor's URL, pinged after a
	// clock run's success report reaches the data-platform, or a beat the flows
	// took (Beat), at most once a heartbeatEvery. The URL is the monitor's credential, so only its host is
	// ever logged.
	heartbeatURL   string
	heartbeatHost  string
	beatClient     *http.Client
	heartbeatEvery time.Duration
	beatMu         sync.Mutex
	lastBeat       time.Time
}

// New creates a Reporter that POSTs to baseURL/v1/internal/cron/job-runs.
func New(baseURL, token string, log zerolog.Logger) *Reporter {
	return &Reporter{
		url:        baseURL + "/v1/internal/cron/job-runs",
		token:      token,
		client:     &http.Client{Timeout: reportTimeout},
		retryDelay: reportRetryDelay,
		log:        log.With().Str("component", "reporter").Logger(),
	}
}

// SetHeartbeat turns on the heartbeat: after a clock run's success report
// reaches the data-platform, raw gets a GET, at most once a minute. An outside
// uptime monitor (Better Stack, Healthchecks) that hears nothing for a few
// minutes tells the owner: the clock is down or hung, its clocks stopped, or
// the data-platform can't take its reports. That is the one failure nothing
// inside Railway can report, since the alerts come from these runs. Event runs
// don't ping, so the listener alone can't keep the monitor quiet while the
// clocks have stopped.
//
// The URL is the monitor's credential (anyone holding it can ping), so it must
// be https, a redirect away from https is refused, and logs name its host only.
// Anything else is an error and the heartbeat stays off.
func (r *Reporter) SetHeartbeat(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return errors.New("heartbeat URL must be an https:// address")
	}
	r.heartbeatURL = raw
	r.heartbeatHost = u.Host
	r.beatClient = &http.Client{
		Transport:     r.client.Transport, // nil: the default transport
		Timeout:       heartbeatTimeout,
		CheckRedirect: refuseInsecureRedirect,
	}
	if r.heartbeatEvery == 0 {
		r.heartbeatEvery = heartbeatEvery
	}
	return nil
}

var (
	errInsecureRedirect = errors.New("redirect away from https refused")
	errTooManyRedirects = errors.New("stopped after 10 redirects")
)

// refuseInsecureRedirect keeps the heartbeat URL's capability on https: a
// redirect to any other scheme is refused (and only 10 are followed, as Go's
// default does).
func refuseInsecureRedirect(req *http.Request, via []*http.Request) error {
	if req.URL.Scheme != "https" {
		return errInsecureRedirect
	}
	if len(via) >= 10 {
		return errTooManyRedirects
	}
	return nil
}

// heartbeatError says what went wrong without any text that could quote the
// URL: Go's client errors carry the whole address, and some inner ones the
// monitor's own Location header. Only our redirect refusals, timeouts and the
// network layer's errors (which name a host at most) are spelled out; anything
// else is its type.
func heartbeatError(err error) string {
	var ue *url.Error
	switch {
	case errors.Is(err, errInsecureRedirect):
		return errInsecureRedirect.Error()
	case errors.Is(err, errTooManyRedirects):
		return errTooManyRedirects.Error()
	case errors.As(err, &ue) && ue.Timeout():
		return "timeout"
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Err != nil {
		return op.Op + ": " + op.Err.Error()
	}
	if errors.As(err, &ue) {
		return fmt.Sprintf("%s: %T", ue.Op, ue.Err)
	}
	return fmt.Sprintf("%T", err)
}

// Report sends a job run report asynchronously. It never blocks the caller.
// fromClock says the run was a clock tick (or a run by hand) rather than
// events: only those ping the heartbeat.
func (r *Reporter) Report(jobName string, triggeredAt time.Time, completedAt time.Time,
	durationMs int64, result string, httpStatus *int, attempts int,
	errMsg *string, responseBody string, fromClock bool,
) {
	var snippet *string
	if responseBody != "" {
		s := responseBody
		if len(s) > responseSnippetMax {
			s = s[:responseSnippetMax]
		}
		snippet = &s
	}

	report := RunReport{
		JobName:         jobName,
		TriggeredAt:     triggeredAt,
		CompletedAt:     completedAt,
		DurationMs:      durationMs,
		Result:          result,
		HTTPStatus:      httpStatus,
		Attempts:        attempts,
		ErrorMessage:    errMsg,
		ResponseSnippet: snippet,
		FromClock:       fromClock,
	}

	go r.send(report)
}

// send POSTs the report, retrying once after retryDelay on a transport error
// or a 5xx response. A 4xx is logged but not retried — it would fail the same
// way again. Failure reports drive the data-platform's job-failure alert
// streaks, so one dropped report is one missed alert; still warn-only, never
// more than one retry, never blocking a job.
func (r *Reporter) send(report RunReport) {
	body, err := json.Marshal(report)
	if err != nil {
		r.log.Warn().Err(err).Msg("reporter_marshal_failed")
		return
	}

	for attempt := 1; ; attempt++ {
		status, err := r.post(body)
		if err == nil && status < 500 {
			if status >= 300 {
				r.log.Warn().
					Int("status", status).
					Str("job", report.JobName).
					Msg("reporter_non_success_status")
			} else if report.Result == "success" && report.FromClock {
				r.beat()
			}
			return
		}

		ev := r.log.Warn().Err(err).Str("job", report.JobName).Int("attempt", attempt)
		if status != 0 {
			ev = ev.Int("status", status)
		}
		if attempt >= reportMaxAttempts {
			ev.Msg("reporter_send_failed")
			return
		}
		ev.Dur("retry_in", r.retryDelay).Msg("reporter_send_retrying")
		time.Sleep(r.retryDelay)
	}
}

// post sends the report once and returns the HTTP status, or 0 and the
// transport error.
func (r *Reporter) post(body []byte) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), reportTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.url, bytes.NewReader(body))
	if err != nil {
		return 0, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+r.token)

	resp, err := r.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body) // drain so the connection is reusable
	return resp.StatusCode, nil
}

// Beat says that a clock ran whose work isn't reported here: it was handed to the
// durable flows, which report it. It never blocks the caller.
func (r *Reporter) Beat() { go r.beat() }

// beat pings the heartbeat URL unless it was pinged within heartbeatEvery. A
// failed ping is logged and forgotten: the monitor's silence is the alert.
func (r *Reporter) beat() {
	if r.heartbeatURL == "" {
		return
	}
	r.beatMu.Lock()
	now := time.Now()
	if !r.lastBeat.IsZero() && now.Sub(r.lastBeat) < r.heartbeatEvery {
		r.beatMu.Unlock()
		return
	}
	r.lastBeat = now
	r.beatMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), heartbeatTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.heartbeatURL, nil)
	if err != nil {
		r.log.Warn().Str("host", r.heartbeatHost).Msg("heartbeat_request_invalid")
		return
	}
	resp, err := r.beatClient.Do(req)
	if err != nil {
		r.log.Warn().Str("host", r.heartbeatHost).Str("error", heartbeatError(err)).Msg("heartbeat_failed")
		return
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode >= 300 {
		r.log.Warn().Str("host", r.heartbeatHost).Int("status", resp.StatusCode).Msg("heartbeat_non_success_status")
	}
}
