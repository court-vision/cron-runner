// Package wire is the live wire: live stats pushed to the browsers that have
// the app open, as server-sent events.
//
// The live-stats job (internal/jobs) calls the data-platform every 5 s while
// games are on. When a run's writes are in, its answer carries the night as the
// run left it: every game's newest score snapshot and every player's line (the
// data-platform's services/live_sheet.py). The clock hands that sheet to the
// wire (Forwarder, here), and the wire (cmd/live-wire, its own Railway service)
// streams what changed to every open browser. The writer's own answer is the
// push: nothing watches a table, and the clock stays the only thing that
// ticks. The "Pushed live stats" plan has the why.
//
// The wire is a small pub/sub: the clock publishes, a stream (GET
// /v1/live/stream?topics=) subscribes to topics, and the hub sends each event to
// the streams that take it. Nothing in it is a browser's: whatever can hold an
// HTTP request open can subscribe, a terminal too.
//
// On the topic "sheet" (the one a stream gets when it asks for none), each event
// a LiveSheet:
//
//	snapshot  when it connects, and when the night changes: the whole sheet
//	lines     after a run that changed something: only the games and lines
//	          that changed, whole
//	final     a game whose status went to final (3) on that run: that game
//
// On "plays" (every game) and "plays:<game id>" (one game), each event a
// PlaysChange:
//
//	plays     what a read of one game's plays changed: plays new or corrected,
//	          whole, those the NBA took back, and the revision that leads to
//
// The wire keeps no plays. A subscriber reads the game from the API (GET
// /v1/games/{date}/{game_id}/plays) once, lays each change over it, and reads it
// again when a revision was skipped and each time its stream comes up.
//
// Every stream also gets a comment line every 20 s, so idle proxies keep it,
// and an end after 10 minutes (Railway closes a request at 15), after which the
// browser reconnects on its own; on the sheet it gets a fresh snapshot. Nothing on the wire
// is private: it is what the API already serves to anyone.
//
// The messages are the data-platform's, so their types come from that service's
// contract (typestry), here and in the browser. A sheet passes through these
// types: a field the data-platform adds goes out once this build knows it.
package wire

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"

	"github.com/court-vision/typestry/go/dataplatform"
)

// Final is the game_status of a game that is over.
const Final = 3

func gameKey(g dataplatform.LiveSheetGame) dataplatform.NBAGameID { return g.GameID }

// lineID tells lines apart: a player has one per game.
type lineID struct {
	game   dataplatform.NBAGameID
	player dataplatform.NBAPlayerID
}

func lineKey(l dataplatform.LiveSheetLine) lineID { return lineID{l.GameID, l.PlayerID} }

// Every run writes every line and snapshot anew, which moves their stamps, so
// two that differ only in those are the same.

func sameGame(a, b dataplatform.LiveSheetGame) bool {
	a.CapturedAt, b.CapturedAt = nil, nil
	return reflect.DeepEqual(a, b)
}

func sameLine(a, b dataplatform.LiveSheetLine) bool {
	a.LastUpdated, b.LastUpdated = nil, nil
	return reflect.DeepEqual(a, b)
}

// ParseSheet reads a sheet as the data-platform sends it and checks that every
// game and line can be told apart: each has its ids, and none is there twice
// (Diff keys them, so a twin would hide a change or a row gone).
func ParseSheet(body []byte) (*dataplatform.LiveSheet, error) {
	var s dataplatform.LiveSheet
	if err := json.Unmarshal(body, &s); err != nil {
		return nil, fmt.Errorf("not a sheet: %w", err)
	}
	if s.GameDate == "" {
		return nil, errors.New("sheet has no game_date")
	}
	games := make(map[dataplatform.NBAGameID]bool, len(s.Games))
	for _, g := range s.Games {
		k := gameKey(g)
		if k == "" {
			return nil, errors.New("a game has no game_id")
		}
		if games[k] {
			return nil, fmt.Errorf("game %s is on the sheet twice", k)
		}
		games[k] = true
	}
	lines := make(map[lineID]bool, len(s.Lines))
	for _, l := range s.Lines {
		k := lineKey(l)
		if k.game == "" || k.player == 0 {
			return nil, errors.New("a line has no game_id or player_id")
		}
		if lines[k] {
			return nil, fmt.Errorf("player %d's line in game %s is on the sheet twice", k.player, k.game)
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
	Games    []dataplatform.LiveSheetGame // games new or changed, whole (none on a snapshot)
	Lines    []dataplatform.LiveSheetLine // lines new or changed, whole (none on a snapshot)
	Finals   []dataplatform.LiveSheetGame // games that went final on this sheet, snapshot or not
}

// Empty reports whether the sheet changed nothing.
func (c Change) Empty() bool {
	return !c.Snapshot && len(c.Games) == 0 && len(c.Lines) == 0 && len(c.Finals) == 0
}

// FinalIDs names the games that went final.
func (c Change) FinalIDs() []string {
	ids := make([]string, len(c.Finals))
	for i, g := range c.Finals {
		ids[i] = string(g.GameID)
	}
	return ids
}

// Diff is what next changed from prev (nil: none yet).
func Diff(prev, next *dataplatform.LiveSheet) Change {
	if prev == nil || prev.GameDate != next.GameDate {
		return Change{Snapshot: true}
	}
	games, gameGone := changed(prev.Games, next.Games, gameKey, sameGame)
	lines, lineGone := changed(prev.Lines, next.Lines, lineKey, sameLine)
	finals := wentFinal(prev.Games, next.Games)
	if gameGone || lineGone {
		return Change{Snapshot: true, Finals: finals}
	}
	return Change{Games: games, Lines: lines, Finals: finals}
}

// changed is every item of next that is new or not the same as it was in prev,
// and whether one of prev's is gone.
func changed[T any, K comparable](prev, next []T, key func(T) K, same func(a, b T) bool) (moved []T, gone bool) {
	before := make(map[K]T, len(prev))
	for _, item := range prev {
		before[key(item)] = item
	}
	moved = []T{} // a sheet's lists are never null
	for _, item := range next {
		old, was := before[key(item)]
		if !was || !same(old, item) {
			moved = append(moved, item)
		}
		delete(before, key(item))
	}
	return moved, len(before) > 0
}

// wentFinal is every game that is over in next and was not in prev.
func wentFinal(prev, next []dataplatform.LiveSheetGame) []dataplatform.LiveSheetGame {
	over := make(map[dataplatform.NBAGameID]bool, len(prev))
	for _, g := range prev {
		over[g.GameID] = g.GameStatus == Final
	}
	var finals []dataplatform.LiveSheetGame
	for _, g := range next {
		if g.GameStatus == Final && !over[g.GameID] {
			finals = append(finals, g)
		}
	}
	return finals
}
