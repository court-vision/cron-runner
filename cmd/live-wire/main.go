// Command live-wire is the live wire: it streams live stats and plays to the
// browsers that have the app open, as server-sent events. The clock sends it
// each live run's sheet (POST /v1/sheet) and each change to a game's plays
// (POST /v1/plays), and it sends every open stream what it subscribed to. It
// holds no data of its own beyond the night's last sheet, reads no database and
// polls nothing. See internal/wire.
package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"gofer/internal/logger"
	"gofer/internal/wire"
)

func main() {
	cfg, err := wire.LoadConfig(os.Getenv)
	if err != nil {
		os.Stderr.WriteString("Configuration error: " + err.Error() + "\n")
		os.Exit(1)
	}
	log := logger.Named("live-wire", cfg.LogLevel, cfg.LogJSON)

	hub := wire.NewHub(cfg.MaxStreams, cfg.MaxPerAddr, cfg.Buffer)
	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           wire.NewServer(hub, cfg, log).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		// No WriteTimeout: a stream writes for minutes. Each write has its own
		// deadline instead (internal/wire).
	}

	go func() {
		log.Info().
			Str("port", cfg.Port).
			Strs("origins", cfg.Origins).
			Int("max_streams", cfg.MaxStreams).
			Int("max_per_addr", cfg.MaxPerAddr).
			Dur("heartbeat", cfg.Heartbeat).
			Dur("stream_life", cfg.Life).
			Msg("live-wire starting")
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal().Err(err).Msg("live-wire server")
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGTERM, syscall.SIGINT)
	<-quit
	log.Info().Msg("shutdown signal received")

	// End every stream first (their browsers reconnect, to the next deploy),
	// then let the server finish.
	hub.CloseAll()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Error().Err(err).Msg("live-wire shutdown")
	}
	log.Info().Msg("shutdown complete")
}
