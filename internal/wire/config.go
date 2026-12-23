package wire

import (
	"errors"
	"strconv"
	"strings"
	"time"
)

// Config is the live wire's service settings (cmd/live-wire).
type Config struct {
	// Port the wire listens on: PORT (Railway injects it), else 8083.
	Port string
	// Token the clock sends with each sheet (LIVE_WIRE_TOKEN, required).
	Token string
	// Origins are the pages allowed to open a stream (LIVE_WIRE_ORIGINS, comma
	// separated). A request from any other page is refused; one with no Origin
	// (curl, a check from a script) is served.
	Origins []string
	// MaxStreams is how many streams the wire holds at once
	// (LIVE_WIRE_MAX_STREAMS); MaxPerAddr how many one address may hold
	// (LIVE_WIRE_MAX_PER_ADDR: one per open tab, so a household's few).
	MaxStreams int
	MaxPerAddr int
	// Buffer is how many events a stream may fall behind before it is cut. One
	// beat of a full night is about 20: a change a game, the lines, the finals.
	Buffer int
	// Heartbeat is how often an idle stream gets a comment line, so no proxy
	// on the way closes it; Life is how long a stream runs before the wire ends
	// it and the browser reconnects (Railway closes a request at 15 minutes).
	Heartbeat time.Duration
	Life      time.Duration

	LogLevel string
	LogJSON  bool
}

// DefaultOrigins are the app's own pages, and the frontend's dev server.
const DefaultOrigins = "https://www.courtvision.dev,https://courtvision.dev,http://localhost:3000"

// LoadConfig reads the wire's settings through getenv (os.Getenv in main).
func LoadConfig(getenv func(string) string) (Config, error) {
	get := func(key, def string) string {
		if v := strings.TrimSpace(getenv(key)); v != "" {
			return v
		}
		return def
	}
	num := func(key string, def int) int {
		if n, err := strconv.Atoi(get(key, "")); err == nil && n > 0 {
			return n
		}
		return def
	}
	dur := func(key string, def time.Duration) time.Duration {
		if d, err := time.ParseDuration(get(key, "")); err == nil && d > 0 {
			return d
		}
		return def
	}
	jsonLogs, err := strconv.ParseBool(get("LOG_JSON", "true"))
	if err != nil {
		jsonLogs = true
	}
	var origins []string
	for _, o := range strings.Split(get("LIVE_WIRE_ORIGINS", DefaultOrigins), ",") {
		if o = strings.TrimRight(strings.TrimSpace(o), "/"); o != "" {
			origins = append(origins, o)
		}
	}
	c := Config{
		Port:       get("PORT", "8083"),
		Token:      get("LIVE_WIRE_TOKEN", ""),
		Origins:    origins,
		MaxStreams: num("LIVE_WIRE_MAX_STREAMS", 2000),
		MaxPerAddr: num("LIVE_WIRE_MAX_PER_ADDR", 8),
		Buffer:     num("LIVE_WIRE_BUFFER", 64),
		Heartbeat:  dur("LIVE_WIRE_HEARTBEAT", 20*time.Second),
		Life:       dur("LIVE_WIRE_STREAM_LIFE", 10*time.Minute),
		LogLevel:   get("LOG_LEVEL", "info"),
		LogJSON:    jsonLogs,
	}
	if c.Token == "" {
		return c, errors.New("LIVE_WIRE_TOKEN is required: it is what the clock sends with each sheet")
	}
	return c, nil
}
