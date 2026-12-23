package main

import (
	"context"
	"os"
	"os/signal"
	"sort"
	"syscall"
	_ "time/tzdata" // the image has no zoneinfo; the ET clocks (CRON_TZ=America/New_York) need it

	"gofer/internal/config"
	"gofer/internal/events"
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

	sched := scheduler.New(log)
	// The features service (the pricing engine): its rerun job runs only when
	// the clock knows where it is.
	var features *pipeline.Client
	if cfg.FeaturesURL != "" {
		features = client.WithTarget(cfg.FeaturesURL, cfg.FeaturesToken)
	} else if cfg.RestateIngressURL == "" { // the flows call it themselves
		log.Warn().Str("event", "engine_rerun_off").Msg("FEATURES_SERVER_ENDPOINT is not set: the engine-rerun job is not registered")
	}
	// The backend API: Dime's check-ins and events, the late-scratch swap and
	// the question retention sweep run only when the clock knows where it is
	// (the same pipeline token).
	var api *pipeline.Client
	if cfg.APIURL != "" {
		api = client.WithTarget(cfg.APIURL, cfg.PipelineAuth)
	} else if !cfg.SourcesInFlows { // the flows call it themselves
		log.Warn().Str("event", "api_jobs_off").Msg("BACKEND_INTERNAL_URL is not set: the backend's jobs (dime-checkins, question-retention, dime-events, late-scratch) are not registered")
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
	targets := jobs.Targets{Features: features, API: api, Sources: cfg.SourcesInFlows}
	// The durable flows: with Restate's address the game nights are theirs. The clock
	// tells them where the night stands (off the job's path too) and what else the
	// pricing engine reads has changed; without it the clock runs that work itself.
	nightToFlows := func(string) {}
	if cfg.RestateIngressURL != "" {
		targets.Flows = ingress.New(cfg.RestateIngressURL, cfg.PipelineAuth)
		nights := ingress.NewNights(targets.Flows, log)
		go nights.Run(liveCtx)
		nightToFlows = nights.Offer
		log.Info().Str("event", "game_nights_in_flows").Str("restate", cfg.RestateIngressURL).
			Msg("the game nights are the flows': their jobs are not registered here")
	} else {
		log.Info().Str("event", "game_nights_here").
			Msg("RESTATE_INGRESS_URL is not set: this clock runs the game nights' jobs itself")
	}
	if cfg.SourcesInFlows {
		log.Info().Str("event", "sources_in_flows").
			Msg("the outside sources are the flows' too: this clock runs live-stats and sends a beat for each source")
	}
	targets.Live = func(answer string) {
		sheetToWire(answer)
		plays.Offer(answer)
		nightToFlows(answer)
	}
	for _, def := range jobs.RegisterAll(client, targets, rep, log) {
		if err := sched.Register(def); err != nil {
			log.Fatal().Err(err).Str("job", def.Name).Msg("failed to register job")
		}
	}

	srv := server.New(cfg.HTTPPort, sched, log)

	// The events listener: writes to our own tables start the jobs that take
	// them (JobDef.On). Off when none does (the flows have their work), and
	// without DATABASE_URL, when those jobs keep their clocks.
	listenCtx, stopListening := context.WithCancel(context.Background())
	defer stopListening()
	listenerDone := make(chan struct{})
	switch {
	case len(sched.EventJobs()) == 0:
		close(listenerDone)
		srv.SetEvents(func() any { return map[string]any{"connected": false, "off": "no job takes events"} })
		log.Info().Str("event", "events_off").Msg("no job here takes events: the listener is off")
	case cfg.DatabaseURL != "":
		store, err := events.NewPGStore(listenCtx, cfg.DatabaseURL)
		if err != nil {
			log.Fatal().Err(err).Msg("events store")
		}
		defer store.Close()
		d := events.NewDispatcher(store, sched, sched.EventJobs(), log)
		d.SetBatches(sched.EventBatches())
		listener := events.NewListener(cfg.DatabaseURL, d, store, log)
		srv.SetEvents(func() any { return listener.Status() })
		go func() {
			defer close(listenerDone)
			listener.Run(listenCtx)
		}()
	default:
		close(listenerDone)
		// A job with a clock runs on it alone; one with no clock (dime-checkins) does not run at all.
		var idle []string
		for _, st := range sched.Statuses() {
			if st.Schedule == "" && len(st.On) > 0 {
				idle = append(idle, st.Name)
			}
		}
		sort.Strings(idle)
		log.Warn().Strs("not_running", idle).
			Msg("events_off: no DATABASE_URL, so jobs that take events run on their clock ticks only, and those with no clock do not run")
	}

	go srv.Start()

	sched.Start()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGTERM, syscall.SIGINT)
	<-quit

	log.Info().Msg("shutdown signal received")

	ctx, cancel := context.WithTimeout(context.Background(), cfg.DrainTimeout)
	defer cancel()

	// No new event runs; the scheduler's shutdown below cancels any going.
	stopListening()

	if err := sched.Shutdown(ctx); err != nil {
		log.Error().Err(err).Msg("scheduler shutdown error")
	}
	if err := srv.Shutdown(ctx); err != nil {
		log.Error().Err(err).Msg("http server shutdown error")
	}
	select {
	case <-listenerDone:
	case <-ctx.Done():
		log.Warn().Msg("events listener drain timeout exceeded")
	}

	log.Info().Msg("shutdown complete")
}
