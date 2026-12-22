package flows

// The Pickup object end to end: a real Restate server calls this package's
// handlers, which call a fake backend (fakebackend_test.go). Restate's server
// comes from RESTATE_SERVER_BIN (CI unpacks the npm package
// @restatedev/restate-server-linux-x64); without it this test is skipped.
// Times are a few seconds out, so it waits a little.

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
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

	"github.com/court-vision/cv-core/go/catalog"
	"github.com/mr-tron/base58"
	"github.com/restatedev/sdk-go/server"
	"github.com/rs/zerolog"
)

const (
	testToken = "test-token"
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

	fake := newFakeBackend(testToken)
	backend := httptest.NewServer(fake)
	defer backend.Close()

	base := t.TempDir()
	keyFile, identity := identityKey(t, base) // Restate signs with it, as in production
	logFile, _ := os.Create(filepath.Join(base, "restate.log"))
	cmd := exec.CommandContext(ctx, bin, "--no-logo")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + base, "RESTATE_BASE_DIR=" + base,
		"RESTATE_NODE_NAME=test", "RESTATE_BIND_IP=127.0.0.1", "RESTATE_DEFAULT_NUM_PARTITIONS=2",
		"RESTATE_ROCKSDB_TOTAL_MEMORY_SIZE=128 MiB", "RESTATE_DISABLE_TELEMETRY=true",
		"RESTATE_WORKER__INVOKER__REQUEST_IDENTITY_PRIVATE_KEY_PEM_FILE=" + keyFile}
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

	pickup := Pickup{Backend: NewBackend(backend.URL, testToken), RetryFirst: time.Second, RetryMax: 2 * time.Second}
	handler, err := server.NewRestate().Bind(pickup.Definition()).WithIdentityV1(identity).Handler()
	if err != nil {
		t.Fatal(err)
	}
	srv := HTTPServer(flowsAddr, handler) // as cmd/flows serves it
	go func() { _ = srv.ListenAndServe() }()
	defer srv.Close()
	if !(Register{AdminURL: admin, SelfURL: "http://" + flowsAddr, Log: zerolog.Nop(),
		Want:  map[string][]string{catalog.PickupObject: catalog.PickupHandlers},
		First: 500 * time.Millisecond, Every: 500 * time.Millisecond, Attempts: 60}).Run(ctx) {
		t.Fatal("flows never registered with Restate")
	}
	next := time.Now().Unix() % 100000 * 10
	newID := func() string { next++; return fmt.Sprint(next) }

	t.Run("stored then made at its time, with a retry", func(t *testing.T) {
		id := newID()
		fake.script(id, "defer:1", "settle:executed")
		a := call(t, id, "schedule", scheduleCmd(1, 2*time.Second), "schedule-"+id)
		if a.Outcome != catalog.PickupOutcomeStored || a.Pickup["status"] != "pending" {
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
		if a := call(t, id, "cancel", catalog.CancelPickup{TeamID: 2}, ""); a.Outcome != catalog.PickupOutcomeCancelled {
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
		if a := call(t, id, "cancel", catalog.CancelPickup{TeamID: 99}, ""); a.Outcome != catalog.PickupOutcomeNotFound {
			t.Fatalf("cancel = %+v", a)
		}
		time.Sleep(time.Second) // give a wrongly cleared state time to show in the SQL view
		if !hasTimer(t, id) {
			t.Fatal("the timer went")
		}
		call(t, id, "cancel", catalog.CancelPickup{TeamID: 3}, "")
	})

	t.Run("a duplicate is refused and not timed", func(t *testing.T) {
		first, second := newID(), newID()
		call(t, first, "schedule", scheduleCmd(4, 30*time.Second), "")
		a := call(t, second, "schedule", scheduleCmd(4, 30*time.Second), "")
		if a.Outcome != catalog.PickupOutcomeDuplicate || a.Error == nil || a.Error.ErrorCode != "SCHEDULED_PICKUP_DUPLICATE" {
			t.Fatalf("schedule = %+v", a)
		}
		if s := objectState(t, second); len(s) != 0 {
			t.Fatalf("state left: %v", s)
		}
		call(t, first, "cancel", catalog.CancelPickup{TeamID: 4}, "")
	})

	t.Run("the same command sent twice runs once", func(t *testing.T) {
		id := newID()
		cmd := scheduleCmd(5, 30*time.Second)
		one := call(t, id, "schedule", cmd, "schedule-"+id)
		two := call(t, id, "schedule", cmd, "schedule-"+id)
		if !reflect.DeepEqual(one, two) || !reflect.DeepEqual(fake.callsFor(id), []string{"write"}) {
			t.Fatalf("one=%+v two=%+v calls=%v", one, two, fake.callsFor(id))
		}
		call(t, id, "cancel", catalog.CancelPickup{TeamID: 5}, "")
	})

	t.Run("an attempt the backend refuses is tried again later", func(t *testing.T) {
		id := newID()
		fake.script(id, "refuse:401", "refuse:401", "refuse:401", "settle:executed")
		call(t, id, "schedule", scheduleCmd(6, time.Second), "")
		waitUntil(t, "a missed attempt timed again", func() bool { return objectState(t, id)["missed"] != "" })
		waitUntil(t, "the pickup made", func() bool { return fake.status(id) == "executed" })
		if got := fake.callsFor(id); !reflect.DeepEqual(got, []string{"write", "attempt", "attempt", "attempt", "attempt"}) {
			t.Fatalf("one call per try, none retried in place: %v", got)
		}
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
		if a := call(t, id, "cancel", catalog.CancelPickup{TeamID: 7}, ""); a.Outcome != catalog.PickupOutcomeCancelled {
			t.Fatalf("cancel = %+v", a)
		}
		if waited := time.Since(start); waited > 2*time.Second {
			t.Fatalf("the cancel waited %s behind the retries", waited)
		}
		waitUntil(t, "the object cleared", func() bool { return len(objectState(t, id)) == 0 })
		tried := len(fake.callsFor(id))
		time.Sleep(4 * time.Second) // past the next try: nothing fires
		if got := fake.callsFor(id); len(got) != tried || got[len(got)-1] != "cancel" {
			t.Fatalf("calls after the cancel: %v", got)
		}
	})

	t.Run("a call that doesn't come from Restate is refused", func(t *testing.T) {
		id := newID()
		raw, _ := json.Marshal(scheduleCmd(8, time.Minute))
		resp, err := http.Post("http://"+flowsAddr+"/invoke/Pickup/"+id+"/schedule", "application/json", bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized || len(fake.callsFor(id)) != 0 {
			t.Fatalf("status %d, calls %v", resp.StatusCode, fake.callsFor(id))
		}
	})

	t.Run("a command the backend didn't sign is refused", func(t *testing.T) {
		id := newID()
		raw, _ := json.Marshal(scheduleCmd(9, time.Minute))
		for _, signature := range []string{
			"",      // none
			"v1=00", // made up
			SignCommand("other", catalog.PickupObject, id, "schedule", raw),       // another key
			SignCommand(testToken, catalog.PickupObject, id+"1", "schedule", raw), // another pickup's
			SignCommand(testToken, catalog.PickupObject, id, "cancel", raw),       // another command's
		} {
			if status, out := send(t, id, "schedule", raw, "", signature); status == http.StatusOK {
				t.Fatalf("signature %q accepted: %s", signature, out)
			}
		}
		other, _ := json.Marshal(scheduleCmd(10, time.Minute)) // a signature for another body
		if status, _ := send(t, id, "schedule", raw, "", SignCommand(testToken, catalog.PickupObject, id, "schedule", other)); status == http.StatusOK {
			t.Fatal("a signature for another body accepted")
		}
		if got := fake.callsFor(id); len(got) != 0 {
			t.Fatalf("an unsigned command reached the backend: %v", got)
		}
		if s := objectState(t, id); len(s) != 0 {
			t.Fatalf("state left: %v", s)
		}
	})

	t.Run("a fire an operator cancels is marked stopped", func(t *testing.T) {
		id := newID()
		fake.script(id, "hold", "defer:1")
		call(t, id, "schedule", scheduleCmd(11, time.Second), "")
		var timer string
		waitUntil(t, "a timer held", func() bool { timer = strings.Trim(objectState(t, id)["timer"], `"`); return timer != "" })
		waitUntil(t, "the attempt running", func() bool { return fake.isHolding(id) })
		cancelInvocation(t, timer)
		time.Sleep(time.Second) // the cancel reaches the running fire before its call answers
		fake.letGo()
		waitUntil(t, "the fire marked stopped", func() bool { return objectState(t, id)["stopped"] == "true" })
		state := objectState(t, id)
		if _, due := state["due_at"]; due || state["timer"] != "" {
			t.Fatalf("a stopped fire still shows a timer: %v", state)
		}
		time.Sleep(3 * time.Second) // past the deferred try: nothing fires
		if got := fake.callsFor(id); !reflect.DeepEqual(got, []string{"write", "attempt"}) {
			t.Fatalf("calls = %v", got)
		}
		if a := call(t, id, "cancel", catalog.CancelPickup{TeamID: 11}, ""); a.Outcome != catalog.PickupOutcomeCancelled {
			t.Fatalf("cancel = %+v", a)
		}
		waitUntil(t, "the object cleared", func() bool { return len(objectState(t, id)) == 0 })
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

// identityKey writes a fresh ed25519 private key for Restate's request identity
// under dir, and answers its file and the public key flows checks
// (publickeyv1_ and the key's base58), as Restate logs it at startup.
func identityKey(t *testing.T, dir string) (string, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "identity.pem")
	if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return file, "publickeyv1_" + base58.Encode(pub)
}

// call sends a command through Restate's ingress, signed as the backend signs it.
func call(t *testing.T, id, handler string, body any, key string) catalog.PickupAnswer {
	t.Helper()
	raw, _ := json.Marshal(body)
	status, out := send(t, id, handler, raw, key, SignCommand(testToken, catalog.PickupObject, id, handler, raw))
	if status != http.StatusOK {
		t.Fatalf("%s %s: %d %s", handler, id, status, out)
	}
	var a catalog.PickupAnswer
	if err := json.Unmarshal(out, &a); err != nil {
		t.Fatalf("%s: %s", err, out)
	}
	return a
}

// send posts raw to the handler through Restate's ingress, with the signature
// given (none when empty), and answers the status and body.
func send(t *testing.T, id, handler string, raw []byte, key, signature string) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, ingress+"/Pickup/"+id+"/"+handler, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("idempotency-key", key)
	}
	if signature != "" {
		req.Header.Set(CommandHeader, signature)
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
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

// cancelInvocation cancels a running invocation through the admin API, as an
// operator does from Restate's UI.
func cancelInvocation(t *testing.T, invocation string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPatch, admin+"/invocations/"+invocation+"/cancel", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		t.Fatalf("cancel %s: %d %s", invocation, resp.StatusCode, out)
	}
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
