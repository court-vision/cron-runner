package wire

import (
	"bytes"
	"encoding/json"
	"errors"
	"strconv"
	"sync"
	"time"

	"github.com/court-vision/typestry/go/dataplatform"
)

// Hub holds the night's sheet and every open stream, and sends each stream
// what a new sheet changed. One process holds them all, so nothing between
// processes is needed.
type Hub struct {
	mu       sync.Mutex
	sheet    *dataplatform.LiveSheet
	snapshot []byte // the held sheet as JSON: a snapshot's data
	received time.Time
	seq      uint64 // the last event id sent
	streams  map[*stream]struct{}
	perAddr  map[string]int
	closed   bool // CloseAll ran: the wire is shutting down and takes no stream

	maxPerAddr int
	maxStreams int
	buffer     int

	published uint64 // sheets taken
	plays     uint64 // changes to a game's plays taken
	dropped   uint64 // streams cut for falling behind
	now       func() time.Time
}

// stream is one browser's stream: the frames waiting to be written to it.
type stream struct {
	topics Topics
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

// join opens a stream for addr on topics. For one that takes the sheet the first
// frame is the held one, when there is one, taken with the stream's place in the
// same step so no event falls between them.
func (h *Hub) join(addr string, topics Topics) (*stream, []byte, error) {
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
	st := &stream{topics: topics, frames: make(chan []byte, h.buffer), addr: addr, gone: make(chan struct{})}
	h.streams[st] = struct{}{}
	h.perAddr[addr]++
	var first []byte
	if topics.Sheet && h.snapshot != nil {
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

// send queues f on every stream whose topics take it, and says how many that
// was; h.mu held. A stream with no room left is cut.
func (h *Hub) send(f []byte, takes func(Topics) bool) int {
	sent := 0
	for st := range h.streams {
		if !takes(st.topics) {
			continue
		}
		select {
		case st.frames <- f:
			sent++
		default:
			h.dropped++
			h.remove(st)
		}
	}
	return sent
}

// Published is what one sheet did.
type Published struct {
	Change  Change
	Streams int // streams that take the sheet
	Bytes   int // the frames' size, for one stream
	Sheet   int // the whole sheet's size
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

// count is how many streams' topics take something; h.mu held.
func (h *Hub) count(takes func(Topics) bool) int {
	n := 0
	for st := range h.streams {
		if takes(st.topics) {
			n++
		}
	}
	return n
}

// Publish takes a run's sheet and sends each stream that takes it what it
// changed. A sheet that changed nothing sends nothing.
func (h *Hub) Publish(s *dataplatform.LiveSheet) Published {
	whole, _ := json.Marshal(s)
	h.mu.Lock()
	defer h.mu.Unlock()
	change := Diff(h.sheet, s)
	h.sheet, h.snapshot, h.received = s, whole, h.now()
	h.published++
	out := Published{Change: change, Streams: h.count(Topics.sheet), Sheet: len(whole)}
	if change.Empty() {
		return out
	}
	var frames [][]byte
	add := func(event string, data []byte) {
		h.seq++
		frames = append(frames, frame(h.seq, event, data))
	}
	part := func(games []dataplatform.LiveSheetGame, lines []dataplatform.LiveSheetLine) []byte {
		data, _ := json.Marshal(dataplatform.LiveSheet{
			GameDate: s.GameDate, WrittenAt: s.WrittenAt, Games: games, Lines: lines,
		})
		return data
	}
	switch {
	case change.Snapshot:
		add("snapshot", whole)
	case len(change.Games) > 0 || len(change.Lines) > 0:
		add("lines", part(change.Games, change.Lines))
	}
	// A game that went final says so after the sheet that shows it, snapshot
	// or lines, so a browser's "game over" never comes before its last line.
	for _, g := range change.Finals {
		add("final", part([]dataplatform.LiveSheetGame{g}, []dataplatform.LiveSheetLine{}))
	}
	for _, f := range frames {
		out.Bytes += len(f)
		h.send(f, Topics.sheet)
	}
	return out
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
	Plays     uint64       `json:"plays"` // changes to a game's plays taken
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
	st := Status{Streams: len(h.streams), Addresses: len(h.perAddr), Published: h.published, Plays: h.plays, Dropped: h.dropped}
	if h.sheet != nil {
		st.Sheet = &SheetStatus{
			GameDate: h.sheet.GameDate, WrittenAt: h.sheet.WrittenAt, ReceivedAt: h.received,
			Games: len(h.sheet.Games), Lines: len(h.sheet.Lines),
		}
	}
	return st
}
