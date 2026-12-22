package pipeline

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"gofer/internal/config"

	"github.com/rs/zerolog"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func newTestClient(baseURL string, transport http.RoundTripper) *Client {
	cfg := &config.Config{
		DataPlatformURL:     baseURL,
		PipelineAuth:        "test-token",
		MaxRetries:          0,
		InitialBackoff:      time.Millisecond,
		MaxBackoff:          time.Millisecond,
		BackoffFactor:       1,
		RequestTimeout:      time.Second,
		PollInitialInterval: time.Millisecond,
		PollMaxInterval:     time.Millisecond,
		PollMaxWaitTime:     time.Second,
		LogLevel:            "info",
		LogJSON:             true,
	}

	client := NewClient(cfg, zerolog.New(io.Discard))
	client.httpClient.Transport = transport
	return client
}

func TestTriggerEndpointSuccess200(t *testing.T) {
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("ok")),
			Header:     make(http.Header),
		}, nil
	})

	client := newTestClient("http://example.test", transport)
	result := client.TriggerEndpoint(context.Background(), "/test", "")

	if !result.Success {
		t.Fatalf("expected success true, got false with error: %v", result.Error)
	}
	if result.Error != nil {
		t.Fatalf("expected nil error, got: %v", result.Error)
	}
	if result.StatusCode != http.StatusOK {
		t.Fatalf("expected status 200, got %d", result.StatusCode)
	}
	if result.ResponseBody != "ok" {
		t.Fatalf("expected response body %q, got %q", "ok", result.ResponseBody)
	}
}

func TestTriggerEndpointFailure500(t *testing.T) {
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusInternalServerError,
			Body:       io.NopCloser(strings.NewReader("boom")),
			Header:     make(http.Header),
		}, nil
	})

	client := newTestClient("http://example.test", transport)
	result := client.TriggerEndpoint(context.Background(), "/test", "")

	if result.Success {
		t.Fatalf("expected success false, got true")
	}
	if result.Error == nil {
		t.Fatalf("expected non-nil error")
	}
	if result.StatusCode != http.StatusInternalServerError {
		t.Fatalf("expected status 500, got %d", result.StatusCode)
	}
	if result.ResponseBody != "boom" {
		t.Fatalf("expected response body %q, got %q", "boom", result.ResponseBody)
	}
}

func TestTriggerEndpointFailure404(t *testing.T) {
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Body:       io.NopCloser(strings.NewReader("missing")),
			Header:     make(http.Header),
		}, nil
	})

	client := newTestClient("http://example.test", transport)
	result := client.TriggerEndpoint(context.Background(), "/test", "")

	if result.Success {
		t.Fatalf("expected success false, got true")
	}
	if result.Error == nil {
		t.Fatalf("expected non-nil error")
	}
	if result.StatusCode != http.StatusNotFound {
		t.Fatalf("expected status 404, got %d", result.StatusCode)
	}
	if result.ResponseBody != "missing" {
		t.Fatalf("expected response body %q, got %q", "missing", result.ResponseBody)
	}
}

func TestTriggerEndpointCorrelationHeader(t *testing.T) {
	var got []string
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		got = append(got, req.Header.Get(CorrelationHeader))
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("ok")),
			Header:     make(http.Header),
		}, nil
	})

	client := newTestClient("http://example.test", transport)
	client.TriggerEndpoint(context.Background(), "/test", "cid-123")
	client.TriggerEndpoint(context.Background(), "/test", "")

	if len(got) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(got))
	}
	if got[0] != "cid-123" {
		t.Errorf("expected %s %q on the request, got %q", CorrelationHeader, "cid-123", got[0])
	}
	if got[1] != "" {
		t.Errorf("expected no %s header when the id is empty, got %q", CorrelationHeader, got[1])
	}
}

// TestQuiet: only a live-stats answer whose data says quiet is; a run that
// read box scores, another envelope, or a body that isn't JSON is not.
func TestNewPrices(t *testing.T) {
	cases := map[string]bool{
		`{"refreshed":{"outcome":"rerun","players":3,"teams":[],"as_of":"2026-12-22"},"state":{"version":9}}`: true,
		`{"refreshed":{"outcome":"morning","matched":true}}`:                                                  true,
		`{"refreshed":{"outcome":"unchanged"}}`:                                                               false,
		`{"refreshed":{"outcome":"no_snapshot"}}`:                                                             false,
		`{"skipped":"engine off","events":0}`:                                                                 false,
		`not json`:                                                                                            false,
	}
	for body, want := range cases {
		if got := NewPrices(body); got != want {
			t.Errorf("NewPrices(%q) = %v, want %v", body, got, want)
		}
	}
}

func TestRestUntil(t *testing.T) {
	at := time.Date(2026, time.December, 22, 8, 0, 0, 0, time.UTC)
	cases := map[string]time.Time{
		`{"status":"success","data":{"kept":0,"rest_until":"2026-12-22T08:00:00Z"}}`: at,
		`{"status":"success","data":{"kept":4,"rest_until":null}}`:                   {},
		`{"status":"success","data":{"kept":4,"rest_until":"tomorrow"}}`:             {},
		`{}`:       {},
		`not json`: {},
	}
	for body, want := range cases {
		if got := RestUntil(body); !got.Equal(want) {
			t.Errorf("RestUntil(%q) = %v, want %v", body, got, want)
		}
	}
}

func TestQuiet(t *testing.T) {
	cases := map[string]bool{
		`{"status":"success","message":"Games haven't started yet.","data":{"status":"skipped","quiet":true}}`: true,
		`{"status":"success","message":"ok","data":{"status":"success","quiet":false,"sheet":{}}}`:             false,
		`{"status":"success","message":"ok","data":{"status":"skipped"}}`:                                      false,
		`{"status":"success","quiet":true}`:                                                                    false,
		`not json`:                                                                                             false,
		``:                                                                                                     false,
	}
	for body, want := range cases {
		if got := Quiet(body); got != want {
			t.Errorf("Quiet(%q) = %v, want %v", body, got, want)
		}
	}
}
