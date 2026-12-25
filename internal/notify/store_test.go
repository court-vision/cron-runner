package notify

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/url"
	"os"
	"strings"
	"testing"

	_ "embed"

	"github.com/jackc/pgx/v5"
)

//go:embed role.sql
var roleSQL string

// The tables as the backend's migrations have them (0001, 0074, 0076), with what else
// they hold that the service has no business with.
const tables = `
	CREATE SCHEMA usr;
	CREATE TABLE usr.users (user_id serial PRIMARY KEY, email varchar(255) NOT NULL UNIQUE, clerk_user_id varchar(255));
	CREATE TABLE usr.notification_preferences (id serial PRIMARY KEY, user_id integer NOT NULL UNIQUE REFERENCES usr.users,
		email varchar(255), delivery varchar(8), channels jsonb, alert_minutes_before integer);
	CREATE TABLE usr.notification_team_preferences (id serial PRIMARY KEY, user_id integer NOT NULL REFERENCES usr.users,
		team_id integer NOT NULL, email varchar(255), channels jsonb, UNIQUE (user_id, team_id));
	CREATE TABLE usr.push_subscriptions (id serial PRIMARY KEY, user_id integer NOT NULL REFERENCES usr.users,
		endpoint text NOT NULL UNIQUE, p256dh text NOT NULL, auth text NOT NULL, label varchar(80),
		created_at timestamp NOT NULL DEFAULT now(), last_sent_at timestamp, failures integer NOT NULL DEFAULT 0, last_error text);
	CREATE TABLE usr.provider_connections (id serial PRIMARY KEY, secret text);
	INSERT INTO usr.users (email) VALUES ('wemby@example.com'), ('chet@example.com');
	INSERT INTO usr.push_subscriptions (user_id, endpoint, p256dh, auth, failures) VALUES
		(1, 'https://web.push.apple.com/a', 'key-a', 'auth-a', 4), (1, 'https://web.push.apple.com/b', 'key-b', 'auth-b', 1),
		(1, 'https://web.push.apple.com/c', 'key-c', 'auth-c', 0), (2, 'https://web.push.apple.com/d', 'key-d', 'auth-d', 0);`

