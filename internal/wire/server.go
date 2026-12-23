package wire

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/rs/zerolog"
)

// maxBody bounds what the clock sends. A full night's sheet is about 30-40 KB;
// a whole game's plays, sent when its first read comes late, about 150 KB.
const maxBody = 4 << 20

// writeWait bounds one write to a browser; a stream that can't take a frame in
// that long is ended.
const writeWait = 30 * time.Second

// Server is the wire's HTTP face.
//
//	GET  /v1/live/stream  a browser's stream (public, read only), on the
//	                      ?topics= it asks for (Topics)
//	POST /v1/sheet        a live run's sheet, from the clock (Bearer token)
//	POST /v1/plays        what a read of the plays changed, from the clock too
//	GET  /health          up
//	GET  /status          the hub: streams, sheets taken, the held sheet
type Server struct {
	hub       *Hub
	token     []byte
	origins   map[string]bool
	heartbeat time.Duration
	life      time.Duration
	log       zerolog.Logger
	now       func() time.Time // a sheet's arrival, for lag_ms
}

// NewServer makes the wire's server over hub.
func NewServer(hub *Hub, cfg Config, log zerolog.Logger) *Server {
	origins := make(map[string]bool, len(cfg.Origins))
	for _, o := range cfg.Origins {
		origins[o] = true
	}
	return &Server{
		hub:       hub,
		token:     []byte(cfg.Token),
		origins:   origins,
		heartbeat: cfg.Heartbeat,
		life:      cfg.Life,
		log:       log,
		now:       time.Now,
	}
}

// Handler routes the wire's requests.
func (s *Server) Handler() http.Handler {
	return noBody(s.routes())
}

// noBody refuses a GET or HEAD that says it carries a body. Go reads such a
// body only when the handler does, and until it is read the server can't see
// the browser go: a stream would hold its place, and its address's share,
// until a write failed. Nothing the wire serves takes one, so it is refused at
// once, and the connection with it: the read deadline in the past stops the
// server waiting for the body after the answer, so the socket closes too.
func noBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
			(r.ContentLength != 0 || len(r.TransferEncoding) > 0) {
			_ = http.NewResponseController(w).SetReadDeadline(time.Now())
			w.Header().Set("Connection", "close")
			http.Error(w, "a GET takes no body", http.StatusBadRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/live/stream", s.stream)
	mux.HandleFunc("POST /v1/sheet", s.sheet)
	mux.HandleFunc("POST /v1/plays", s.plays)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, s.hub.Status())
	})
	return mux
}

