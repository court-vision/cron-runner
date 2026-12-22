package pipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"gofer/internal/config"
	"gofer/internal/retry"

	"github.com/rs/zerolog"
)

// Client handles communication with the backend pipeline API.
type Client struct {
	httpClient *http.Client
	baseURL    string
	authToken  string
	retryCfg   retry.Config
	pollCfg    PollConfig
	log        zerolog.Logger
}

// PollConfig holds settings for job status polling.
type PollConfig struct {
	InitialInterval time.Duration
	MaxInterval     time.Duration
	MaxWaitTime     time.Duration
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
		pollCfg: PollConfig{
			InitialInterval: cfg.PollInitialInterval,
			MaxInterval:     cfg.PollMaxInterval,
			MaxWaitTime:     cfg.PollMaxWaitTime,
		},
		log: log.With().Str("component", "pipeline-client").Logger(),
	}
}

// WithRequestTimeout returns a copy of the client whose requests may each run
// for d instead of REQUEST_TIMEOUT: for an endpoint that answers only when its
// work is done (the news feed), so a slow run isn't cancelled and retried while
// the first is still going. Retries, auth and logging are the same.
func (c *Client) WithRequestTimeout(d time.Duration) *Client {
	cp := *c
	cp.httpClient = &http.Client{Timeout: d}
	return &cp
}

// WithTarget returns a copy of the client that sends to another service
// (baseURL, with token as its bearer): the features service for the engine's
// reruns. Timeouts, retries and logging are the same.
func (c *Client) WithTarget(baseURL, token string) *Client {
	cp := *c
	cp.baseURL = strings.TrimRight(baseURL, "/")
	cp.authToken = token
	return &cp
}

// BaseURL is the service this client sends to.
func (c *Client) BaseURL() string { return c.baseURL }

// RequestTimeout is how long each request may run.
func (c *Client) RequestTimeout() time.Duration { return c.httpClient.Timeout }

