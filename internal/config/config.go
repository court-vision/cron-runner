package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"time"
)

// Config holds all configuration for the clock service (cmd/clock).
// Job-specific settings (endpoints, loop intervals, etc.) are hardcoded in
// internal/jobs/registry.go — only global service settings live here.
type Config struct {
	// The data platform: every pipeline job posts to it, and every run is
	// reported to it. (Named BACKEND_URL until 2026-12.)
	DataPlatformURL string
	PipelineAuth    string

	// DatabaseURL is Postgres, for the events listener (LISTEN cv_events and
	// ops.events). Optional: without it the clock runs its schedules only, and
	// jobs that also take events run on their clock ticks alone. Not used once no job
	// takes events (SourcesInFlows).
	DatabaseURL string

	// The features service (the pricing engine), for the engine-rerun event
	// job. The same names the backend uses. Optional: without the URL the job is
	// not registered and its events wait in ops.events (deleted after 14 days).
	FeaturesURL   string
	FeaturesToken string

	// The backend API, for the jobs that call it: the scheduled pickups, Dime's
	// check-ins, asks and events, the late-scratch swap and the question
	// retention sweep. The data platform's name for it, BACKEND_INTERNAL_URL, and
	// the same pipeline token.
	// Optional: without it those jobs are not registered (their events wait in
	// ops.events), and nothing makes the pickups or starts Dime's turns.
	APIURL string

	// The live wire (cmd/live-wire), which streams live stats and plays to
	// browsers: each live-stats answer's sheet is sent to it, and what each read
	// of the plays changed. Optional: without both the URL and the token they
	// go nowhere (the plays are still read, and kept).
	LiveWireURL   string
	LiveWireToken string

	// RestateIngressURL is Restate's ingress, through which the clock reaches the
	// durable flows (internal/flows). Set, the game nights are theirs: the clock tells
	// the night's object where the night stands and pokes the engine's, and doesn't
	// register the jobs that did that work (internal/jobs, Targets.Flows). Unset, it runs
	// those jobs itself. So this one variable is the move to the flows and the way back.
	RestateIngressURL string

	// SourcesInFlows (SOURCES_IN_FLOWS, with RestateIngressURL): the outside sources are the
	// flows' too. The clock then runs live-stats and sends a beat for each source, and no
	// job here takes an event, so it has no use for DatabaseURL.
	SourcesInFlows bool

	// HeartbeatURL is an outside uptime monitor's heartbeat (Better Stack,
	// Healthchecks): pinged after job successes, at most once a minute, so the
	// monitor tells the owner when the clock stops. Optional: unset, off.
	HeartbeatURL string

	// Retry settings (used by pipeline client for all requests)
	MaxRetries     int
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
	BackoffFactor  float64

	// HTTP client settings
	RequestTimeout time.Duration

	// Job polling settings (used by PollTask via pipeline client)
	PollInitialInterval time.Duration
	PollMaxInterval     time.Duration
	PollMaxWaitTime     time.Duration

	// HTTP server. HTTP_PORT, else PORT (Railway injects it and points its
	// healthcheck at it), else 8082.
	HTTPPort string

	// Graceful shutdown drain window
	DrainTimeout time.Duration

	// Logging
	LogLevel string
	LogJSON  bool
}

