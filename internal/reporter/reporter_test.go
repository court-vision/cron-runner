package reporter

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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
	monitor := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			t.Errorf("heartbeat method = %s, want GET", req.Method)
		}
		beats.Add(1)
	}))
	t.Cleanup(monitor.Close)

	status := http.StatusCreated
	r := newTestReporter(t, func(w http.ResponseWriter, req *http.Request) { w.WriteHeader(status) })
	r.client = monitor.Client() // trusts the monitor's certificate; plain http to the data-platform still works
	success := sampleReport()
	success.Result = "success"
	success.FromClock = true

	r.send(success) // heartbeat off: nothing
	if got := beats.Load(); got != 0 {
		t.Fatalf("beats with no URL = %d, want 0", got)
	}

	if err := r.SetHeartbeat(monitor.URL + "/ping/secret"); err != nil {
		t.Fatalf("SetHeartbeat(https) = %v", err)
	}
	r.send(sampleReport()) // a failure report
	if got := beats.Load(); got != 0 {
		t.Fatalf("beats after a failure report = %d, want 0", got)
	}

	fromEvents := success
	fromEvents.FromClock = false
	r.send(fromEvents) // an event run: the listener alone must not keep the monitor quiet
	if got := beats.Load(); got != 0 {
		t.Fatalf("beats after an event run = %d, want 0", got)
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

	r.Beat() // a beat the flows took: a clock ran, and its work is reported there
	for range 200 {
		if beats.Load() == 3 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("beats after Beat = %d, want 3", beats.Load())
}

// TestHeartbeatNeedsHTTPS: the URL is the monitor's credential, so anything but
// https leaves the heartbeat off.
func TestHeartbeatNeedsHTTPS(t *testing.T) {
	for _, raw := range []string{"http://uptime.example/ping/secret", "uptime.example/ping", "https://", "::"} {
		r := New("http://dp.invalid", "t", zerolog.New(io.Discard))
		if err := r.SetHeartbeat(raw); err == nil {
			t.Errorf("SetHeartbeat(%q) = nil, want an error", raw)
		}
		if r.heartbeatURL != "" {
			t.Errorf("SetHeartbeat(%q) turned the heartbeat on", raw)
		}
	}
}

// TestHeartbeatRefusesARedirectToHTTP and never logs the URL: a redirect off
// https is not followed, and the failure names the monitor's host only.
func TestHeartbeatRefusesARedirectToHTTP(t *testing.T) {
	var plain atomic.Int32
	insecure := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) { plain.Add(1) }))
	t.Cleanup(insecure.Close)
	monitor := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, insecure.URL+"/ping/secret", http.StatusFound)
	}))
	t.Cleanup(monitor.Close)

	var logs bytes.Buffer
	r := newTestReporter(t, func(w http.ResponseWriter, req *http.Request) { w.WriteHeader(http.StatusCreated) })
	r.log = zerolog.New(&logs)
	r.client = monitor.Client()
	if err := r.SetHeartbeat(monitor.URL + "/ping/secret"); err != nil {
		t.Fatal(err)
	}
	success := sampleReport()
	success.Result = "success"
	success.FromClock = true
	r.send(success)

	if got := plain.Load(); got != 0 {
		t.Fatalf("plain-http pings = %d, want 0", got)
	}
	out := logs.String()
	if !strings.Contains(out, "heartbeat_failed") || strings.Contains(out, "secret") {
		t.Fatalf("log = %q: want heartbeat_failed without the URL's path", out)
	}
}

// TestHeartbeatFailureIsQuiet: a monitor that is down never blocks or fails a
// report, and its log line carries no part of the URL but the host.
func TestHeartbeatFailureIsQuiet(t *testing.T) {
	var logs bytes.Buffer
	r := newTestReporter(t, func(w http.ResponseWriter, req *http.Request) { w.WriteHeader(http.StatusCreated) })
	r.log = zerolog.New(&logs)
	if err := r.SetHeartbeat("https://127.0.0.1:1/ping/secret?token=secret"); err != nil {
		t.Fatal(err)
	}
	success := sampleReport()
	success.Result = "success"
	success.FromClock = true
	r.send(success) // returns; the failed ping is only logged

	out := logs.String()
	if !strings.Contains(out, "heartbeat_failed") || !strings.Contains(out, "127.0.0.1:1") || strings.Contains(out, "secret") {
		t.Fatalf("log = %q: want heartbeat_failed naming the host only", out)
	}
}

// TestHeartbeatNeverLogsAMalformedRedirect: Go quotes a Location header it
// can't parse in its error, and a monitor's redirect may repeat the URL's
// secret part; the log line must not carry it.
func TestHeartbeatNeverLogsAMalformedRedirect(t *testing.T) {
	monitor := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Location", "https://uptime.example/ping/secret%zz?token=secret")
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(monitor.Close)

	var logs bytes.Buffer
	r := newTestReporter(t, func(w http.ResponseWriter, req *http.Request) { w.WriteHeader(http.StatusCreated) })
	r.log = zerolog.New(&logs)
	r.client = monitor.Client()
	if err := r.SetHeartbeat(monitor.URL + "/ping/secret"); err != nil {
		t.Fatal(err)
	}
	success := sampleReport()
	success.Result = "success"
	success.FromClock = true
	r.send(success)

	out := logs.String()
	if !strings.Contains(out, "heartbeat_failed") || strings.Contains(out, "secret") {
		t.Fatalf("log = %q: want heartbeat_failed without the redirect's text", out)
	}
}
