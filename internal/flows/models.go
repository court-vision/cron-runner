package flows

import "time"

// The messages the Pickup object takes and the answers its steps get, typed by
// hand for the pilot. Step 2 of the plan (the catalog in cv-core) generates them
// from one file, beside the backend's pydantic models; until then the backend's
// side is schemas/scheduled_pickup.py (PickupFlowWriteReq, PickupStepAnswer).
// Keep the two in step.
//
// State and journals only grow: a field added here is optional (a pointer or
// omitempty), so a command or an answer journaled by an older build still reads.

// SchedulePickup is the command: a pickup the backend has checked against the
// board and the pool, to store under the object's key (an id the backend took
// from the table's sequence) and to make at its time.
type SchedulePickup struct {
	UserID          int        `json:"user_id"`
	TeamID          int        `json:"team_id"`
	AddPlayerID     int        `json:"add_player_id"`
	DropPlayerID    *int       `json:"drop_player_id,omitempty"`
	AddName         string     `json:"add_name"`
	AddTeam         *string    `json:"add_team,omitempty"`
	DropName        *string    `json:"drop_name,omitempty"`
	DropTeam        *string    `json:"drop_team,omitempty"`
	ScoringPeriodID int        `json:"scoring_period_id"`
	NBADate         string     `json:"nba_date"` // YYYY-MM-DD
	NotBeforeAt     time.Time  `json:"not_before_at"`
	DeadlineAt      *time.Time `json:"deadline_at,omitempty"`
	MadeByAutopilot bool       `json:"made_by_autopilot"`
}

// CancelPickup is the command: cancel the pickup, if it is this team's and
// nothing is making it right now.
type CancelPickup struct {
	TeamID int `json:"team_id"`
}

// StepAnswer is what a backend step route answers about one pickup. Business
// outcomes are answers, not errors:
//
//   - write:   stored | duplicate (another pending pickup of that player) |
//     refused (the drop is a player an active stream lane holds) | conflict
//     (the id is another pickup's, or one the sequence never handed out)
//   - cancel:  cancelled | not_pending | in_progress | not_found
//   - attempt: attempted (this call ran the attempt) | waiting (not due, or
//     another attempt holds it) | settled (it had already ended) | not_found
//
// Pickup is the row as the desk shows it (the backend's ScheduledPickup),
// passed back untouched. DueAt is when the next attempt is due while the row is
// pending, else nil: the object's timer. Error carries a refusal's error_code,
// message and data, for the backend to raise again.
type StepAnswer struct {
	Outcome string         `json:"outcome"`
	Pickup  map[string]any `json:"pickup,omitempty"`
	DueAt   *time.Time     `json:"due_at,omitempty"`
	Error   map[string]any `json:"error,omitempty"`
}

// The step outcomes the object acts on.
const (
	Stored     = "stored"
	Cancelled  = "cancelled"
	NotPending = "not_pending"
)
