// Command notifier is the notification service: it sends a push or an email to a
// user, for any service that asks (POST /v1/send). See internal/notify.
//
// `notifier contract` prints the OpenAPI document of its call instead, which CI
// publishes to typestry.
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
	"gofer/internal/notify"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "contract" {
		document, err := notify.Contract()
		if err != nil {
			fail("Contract", err)
		}
		_, _ = os.Stdout.Write(append(document, '\n'))
		return
	}

	cfg, err := notify.LoadConfig(os.Getenv)
	if err != nil {
		fail("Configuration", err)
	}
	store, err := notify.NewStore(cfg.DatabaseURL)
	if err != nil {
		fail("Configuration", err)
	}
	log := logger.Named("notifier", cfg.LogLevel, cfg.LogJSON)
	sender := notify.NewSender(store, notify.NewPusher(cfg.VAPID, cfg.Subject, nil),
		notify.NewMailer(cfg.ResendKey, cfg.From, nil), cfg.Owners, log)
	sender.KnowOwners(context.Background())

	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           notify.NewHandler(cfg.Token, sender.Send, sender.KnowOwners),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	go func() {
		log.Info().Str("port", cfg.Port).Int("owners", len(cfg.Owners)).Msg("notifier starting")
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal().Err(err).Msg("notifier server")
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGTERM, syscall.SIGINT)
	<-quit
	log.Info().Msg("shutdown signal received")

	// What has begun is finished: a notification cut off here would be told to nobody.
	ctx, cancel := context.WithTimeout(context.Background(), notify.Longest)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Error().Err(err).Msg("notifier shutdown")
	}
	log.Info().Msg("shutdown complete")
}

func fail(what string, err error) {
	os.Stderr.WriteString(what + " error: " + err.Error() + "\n")
	os.Exit(1)
}
