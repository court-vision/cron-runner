package flows

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/court-vision/typestry/go/backend"
	"github.com/rs/zerolog"
)

// An admin API whose first answers come from the old build (no fire handler),
// as during a deploy, then from this one.
func TestRegistrationWaitsForThisBuildsHandlers(t *testing.T) {
	var asked atomic.Int32
	var uri string
	admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		uri, _ = body["uri"].(string)
		handlers := []map[string]string{{"name": "schedule"}, {"name": "cancel"}}
		if asked.Add(1) >= 3 {
			handlers = append(handlers, map[string]string{"name": "fire"}, map[string]string{"name": "time"}, map[string]string{"name": "drop"})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "dp_1", "services": []any{
			map[string]any{"name": "Pickup", "handlers": handlers}}})
	}))
	defer admin.Close()

	ok := Register{AdminURL: admin.URL, SelfURL: "http://flows.railway.internal:9080",
		Want: map[string][]string{backend.PickupObject: PickupHandlers}, Log: zerolog.Nop(),
		First: time.Millisecond, Every: time.Millisecond, Attempts: 5}.Run(context.Background())
	if !ok || asked.Load() != 3 || uri != "http://flows.railway.internal:9080" {
		t.Fatalf("ok=%v asked=%d uri=%q", ok, asked.Load(), uri)
	}
}

func TestRegistrationGivesUpAndSkipsWithoutAddresses(t *testing.T) {
	admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "starting", http.StatusServiceUnavailable)
	}))
	defer admin.Close()
	r := Register{AdminURL: admin.URL, SelfURL: "http://x:1", Want: map[string][]string{backend.PickupObject: {fireHandler}},
		Log: zerolog.Nop(), First: time.Millisecond, Every: time.Millisecond, Attempts: 2}
	if r.Run(context.Background()) {
		t.Fatal("registered against a 503")
	}
	r.AdminURL = ""
	if r.Run(context.Background()) {
		t.Fatal("registered with no admin address")
	}
}
