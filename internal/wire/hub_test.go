package wire

import (
	"strings"
	"testing"

	"github.com/court-vision/typestry/go/dataplatform"
)

// sheetOnly is what a stream that names no topic subscribes to.
var sheetOnly = Topics{Sheet: true}

func publish(t *testing.T, h *Hub, body string) Published {
	t.Helper()
	return h.Publish(mustSheet(t, body))
}

// data is the sheet an event frame carries, or t fails: every event carries one.
func data(t *testing.T, frame string) dataplatform.LiveSheet {
	t.Helper()
	_, body, _ := strings.Cut(frame, "\ndata: ")
	return *mustSheet(t, body)
}

// finalOf checks a frame against the final event of the night's first game.
func finalOf(t *testing.T, id, frame string) {
	t.Helper()
	s := data(t, frame)
	if !strings.HasPrefix(frame, "id: "+id+"\nevent: final\n") || !strings.HasSuffix(frame, `"lines":[]}`+"\n\n") ||
		s.GameDate != "2026-12-11" || len(s.Games) != 1 || s.Games[0].GameID != "0022600400" || s.Games[0].GameStatus != Final {
		t.Fatalf("final frame: %q", frame)
	}
}

// queued is every frame waiting on st.
func queued(st *stream) []string {
	var out []string
	for {
		select {
		case f := <-st.frames:
			out = append(out, string(f))
		default:
			return out
		}
	}
}

func TestAStreamStartsFromTheHeldSheet(t *testing.T) {
	h := NewHub(10, 10, 4)
	st, first, err := h.join("1.2.3.4", sheetOnly)
	if err != nil || first != nil {
		t.Fatalf("before any sheet: first %q, err %v", first, err)
	}
	p := publish(t, h, night)
	if p.Kind() != "snapshot" || p.Streams != 1 {
		t.Fatalf("first sheet: %+v", p)
	}
	frames := queued(st)
	if len(frames) != 1 || !strings.HasPrefix(frames[0], "id: 1\nevent: snapshot\ndata: {\"game_date\":\"2026-12-11\"") ||
		!strings.HasSuffix(frames[0], "}\n\n") || strings.Count(frames[0], "\n") != 4 {
		t.Fatalf("snapshot frame: %q", frames)
	}

	late, first, err := h.join("5.6.7.8", sheetOnly)
	if err != nil || !strings.HasPrefix(string(first), "id: 1\nevent: snapshot\n") {
		t.Fatalf("a later stream starts from the sheet: %q, %v", first, err)
	}
	if queued(late) != nil {
		t.Fatal("a later stream was sent the first sheet twice")
	}
}

func TestARunSendsWhatChangedAndThenTheFinals(t *testing.T) {
	h := NewHub(10, 10, 4)
	publish(t, h, night)
	st, _, _ := h.join("1.2.3.4", sheetOnly)

	if p := publish(t, h, strings.ReplaceAll(night, "01:30:00", "01:30:15")); p.Kind() != "none" || p.Bytes != 0 {
		t.Fatalf("stamps only: %+v", p)
	}
	if f := queued(st); f != nil {
		t.Fatalf("stamps only sent %q", f)
	}

	final := strings.Replace(night, `"period": 3, "game_clock": "PT08M12.00S", "game_status": 2,`, `"period": 4, "game_clock": "", "game_status": 3,`, 1)
	final = strings.Replace(final, `"fpts": 41`, `"fpts": 52`, 1)
	p := publish(t, h, final)
	if p.Kind() != "lines" || len(p.Change.Finals) != 1 {
		t.Fatalf("final: %+v", p)
	}
	frames := queued(st)
	if len(frames) != 2 {
		t.Fatalf("want lines then final, got %q", frames)
	}
	if !strings.HasPrefix(frames[0], "id: 2\nevent: lines\ndata: ") || !strings.Contains(frames[0], `"fpts":52`) ||
		strings.Contains(frames[0], "De'Aaron Fox") || !strings.Contains(frames[0], `"games":[{`) {
		t.Fatalf("lines frame: %q", frames[0])
	}
	finalOf(t, "3", frames[1])
	if p.Bytes != len(frames[0])+len(frames[1]) {
		t.Fatalf("bytes %d, frames %d", p.Bytes, len(frames[0])+len(frames[1]))
	}
}

