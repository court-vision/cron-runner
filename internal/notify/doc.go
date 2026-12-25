// Package notify is the notification service (cmd/notifier): it sends a push or
// an email to a user, for any service that asks. It is the sending half of
// cv_core's alert sender (cv_core/notifications.py, web_push.py,
// alert_channels.py, db/alerts.py), ported so that any language can call it.
// What an alert says stays with the service that knows what happened.
//
// It only sends. It polls nothing, keeps no table of its own, and never tries
// again by itself: a caller that gets no answer, or a 5xx, asks again with the
// same key.
package notify