// clientAddr is the browser's address: Railway's edge puts it in X-Real-IP
// (and first in X-Forwarded-For); the socket's peer is the edge itself.
func clientAddr(r *http.Request) string {
	if ip := strings.TrimSpace(r.Header.Get("X-Real-IP")); ip != "" {
		return ip
	}
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if ip, _, _ := strings.Cut(xff, ","); strings.TrimSpace(ip) != "" {
			return strings.TrimSpace(ip)
		}
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// stream serves one browser's stream until the browser goes, the hub drops
// it, or it has run its life (the browser then reconnects by itself, after the
// retry the stream opens with, and starts again from a snapshot).
func (s *Server) stream(w http.ResponseWriter, r *http.Request) {
	if origin := r.Header.Get("Origin"); origin != "" {
		if !s.origins[origin] {
			http.Error(w, "this page may not open the stream", http.StatusForbidden)
			return
		}
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Set("Vary", "Origin")
	}
	topics, err := ParseTopics(r.URL.Query().Get("topics"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	st, first, err := s.hub.join(clientAddr(r), topics)
	switch {
	case errors.Is(err, ErrTooMany):
		w.Header().Set("Retry-After", "30")
		http.Error(w, err.Error(), http.StatusTooManyRequests)
		return
	case err != nil: // ErrFull, or ErrClosed while the wire shuts down
		w.Header().Set("Retry-After", "30")
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	defer s.hub.leave(st)

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache, no-transform")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	rc := http.NewResponseController(w)
	write := func(b []byte) error {
		// The socket's deadline is on the real clock (s.now is for the lag only).
		_ = rc.SetWriteDeadline(time.Now().Add(writeWait)) // not every writer has one
		if _, err := w.Write(b); err != nil {
			return err
		}
		return rc.Flush()
	}
	// The browser waits 2 s before it reconnects, after any end.
	open := append([]byte("retry: 2000\n\n"), first...)
	if write(open) != nil {
		return
	}

	beat := time.NewTicker(s.heartbeat)
	defer beat.Stop()
	end := time.NewTimer(s.streamLife())
	defer end.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-st.gone: // cut for falling behind, or the wire is shutting down
			return
		case <-end.C:
			return
		case f := <-st.frames:
			if write(f) != nil {
				return
			}
		case <-beat.C:
			if write([]byte(": ping\n\n")) != nil {
				return
			}
		}
	}
}

// streamLife is the stream's life less up to a tenth, so streams opened
// together (after a deploy) don't all reconnect together ever after.
func (s *Server) streamLife() time.Duration {
	tenth := int64(s.life / 10)
	if tenth <= 0 {
		return s.life
	}
	return s.life - time.Duration(rand.Int64N(tenth))
}

// fromClock reads a body only the clock may send. False: the request has been
// refused, and answered.
func (s *Server) fromClock(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	auth, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || subtle.ConstantTimeCompare([]byte(auth), s.token) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return nil, false
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		http.Error(w, "body too large or unreadable", http.StatusRequestEntityTooLarge)
		return nil, false
	}
	return body, true
}

// plays takes what a read of the plays changed from the clock and sends each
// change to the streams that take its game.
func (s *Server) plays(w http.ResponseWriter, r *http.Request) {
	body, ok := s.fromClock(w, r)
	if !ok {
		return
	}
	changes, err := ParsePlays(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	p := s.hub.PublishPlays(changes)
	plays := 0
	for _, c := range changes {
		plays += len(c.Plays)
	}
	s.log.Info().
		Str("event", "wire_plays_published").
		Int("changes", len(changes)).
		Int("plays", plays).
		Int("sent", p.Sent).
		Int("bytes", p.Bytes).
		Msg("wire_plays_published")
	writeJSON(w, http.StatusOK, map[string]any{"changes": len(changes), "sent": p.Sent})
}

// sheet takes a live run's sheet from the clock and sends each stream what
// it changed.
func (s *Server) sheet(w http.ResponseWriter, r *http.Request) {
	body, ok := s.fromClock(w, r)
	if !ok {
		return
	}
	sheet, err := ParseSheet(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	p := s.hub.Publish(sheet)

	ev := s.log.Info().
		Str("event", "wire_published").
		Str("kind", p.Kind()).
		Str("game_date", sheet.GameDate).
		Int("games", len(sheet.Games)).
		Int("lines", len(sheet.Lines)).
		Int("games_changed", len(p.Change.Games)).
		Int("lines_changed", len(p.Change.Lines)).
		Strs("finals", p.Change.FinalIDs()).
		Int("streams", p.Streams).
		Int("bytes", p.Bytes).
		Int("sheet_bytes", p.Sheet)
	if lag, ok := lagMs(sheet.WrittenAt, s.now()); ok {
		ev = ev.Int64("lag_ms", lag)
	}
	ev.Msg("wire_published")

	writeJSON(w, http.StatusOK, map[string]any{
		"kind":          p.Kind(),
		"streams":       p.Streams,
		"games_changed": len(p.Change.Games),
		"lines_changed": len(p.Change.Lines),
		"finals":        p.Change.FinalIDs(),
	})
}

// lagMs is how long after the sheet's newest write it reached the wire. The
// data-platform's stamps are UTC without an offset.
func lagMs(writtenAt *string, now time.Time) (int64, bool) {
	if writtenAt == nil || *writtenAt == "" {
		return 0, false
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999"} {
		if t, err := time.Parse(layout, *writtenAt); err == nil {
			return now.Sub(t).Milliseconds(), true
		}
	}
	return 0, false
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
