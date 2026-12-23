package jobs

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gofer/internal/config"
	"gofer/internal/pipeline"
	"gofer/internal/reporter"

	"github.com/rs/zerolog"
)

func liveAnswer(due string) string {
	return `{"status":"success","message":"ok","data":{"pipeline_name":"live_game_stats","status":"success",` +
		`"sheet":{"game_date":"2026-12-11","written_at":null,"games":[],"lines":[]},"plays_due":` + due + `}}`
}

// dataPlatform records the plays it is asked for and the runs reported to it.
type dataPlatform struct {
	mu      sync.Mutex
	asked   []string
	reports []reporter.RunReport
	hold    chan struct{} // the first call waits for it
	answer  string
}

func (d *dataPlatform) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	switch r.URL.Path {
	case "/v1/internal/live-plays":
		d.mu.Lock()
		d.asked = append(d.asked, string(body))
		first := len(d.asked) == 1
		d.mu.Unlock()
		if first && d.hold != nil {
			<-d.hold
		}
		io.WriteString(w, d.answer)
	case "/v1/internal/cron/job-runs":
		var report reporter.RunReport
		_ = json.Unmarshal(body, &report)
		d.mu.Lock()
		d.reports = append(d.reports, report)
		d.mu.Unlock()
	default:
		http.NotFound(w, r)
	}
}

func (d *dataPlatform) seen() (asked []string, reports []reporter.RunReport) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.asked...), append([]reporter.RunReport(nil), d.reports...)
}

func startPlays(t *testing.T, d *dataPlatform, changed func(string)) *PlaysReader {
	t.Helper()
	srv := httptest.NewServer(d)
	t.Cleanup(srv.Close)
	log := zerolog.New(io.Discard)
	cfg := &config.Config{DataPlatformURL: srv.URL, PipelineAuth: "t", RequestTimeout: 2 * time.Second}
	p := NewPlaysReader(pipeline.NewClient(cfg, log), reporter.New(srv.URL, "t", log), changed, log)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go p.Run(ctx)
	return p
}

func soon(t *testing.T, ok func() bool) {
	t.Helper()
	for i := 0; i < 400; i++ {
		if ok() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out")
}

// While one call runs, newer asks replace each other: only the newest is made,
// and the live-stats run that offers never waits.
func TestTheNewestAskIsMadeOnceTheCallIsBack(t *testing.T) {
	d := &dataPlatform{hold: make(chan struct{}), answer: `{"status":"success","message":"","data":{"changes":[],"unread":[]}}`}
	var mu sync.Mutex
	var handed []string
	p := startPlays(t, d, func(a string) { mu.Lock(); defer mu.Unlock(); handed = append(handed, a) })
	given := func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(handed) }

	p.Offer(liveAnswer(`["0022600400"]`))
	soon(t, func() bool { asked, _ := d.seen(); return len(asked) == 1 })
	p.Offer(liveAnswer(`["0022600400","0022600401"]`))
	p.Offer(liveAnswer(`["0022600401"]`))
	close(d.hold)
	soon(t, func() bool { _, reports := d.seen(); return len(reports) == 2 && len(given()) == 2 })

	asked, reports := d.seen()
	want := `{"game_date":"2026-12-11","games":["0022600400"]} {"game_date":"2026-12-11","games":["0022600401"]}`
	if strings.Join(asked, " ") != want {
		t.Fatalf("asked %q", asked)
	}
	for _, r := range reports {
		if r.JobName != "live-plays" || r.Result != "success" {
			t.Errorf("reported %+v", r)
		}
	}
	if got := given(); got[0] != d.answer {
		t.Fatalf("handed on %q", got)
	}
}

// The newest answer also says when nothing is due any more: an ask that waits is dropped.
func TestAnAskIsDroppedWhenNothingIsDueAnyMore(t *testing.T) {
	d := &dataPlatform{hold: make(chan struct{}), answer: `{"status":"success","message":"","data":{"changes":[],"unread":[]}}`}
	p := startPlays(t, d, func(string) {})
	p.Offer(liveAnswer(`["0022600400"]`))
	soon(t, func() bool { asked, _ := d.seen(); return len(asked) == 1 })
	p.Offer(liveAnswer(`["0022600400"]`))
	p.Offer(liveAnswer("null"))
	close(d.hold)
	soon(t, func() bool { _, reports := d.seen(); return len(reports) == 1 })
	time.Sleep(30 * time.Millisecond)
	if asked, _ := d.seen(); len(asked) != 1 {
		t.Fatalf("asked %q", asked)
	}
}

func TestNothingDueIsNotAsked(t *testing.T) {
	d := &dataPlatform{answer: `{"status":"success"}`}
	p := startPlays(t, d, func(string) {})
	for _, a := range []string{
		liveAnswer("null"), liveAnswer("[]"), `{"status":"success","data":{"quiet":true}}`, `not json`, ``,
		`{"status":"success","data":{"plays_due":["0022600400"]}}`, // no sheet: no night to ask for
	} {
		p.Offer(a)
	}
	time.Sleep(50 * time.Millisecond)
	if asked, _ := d.seen(); asked != nil {
		t.Fatalf("asked %q", asked)
	}
}

// No game's file could be read: a 200 whose status is error. It is reported as
// a failure, and there is nothing in it for the wire.
func TestPlaysNobodyCouldReadAreAFailure(t *testing.T) {
	d := &dataPlatform{answer: `{"status":"error","message":"0 plays","data":{"changes":[],"unread":["0022600400"]}}`}
	p := startPlays(t, d, func(a string) { t.Errorf("handed on %q", a) })
	p.Offer(liveAnswer(`["0022600400"]`))
	soon(t, func() bool { _, reports := d.seen(); return len(reports) == 1 })
	if _, reports := d.seen(); reports[0].Result != "failure" {
		t.Fatalf("reported %+v", reports[0])
	}
}
