package wire

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

const token = "wire-token"

type wireTest struct {
	srv  *httptest.Server
	hub  *Hub
	logs *bytes.Buffer
}

func newWire(t *testing.T, mutate func(*Config)) *wireTest {
	t.Helper()
	cfg, err := LoadConfig(func(k string) string {
		if k == "LIVE_WIRE_TOKEN" {
			return token
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	if mutate != nil {
		mutate(&cfg)
	}
	logs := &bytes.Buffer{}
	hub := NewHub(cfg.MaxStreams, cfg.MaxPerAddr, cfg.Buffer)
	s := NewServer(hub, cfg, zerolog.New(logs))
	s.now = func() time.Time { return time.Date(2026, 12, 12, 1, 30, 1, 0, time.UTC) }
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(func() { hub.CloseAll(); srv.Close() })
	return &wireTest{srv: srv, hub: hub, logs: logs}
}

func (w *wireTest) post(t *testing.T, auth, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, w.srv.URL+"/v1/sheet", strings.NewReader(body))
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// event is one server-sent event as a browser reads it.
type event struct {
	id, name, data, comment, retry string
}

type reader struct {
	resp *http.Response
	r    *bufio.Reader
}

func (w *wireTest) open(t *testing.T, origin string) (*http.Response, *reader) {
	t.Helper()
	return w.openOn(t, "", origin)
}

// openOn opens a stream with a query ("?topics=...").
func (w *wireTest) openOn(t *testing.T, query, origin string) (*http.Response, *reader) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, w.srv.URL+"/v1/live/stream"+query, nil)
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp, &reader{resp: resp, r: bufio.NewReader(resp.Body)}
}

// next reads up to the next blank line. io.EOF when the stream ended.
func (r *reader) next(t *testing.T) (event, error) {
	t.Helper()
	var e event
	for {
		line, err := r.r.ReadString('\n')
		if err != nil {
			return e, err
		}
		line = strings.TrimSuffix(line, "\n")
		if line == "" {
			return e, nil
		}
		switch k, v, _ := strings.Cut(line, ": "); k {
		case "id":
			e.id = v
		case "event":
			e.name = v
		case "data":
			e.data = v
		case "retry":
			e.retry = v
		case "":
			e.comment = v
		}
	}
}

func TestTheStreamFromConnectToFinal(t *testing.T) {
	w := newWire(t, nil)
	if code, _ := w.post(t, "Bearer "+token, night); code != http.StatusOK {
		t.Fatalf("first sheet: %d", code)
	}

	resp, r := w.open(t, "https://www.courtvision.dev")
	if resp.StatusCode != http.StatusOK ||
		resp.Header.Get("Content-Type") != "text/event-stream" ||
		resp.Header.Get("Cache-Control") != "no-cache, no-transform" ||
		resp.Header.Get("Access-Control-Allow-Origin") != "https://www.courtvision.dev" {
		t.Fatalf("stream answer: %d %v", resp.StatusCode, resp.Header)
	}
	if e, err := r.next(t); err != nil || e.retry != "2000" {
		t.Fatalf("opens with retry: %+v %v", e, err)
	}
	e, err := r.next(t)
	if err != nil || e.name != "snapshot" || e.id != "1" {
		t.Fatalf("then the snapshot: %+v %v", e, err)
	}
	if snap := mustSheet(t, e.data); len(snap.Lines) != 2 || len(snap.Games) != 2 {
		t.Fatalf("snapshot data: %+v", snap)
	}

	final := strings.Replace(night, `"period": 3, "game_clock": "PT08M12.00S", "game_status": 2,`, `"period": 4, "game_clock": "", "game_status": 3,`, 1)
	code, answer := w.post(t, "Bearer "+token, final)
	if code != http.StatusOK || !strings.Contains(answer, `"kind":"lines"`) || !strings.Contains(answer, `"streams":1`) ||
		!strings.Contains(answer, `"finals":["0022600400"]`) {
		t.Fatalf("final sheet: %d %s", code, answer)
	}
	if e, _ := r.next(t); e.name != "lines" || !strings.Contains(e.data, `"game_status":3`) {
		t.Fatalf("lines: %+v", e)
	}
	if e, _ := r.next(t); e.name != "final" || len(mustSheet(t, e.data).Games) != 1 {
		t.Fatalf("final: %+v", e)
	}

	log := w.logs.String()
	if !strings.Contains(log, `"event":"wire_published"`) || !strings.Contains(log, `"kind":"lines"`) ||
		!strings.Contains(log, `"lag_ms":750`) || !strings.Contains(log, `"finals":["0022600400"]`) {
		t.Fatalf("published log: %s", log)
	}
}

func TestAStreamBeforeAnySheetWaitsForOne(t *testing.T) {
	w := newWire(t, nil)
	_, r := w.open(t, "")
	if e, _ := r.next(t); e.retry != "2000" {
		t.Fatalf("retry: %+v", e)
	}
	w.post(t, "Bearer "+token, night)
	if e, _ := r.next(t); e.name != "snapshot" {
		t.Fatalf("first sheet: %+v", e)
	}
}

func TestIdleStreamsGetAHeartbeatAndEndInTime(t *testing.T) {
	w := newWire(t, func(c *Config) {
		c.Heartbeat = 20 * time.Millisecond
		c.Life = 120 * time.Millisecond
	})
	_, r := w.open(t, "")
	r.next(t) // retry
	if e, err := r.next(t); err != nil || e.comment != "ping" {
		t.Fatalf("heartbeat: %+v %v", e, err)
	}
	deadline := time.After(2 * time.Second)
	done := make(chan error, 1)
	go func() {
		for {
			if _, err := r.next(t); err != nil {
				done <- err
				return
			}
		}
	}()
	select {
	case err := <-done:
		if err != io.EOF {
			t.Fatalf("stream end: %v", err)
		}
	case <-deadline:
		t.Fatal("the stream outlived its life")
	}
	for i := 0; i < 50 && w.hub.Status().Streams != 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if s := w.hub.Status(); s.Streams != 0 {
		t.Fatalf("an ended stream kept its place: %+v", s)
	}
}

func TestShuttingDownEndsTheStreams(t *testing.T) {
	w := newWire(t, nil)
	_, r := w.open(t, "")
	r.next(t)
	w.hub.CloseAll()
	for {
		if _, err := r.next(t); err != nil {
			if err != io.EOF {
				t.Fatalf("end: %v", err)
			}
			return
		}
	}
}

func TestNoStreamOpensWhileShuttingDown(t *testing.T) {
	w := newWire(t, nil)
	w.hub.CloseAll()
	resp, _ := w.open(t, "")
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("a stream after CloseAll: %d", resp.StatusCode)
	}
	if s := w.hub.Status(); s.Streams != 0 {
		t.Fatalf("a refused stream took a place: %+v", s)
	}
}