// Load reads configuration from environment variables with sensible defaults.
func Load() (*Config, error) {
	cfg := &Config{
		DataPlatformURL:     getEnvOrDefault("DATA_PLATFORM_URL", "https://data.courtvision.dev"),
		PipelineAuth:        os.Getenv("PIPELINE_API_TOKEN"),
		DatabaseURL:         os.Getenv("DATABASE_URL"),
		FeaturesURL:         os.Getenv("FEATURES_SERVER_ENDPOINT"),
		FeaturesToken:       os.Getenv("FEATURES_TOKEN"),
		APIURL:              os.Getenv("BACKEND_INTERNAL_URL"),
		LiveWireURL:         os.Getenv("LIVE_WIRE_URL"),
		LiveWireToken:       os.Getenv("LIVE_WIRE_TOKEN"),
		RestateIngressURL:   os.Getenv("RESTATE_INGRESS_URL"),
		HeartbeatURL:        os.Getenv("HEARTBEAT_URL"),
		MaxRetries:          getEnvIntOrDefault("MAX_RETRIES", 3),
		InitialBackoff:      getEnvDurationOrDefault("INITIAL_BACKOFF", 2*time.Second),
		MaxBackoff:          getEnvDurationOrDefault("MAX_BACKOFF", 30*time.Second),
		BackoffFactor:       getEnvFloatOrDefault("BACKOFF_FACTOR", 2.0),
		RequestTimeout:      getEnvDurationOrDefault("REQUEST_TIMEOUT", 30*time.Second),
		PollInitialInterval: getEnvDurationOrDefault("POLL_INITIAL_INTERVAL", 5*time.Second),
		PollMaxInterval:     getEnvDurationOrDefault("POLL_MAX_INTERVAL", 30*time.Second),
		PollMaxWaitTime:     getEnvDurationOrDefault("POLL_MAX_WAIT_TIME", 15*time.Minute),
		HTTPPort:            getEnvOrDefault("HTTP_PORT", getEnvOrDefault("PORT", "8082")),
		DrainTimeout:        getEnvDurationOrDefault("DRAIN_TIMEOUT", 30*time.Second),
		LogLevel:            getEnvOrDefault("LOG_LEVEL", "info"),
		LogJSON:             getEnvBoolOrDefault("LOG_JSON", true),
	}

	// Not true or false is a mistake, not a no: the clock would go on as it was, unnoticed.
	if raw := os.Getenv("SOURCES_IN_FLOWS"); raw != "" {
		on, err := strconv.ParseBool(raw)
		if err != nil {
			return nil, fmt.Errorf("SOURCES_IN_FLOWS is not true or false: %q", raw)
		}
		cfg.SourcesInFlows = on
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	return cfg, nil
}

// Validate checks that required configuration is present.
func (c *Config) Validate() error {
	if c.DataPlatformURL == "" {
		return errors.New("DATA_PLATFORM_URL environment variable is required")
	}
	if c.PipelineAuth == "" {
		return errors.New("PIPELINE_API_TOKEN environment variable is required")
	}
	// A mistake here would leave the night's work to nobody, so the clock doesn't start on one.
	if c.RestateIngressURL != "" {
		if u, err := url.Parse(c.RestateIngressURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("RESTATE_INGRESS_URL is not an http(s) URL: %q", c.RestateIngressURL)
		}
	}
	if c.SourcesInFlows && c.RestateIngressURL == "" {
		return errors.New("SOURCES_IN_FLOWS needs RESTATE_INGRESS_URL: the beats have nowhere to go without it")
	}
	return nil
}

func getEnvOrDefault(key, defaultVal string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return defaultVal
}

func getEnvIntOrDefault(key string, defaultVal int) int {
	if val := os.Getenv(key); val != "" {
		if i, err := strconv.Atoi(val); err == nil {
			return i
		}
	}
	return defaultVal
}

func getEnvFloatOrDefault(key string, defaultVal float64) float64 {
	if val := os.Getenv(key); val != "" {
		if f, err := strconv.ParseFloat(val, 64); err == nil {
			return f
		}
	}
	return defaultVal
}

func getEnvDurationOrDefault(key string, defaultVal time.Duration) time.Duration {
	if val := os.Getenv(key); val != "" {
		if d, err := time.ParseDuration(val); err == nil {
			return d
		}
	}
	return defaultVal
}

func getEnvBoolOrDefault(key string, defaultVal bool) bool {
	if val := os.Getenv(key); val != "" {
		if b, err := strconv.ParseBool(val); err == nil {
			return b
		}
	}
	return defaultVal
}