// Quiet reads a live-stats answer ({"data": {"quiet": true, ...}}): the
// data-platform says no game is on, so the run read nothing and the next can
// wait. Any other body, or one that isn't that JSON, is not quiet.
func Quiet(body string) bool {
	var env struct {
		Data struct {
			Quiet bool `json:"quiet"`
		} `json:"data"`
	}
	return json.Unmarshal([]byte(body), &env) == nil && env.Data.Quiet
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

// RestUntil reads when an endpoint says it next has something to do
// ({"data": {"rest_until": "2026-12-22T08:00:00Z"}}): zero when it says nothing
// of it, or the body isn't that JSON.
func RestUntil(body string) time.Time {
	var env struct {
		Data struct {
			RestUntil time.Time `json:"rest_until"`
		} `json:"data"`
	}
	if json.Unmarshal([]byte(body), &env) != nil {
		return time.Time{}
	}
	return env.Data.RestUntil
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
	JobID        string
	StatusCode   int
	ResponseBody string
	Attempts     int
	Duration     time.Duration
	Error        error
	JobDetails   *JobStatus
}

// JobStatus represents the status of a pipeline job from the API.
type JobStatus struct {
	JobID              string                    `json:"job_id"`
	Status             string                    `json:"status"`
	CreatedAt          string                    `json:"created_at"`
	StartedAt          string                    `json:"started_at,omitempty"`
	CompletedAt        string                    `json:"completed_at,omitempty"`
	DurationSeconds    float64                   `json:"duration_seconds,omitempty"`
	PipelinesTotal     int                       `json:"pipelines_total"`
	PipelinesCompleted int                       `json:"pipelines_completed"`
	PipelinesFailed    int                       `json:"pipelines_failed"`
	CurrentPipeline    string                    `json:"current_pipeline,omitempty"`
	Results            map[string]PipelineResult `json:"results,omitempty"`
	Error              string                    `json:"error,omitempty"`
}

// PipelineResult represents the result of a single pipeline.
type PipelineResult struct {
	PipelineName     string  `json:"pipeline_name"`
	Status           string  `json:"status"`
	Message          string  `json:"message"`
	DurationSeconds  float64 `json:"duration_seconds,omitempty"`
	RecordsProcessed int     `json:"records_processed,omitempty"`
	Error            string  `json:"error,omitempty"`
}

// jobCreatedResponse is the response from POST /pipelines/all
type jobCreatedResponse struct {
	Status  string `json:"status"`
	Message string `json:"message"`
	Data    struct {
		JobID          string `json:"job_id"`
		Status         string `json:"status"`
		CreatedAt      string `json:"created_at"`
		PipelinesTotal int    `json:"pipelines_total"`
	} `json:"data"`
}

// jobStatusResponse is the response from GET /pipelines/jobs/{job_id}
type jobStatusResponse struct {
	Status  string    `json:"status"`
	Message string    `json:"message"`
	Data    JobStatus `json:"data"`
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

// TriggerEndpoint POSTs to a custom endpoint path and returns immediately.
// Use this for fire-and-forget triggers like alert mode.
//
// A non-empty correlationID is sent as X-Correlation-ID and attached to every
// log line of this call, retries included, so the request can be found in the
// data-platform's http_request logs.
func (c *Client) TriggerEndpoint(ctx context.Context, endpoint, correlationID string) TriggerResult {
	return c.PostEndpoint(ctx, endpoint, correlationID, nil)
}

// PostEndpoint is TriggerEndpoint with a JSON request body (nil = none, as
// TriggerEndpoint sends): an event run sends the events that started it. The
// body is sent again on each retry.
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

// FetchEndpoint GETs a custom endpoint path and returns the response body.
// Use this for read-only data fetches like the schedule endpoint.
func (c *Client) FetchEndpoint(ctx context.Context, endpoint string) TriggerResult {
	startTime := time.Now()
	url := c.baseURL + endpoint

	c.log.Info().
		Str("url", url).
		Msg("fetching endpoint")

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return TriggerResult{
			Duration: time.Since(startTime),
			Error:    fmt.Errorf("failed to create request: %w", err),
		}
	}

	req.Header.Set("Authorization", "Bearer "+c.authToken)

	result := retry.Do(ctx, c.httpClient, req, c.retryCfg, c.log)

	triggerResult := TriggerResult{
		Attempts: result.Attempts,
		Duration: time.Since(startTime),
	}

	if result.FinalError != nil {
		triggerResult.Error = fmt.Errorf("failed to fetch endpoint: %w", result.FinalError)
		c.log.Error().
			Err(triggerResult.Error).
			Str("endpoint", endpoint).
			Int("attempts", result.Attempts).
			Dur("duration", triggerResult.Duration).
			Msg("failed to fetch endpoint")
		return triggerResult
	}

	if result.Response != nil {
		triggerResult.StatusCode = result.Response.StatusCode
		bodyBytes, readErr := io.ReadAll(result.Response.Body)
		result.Response.Body.Close()
		if readErr != nil {
			triggerResult.Error = fmt.Errorf("failed to read fetch response body: %w", readErr)
			c.log.Error().
				Err(triggerResult.Error).
				Str("endpoint", endpoint).
				Int("status_code", triggerResult.StatusCode).
				Msg("failed to read fetch response")
			return triggerResult
		}
		triggerResult.ResponseBody = string(bodyBytes)
	} else {
		triggerResult.Error = fmt.Errorf("no response received from endpoint")
		return triggerResult
	}

	if triggerResult.StatusCode < 200 || triggerResult.StatusCode >= 300 {
		bodySnippet := truncateForLog(triggerResult.ResponseBody, endpointErrorBodyMaxLen)
		triggerResult.Error = fmt.Errorf(
			"endpoint returned status %d: %s",
			triggerResult.StatusCode,
			bodySnippet,
		)
		c.log.Error().
			Err(triggerResult.Error).
			Str("endpoint", endpoint).
			Int("status_code", triggerResult.StatusCode).
			Msg("fetch returned non-success status")
		return triggerResult
	}

	triggerResult.Success = true
	c.log.Info().
		Str("endpoint", endpoint).
		Int("attempts", result.Attempts).
		Int("status_code", triggerResult.StatusCode).
		Dur("duration", triggerResult.Duration).
		Msg("endpoint fetched successfully")

	return triggerResult
}

// TriggerAll starts a pipeline job at the given endpoint and polls until completion.
func (c *Client) TriggerAll(ctx context.Context, endpoint string) TriggerResult {
	startTime := time.Now()

	// Step 1: Start the job
	jobID, attempts, err := c.startJob(ctx, endpoint)
	if err != nil {
		return TriggerResult{
			Attempts: attempts,
			Duration: time.Since(startTime),
			Error:    err,
		}
	}

	c.log.Info().
		Str("job_id", jobID).
		Int("attempts", attempts).
		Msg("pipeline job started, polling for completion")

	// Step 2: Poll for completion
	jobStatus, err := c.pollJobCompletion(ctx, jobID)

	result := TriggerResult{
		JobID:      jobID,
		Attempts:   attempts,
		Duration:   time.Since(startTime),
		JobDetails: jobStatus,
	}

	if err != nil {
		result.Error = err
		c.log.Error().
			Err(err).
			Str("job_id", jobID).
			Dur("duration", result.Duration).
			Msg("pipeline job polling failed")
		return result
	}

	if jobStatus != nil {
		result.Success = jobStatus.Status == "completed" && jobStatus.PipelinesFailed == 0

		if result.Success {
			c.log.Info().
				Str("job_id", jobID).
				Int("pipelines_completed", jobStatus.PipelinesCompleted).
				Float64("job_duration_seconds", jobStatus.DurationSeconds).
				Dur("total_duration", result.Duration).
				Msg("all pipelines completed successfully")
		} else {
			c.log.Error().
				Str("job_id", jobID).
				Str("job_status", jobStatus.Status).
				Int("pipelines_failed", jobStatus.PipelinesFailed).
				Int("pipelines_completed", jobStatus.PipelinesCompleted).
				Str("error", jobStatus.Error).
				Msg("pipeline job failed")
		}
	}

	return result
}

// startJob initiates a new pipeline job and returns the job ID.
func (c *Client) startJob(ctx context.Context, endpoint string) (string, int, error) {
	url := c.baseURL + endpoint

	c.log.Info().
		Str("url", url).
		Msg("starting pipeline job")

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, nil)
	if err != nil {
		return "", 0, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.authToken)

	result := retry.Do(ctx, c.httpClient, req, c.retryCfg, c.log)

	if result.FinalError != nil {
		return "", result.Attempts, fmt.Errorf("failed to start job: %w", result.FinalError)
	}

	if result.Response == nil {
		return "", result.Attempts, fmt.Errorf("no response received")
	}
	defer result.Response.Body.Close()

	body, err := io.ReadAll(result.Response.Body)
	if err != nil {
		return "", result.Attempts, fmt.Errorf("failed to read response: %w", err)
	}

	if result.Response.StatusCode < 200 || result.Response.StatusCode >= 300 {
		return "", result.Attempts, fmt.Errorf("unexpected status %d: %s", result.Response.StatusCode, string(body))
	}

	var resp jobCreatedResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", result.Attempts, fmt.Errorf("failed to parse response: %w", err)
	}

	if resp.Data.JobID == "" {
		return "", result.Attempts, fmt.Errorf("no job ID in response")
	}

	return resp.Data.JobID, result.Attempts, nil
}

