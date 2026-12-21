package flows

// The Pickup object end to end: a real Restate server calls this package's
// handlers, which call a fake backend (fakebackend_test.go). Restate's server
// comes from RESTATE_SERVER_BIN (CI unpacks the npm package
// @restatedev/restate-server-linux-x64); without it this test is skipped.
// Times are a few seconds out, so it waits a little.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/restatedev/sdk-go/server"
	"github.com/rs/zerolog"
)

const (
	ingress   = "http://127.0.0.1:8080"
	admin     = "http://127.0.0.1:9070"
	flowsAddr = "127.0.0.1:19080"
)

func TestPickupEndToEnd(t *testing.T) {
	bin := os.Getenv("RESTATE_SERVER_BIN")
	if bin == "" {
		t.Skip("no restate-server binary (set RESTATE_SERVER_BIN)")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	fake := newFakeBackend("test-token")
	backend := httptest.NewServer(fake)
	defer backend.Close()

	base := t.TempDir()
	logFile, _ := os.Create(filepath.Join(base, "restate.log"))
	cmd := exec.CommandContext(ctx, bin, "--no-logo")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + base, "RESTATE_BASE_DIR=" + base,
		"RESTATE_NODE_NAME=test", "RESTATE_BIND_IP=127.0.0.1", "RESTATE_DEFAULT_NUM_PARTITIONS=2",
		"RESTATE_ROCKSDB_TOTAL_MEMORY_SIZE=128 MiB", "RESTATE_DISABLE_TELEMETRY=true"}
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cancel()
		_ = cmd.Wait()
		if t.Failed() {
			raw, _ := os.ReadFile(logFile.Name())
			t.Logf("restate log (tail):\n%s", raw[max(0, len(raw)-4000):])
		}
	}()

	pickup := Pickup{Backend: NewBackend(backend.URL, "test-token"),
		AttemptFor: time.Second, RetryFirst: 2 * time.Second, RetryMax: 4 * time.Second}
	handler, err := server.NewRestate().Bind(pickup.Definition()).Handler()
	if err != nil {
		t.Fatal(err)
	}
	srv := HTTPServer(flowsAddr, handler) // as cmd/flows serves it
	go func() { _ = srv.ListenAndServe() }()
	defer srv.Close()
	if !(Register{AdminURL: admin, SelfURL: "http://" + flowsAddr, Log: zerolog.Nop(),
		Want:  map[string][]string{PickupName: {"schedule", "cancel", "fire"}},
		First: 500 * time.Millisecond, Every: 500 * time.Millisecond, Attempts: 60}).Run(ctx) {
		t.Fatal("flows never registered with Restate")
	}
	next := time.Now().Unix() % 100000 * 10
	newID := func() string { next++; return fmt.Sprint(next) }

	t.Run("stored then made at its time, with a retry", func(t *testing.T) {
		id := newID()
		fake.script(id, "defer:1", "settle:executed")
		a := call(t, id, "schedule", scheduleCmd(1, 2*time.Second), "schedule-"+id)
		if a.Outcome != Stored || a.Pickup["status"] != "pending" {
			t.Fatalf("schedule = %+v", a)
		}
		if got := fake.callsFor(id); !reflect.DeepEqual(got, []string{"write"}) {
			t.Fatalf("the write is done before the call returns: %v", got)
		}
		waitUntil(t, "a timer held", func() bool { return hasTimer(t, id) })
		waitUntil(t, "the pickup made", func() bool { return fake.status(id) == "executed" })
		if got := fake.callsFor(id); !reflect.DeepEqual(got, []string{"write", "attempt", "attempt"}) {
			t.Fatalf("due once, deferred once, made: %v", got)
		}
		waitUntil(t, "the object cleared", func() bool { return len(objectState(t, id)) == 0 })
	})

	t.Run("cancel stops the timer", func(t *testing.T) {
		id := newID()
		call(t, id, "schedule", scheduleCmd(2, 2*time.Second), "")
		if a := call(t, id, "cancel", CancelPickup{TeamID: 2}, ""); a.Outcome != Cancelled {
			t.Fatalf("cancel = %+v", a)
		}
		waitUntil(t, "the object cleared", func() bool { return len(objectState(t, id)) == 0 })
		time.Sleep(3 * time.Second) // past its time: nothing fires
		if got := fake.callsFor(id); !reflect.DeepEqual(got, []string{"write", "cancel"}) {
			t.Fatalf("calls = %v", got)
		}
	})

	t.Run("another team's cancel changes nothing", func(t *testing.T) {
		id := newID()
		call(t, id, "schedule", scheduleCmd(3, 30*time.Second), "")
		waitUntil(t, "a timer held", func() bool { return hasTimer(t, id) })
		if a := call(t, id, "cancel", CancelPickup{TeamID: 99}, ""); a.Outcome != "not_found" {
			t.Fatalf("cancel = %+v", a)
		}
		time.Sleep(time.Second) // give a wrongly cleared state time to show in the SQL view
		if !hasTimer(t, id) {
			t.Fatal("the timer went")
		}
		call(t, id, "cancel", CancelPickup{TeamID: 3}, "")
	})

	t.Run("a duplicate is refused and not timed", func(t *testing.T) {
		first, second := newID(), newID()
		call(t, first, "schedule", scheduleCmd(4, 30*time.Second), "")
		a := call(t, second, "schedule", scheduleCmd(4, 30*time.Second), "")
		if a.Outcome != "duplicate" || a.Error["error_code"] != "SCHEDULED_PICKUP_DUPLICATE" {
			t.Fatalf("schedule = %+v", a)
		}
		if s := objectState(t, second); len(s) != 0 {
			t.Fatalf("state left: %v", s)
		}
		call(t, first, "cancel", CancelPickup{TeamID: 4}, "")
	})

	t.Run("the same command sent twice runs once", func(t *testing.T) {
		id := newID()
		cmd := scheduleCmd(5, 30*time.Second)
		one := call(t, id, "schedule", cmd, "schedule-"+id)
		two := call(t, id, "schedule", cmd, "schedule-"+id)
		if !reflect.DeepEqual(one, two) || !reflect.DeepEqual(fake.callsFor(id), []string{"write"}) {
			t.Fatalf("one=%+v two=%+v calls=%v", one, two, fake.callsFor(id))
		}
		call(t, id, "cancel", CancelPickup{TeamID: 5}, "")
	})

	t.Run("an attempt the backend refuses is tried again later", func(t *testing.T) {
		id := newID()
		fake.script(id, "refuse:401", "refuse:401", "refuse:401", "refuse:401", "settle:executed")
		call(t, id, "schedule", scheduleCmd(6, time.Second), "")
		waitUntil(t, "a missed attempt timed again", func() bool { return objectState(t, id)["missed"] != "" })
		waitUntil(t, "the pickup made", func() bool { return fake.status(id) == "executed" })
		waitUntil(t, "the object cleared", func() bool { return len(objectState(t, id)) == 0 })
	})

	t.Run("a cancel gets in between tries the backend refused", func(t *testing.T) {
		id := newID()
		refusals := make([]string, 100)
		for i := range refusals {
			refusals[i] = "refuse:503"
		}
		fake.script(id, refusals...)
		call(t, id, "schedule", scheduleCmd(7, time.Second), "")
		waitUntil(t, "a missed attempt timed again", func() bool { return objectState(t, id)["missed"] != "" })
		start := time.Now()
		if a := call(t, id, "cancel", CancelPickup{TeamID: 7}, ""); a.Outcome != Cancelled {
			t.Fatalf("cancel = %+v", a)
		}
		if waited := time.Since(start); waited > 5*time.Second {
			t.Fatalf("the cancel waited %s behind the retries", waited)
		}
		waitUntil(t, "the object cleared", func() bool { return len(objectState(t, id)) == 0 })
		tried := len(fake.callsFor(id))
		time.Sleep(5 * time.Second) // past the next try: nothing fires
		if got := fake.callsFor(id); len(got) != tried || got[len(got)-1] != "cancel" {
			t.Fatalf("calls after the cancel: %v", got)
		}
	})

	t.Run("fire is not reachable from outside", func(t *testing.T) {
		id := newID()
		resp, err := http.Post(ingress+"/Pickup/"+id+"/fire", "application/json", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode < 400 || len(fake.callsFor(id)) != 0 {
			t.Fatalf("status %d, calls %v", resp.StatusCode, fake.callsFor(id))
		}
	})
}

