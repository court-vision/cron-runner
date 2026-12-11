package wire

import (
	"bytes"
	"encoding/json"
	"errors"
	"strconv"
	"sync"
	"time"
)

// Hub holds the night's sheet and every open stream, and sends each stream
// what a new sheet changed. One process holds them all, so nothing between
// processes is needed.
type Hub struct {
	mu       sync.Mutex
	sheet    *Sheet
	snapshot []byte // the held sheet, compact JSON: a snapshot's data
	received time.Time
	seq      uint64 // the last event id sent
	streams  map[*stream]struct{}
	perAddr  map[string]int
	closed   bool // CloseAll ran: the wire is shutting down and takes no stream

	maxPerAddr int
	maxStreams int
	buffer     int

	published uint64 // sheets taken
	dropped   uint64 // streams cut for falling behind
	now       func() time.Time
}

// stream is one browser's stream: the frames waiting to be written to it.
type stream struct {
	frames chan []byte
	addr   string
	gone   chan struct{} // closed when the hub drops the stream
}

var (
	// ErrTooMany: this address already holds its share of streams.
	ErrTooMany = errors.New("too many streams from this address")
	// ErrFull: the wire holds as many streams as it takes.
	ErrFull = errors.New("the wire is full")
	// ErrClosed: the wire is shutting down (the browser retries, onto the next one).
	ErrClosed = errors.New("the wire is shutting down")
)

// NewHub makes a hub that takes up to maxStreams streams, maxPerAddr from one
// address. A stream that falls buffer frames behind is cut (its browser
// reconnects and starts again from a snapshot).
func NewHub(maxStreams, maxPerAddr, buffer int) *Hub {
	return &Hub{
		streams:    make(map[*stream]struct{}),
		perAddr:    make(map[string]int),
		maxStreams: maxStreams,
		maxPerAddr: maxPerAddr,
		buffer:     buffer,
		now:        time.Now,
	}
}

// frame is one server-sent event. data is compact JSON, so one line.
func frame(id uint64, event string, data []byte) []byte {
	var b bytes.Buffer
	b.WriteString("id: ")
	b.WriteString(strconv.FormatUint(id, 10))
	b.WriteString("\nevent: ")
	b.WriteString(event)
	b.WriteString("\ndata: ")
	b.Write(data)
	b.WriteString("\n\n")
	return b.Bytes()
}

// join opens a stream for addr. The first frame is the held sheet, when there
// is one, taken with the stream's place in the same step so no event falls
// between them.
func (h *Hub) join(addr string) (*stream, []byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, nil, ErrClosed
	}
	if len(h.streams) >= h.maxStreams {
		return nil, nil, ErrFull
	}
	if h.perAddr[addr] >= h.maxPerAddr {
		return nil, nil, ErrTooMany
	}
	st := &stream{frames: make(chan []byte, h.buffer), addr: addr, gone: make(chan struct{})}
	h.streams[st] = struct{}{}
	h.perAddr[addr]++
	var first []byte
	if h.snapshot != nil {
		first = frame(h.seq, "snapshot", h.snapshot)
	}
	return st, first, nil
}

// leave closes a stream's place (the browser went, or the stream ran its time).
func (h *Hub) leave(st *stream) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.remove(st)
}

// remove takes st out; h.mu held. Safe to call twice.
func (h *Hub) remove(st *stream) {
	if _, ok := h.streams[st]; !ok {
		return
	}
	delete(h.streams, st)
	if h.perAddr[st.addr]--; h.perAddr[st.addr] <= 0 {
		delete(h.perAddr, st.addr)
	}
	close(st.gone)
}

// send queues f on every stream; h.mu held. A stream with no room left is cut.
func (h *Hub) send(f []byte) {
	for st := range h.streams {
		select {
		case st.frames <- f:
		default:
			h.dropped++
			h.remove(st)
		}
	}
}

// Published is what one sheet did.
type Published struct {
	Change  Change
	Streams int // streams it went to
	Bytes   int // the frames' size, for one stream
}

// Kind names what went out: "snapshot", "lines" or "none".
func (p Published) Kind() string {
	switch {
	case p.Change.Snapshot:
		return "snapshot"
	case p.Change.Empty():
		return "none"
	default:
		return "lines"
	}
}

// Publish takes a run's sheet (compact is its JSON, compacted) and sends each
// stream what it changed. A sheet that changed nothing sends nothing.
func (h *Hub) Publish(s *Sheet, compact []byte) Published {
	h.mu.Lock()
	defer h.mu.Unlock()
	change := Diff(h.sheet, s)
	h.sheet, h.snapshot, h.received = s, compact, h.now()
	h.published++
	out := Published{Change: change, Streams: len(h.streams)}
	if change.Empty() {
		return out
	}
	var frames [][]byte
	switch {
	case change.Snapshot:
		h.seq++
		frames = append(frames, frame(h.seq, "snapshot", compact))
	case len(change.Games) > 0 || len(change.Lines) > 0:
		data, _ := json.Marshal(struct {
			GameDate  string  `json:"game_date"`
			WrittenAt *string `json:"written_at"`
			Games     []Item  `json:"games"`
			Lines     []Item  `json:"lines"`
		}{s.GameDate, s.WrittenAt, nonNil(change.Games), nonNil(change.Lines)})
		h.seq++
		frames = append(frames, frame(h.seq, "lines", data))
	}
	// A game that went final says so after the sheet that shows it, snapshot
	// or lines, so a browser's "game over" never comes before its last line.
	for _, id := range change.Finals {
		data, _ := json.Marshal(struct {
			GameDate string `json:"game_date"`
			GameID   string `json:"game_id"`
		}{s.GameDate, id})
		h.seq++
		frames = append(frames, frame(h.seq, "final", data))
	}
	for _, f := range frames {
		out.Bytes += len(f)
		h.send(f)
	}
	return out
}

func nonNil(items []Item) []Item {
	if items == nil {
		return []Item{}
	}
	return items
}

// CloseAll ends every stream and takes no new one (the wire is shutting down:
// browsers reconnect to the next one).
func (h *Hub) CloseAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = true
	for st := range h.streams {
		h.remove(st)
	}
}

// Status is the hub as GET /status shows it.
type Status struct {
	Streams   int          `json:"streams"`
	Addresses int          `json:"addresses"`
	Published uint64       `json:"published"`
	Dropped   uint64       `json:"dropped"`
	Sheet     *SheetStatus `json:"sheet"`
}

// SheetStatus describes the held sheet.
type SheetStatus struct {
	GameDate   string    `json:"game_date"`
	WrittenAt  *string   `json:"written_at"`
	ReceivedAt time.Time `json:"received_at"`
	Games      int       `json:"games"`
	Lines      int       `json:"lines"`
}

// Status reads the hub.
func (h *Hub) Status() Status {
	h.mu.Lock()
	defer h.mu.Unlock()
	st := Status{Streams: len(h.streams), Addresses: len(h.perAddr), Published: h.published, Dropped: h.dropped}
	if h.sheet != nil {
		st.Sheet = &SheetStatus{
			GameDate: h.sheet.GameDate, WrittenAt: h.sheet.WrittenAt, ReceivedAt: h.received,
			Games: len(h.sheet.Games), Lines: len(h.sheet.Lines),
		}
	}
	return st
}