// A GET that says it has a body is answered at once and its connection shut,
// without waiting for the body or holding a stream.
func TestAGetWithABodyIsRefusedAtOnce(t *testing.T) {
	w := newWire(t, nil)
	for name, head := range map[string]string{
		"content-length": "Content-Length: 100\r\n\r\nx",
		"chunked":        "Transfer-Encoding: chunked\r\n\r\n1\r\nx\r\n",
	} {
		conn, err := net.Dial("tcp", w.srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		if _, err := io.WriteString(conn, "GET /v1/live/stream HTTP/1.1\r\nHost: wire\r\n"+head); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatalf("%s: no answer: %v", name, err)
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest || !resp.Close {
			t.Fatalf("%s: %d, close %v", name, resp.StatusCode, resp.Close)
		}
		// The server shuts the socket without waiting for the rest of the body.
		if _, err := conn.Read(make([]byte, 1)); err != io.EOF {
			t.Fatalf("%s: connection still open: %v", name, err)
		}
		conn.Close()
		if s := w.hub.Status(); s.Streams != 0 {
			t.Fatalf("%s: took a stream: %+v", name, s)
		}
	}
	if resp, _ := w.open(t, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("a plain GET after: %d", resp.StatusCode)
	}
}

func TestOtherPagesAndTooManyStreamsAreRefused(t *testing.T) {
	w := newWire(t, func(c *Config) { c.MaxPerAddr = 1 })
	if resp, _ := w.open(t, "https://elsewhere.example"); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("another page: %d", resp.StatusCode)
	}
	if resp, _ := w.open(t, "http://localhost:3000"); resp.StatusCode != http.StatusOK {
		t.Fatalf("the dev server: %d", resp.StatusCode)
	}
	resp, _ := w.open(t, "")
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("a second stream from one address: %d", resp.StatusCode)
	}
}