// pollJobCompletion polls the job status endpoint until the job completes or times out.
func (c *Client) pollJobCompletion(ctx context.Context, jobID string) (*JobStatus, error) {
	url := c.baseURL + "/v1/internal/pipelines/jobs/" + jobID

	interval := c.pollCfg.InitialInterval
	deadline := time.Now().Add(c.pollCfg.MaxWaitTime)

	for {
		// Check if we've exceeded the deadline
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("polling timeout after %v", c.pollCfg.MaxWaitTime)
		}

		// Check context cancellation
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}

		// Fetch job status
		status, err := c.fetchJobStatus(ctx, url)
		if err != nil {
			c.log.Warn().
				Err(err).
				Str("job_id", jobID).
				Msg("failed to fetch job status, will retry")
		} else {
			c.log.Debug().
				Str("job_id", jobID).
				Str("status", status.Status).
				Int("completed", status.PipelinesCompleted).
				Int("total", status.PipelinesTotal).
				Str("current", status.CurrentPipeline).
				Msg("job status update")

			// Check if job is done
			if status.Status == "completed" || status.Status == "failed" {
				return status, nil
			}
		}

		// Wait before next poll
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(interval):
		}

		// Increase interval with backoff (cap at max)
		interval = time.Duration(float64(interval) * 1.5)
		if interval > c.pollCfg.MaxInterval {
			interval = c.pollCfg.MaxInterval
		}
	}
}

// fetchJobStatus fetches the current status of a job.
func (c *Client) fetchJobStatus(ctx context.Context, url string) (*JobStatus, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+c.authToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	if resp.StatusCode == 404 {
		return nil, fmt.Errorf("job not found")
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("unexpected status %d: %s", resp.StatusCode, string(body))
	}

	var statusResp jobStatusResponse
	if err := json.Unmarshal(body, &statusResp); err != nil {
		return nil, fmt.Errorf("failed to parse response: %w", err)
	}

	return &statusResp.Data, nil
}
