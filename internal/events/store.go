package events

import (
	"context"
	"encoding/json"
	"time"

	"cron-runner/internal/task"

	"github.com/jackc/pgx/v5/pgxpool"
)

// PGStore is Store over Postgres (ops.events, ops.events_handled).
type PGStore struct {
	pool *pgxpool.Pool
}

// NewPGStore opens a small pool on databaseURL. It does not connect until used.
func NewPGStore(ctx context.Context, databaseURL string) (*PGStore, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, err
	}
	cfg.MaxConns = 4
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &PGStore{pool: pool}, nil
}

// Close closes the pool.
func (s *PGStore) Close() { s.pool.Close() }

// unhandledSQL reads what is due: an event with a due time once it has passed,
// however late (a pickup a day overdue still settles, as expired); one without,
// while it is inside the catch-up window. Soonest due first, then as written.
const unhandledSQL = `
SELECT e.id, e.kind, e.keys, e.at, e.due_at
FROM ops.events e
WHERE e.kind = ANY($1)
  AND coalesce(e.due_at, e.at) <= now()
  AND (e.due_at IS NOT NULL OR e.at > now() - make_interval(secs => $2))
  AND NOT EXISTS (SELECT 1 FROM ops.events_handled h WHERE h.event_id = e.id AND h.job = $3)
ORDER BY e.due_at NULLS FIRST, e.id
LIMIT $4`

// Unhandled implements Store.
func (s *PGStore) Unhandled(ctx context.Context, job string, kinds []string, maxAge time.Duration, limit int) ([]task.Event, error) {
	rows, err := s.pool.Query(ctx, unhandledSQL, kinds, maxAge.Seconds(), job, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []task.Event
	for rows.Next() {
		var e task.Event
		var keys []byte
		if err := rows.Scan(&e.ID, &e.Kind, &keys, &e.At, &e.DueAt); err != nil {
			return nil, err
		}
		e.Keys = json.RawMessage(keys)
		out = append(out, e)
	}
	return out, rows.Err()
}

// nextDueSQL is how long until the soonest unhandled due event of the kinds, by
// the database's clock (the one Unhandled compares with), in seconds; NULL when
// there is none.
const nextDueSQL = `
SELECT extract(epoch FROM min(e.due_at) - now())::float8
FROM ops.events e
WHERE e.kind = ANY($1)
  AND e.due_at IS NOT NULL
  AND NOT EXISTS (SELECT 1 FROM ops.events_handled h WHERE h.event_id = e.id AND h.job = $2)`

// NextDue implements Store.
func (s *PGStore) NextDue(ctx context.Context, job string, kinds []string) (time.Duration, bool, error) {
	var secs *float64
	if err := s.pool.QueryRow(ctx, nextDueSQL, kinds, job).Scan(&secs); err != nil {
		return 0, false, err
	}
	if secs == nil {
		return 0, false, nil
	}
	return time.Duration(*secs * float64(time.Second)), true, nil
}

// MarkHandled implements Store. Only events that still exist are marked: a
// run's own write can replace the due event that started it (a pickup's claim
// moves its time to the lease's end, a settle drops it), and the event goes
// with it. FOR KEY SHARE holds each one until the insert, so one deleted
// meanwhile is skipped rather than failing the insert.
func (s *PGStore) MarkHandled(ctx context.Context, job string, ids []int64) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO ops.events_handled (event_id, job)
		 SELECT e.id, $2 FROM ops.events e WHERE e.id = ANY($1::bigint[]) FOR KEY SHARE
		 ON CONFLICT DO NOTHING`,
		ids, job)
	return err
}

// Prune implements Store. Handled rows go with their events (ON DELETE CASCADE).
// A due event is kept until its time is past the retention too.
func (s *PGStore) Prune(ctx context.Context, maxAge time.Duration) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM ops.events WHERE coalesce(due_at, at) < now() - make_interval(secs => $1)`, maxAge.Seconds())
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}
