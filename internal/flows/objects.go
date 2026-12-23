package flows

import (
	"strings"
	"time"

	"gofer/internal/reporter"

	"github.com/court-vision/typestry/go/backend"
	"github.com/court-vision/typestry/go/dataplatform"
	restate "github.com/restatedev/sdk-go"
	"github.com/rs/zerolog"
)

// persistent is every object's rule for a call to this service that fails (it is
// down, or crashed): Restate tries again for as long as it takes. Restate's own
// rule gives up after 70 tries, about an hour, and then parks the call; a parked
// call keeps its key, so everything after it for that team or night (commands,
// timers, the list Timers reads at startup) would wait until someone resumed it by hand.
var persistent = restate.WithInvocationRetryPolicy(
	restate.WithInitialRetryInterval(200*time.Millisecond), restate.WithRetryIntervalFactor(2),
	restate.WithMaxRetryInterval(30*time.Second), restate.WithMaxRetryAttempts(1_000_000_000))

// Handlers is each object's handlers: registration checks that Restate lists them, and
// only an object that has one for it is given a time (giveTime).
var Handlers = map[string][]string{
	backend.PickupObject:      PickupHandlers,
	backend.LaneObject:        LaneHandlers,
	backend.AskObject:         AskHandlers,
	backend.AccountObject:     AccountHandlers,
	backend.TeamObject:        TeamHandlers,
	backend.CalendarObject:    CalendarHandlers,
	dataplatform.NightObject:  NightHandlers,
	MorningObject:             MorningHandlers,
	dataplatform.EngineObject: EngineHandlers,
	dataplatform.SourceObject: SourceHandlers,
	NewsReaderObject:          NewsReaderHandlers,
	LateScratchObject:         LateScratchHandlers,
	TimersObject:              TimersHandlers,
}

// Services are what the flows call.
type Services struct {
	Backend      *Backend
	DataPlatform *DataPlatform
	Features     *Features
}

// Connect makes the clients for the addresses cfg has. Each look and each run of a job
// is reported to the data platform.
func Connect(cfg Config, log zerolog.Logger) Services {
	reports := reporter.New(strings.TrimRight(cfg.DataPlatformURL, "/"), cfg.Token, log)
	if cfg.HeartbeatURL != "" {
		if err := reports.SetHeartbeat(cfg.HeartbeatURL); err != nil {
			// As on the clock: the monitor then hears nothing, and says so
			log.Error().Str("event", "heartbeat_off").Err(err).Msg("HEARTBEAT_URL refused: the heartbeat is off")
		}
	}
	return Services{
		Backend:      NewBackend(cfg.BackendURL, cfg.Token, reports),
		DataPlatform: NewDataPlatform(cfg.DataPlatformURL, cfg.Token, reports),
		Features:     NewFeatures(cfg.FeaturesURL, cfg.FeaturesToken, reports),
	}
}

// Objects are the definitions this service serves, over those services' steps.
func (s Services) Objects() []restate.ServiceDefinition {
	return []restate.ServiceDefinition{
		Pickup{Backend: s.Backend}.Definition(),
		Lane{Backend: s.Backend}.Definition(),
		Ask{Backend: s.Backend}.Definition(),
		Account{Backend: s.Backend}.Definition(),
		Team{Backend: s.Backend}.Definition(),
		LateScratch{Backend: s.Backend}.Definition(),
		Calendar{DataPlatform: s.DataPlatform, Backend: s.Backend}.Definition(),
		Night{DataPlatform: s.DataPlatform}.Definition(),
		Morning{DataPlatform: s.DataPlatform}.Definition(),
		Engine{Features: s.Features, DataPlatform: s.DataPlatform}.Definition(),
		Source{DataPlatform: s.DataPlatform}.Definition(),
		NewsReader{DataPlatform: s.DataPlatform}.Definition(),
		Timers{Backend: s.Backend, DataPlatform: s.DataPlatform}.Definition(),
	}
}
