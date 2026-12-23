package flows

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/court-vision/typestry/go/backend"
)

// fakeBackend stands in for the backend's step routes, and the data platform's and
// the features service's. The pickups' three have rows in memory, attempts scripted
// per pickup, every call counted; any other route answers what a test says it does
// (answers).
type fakeBackend struct {
	mu      sync.Mutex
	token   string
	rows    map[string]*fakeRow
	scripts map[string][]string // per pickup: "defer:<seconds>", "settle:<status>", "refuse:<http code>" or "hold", in turn
	calls   []string            // "<route> <id>"
	holding string              // the pickup whose attempt a "hold" step keeps waiting
	release chan struct{}       // lets it go on to its next step

	said map[string][]any // per path: what each call in turn is answered (the last one from then on): a
	// message, a bare answer, one cut off or held, or an HTTP code that refuses the call
	asked map[string][]string // per path: the bodies it was sent
}

// bare is an answer sent as it is, outside the services' envelope.
type bare string

// cutOff is an answer whose body breaks off after this.
type cutOff string

// held is a refusal that waits until the test closes it.
type held chan struct{}

// answers scripts a route: what each call to path is answered, in turn, the last
// one from then on. An int refuses the call with that HTTP code.
func (f *fakeBackend) answers(path string, said ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.said[path], f.asked[path] = said, nil
}

// askedOf is the bodies path was sent since it was scripted.
func (f *fakeBackend) askedOf(path string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.asked[path])
}

// say answers a scripted route, and says whether path is one.
func (f *fakeBackend) say(w http.ResponseWriter, path string, body io.Reader) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	said := f.said[path]
	if len(said) == 0 {
		return false
	}
	raw, _ := io.ReadAll(body)
	f.asked[path] = append(f.asked[path], string(raw))
	if len(said) > 1 {
		f.said[path] = said[1:]
	}
	if code, refused := said[0].(int); refused {
		http.Error(w, `{"message":"refused"}`, code)
		return true
	}
	if until, ok := said[0].(held); ok {
		f.mu.Unlock()
		<-until
		f.mu.Lock()
		http.Error(w, `{"message":"refused"}`, http.StatusServiceUnavailable)
		return true
	}
	w.Header().Set("Content-Type", "application/json")
	if text, ok := said[0].(cutOff); ok {
		w.Header().Set("Content-Length", strconv.Itoa(len(text)+1))
		_, _ = io.WriteString(w, string(text))
		return true
	}
	if text, ok := said[0].(bare); ok {
		_, _ = io.WriteString(w, string(text))
		return true
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "message": "", "data": said[0]})
	return true
}

type fakeRow struct {
	ID          string     `json:"id"`
	TeamID      int        `json:"team_id"`
	AddPlayerID int        `json:"add_player_id"`
	Status      string     `json:"status"`
	Attempts    int        `json:"attempts"`
	NotBeforeAt time.Time  `json:"not_before_at"`
	NextAttempt *time.Time `json:"next_attempt_at"`
}

func newFakeBackend(token string) *fakeBackend {
	return &fakeBackend{token: token, rows: map[string]*fakeRow{}, scripts: map[string][]string{},
		release: make(chan struct{}), said: map[string][]any{}, asked: map[string][]string{}}
}

// store puts a pending pickup in the table, as something other than its own flow would.
func (f *fakeBackend) store(id string, team int, due time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows[id] = &fakeRow{ID: id, TeamID: team, AddPlayerID: wemby, Status: "pending", NotBeforeAt: due}
}

func (f *fakeBackend) isHolding(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.holding == id
}

// letGo ends the attempt a "hold" step keeps waiting.
func (f *fakeBackend) letGo() {
	select {
	case f.release <- struct{}{}:
	case <-time.After(5 * time.Second):
	}
}

func (f *fakeBackend) script(id string, steps ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scripts[id] = steps
}

func (f *fakeBackend) callsFor(id string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []string{}
	for _, c := range f.calls {
		route, of, _ := strings.Cut(c, " ")
		if of == id {
			out = append(out, route)
		}
	}
	return out
}

func (f *fakeBackend) status(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r := f.rows[id]; r != nil {
		return r.Status
	}
	return ""
}

func (r *fakeRow) due() time.Time {
	if r.NextAttempt != nil && r.NextAttempt.After(r.NotBeforeAt) {
		return *r.NextAttempt
	}
	return r.NotBeforeAt
}

// rowOf reads the row in an answer, which flows itself never does.
func rowOf(a backend.PickupAnswer) fakeRow {
	var r fakeRow
	_ = json.Unmarshal(a.Pickup, &r)
	return r
}