func TestOnlyTheClockSendsSheets(t *testing.T) {
	w := newWire(t, nil)
	for _, auth := range []string{"", "Bearer nope", token} {
		if code, _ := w.post(t, auth, night); code != http.StatusUnauthorized {
			t.Errorf("auth %q: %d", auth, code)
		}
	}
	if code, _ := w.post(t, "Bearer "+token, "{"); code != http.StatusBadRequest {
		t.Errorf("not json: %d", code)
	}
	if code, _ := w.post(t, "Bearer "+token, `{"games": []}`); code != http.StatusBadRequest {
		t.Errorf("no date: %d", code)
	}
	if w.hub.Status().Published != 0 {
		t.Fatal("a refused sheet was taken")
	}
}

func TestHealthAndStatus(t *testing.T) {
	w := newWire(t, nil)
	w.post(t, "Bearer "+token, night)
	for path, want := range map[string]string{"/health": `"status":"ok"`, "/status": `"game_date":"2026-12-11"`} {
		resp, err := http.Get(w.srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(b), want) {
			t.Errorf("%s: %d %s", path, resp.StatusCode, b)
		}
	}
}

func TestClientAddr(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/v1/live/stream", nil)
	r.RemoteAddr = "10.0.0.9:5555"
	if a := clientAddr(r); a != "10.0.0.9" {
		t.Errorf("socket: %q", a)
	}
	r.Header.Set("X-Forwarded-For", "203.0.113.7, 10.0.0.1")
	if a := clientAddr(r); a != "203.0.113.7" {
		t.Errorf("forwarded: %q", a)
	}
	r.Header.Set("X-Real-IP", "198.51.100.2")
	if a := clientAddr(r); a != "198.51.100.2" {
		t.Errorf("real ip: %q", a)
	}
}

func TestLag(t *testing.T) {
	now := time.Date(2026, 12, 12, 1, 30, 1, 0, time.UTC)
	for in, want := range map[string]int64{
		"2026-12-12T01:30:00.250000":       750,
		"2026-12-12T01:30:00":              1000,
		"2026-12-12T01:30:00.5Z":           500,
		"2026-12-11T20:30:00.000000-05:00": 1000,
	} {
		s := in
		if got, ok := lagMs(&s, now); !ok || got != want {
			t.Errorf("lagMs(%q) = %d, %v; want %d", in, got, ok, want)
		}
	}
	if _, ok := lagMs(nil, now); ok {
		t.Error("no stamp")
	}
}

func TestConfig(t *testing.T) {
	if _, err := LoadConfig(func(string) string { return "" }); err == nil {
		t.Fatal("no token was taken")
	}
	env := map[string]string{
		"LIVE_WIRE_TOKEN":       token,
		"PORT":                  "9000",
		"LIVE_WIRE_ORIGINS":     " https://www.courtvision.dev/ , ,https://preview.example ",
		"LIVE_WIRE_MAX_STREAMS": "-1",
		"LIVE_WIRE_HEARTBEAT":   "15s",
		"LOG_JSON":              "false",
	}
	c, err := LoadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if c.Port != "9000" || c.MaxStreams != 2000 || c.MaxPerAddr != 8 || c.Heartbeat != 15*time.Second ||
		c.Life != 10*time.Minute || c.LogJSON || strings.Join(c.Origins, " ") != "https://www.courtvision.dev https://preview.example" {
		t.Fatalf("config: %+v", c)
	}
}
