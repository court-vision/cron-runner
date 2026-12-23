package pipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"gofer/internal/config"
	"gofer/internal/retry"

	"github.com/court-vision/typestry/go/dataplatform"
	"github.com/rs/zerolog"
)

// Client calls the data-platform's internal API.
type Client struct {
	httpClient *http.Client
	baseURL    string
	authToken  string
	retryCfg   retry.Config
	log        zerolog.Logger
}

// NewClient creates a new pipeline client.
func NewClient(cfg *config.Config, log zerolog.Logger) *Client {
	return &Client{
		httpClient: &http.Client{Timeout: cfg.RequestTimeout},
		baseURL:    cfg.DataPlatformURL,
		authToken:  cfg.PipelineAuth,
		retryCfg: retry.Config{
			MaxRetries:     cfg.MaxRetries,
			InitialBackoff: cfg.InitialBackoff,
			MaxBackoff:     cfg.MaxBackoff,
			BackoffFactor:  cfg.BackoffFactor,
		},
		log: log.With().Str("component", "pipeline-client").Logger(),
	}
}

// Quiet reads a live-stats answer: the data-platform says no game is on, so
// the run read nothing and the next can wait. Any other body, or one that isn't
// that JSON, is not quiet.
func Quiet(body string) bool {
	var answer dataplatform.LiveStatsResponse
	return json.Unmarshal([]byte(body), &answer) == nil && answer.Data.Quiet
}

// NewPrices reads a rerun's answer from the pricing engine ({"refreshed":
// {"outcome": ...}}): whether it published a new state, on a newly stored
// morning or on something it read having moved. The other outcomes (nothing
// moved, nothing to build on) and any other body are not new prices.
func NewPrices(body string) bool {
	var env struct {
		Refreshed struct {
			Outcome string `json:"outcome"`
		} `json:"refreshed"`
	}
	if json.Unmarshal([]byte(body), &env) != nil {
		return false
	}
	return env.Refreshed.Outcome == "morning" || env.Refreshed.Outcome == "rerun"
}

// ReportedError reads a 2xx response body in the data-platform's envelope
// ({"status": ..., "message": ...}) and returns an error when its status is
// "error": a pipeline that failed but answered 200. Any other body, or one that
// isn't that JSON, is nil.
func ReportedError(body string) error {
	var env struct {
		Status  string `json:"status"`
		Message string `json:"message"`
	}
	if json.Unmarshal([]byte(body), &env) != nil || env.Status != "error" {
		return nil
	}
	if env.Message == "" {
		return fmt.Errorf("endpoint reported status error")
	}
	return fmt.Errorf("endpoint reported status error: %s", truncateForLog(env.Message, endpointErrorBodyMaxLen))
}

// TriggerResult contains the outcome of a pipeline trigger.
type TriggerResult struct {
	Success      bool
	StatusCode   int
	ResponseBody string
	Attempts     int
	Duration     time.Duration
	Error        error
}

const endpointErrorBodyMaxLen = 512

// CorrelationHeader is the request header the data-platform's correlation
// middleware reads and echoes into its logs and response.
const CorrelationHeader = "X-Correlation-ID"

func truncateForLog(body string, maxLen int) string {
	if len(body) <= maxLen {
		return body
	}
	return body[:maxLen] + "...(truncated)"
}

// PostEndpoint POSTs to an endpoint and returns its answer. body is sent as JSON,
// again on each retry (nil = none): the plays reader names the games it asks for.
//
// A non-empty correlationID is sent as X-Correlation-ID and attached to every
// log line of this call, retries included, so the request can be found in the
// data-platform's http_request logs.
func (c *Client) PostEndpoint(ctx context.Context, endpoint, correlationID string, body []byte) TriggerResult {
	startTime := time.Now()
	url := c.baseURL + endpoint

	log := c.log
	if correlationID != "" {
		log = log.With().Str("correlation_id", correlationID).Logger()
	}

	log.Info().
		Str("url", url).
		Int("body_bytes", len(body)).
		Msg("triggering endpoint")

	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, reader)
	if err != nil {
		return TriggerResult{
			Duration: time.Since(startTime),
			Error:    fmt.Errorf("failed to create request: %w", err),
		}
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.authToken)
	if correlationID != "" {
		req.Header.Set(CorrelationHeader, correlationID)
	}

	result := retry.Do(ctx, c.httpClient, req, c.retryCfg, log)

	triggerResult := TriggerResult{
		Attempts: result.Attempts,
		Duration: time.Since(startTime),
	}

	if result.FinalError != nil {
		triggerResult.Error = fmt.Errorf("failed to trigger endpoint: %w", result.FinalError)
		log.Error().
			Err(triggerResult.Error).
			Str("endpoint", endpoint).
			Int("attempts", result.Attempts).
			Dur("duration", triggerResult.Duration).
			Msg("failed to trigger endpoint")
		return triggerResult
	}

	if result.Response != nil {
		triggerResult.StatusCode = result.Response.StatusCode
		bodyBytes, readErr := io.ReadAll(result.Response.Body)
		result.Response.Body.Close()
		if readErr != nil {
			triggerResult.Error = fmt.Errorf("failed to read endpoint response body: %w", readErr)
			log.Error().
				Err(triggerResult.Error).
				Str("endpoint", endpoint).
				Int("status_code", triggerResult.StatusCode).
				Msg("failed to read endpoint response")
			return triggerResult
		}
		triggerResult.ResponseBody = string(bodyBytes)
	} else {
		triggerResult.Error = fmt.Errorf("no response received from endpoint")
		log.Error().
			Err(triggerResult.Error).
			Str("endpoint", endpoint).
			Msg("failed to trigger endpoint")
		return triggerResult
	}

	if triggerResult.StatusCode < 200 || triggerResult.StatusCode >= 300 {
		bodySnippet := truncateForLog(triggerResult.ResponseBody, endpointErrorBodyMaxLen)
		triggerResult.Error = fmt.Errorf(
			"endpoint returned status %d: %s",
			triggerResult.StatusCode,
			bodySnippet,
		)
		log.Error().
			Err(triggerResult.Error).
			Str("endpoint", endpoint).
			Int("attempts", result.Attempts).
			Int("status_code", triggerResult.StatusCode).
			Str("response_body", bodySnippet).
			Dur("duration", triggerResult.Duration).
			Msg("endpoint returned non-success status")
		return triggerResult
	}

	triggerResult.Success = true
	log.Info().
		Str("endpoint", endpoint).
		Int("attempts", result.Attempts).
		Int("status_code", triggerResult.StatusCode).
		Dur("duration", triggerResult.Duration).
		Msg("endpoint triggered successfully")

	return triggerResult
}
