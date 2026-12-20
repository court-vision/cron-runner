package reporter

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func newTestReporter(t *testing.T, handler http.HandlerFunc) *Reporter {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	r := New(srv.URL, "test-token", zerolog.New(io.Discard))
	r.retryDelay = 0
	return r
}

func sampleReport() RunReport {
	now := time.Now().UTC()
	return RunReport{
		JobName:     "live-stats",
		TriggeredAt: now,
		CompletedAt: now,
		DurationMs:  12,
		Result:      "failure",
		Attempts:    1,
	}
}

// TestSendRetryPolicy: exactly one retry, and only on 5xx.
func TestSendRetryPolicy(t *testing.T) {
	cases := []struct {
		name      string
		statuses  []int // answered in order; the last one repeats
		wantCalls int32
	}{
		{"created first try", []int{http.StatusCreated}, 1},
		{"4xx is not retried", []int{http.StatusUnprocessableEntity}, 1},
		{"5xx then success", []int{http.StatusServiceUnavailable, http.StatusCreated}, 2},
		{"5xx twice gives up", []int{http.StatusInternalServerError}, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			r := newTestReporter(t, func(w http.ResponseWriter, req *http.Request) {
				i := int(calls.Add(1)) - 1
				if i >= len(tc.statuses) {
					i = len(tc.statuses) - 1
				}
				w.WriteHeader(tc.statuses[i])
			})
			r.send(sampleReport())
			if got := calls.Load(); got != tc.wantCalls {
				t.Errorf("sent %d requests, want %d", got, tc.wantCalls)
			}
		})
	}
}

// TestSendRetryResendsSamePayload: the retry carries the same report and auth.
func TestSendRetryResendsSamePayload(t *testing.T) {
	var calls atomic.Int32
	seen := make(chan RunReport, 2)
	r := newTestReporter(t, func(w http.ResponseWriter, req *http.Request) {
		if got := req.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Errorf("Authorization = %q", got)
		}
		var rep RunReport
		if err := json.NewDecoder(req.Body).Decode(&rep); err != nil {
			t.Errorf("decode body: %v", err)
		}
		seen <- rep
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusCreated)
	})

	want := sampleReport()
	r.send(want)
	if got := calls.Load(); got != 2 {
		t.Fatalf("sent %d requests, want 2", got)
	}
	for i := 0; i < 2; i++ {
		got := <-seen
		if got.JobName != want.JobName || got.Result != want.Result || got.Attempts != want.Attempts {
			t.Errorf("request %d carried %+v, want %+v", i+1, got, want)
		}
	}
}

func TestSendRetriesOnTransportError(t *testing.T) {
	r := New("http://example.test", "test-token", zerolog.New(io.Discard))
	r.retryDelay = 0

	calls := 0
	r.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("connection refused")
		}
		return &http.Response{
			StatusCode: http.StatusCreated,
			Body:       http.NoBody,
			Header:     make(http.Header),
		}, nil
	})

	r.send(sampleReport())
	if calls != 2 {
		t.Errorf("sent %d requests, want 2 (one retry after the transport error)", calls)
	}
}

// TestHeartbeat: a success report that reached the data-platform pings the
// heartbeat, at most once a heartbeatEvery; a failure report, a report the
// data-platform refused and an unset URL never ping.
func TestHeartbeat(t *testing.T) {
	var beats atomic.Int32
	monitor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			t.Errorf("heartbeat method = %s, want GET", req.Method)
		}
		beats.Add(1)
	}))
	t.Cleanup(monitor.Close)

	status := http.StatusCreated
	r := newTestReporter(t, func(w http.ResponseWriter, req *http.Request) { w.WriteHeader(status) })
	success := sampleReport()
	success.Result = "success"

	r.send(success) // heartbeat off: nothing
	if got := beats.Load(); got != 0 {
		t.Fatalf("beats with no URL = %d, want 0", got)
	}

	r.SetHeartbeat(monitor.URL)
	r.send(sampleReport()) // a failure report
	if got := beats.Load(); got != 0 {
		t.Fatalf("beats after a failure report = %d, want 0", got)
	}

	r.send(success)
	r.send(success) // inside the minute
	if got := beats.Load(); got != 1 {
		t.Fatalf("beats after two successes in a minute = %d, want 1", got)
	}

	r.heartbeatEvery = 0 // the minute has passed
	status = http.StatusUnprocessableEntity
	r.send(success) // the data-platform refused the report
	if got := beats.Load(); got != 1 {
		t.Fatalf("beats after a refused report = %d, want 1", got)
	}
	status = http.StatusCreated
	r.send(success)
	if got := beats.Load(); got != 2 {
		t.Fatalf("beats once the minute passed = %d, want 2", got)
	}
}

// TestHeartbeatFailureIsQuiet: a monitor that is down never blocks or fails a report.
func TestHeartbeatFailureIsQuiet(t *testing.T) {
	r := newTestReporter(t, func(w http.ResponseWriter, req *http.Request) { w.WriteHeader(http.StatusCreated) })
	r.SetHeartbeat("http://127.0.0.1:1/heartbeat")
	success := sampleReport()
	success.Result = "success"
	r.send(success) // returns; the failed ping is only logged
}
