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

const unhandledSQL = `
SELECT e.id, e.kind, e.keys, e.at
FROM ops.events e
WHERE e.kind = ANY($1)
  AND e.at > now() - make_interval(secs => $2)
  AND NOT EXISTS (SELECT 1 FROM ops.events_handled h WHERE h.event_id = e.id AND h.job = $3)
ORDER BY e.id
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
		if err := rows.Scan(&e.ID, &e.Kind, &keys, &e.At); err != nil {
			return nil, err
		}
		e.Keys = json.RawMessage(keys)
		out = append(out, e)
	}
	return out, rows.Err()
}

// MarkHandled implements Store.
func (s *PGStore) MarkHandled(ctx context.Context, job string, ids []int64) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO ops.events_handled (event_id, job) SELECT unnest($1::bigint[]), $2 ON CONFLICT DO NOTHING`,
		ids, job)
	return err
}

// Prune implements Store. Handled rows go with their events (ON DELETE CASCADE).
func (s *PGStore) Prune(ctx context.Context, maxAge time.Duration) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM ops.events WHERE at < now() - make_interval(secs => $1)`, maxAge.Seconds())
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}