func answerOf(outcome backend.PickupOutcome, r *fakeRow, refusal *backend.PickupRefusal) backend.PickupAnswer {
	a := backend.PickupAnswer{Outcome: outcome, Error: refusal}
	if r != nil {
		a.Pickup, _ = json.Marshal(r)
		if r.Status == "pending" {
			d := r.due()
			a.DueAt = &d
		}
	}
	return a
}

func (f *fakeBackend) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Header.Get("Authorization") == "Bearer "+f.token && f.say(w, req.URL.Path, req.Body) {
		return
	}
	parts := strings.Split(strings.Trim(req.URL.Path, "/"), "/") // v1 internal flows pickups {id} {route}
	if req.Method != http.MethodPost || len(parts) != 6 || strings.Join(parts[:4], "/") != "v1/internal/flows/pickups" {
		http.Error(w, `{"message":"no such route"}`, http.StatusNotFound)
		return
	}
	if req.Header.Get("Authorization") != "Bearer "+f.token {
		http.Error(w, `{"message":"bad token"}`, http.StatusUnauthorized)
		return
	}
	id, route := parts[4], parts[5]
	var body map[string]any
	_ = json.NewDecoder(req.Body).Decode(&body)

	if route == "attempt" { // a "hold" step: the call is counted, then waits until the test lets it go
		f.mu.Lock()
		hold := len(f.scripts[id]) > 0 && f.scripts[id][0] == "hold"
		if hold {
			f.scripts[id] = f.scripts[id][1:]
			f.holding = id
		}
		f.mu.Unlock()
		if hold {
			<-f.release
			f.mu.Lock()
			f.holding = ""
			f.mu.Unlock()
		}
	}

	f.mu.Lock()
	f.calls = append(f.calls, route+" "+id)
	var a backend.PickupAnswer
	refused := 0
	switch route {
	case "write":
		a = f.write(id, body)
	case "cancel":
		a = f.cancel(id, body)
	case "attempt":
		a, refused = f.attempt(id)
	}
	f.mu.Unlock()
	if refused != 0 {
		http.Error(w, `{"message":"refused"}`, refused)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "message": route, "data": a})
}

func (f *fakeBackend) write(id string, body map[string]any) backend.PickupAnswer {
	if r := f.rows[id]; r != nil {
		return answerOf(backend.PickupOutcomeStored, r, nil)
	}
	team, player := int(body["team_id"].(float64)), int(body["add_player_id"].(float64))
	for _, other := range f.rows {
		if other.TeamID == team && other.AddPlayerID == player && other.Status == "pending" {
			return answerOf(backend.PickupOutcomeDuplicate, nil, &backend.PickupRefusal{ErrorCode: "SCHEDULED_PICKUP_DUPLICATE",
				Message: "A pickup for that player is already scheduled"})
		}
	}
	at, _ := time.Parse(time.RFC3339Nano, body["not_before_at"].(string))
	f.rows[id] = &fakeRow{ID: id, TeamID: team, AddPlayerID: player, Status: "pending", NotBeforeAt: at}
	return answerOf(backend.PickupOutcomeStored, f.rows[id], nil)
}

func (f *fakeBackend) cancel(id string, body map[string]any) backend.PickupAnswer {
	r := f.rows[id]
	if r == nil || r.TeamID != int(body["team_id"].(float64)) {
		return answerOf(backend.PickupOutcomeNotFound, nil, nil)
	}
	if r.Status != "pending" {
		return answerOf(backend.PickupOutcomeNotPending, r, nil)
	}
	r.Status = "cancelled"
	return answerOf(backend.PickupOutcomeCancelled, r, nil)
}

// attempt answers as the backend's route does, or refuses the call with the
// HTTP code a "refuse:<code>" step names (the row untouched; the step is used up
// only when the row was due, like the others).
func (f *fakeBackend) attempt(id string) (backend.PickupAnswer, int) {
	r := f.rows[id]
	if r == nil {
		return answerOf(backend.PickupOutcomeNotFound, nil, nil), 0
	}
	if r.Status != "pending" {
		return answerOf(backend.PickupOutcomeSettled, r, nil), 0
	}
	if r.due().After(time.Now().Add(50 * time.Millisecond)) {
		return answerOf(backend.PickupOutcomeWaiting, r, nil), 0
	}
	step := "settle:executed"
	if s := f.scripts[id]; len(s) > 0 {
		step, f.scripts[id] = s[0], s[1:]
	}
	kind, value, _ := strings.Cut(step, ":")
	switch kind {
	case "refuse":
		code, _ := strconv.Atoi(value)
		return backend.PickupAnswer{}, code
	case "defer":
		secs, _ := strconv.ParseFloat(value, 64)
		next := time.Now().Add(time.Duration(secs * float64(time.Second)))
		r.NextAttempt = &next
	default:
		r.Status, r.NextAttempt = value, nil
	}
	r.Attempts++
	return answerOf(backend.PickupOutcomeAttempted, r, nil), 0
}
