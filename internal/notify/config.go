package notify

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Config is the service's settings (cmd/notifier).
type Config struct {
	// Port to listen on: PORT (Railway injects it), else 8084.
	Port string
	// Token is what a caller shows (NOTIFIER_TOKEN).
	Token string
	// DatabaseURL is the shared database, as a user that can touch nothing but what
	// role.sql grants (DATABASE_URL).
	DatabaseURL string
	// Owners are the users who are reached with the database down too
	// (OPS_ALERT_USER_IDS, as the data-platform has it).
	Owners []UserID
	// ResendKey and From: how an email goes (RESEND_API_KEY, NOTIFICATION_FROM_EMAIL).
	ResendKey string
	From      string
	// VAPID is the push key, and Subject who the pushes say they are from
	// (VAPID_PRIVATE_KEY, VAPID_SUBJECT). It is the key the devices subscribed with,
	// so the one the backend has.
	VAPID   VAPIDKey
	Subject string

	LogLevel string
	LogJSON  bool
}

// LoadConfig reads the settings through getenv (os.Getenv in main). A service that
// can't send doesn't start: Railway then keeps the build that can.
func LoadConfig(getenv func(string) string) (Config, error) {
	get := func(key, def string) string {
		if v := strings.TrimSpace(getenv(key)); v != "" {
			return v
		}
		return def
	}
	c := Config{
		Port:        get("PORT", "8084"),
		Token:       get("NOTIFIER_TOKEN", ""),
		DatabaseURL: get("DATABASE_URL", ""),
		ResendKey:   get("RESEND_API_KEY", ""),
		From:        get("NOTIFICATION_FROM_EMAIL", "alerts@courtvision.dev"),
		Subject:     get("VAPID_SUBJECT", "https://www.courtvision.dev"),
		LogLevel:    get("LOG_LEVEL", "info"),
		LogJSON:     get("LOG_JSON", "true") != "false",
	}
	for _, need := range []struct{ key, value string }{
		{"NOTIFIER_TOKEN", c.Token},
		{"DATABASE_URL", c.DatabaseURL},
		{"RESEND_API_KEY", c.ResendKey},
	} {
		if need.value == "" {
			return c, errors.New(need.key + " is required")
		}
	}
	var err error
	if c.VAPID, err = ParseVAPIDKey(get("VAPID_PRIVATE_KEY", "")); err != nil {
		return c, err
	}
	for _, part := range strings.FieldsFunc(get("OPS_ALERT_USER_IDS", ""), func(r rune) bool { return strings.ContainsRune(",; ", r) }) {
		n, err := strconv.Atoi(part)
		if err != nil || n <= 0 {
			return c, fmt.Errorf("OPS_ALERT_USER_IDS has %q, which is not a user's id", part)
		}
		c.Owners = append(c.Owners, UserID(n))
	}
	return c, nil
}
