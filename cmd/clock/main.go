package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"gofer/internal/config"
	"gofer/internal/ingress"
	"gofer/internal/jobs"
	"gofer/internal/logger"
	"gofer/internal/pipeline"
	"gofer/internal/reporter"
	"gofer/internal/scheduler"
	"gofer/internal/server"
	"gofer/internal/wire"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		os.Stderr.WriteString("Configuration error: " + err.Error() + "\n")
		os.Exit(1)
	}

	log := logger.New(cfg.LogLevel, cfg.LogJSON)
	log.Info().
		Str("data_platform_url", cfg.DataPlatformURL).
		Str("restate_ingress_url", cfg.RestateIngressURL).
		Str("http_port", cfg.HTTPPort).
		Dur("drain_timeout", cfg.DrainTimeout).
		Msg("clock starting")

	client := pipeline.NewClient(cfg, log)
	rep := reporter.New(cfg.DataPlatformURL, cfg.PipelineAuth, log)
	// The heartbeat: an outside monitor hears from the clock after job
	// successes, and tells the owner when it stops hearing.
	if cfg.HeartbeatURL != "" {
		if err := rep.SetHeartbeat(cfg.HeartbeatURL); err != nil {
			// The monitor then hears nothing and says so: a bad URL can't pass quietly.
			log.Error().Str("event", "heartbeat_off").Err(err).Msg("HEARTBEAT_URL refused: the heartbeat is off")
		}
	} else {
		log.Info().Str("event", "heartbeat_off").Msg("HEARTBEAT_URL is not set: no outside monitor hears from the clock")
	}

	// The live wire: each live-stats answer's sheet goes on to it, and so do the
	// plays, off the jobs' path (the forwarder sends; a job only hands over).
	liveCtx, stopLive := context.WithCancel(context.Background())
	defer stopLive()
	sheetToWire, playsToWire := func(string) {}, func(string) {}
	if cfg.LiveWireURL != "" && cfg.LiveWireToken != "" {
		fwd := wire.NewForwarder(cfg.LiveWireURL, cfg.LiveWireToken, log)
		go fwd.Run(liveCtx)
		sheetToWire, playsToWire = fwd.Offer, fwd.OfferPlays
	} else {
		log.Warn().Str("event", "live_wire_off").Msg("LIVE_WIRE_URL and LIVE_WIRE_TOKEN are not both set: live sheets and plays are not sent to the live wire")
	}
	// The plays of the games each live-stats answer says are due, read beside
	// that job's beat.
	plays := jobs.NewPlaysReader(client, rep, playsToWire, log)
	go plays.Run(liveCtx)
	// The durable flows: the clock tells the night's object where the night stands (off
	// the job's path too) and the outside sources' that their beats have come.
	restate := ingress.New(cfg.RestateIngressURL, cfg.PipelineAuth)
	nights := ingress.NewNights(restate, log)
	go nights.Run(liveCtx)
	live := func(answer string) {
		sheetToWire(answer)
		plays.Offer(answer)
		nights.Offer(answer)
	}
	sched := scheduler.New(log)
	for _, def := range jobs.RegisterAll(client, restate, live, rep, log) {
		if err := sched.Register(def); err != nil {
			log.Fatal().Err(err).Str("job", def.Name).Msg("failed to register job")
		}
	}

	srv := server.New(cfg.HTTPPort, sched, log)

	go srv.Start()

	sched.Start()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGTERM, syscall.SIGINT)
	<-quit

	log.Info().Msg("shutdown signal received")

	ctx, cancel := context.WithTimeout(context.Background(), cfg.DrainTimeout)
	defer cancel()

	if err := sched.Shutdown(ctx); err != nil {
		log.Error().Err(err).Msg("scheduler shutdown error")
	}
	if err := srv.Shutdown(ctx); err != nil {
		log.Error().Err(err).Msg("http server shutdown error")
	}

	log.Info().Msg("shutdown complete")
}
