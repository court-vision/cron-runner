package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// dbTimeout bounds one visit to the database, connecting included.
const dbTimeout = 5 * time.Second

// Person is what the database says of reaching one user.
type Person struct {
	Address  string // where the account's alerts go
	TeamsOwn string // the team's own address, "" when it has none
	// What the user picked for each kind of alert, for this team and for the account, and
	// the account's one choice for them all from before there were picks.
	TeamPicks, Picks map[string]string
	Delivery         string
	Devices          []Device
}

// Store is the shared database, as the one user role.sql makes. It connects for each
// visit: a notification is a rare thing, and a connection kept open between two costs
// Postgres memory all day.
type Store struct{ cfg *pgx.ConnConfig }

// NewStore reads the address and doesn't connect yet: the service starts with the
// database down too.
func NewStore(databaseURL string) (*Store, error) {
	cfg, err := pgx.ParseConfig(databaseURL)
	if err != nil {
		return nil, errors.New("DATABASE_URL can't be read") // its error quotes the address
	}
	cfg.ConnectTimeout = dbTimeout
	return &Store{cfg: cfg}, nil
}

func (s *Store) visit(ctx context.Context, do func(context.Context, *pgx.Conn) error) error {
	ctx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()
	conn, err := pgx.ConnectConfig(ctx, s.cfg.Copy())
	if err != nil {
		return fmt.Errorf("connecting: %w", err)
	}
	defer conn.Close(context.WithoutCancel(ctx))
	return do(ctx, conn)
}

// Find reads one user, with what their team has of its own when there is one. ErrNobody
// when there is no such user.
func (s *Store) Find(ctx context.Context, user UserID, team *TeamID) (Person, error) {
	var who Person
	err := s.visit(ctx, func(ctx context.Context, conn *pgx.Conn) error {
		var teamPicks, picks []byte
		err := conn.QueryRow(ctx, `
			SELECT COALESCE(NULLIF(a.email, ''), u.email), COALESCE(t.email, ''), t.channels, a.channels, COALESCE(a.delivery, '')
			FROM usr.users u
			LEFT JOIN usr.notification_preferences a ON a.user_id = u.user_id
			LEFT JOIN usr.notification_team_preferences t ON t.user_id = u.user_id AND t.team_id = $2
			WHERE u.user_id = $1`, int(user), (*int)(team)).
			Scan(&who.Address, &who.TeamsOwn, &teamPicks, &picks, &who.Delivery)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNobody
		}
		if err != nil {
			return err
		}
		who.TeamPicks, who.Picks = readPicks(teamPicks), readPicks(picks)
		rows, err := conn.Query(ctx,
			`SELECT id, endpoint, p256dh, auth FROM usr.push_subscriptions WHERE user_id = $1 ORDER BY id`, int(user))
		if err != nil {
			return err
		}
		who.Devices, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Device])
		return err
	})
	return who, err
}

// readPicks reads a channels column. What this build can't read is no pick: the alert
// then goes by the next one, and in the end by email.
func readPicks(raw []byte) map[string]string {
	var all map[string]any
	_ = json.Unmarshal(raw, &all)
	picks := map[string]string{}
	for kind, way := range all {
		if text, ok := way.(string); ok {
			picks[kind] = text
		}
	}
	return picks
}

// Record keeps the devices' rows true after a push: a gone one is deleted, one that took
// it is stamped, and one that failed otherwise has the failure counted. Each only as it
// was sent to: a row that has new keys since, or another owner, is a new subscription
// that these outcomes say nothing about.
func (s *Store) Record(ctx context.Context, user UserID, devices []Device, outcomes []Outcome) error {
	if len(devices) == 0 {
		return nil
	}
	return s.visit(ctx, func(ctx context.Context, conn *pgx.Conn) error {
		batch := &pgx.Batch{}
		for i, d := range devices {
			same := []any{d.ID, int(user), d.P256dh}
			switch o := outcomes[i]; {
			case o.Gone:
				batch.Queue(`DELETE FROM usr.push_subscriptions WHERE id = $1 AND user_id = $2 AND p256dh = $3`, same...)
			case o.OK:
				batch.Queue(`UPDATE usr.push_subscriptions
					SET last_sent_at = now() AT TIME ZONE 'UTC', failures = 0, last_error = NULL
					WHERE id = $1 AND user_id = $2 AND p256dh = $3`, same...)
			default:
				batch.Queue(`UPDATE usr.push_subscriptions SET failures = failures + 1, last_error = $4
					WHERE id = $1 AND user_id = $2 AND p256dh = $3`, append(same, o.Why)...)
			}
		}
		return conn.SendBatch(ctx, batch).Close()
	})
}