func TestAStreamThatFallsBehindIsCut(t *testing.T) {
	h := NewHub(10, 10, 1)
	st, _, _ := h.join("1.2.3.4", sheetOnly)
	publish(t, h, night)
	publish(t, h, strings.ReplaceAll(night, "2026-12-11", "2026-12-12"))
	select {
	case <-st.gone:
	default:
		t.Fatal("a stream two frames behind with room for one was kept")
	}
	if s := h.Status(); s.Streams != 0 || s.Dropped != 1 || s.Addresses != 0 {
		t.Fatalf("status: %+v", s)
	}
	h.leave(st) // the stream's own leave after the cut changes nothing
	if s := h.Status(); s.Streams != 0 || s.Dropped != 1 {
		t.Fatalf("status after leave: %+v", s)
	}
}

func TestTheCaps(t *testing.T) {
	h := NewHub(3, 2, 4)
	a1, _, _ := h.join("1.2.3.4", sheetOnly)
	if _, _, err := h.join("1.2.3.4", sheetOnly); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.join("1.2.3.4", sheetOnly); err != ErrTooMany {
		t.Fatalf("third from one address: %v", err)
	}
	if _, _, err := h.join("5.6.7.8", sheetOnly); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.join("9.9.9.9", sheetOnly); err != ErrFull {
		t.Fatalf("over the wire's cap: %v", err)
	}
	h.leave(a1)
	if _, _, err := h.join("1.2.3.4", sheetOnly); err != nil {
		t.Fatalf("a place freed: %v", err)
	}
	h.CloseAll()
	select {
	case <-a1.gone:
	default:
		t.Fatal("left stream not closed")
	}
	if s := h.Status(); s.Streams != 0 || s.Addresses != 0 {
		t.Fatalf("after CloseAll: %+v", s)
	}
	if st, _, err := h.join("1.2.3.4", sheetOnly); err != ErrClosed || st != nil {
		t.Fatalf("a join while shutting down: %v", err)
	}
	if s := h.Status(); s.Streams != 0 || s.Addresses != 0 {
		t.Fatalf("a refused join took a place: %+v", s)
	}
}

func TestASnapshotRunStillSendsItsFinals(t *testing.T) {
	h := NewHub(10, 10, 4)
	publish(t, h, night)
	st, _, _ := h.join("1.2.3.4", sheetOnly)

	// The game ends and, in the same run, the not-yet-tipped game's row goes.
	final := strings.Replace(night, `"period": 3, "game_clock": "PT08M12.00S", "game_status": 2,`, `"period": 4, "game_clock": "", "game_status": 3,`, 1)
	s := mustSheet(t, final)
	s.Games = s.Games[:1]
	p := h.Publish(s)
	if p.Kind() != "snapshot" || len(p.Change.Finals) != 1 {
		t.Fatalf("snapshot with a final: %+v", p)
	}
	frames := queued(st)
	if len(frames) != 2 || !strings.HasPrefix(frames[0], "id: 2\nevent: snapshot\n") {
		t.Fatalf("want the snapshot then the final, got %q", frames)
	}
	finalOf(t, "3", frames[1])
	if p.Bytes != len(frames[0])+len(frames[1]) {
		t.Fatalf("bytes %d, frames %d", p.Bytes, len(frames[0])+len(frames[1]))
	}
}

func TestStatusShowsTheHeldSheet(t *testing.T) {
	h := NewHub(10, 10, 4)
	if s := h.Status(); s.Sheet != nil {
		t.Fatalf("no sheet yet: %+v", s.Sheet)
	}
	publish(t, h, night)
	s := h.Status()
	if s.Published != 1 || s.Sheet == nil || s.Sheet.GameDate != "2026-12-11" || s.Sheet.Games != 2 || s.Sheet.Lines != 2 {
		t.Fatalf("status: %+v %+v", s, s.Sheet)
	}
}
