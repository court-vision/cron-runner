package wire

import (
	"strings"
	"testing"

	"github.com/court-vision/typestry/go/dataplatform"
)

// A night as the data-platform sends it: Wemby's game in play and a game not
// yet tipped.
const night = `{
  "game_date": "2026-12-11",
  "written_at": "2026-12-12T01:30:00.250000",
  "games": [
    {"game_id": "0022600400", "home_team": "SAS", "away_team": "DAL", "home_score": 61, "away_score": 58,
     "period": 3, "game_clock": "PT08M12.00S", "game_status": 2, "captured_at": "2026-12-12T01:30:00.100000"},
    {"game_id": "0022600401", "home_team": "LAL", "away_team": "GSW", "home_score": 0, "away_score": 0,
     "period": 0, "game_clock": "", "game_status": 1, "captured_at": "2026-12-12T01:29:45.000000"}
  ],
  "lines": [
    {"player_id": 1641705, "espn_id": 5104157, "player_name": "Victor Wembanyama", "game_id": "0022600400",
     "game_date": "2026-12-11", "game_status": 2, "period": 3, "game_clock": "PT08M12.00S", "fpts": 41,
     "pts": 22, "reb": 9, "ast": 3, "stl": 1, "blk": 4, "tov": 2, "min": 27, "fgm": 8, "fga": 15,
     "fg3m": 2, "fg3a": 5, "ftm": 4, "fta": 5, "last_updated": "2026-12-12T01:30:00.250000"},
    {"player_id": 1628973, "espn_id": 4277811, "player_name": "De'Aaron Fox", "game_id": "0022600400",
     "game_date": "2026-12-11", "game_status": 2, "period": 3, "game_clock": "PT08M12.00S", "fpts": 25,
     "pts": 15, "reb": 3, "ast": 6, "stl": 1, "blk": 0, "tov": 3, "min": 25, "fgm": 6, "fga": 13,
     "fg3m": 1, "fg3a": 4, "ftm": 2, "fta": 2, "last_updated": "2026-12-12T01:30:00.250000"}
  ]
}`

func mustSheet(t *testing.T, body string) *dataplatform.LiveSheet {
	t.Helper()
	s, err := ParseSheet([]byte(body))
	if err != nil {
		t.Fatalf("ParseSheet: %v", err)
	}
	return s
}

// edit is night with each old string replaced by its new one (in order, once).
func edit(t *testing.T, pairs ...string) string {
	t.Helper()
	s := night
	for i := 0; i+1 < len(pairs); i += 2 {
		if !strings.Contains(s, pairs[i]) {
			t.Fatalf("edit: %q not in the night", pairs[i])
		}
		s = strings.Replace(s, pairs[i], pairs[i+1], 1)
	}
	return s
}

func TestParseSheetRefusesWhatCantBeToldApart(t *testing.T) {
	for name, body := range map[string]string{
		"not json":          `{`,
		"no date":           `{"games": [], "lines": []}`,
		"game without id":   `{"game_date": "2026-12-11", "games": [{"home_team": "SAS"}]}`,
		"line without id":   `{"game_date": "2026-12-11", "lines": [{"game_id": "0022600400"}]}`,
		"line without game": `{"game_date": "2026-12-11", "lines": [{"player_id": 1641705}]}`,
		"game twice":        `{"game_date": "2026-12-11", "games": [{"game_id": "0022600400"}, {"game_id": "0022600400"}]}`,
		"line twice": `{"game_date": "2026-12-11", "lines": [{"game_id": "0022600400", "player_id": 1641705},
			{"game_id": "0022600400", "player_id": 1641705, "fpts": 44}]}`,
	} {
		if _, err := ParseSheet([]byte(body)); err == nil {
			t.Errorf("%s: ParseSheet took it", name)
		}
	}
	s := mustSheet(t, night)
	if s.GameDate != "2026-12-11" || len(s.Games) != 2 || len(s.Lines) != 2 || *s.WrittenAt != "2026-12-12T01:30:00.250000" {
		t.Fatalf("parsed %+v", s)
	}
}

func TestTheFirstSheetAndANewNightAreSnapshots(t *testing.T) {
	s := mustSheet(t, night)
	if c := Diff(nil, s); !c.Snapshot {
		t.Fatalf("first sheet: %+v", c)
	}
	next := mustSheet(t, strings.ReplaceAll(night, "2026-12-11", "2026-12-12"))
	if c := Diff(s, next); !c.Snapshot {
		t.Fatalf("new night: %+v", c)
	}
}

func TestOnlyStampsMovedIsNoChange(t *testing.T) {
	prev := mustSheet(t, night)
	next := mustSheet(t, strings.ReplaceAll(night, "2026-12-12T01:30:00", "2026-12-12T01:30:15"))
	if c := Diff(prev, next); !c.Empty() {
		t.Fatalf("stamps only: %+v", c)
	}
}

