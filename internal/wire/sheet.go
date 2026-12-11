// Package wire is the live wire: live stats pushed to the browsers that have
// the app open, as server-sent events.
//
// The live-stats job (internal/jobs) calls the data-platform every 15 s while
// games are on. When a run's writes are in, its answer carries the night as the
// run left it: every game's newest score snapshot and every player's line (the
// data-platform's services/live_sheet.py). cron-runner hands that sheet to the
// wire (Forwarder, here), and the wire (cmd/live-wire, its own Railway service)
// streams what changed to every open browser. The writer's own answer is the
// push: nothing watches a table, and cron-runner stays the only thing that
// ticks. The "Pushed live stats" plan has the why.
//
// What a browser gets, on one stream (GET /v1/live/stream):
//
//	snapshot  when it connects, and when the night changes: the whole sheet
//	lines     after a run that changed something: only the games and lines
//	          that changed, whole
//	final     a game whose status went to final (3) on that run: its id
//
// plus a comment line every 20 s so idle proxies keep the stream, and an end
// after 10 minutes (Railway closes a request at 15), after which the browser
// reconnects on its own and gets a fresh snapshot. Nothing on the stream is
// private: it is what GET /v1/live/players/today already serves to anyone.
package wire

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
)

// Item is one game or one line, its fields as the data-platform wrote them.
// The wire forwards every field and compares all but the stamps.
type Item map[string]json.RawMessage

// Sheet is the night as one live run left it (data-platform's LiveSheet).
type Sheet struct {
	GameDate  string  `json:"game_date"`
	WrittenAt *string `json:"written_at"` // the newest stamp on it, UTC without an offset
	Games     []Item  `json:"games"`
	Lines     []Item  `json:"lines"`
}

// stamps change on every run (every line is rewritten each time), so two
// items that differ only in them are the same.
var stamps = map[string]bool{"last_updated": true, "captured_at": true}

// same reports whether a and b hold the same values, stamps aside. Both come
// from the same writer, so equal values are equal bytes.
func same(a, b Item) bool {
	for k, v := range a {
		if stamps[k] {
			continue
		}
		if w, ok := b[k]; !ok || !bytes.Equal(v, w) {
			return false
		}
	}
	for k := range b {
		if _, ok := a[k]; !ok && !stamps[k] {
			return false
		}
	}
	return true
}

func gameKey(g Item) string { return string(g["game_id"]) }

// A player has one line per game.
func lineKey(l Item) string { return string(l["game_id"]) + "|" + string(l["player_id"]) }

// status is a game's game_status (1 scheduled, 2 in play, 3 final); 0 when unreadable.
func status(g Item) int {
	n, err := strconv.Atoi(string(g["game_status"]))
	if err != nil {
		return 0
	}
	return n
}

// Final is the game_status of a game that is over.
const Final = 3

// ParseSheet reads a sheet as the data-platform sends it and checks that every
// game and line can be told apart: each has its ids, and none is there twice
// (Diff keys them, so a twin would hide a change or a row gone).
func ParseSheet(body []byte) (*Sheet, error) {
	var s Sheet
	if err := json.Unmarshal(body, &s); err != nil {
		return nil, fmt.Errorf("not a sheet: %w", err)
	}
	if s.GameDate == "" {
		return nil, errors.New("sheet has no game_date")
	}
	games := make(map[string]bool, len(s.Games))
	for _, g := range s.Games {
		if len(g["game_id"]) == 0 {
			return nil, errors.New("a game has no game_id")
		}
		k := gameKey(g)
		if games[k] {
			return nil, fmt.Errorf("game %s is on the sheet twice", k)
		}
		games[k] = true
	}
	lines := make(map[string]bool, len(s.Lines))
	for _, l := range s.Lines {
		if len(l["game_id"]) == 0 || len(l["player_id"]) == 0 {
			return nil, errors.New("a line has no game_id or player_id")
		}
		k := lineKey(l)
		if lines[k] {
			return nil, fmt.Errorf("line %s is on the sheet twice", k)
		}
		lines[k] = true
	}
	return &s, nil
}

// Change is what a sheet changed from the one before it.
type Change struct {
	// Snapshot: the whole sheet goes out. The first sheet, a new night, or a
	// game or line gone (the rare case of a row deleted) are not worth a diff.
	Snapshot bool
	Games    []Item   // games new or changed, whole (none on a snapshot)
	Lines    []Item   // lines new or changed, whole (none on a snapshot)
	Finals   []string // ids of games that went final on this sheet, snapshot or not
}

// Empty reports whether the sheet changed nothing.
func (c Change) Empty() bool {
	return !c.Snapshot && len(c.Games) == 0 && len(c.Lines) == 0 && len(c.Finals) == 0
}

// Diff is what next changed from prev (nil: none yet).
func Diff(prev, next *Sheet) Change {
	if prev == nil || prev.GameDate != next.GameDate {
		return Change{Snapshot: true}
	}
	var c Change
	games := make(map[string]Item, len(prev.Games))
	for _, g := range prev.Games {
		games[gameKey(g)] = g
	}
	seen := 0
	for _, g := range next.Games {
		old, ok := games[gameKey(g)]
		if ok {
			seen++
		}
		if !ok || !same(old, g) {
			c.Games = append(c.Games, g)
		}
		if status(g) == Final && (!ok || status(old) != Final) {
			var id string
			if json.Unmarshal(g["game_id"], &id) != nil {
				id = string(g["game_id"])
			}
			c.Finals = append(c.Finals, id)
		}
	}
	if seen < len(games) {
		return Change{Snapshot: true, Finals: c.Finals}
	}
	lines := make(map[string]Item, len(prev.Lines))
	for _, l := range prev.Lines {
		lines[lineKey(l)] = l
	}
	seen = 0
	for _, l := range next.Lines {
		old, ok := lines[lineKey(l)]
		if ok {
			seen++
		}
		if !ok || !same(old, l) {
			c.Lines = append(c.Lines, l)
		}
	}
	if seen < len(lines) {
		return Change{Snapshot: true, Finals: c.Finals}
	}
	return c
}
