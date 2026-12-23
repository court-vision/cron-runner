package wire

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/court-vision/typestry/go/dataplatform"
)

// PlaysChanges is the body of POST /v1/plays: what one or more reads of the
// plays changed, oldest first. A game can be in it more than once.
type PlaysChanges struct {
	Changes []dataplatform.PlaysChange `json:"changes"`
}

// ParsePlays reads the changes the clock sends and checks that each says which
// game it is of and which revision it leads to: a subscriber can't place one
// that doesn't.
func ParsePlays(body []byte) ([]dataplatform.PlaysChange, error) {
	var p PlaysChanges
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, fmt.Errorf("not plays: %w", err)
	}
	for _, c := range p.Changes {
		if c.GameID == "" {
			return nil, errors.New("a change has no game_id")
		}
		if c.Rev < 1 {
			return nil, fmt.Errorf("game %s's change has no rev", c.GameID)
		}
	}
	return p.Changes, nil
}

// PublishedPlays is what one batch of changes did.
type PublishedPlays struct {
	Sent  int // frames queued, over every stream
	Bytes int // the frames' size, each once
}

// PublishPlays sends each change to the streams that take its game, one event
// a change. The hub holds none of it: a stream that starts later, or misses
// one, reads the game from the API and goes on from there (PlaysChange.rev).
func (h *Hub) PublishPlays(changes []dataplatform.PlaysChange) PublishedPlays {
	var out PublishedPlays
	h.mu.Lock()
	defer h.mu.Unlock()
	h.plays += uint64(len(changes))
	for _, c := range changes {
		data, _ := json.Marshal(c)
		h.seq++
		f := frame(h.seq, "plays", data)
		out.Bytes += len(f)
		out.Sent += h.send(f, func(t Topics) bool { return t.playsOf(c.GameID) })
	}
	return out
}