func call(t *testing.T, id, handler string, body any, key string) StepAnswer {
	t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, ingress+"/Pickup/"+id+"/"+handler, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("idempotency-key", key)
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s %s: %d %s", handler, id, resp.StatusCode, out)
	}
	var a StepAnswer
	if err := json.Unmarshal(out, &a); err != nil {
		t.Fatalf("%s: %s", err, out)
	}
	return a
}

// hasTimer says whether the Pickup object for id holds a timer.
func hasTimer(t *testing.T, id string) bool {
	_, ok := objectState(t, id)["timer"]
	return ok
}

// objectState is the Pickup object's state for id, read from Restate's SQL API. The SQL
// view can trail a finished command by a moment, so checks on it wait (waitUntil).
func objectState(t *testing.T, id string) map[string]string {
	t.Helper()
	q, _ := json.Marshal(map[string]string{"query": "SELECT key, value_utf8 FROM state WHERE service_name = 'Pickup' " +
		"AND service_key = '" + strings.ReplaceAll(id, "'", "") + "'"})
	req, _ := http.NewRequest(http.MethodPost, admin+"/query", bytes.NewReader(q))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Rows []struct {
			Key   string `json:"key"`
			Value string `json:"value_utf8"`
		} `json:"rows"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	state := map[string]string{}
	for _, r := range out.Rows {
		state[r.Key] = r.Value
	}
	return state
}

func waitUntil(t *testing.T, what string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}
