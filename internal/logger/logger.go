package logger

import (
	"os"
	"time"

	"github.com/rs/zerolog"
)

// New creates a configured zerolog logger for cron-runner.
func New(level string, jsonFormat bool) zerolog.Logger {
	return Named("cron-runner", level, jsonFormat)
}

// Named creates a configured zerolog logger whose lines carry service=name
// (the live wire, which is built from this repo, logs as "live-wire").
func Named(name, level string, jsonFormat bool) zerolog.Logger {
	var logger zerolog.Logger

	if jsonFormat {
		logger = zerolog.New(os.Stdout)
	} else {
		logger = zerolog.New(zerolog.ConsoleWriter{
			Out:        os.Stdout,
			TimeFormat: time.RFC3339,
		})
	}

	logger = logger.With().
		Timestamp().
		Str("service", name).
		Logger()

	switch level {
	case "debug":
		logger = logger.Level(zerolog.DebugLevel)
	case "info":
		logger = logger.Level(zerolog.InfoLevel)
	case "warn":
		logger = logger.Level(zerolog.WarnLevel)
	case "error":
		logger = logger.Level(zerolog.ErrorLevel)
	default:
		logger = logger.Level(zerolog.InfoLevel)
	}

	return logger
}