// asNotifier is a database of the test's own with those tables, seen by its owner and
// by the user that role.sql makes. NOTIFIER_TEST_DATABASE_URL is a superuser on a
// throwaway server; without it the test is skipped.
func asNotifier(t *testing.T) (*pgx.Conn, *Store) {
	t.Helper()
	at := os.Getenv("NOTIFIER_TEST_DATABASE_URL")
	if at == "" {
		t.Skip("NOTIFIER_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	u, err := url.Parse(at)
	if err != nil {
		t.Fatal("NOTIFIER_TEST_DATABASE_URL is not a URL")
	}
	connect := func(u *url.URL) *pgx.Conn {
		conn, err := pgx.Connect(ctx, u.String())
		if err != nil {
			t.Fatal(err)
		}
		return conn
	}
	run := func(conn *pgx.Conn, sql string) {
		t.Helper()
		if _, err := conn.Exec(ctx, sql); err != nil {
			t.Fatalf("%v, in %s", err, sql)
		}
	}
	server := connect(u)
	name := fmt.Sprintf("notifier_test_%d", rand.Uint32())
	run(server, "CREATE DATABASE "+name)
	own, role := *u, *u
	own.Path, role.Path = "/"+name, "/"+name
	role.User = url.UserPassword(name, "a-password")
	owner := connect(&own)
	t.Cleanup(func() {
		_ = owner.Close(ctx)
		run(server, "DROP DATABASE "+name+" WITH (FORCE)")
		run(server, "DROP ROLE IF EXISTS "+name)
		_ = server.Close(ctx)
	})
	run(owner, tables)
	// The user under a name of the test's own, since users are the whole server's
	run(owner, strings.NewReplacer("ROLE notifier", "ROLE "+name, "TO notifier", "TO "+name, "CHANGE_ME", "a-password").Replace(roleSQL))
	store, err := NewStore(role.String())
	if err != nil {
		t.Fatal(err)
	}
	return owner, store
}

func TestTheStoreAsItsOwnUser(t *testing.T) {
	owner, store := asNotifier(t)
	ctx, team := t.Context(), TeamID(7)
	run := func(sql string) {
		t.Helper()
		if _, err := owner.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	find := func(user UserID, team *TeamID) Person {
		t.Helper()
		who, err := store.Find(ctx, user, team)
		if err != nil {
			t.Fatal(err)
		}
		return who
	}

	if _, err := store.Find(ctx, 99, nil); err != ErrNobody {
		t.Errorf("nobody: %v", err)
	}

	// Nothing picked, and no row for it
	who := find(1, &team)
	if who.Address != "wemby@example.com" || who.TeamsOwn != "" || who.Delivery != "" || len(who.Picks)+len(who.TeamPicks) != 0 {
		t.Errorf("%+v", who)
	}
	if len(who.Devices) != 3 || who.Devices[1] != (Device{2, "https://web.push.apple.com/b", "key-b", "auth-b"}) {
		t.Errorf("%+v", who.Devices)
	}

	run(`INSERT INTO usr.notification_preferences (user_id, email, delivery, channels)
			VALUES (1, 'alerts@example.com', 'both', '{"late_scratch": "push", "auto_lineup": 3}');
		INSERT INTO usr.notification_team_preferences (user_id, team_id, email, channels)
			VALUES (1, 7, 'coach@example.com', '{"late_scratch": "off"}'), (2, 7, 'other@example.com', NULL), (1, 8, '', NULL)`)
	who = find(1, &team)
	if who.Address != "alerts@example.com" || who.TeamsOwn != "coach@example.com" || who.Delivery != "both" ||
		who.way(KindLateScratch) != "off" || who.way(KindAutoLineup) != "both" {
		t.Errorf("%+v", who)
	}
	if who = find(1, nil); who.TeamsOwn != "" || who.way(KindLateScratch) != "push" {
		t.Errorf("about no team: %+v", who)
	}
	another := TeamID(8)
	if who = find(1, &another); who.TeamsOwn != "" || who.way(KindLateScratch) != "push" {
		t.Errorf("a team with nothing of its own: %+v", who)
	}

	devices := append(find(1, nil).Devices, Device{4, "https://web.push.apple.com/d", "key-d", "auth-d"})
	run(`UPDATE usr.push_subscriptions SET p256dh = 'key-new' WHERE id = 3`) // subscribed again meanwhile
	if err := store.Record(ctx, 1, devices, []Outcome{{OK: true, Status: 201}, {Status: 500, Why: "HTTP 500"}, {Gone: true}, {Gone: true}}); err != nil {
		t.Fatal(err)
	}
	rows, _ := owner.Query(ctx, `SELECT id::text || ' ' || failures || ' ' || COALESCE(last_error, '-') || ' ' ||
		COALESCE((now() AT TIME ZONE 'UTC' - last_sent_at < interval '1 minute')::text, '-') FROM usr.push_subscriptions ORDER BY id`)
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	// 3 has new keys since, and 4 is somebody else's: neither is touched
	if want := "1 0 - true,2 2 HTTP 500 -,3 0 - -,4 0 - -"; strings.Join(got, ",") != want {
		t.Errorf("rows %v, not %s", got, want)
	}
	if err := store.Record(ctx, 1, devices[1:2], []Outcome{{Gone: true, Status: 410}}); err != nil {
		t.Fatal(err)
	}
	if left := find(1, nil).Devices; len(left) != 2 {
		t.Errorf("a gone device stayed: %+v", left)
	}

	// Nothing else is its business
	for _, sql := range []string{
		"SELECT clerk_user_id FROM usr.users",
		"UPDATE usr.users SET email = 'x'",
		"SELECT alert_minutes_before FROM usr.notification_preferences",
		"UPDATE usr.notification_preferences SET delivery = 'push'",
		"UPDATE usr.push_subscriptions SET endpoint = 'x'",
		"INSERT INTO usr.push_subscriptions (user_id, endpoint, p256dh, auth) VALUES (1, 'x', 'x', 'x')",
		"SELECT secret FROM usr.provider_connections",
	} {
		err := store.visit(ctx, func(ctx context.Context, conn *pgx.Conn) error {
			_, err := conn.Exec(ctx, sql)
			return err
		})
		if err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("%s: %v", sql, err)
		}
	}
}
