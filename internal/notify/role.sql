-- The database user of the notification service (cmd/notifier). It reads where a user's
-- alerts go and which devices take them, keeps those devices' rows, and can touch nothing
-- else. Run once, as the database's owner, with a password of your own (not in this
-- file: the repo is public). internal/notify/store_test.go runs the service as this user.

CREATE ROLE notifier LOGIN PASSWORD 'CHANGE_ME' CONNECTION LIMIT 10;

GRANT USAGE ON SCHEMA usr TO notifier;
GRANT SELECT (user_id, email) ON usr.users TO notifier;
GRANT SELECT (user_id, email, delivery, channels) ON usr.notification_preferences TO notifier;
GRANT SELECT (user_id, team_id, email, channels) ON usr.notification_team_preferences TO notifier;
GRANT SELECT (id, user_id, endpoint, p256dh, auth, failures) ON usr.push_subscriptions TO notifier;
GRANT UPDATE (last_sent_at, failures, last_error) ON usr.push_subscriptions TO notifier;
GRANT DELETE ON usr.push_subscriptions TO notifier;