// A value that may be null is compared by what it is, not by where it is kept.
func TestAValueGoneNullIsAChange(t *testing.T) {
	prev := mustSheet(t, night)
	next := mustSheet(t, edit(t, `"espn_id": 5104157`, `"espn_id": null`, `"period": 0, "game_clock": ""`, `"period": null, "game_clock": null`))
	c := Diff(prev, next)
	if len(c.Lines) != 1 || c.Lines[0].ESPNID != nil || len(c.Games) != 1 || c.Games[0].Period != nil {
		t.Fatalf("a null: %+v", c)
	}
}

func TestAChangedLineGoesOutWhole(t *testing.T) {
	prev := mustSheet(t, night)
	next := mustSheet(t, edit(t, `"fpts": 41,
     "pts": 22`, `"fpts": 44,
     "pts": 24`))
	c := Diff(prev, next)
	if c.Snapshot || len(c.Games) != 0 || len(c.Finals) != 0 || len(c.Lines) != 1 {
		t.Fatalf("one line changed: %+v", c)
	}
	if l := c.Lines[0]; l.PlayerName != "Victor Wembanyama" || l.Fpts != 44 || l.Reb != 9 {
		t.Fatalf("the line: %+v", l)
	}
}

func TestANewLineAndAScoreGoOut(t *testing.T) {
	prev := mustSheet(t, night)
	next := mustSheet(t, edit(t,
		`"home_score": 61`, `"home_score": 63`,
		`"ftm": 2, "fta": 2, "last_updated": "2026-12-12T01:30:00.250000"}`,
		`"ftm": 2, "fta": 2, "last_updated": "2026-12-12T01:30:00.250000"},
    {"player_id": 1630577, "espn_id": 4433255, "player_name": "Julian Champagnie", "game_id": "0022600400",
     "game_date": "2026-12-11", "game_status": 2, "period": 3, "game_clock": "PT08M12.00S", "fpts": 6,
     "pts": 3, "reb": 2, "ast": 0, "stl": 0, "blk": 0, "tov": 0, "min": 9, "fgm": 1, "fga": 3,
     "fg3m": 1, "fg3a": 3, "ftm": 0, "fta": 0, "last_updated": "2026-12-12T01:30:00.250000"}`))
	c := Diff(prev, next)
	if c.Snapshot || len(c.Games) != 1 || len(c.Lines) != 1 || len(c.Finals) != 0 {
		t.Fatalf("a score and a new line: %+v", c)
	}
	if c.Games[0].HomeScore != 63 || c.Lines[0].PlayerID != 1630577 {
		t.Fatalf("what went out: %+v %+v", c.Games[0], c.Lines[0])
	}
}

func TestAGameGoingFinalIsNamedOnce(t *testing.T) {
	prev := mustSheet(t, night)
	final := edit(t, `"period": 3, "game_clock": "PT08M12.00S", "game_status": 2,`, `"period": 4, "game_clock": "", "game_status": 3,`)
	next := mustSheet(t, final)
	c := Diff(prev, next)
	if len(c.Finals) != 1 || c.Finals[0].GameID != "0022600400" || len(c.Games) != 1 {
		t.Fatalf("went final: %+v", c)
	}
	again := mustSheet(t, final)
	if c := Diff(next, again); !c.Empty() {
		t.Fatalf("already final: %+v", c)
	}
}

func TestSomethingGoneIsASnapshot(t *testing.T) {
	prev := mustSheet(t, night)
	noFox := mustSheet(t, night)
	noFox.Lines = noFox.Lines[:1]
	if c := Diff(prev, noFox); !c.Snapshot {
		t.Fatalf("a line gone: %+v", c)
	}
	noLate := mustSheet(t, night)
	noLate.Games = noLate.Games[:1]
	if c := Diff(prev, noLate); !c.Snapshot {
		t.Fatalf("a game gone: %+v", c)
	}
}

// A run that drops a row as a game ends still names the game as final: the
// snapshot carries the sheet, the final still has to follow it.
func TestAFinalSurvivesASnapshot(t *testing.T) {
	prev := mustSheet(t, night)
	final := edit(t, `"period": 3, "game_clock": "PT08M12.00S", "game_status": 2,`, `"period": 4, "game_clock": "", "game_status": 3,`)
	noFox := mustSheet(t, final)
	noFox.Lines = noFox.Lines[:1]
	if c := Diff(prev, noFox); !c.Snapshot || len(c.Finals) != 1 || c.Finals[0].GameID != "0022600400" || len(c.Games) != 0 {
		t.Fatalf("a line gone as the game ended: %+v", c)
	}
	noLate := mustSheet(t, final)
	noLate.Games = noLate.Games[:1]
	if c := Diff(prev, noLate); !c.Snapshot || len(c.Finals) != 1 || c.Finals[0].GameID != "0022600400" {
		t.Fatalf("a game gone as another ended: %+v", c)
	}
}
