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

// Services are what the flows call. Without the data platform's and the features
// service's addresses there are no game nights here: the clock still runs that work
// (internal/jobs), and this service holds a team's flows alone.
type Services struct {
	Backend      *Backend
	DataPlatform *DataPlatform // nil: no game nights
	Features     *Features     // nil: no game nights
	Sources      bool          // SOURCES_IN_FLOWS: the outside sources and what follows from them, with the game nights
	Leagues      bool          // LEAGUES_IN_FLOWS: our copy of each fantasy league, with the game nights
}

// Connect makes the clients for the addresses cfg has. With the data platform's,
// each look and each run of a job is reported to it.
func Connect(cfg Config, log zerolog.Logger) Services {
	var reports *reporter.Reporter
	if cfg.DataPlatformURL != "" {
		reports = reporter.New(strings.TrimRight(cfg.DataPlatformURL, "/"), cfg.Token, log)
		if cfg.HeartbeatURL != "" {
			if err := reports.SetHeartbeat(cfg.HeartbeatURL); err != nil {
				// As on the clock: the monitor then hears nothing, and says so
				log.Error().Str("event", "heartbeat_off").Err(err).Msg("HEARTBEAT_URL refused: the heartbeat is off")
			}
		}
	}
	s := Services{Backend: NewBackend(cfg.BackendURL, cfg.Token, reports), Sources: cfg.Sources, Leagues: cfg.Leagues}
	if cfg.GameNights() {
		s.DataPlatform = NewDataPlatform(cfg.DataPlatformURL, cfg.Token, reports)
		s.Features = NewFeatures(cfg.FeaturesURL, cfg.FeaturesToken, reports)
	}
	return s
}

// serving is what the objects may send to each other. The sources need the game nights'
// objects: what one finds has the engine price again and times the calendar. The leagues
// need the data platform, whose list of timers is read for the game nights.
func (s Services) serving() Serving {
	nights := s.DataPlatform != nil && s.Features != nil
	return Serving{GameNights: nights, Sources: nights && s.Sources, Leagues: nights && s.Leagues}
}

// Objects are the definitions this service serves, over those services' steps.
func (s Services) Objects() []restate.ServiceDefinition {
	serving := s.serving()
	objects := []restate.ServiceDefinition{
		Pickup{Backend: s.Backend}.Definition(),
		Lane{Backend: s.Backend}.Definition(),
		Ask{Backend: s.Backend}.Definition(),
		Account{Backend: s.Backend, Serving: serving}.Definition(),
		Timers{Backend: s.Backend, DataPlatform: s.DataPlatform, Serving: serving}.Definition(),
	}
	if serving.GameNights {
		objects = append(objects,
			Night{DataPlatform: s.DataPlatform, Serving: serving}.Definition(),
			Morning{DataPlatform: s.DataPlatform, Serving: serving}.Definition(),
			Calendar{DataPlatform: s.DataPlatform, Backend: s.Backend, Serving: serving}.Definition(),
			Engine{Features: s.Features, DataPlatform: s.DataPlatform}.Definition(),
		)
	}
	if serving.Sources {
		objects = append(objects,
			Source{DataPlatform: s.DataPlatform, Serving: serving}.Definition(),
			NewsReader{DataPlatform: s.DataPlatform, Serving: serving}.Definition(),
			LateScratch{Backend: s.Backend}.Definition(),
			Team{Backend: s.Backend}.Definition(),
		)
	}
	if serving.Leagues {
		objects = append(objects, League{DataPlatform: s.DataPlatform, Serving: serving}.Definition())
	}
	return objects
}

// Handlers is each object's handlers, which registration checks Restate lists.
func (s Services) Handlers() map[string][]string {
	handlers := map[string][]string{
		backend.PickupObject:  PickupHandlers,
		backend.LaneObject:    LaneHandlers,
		backend.AskObject:     AskHandlers,
		backend.AccountObject: AccountHandlers,
		TimersObject:          TimersHandlers,
	}
	serving := s.serving()
	if serving.GameNights {
		handlers[dataplatform.NightObject] = NightHandlers
		handlers[MorningObject] = MorningHandlers
		handlers[backend.CalendarObject] = CalendarHandlers
		handlers[dataplatform.EngineObject] = EngineHandlers
	}
	if serving.Sources {
		handlers[dataplatform.SourceObject] = SourceHandlers
		handlers[NewsReaderObject] = NewsReaderHandlers
		handlers[LateScratchObject] = LateScratchHandlers
		handlers[backend.TeamObject] = TeamHandlers
	}
	if serving.Leagues {
		handlers[backend.LeagueObject] = LeagueHandlers
	}
	return handlers
}

// TimerLists are the keys of Timers whose lists this service sets its timers from.
func (s Services) TimerLists() []string {
	if s.serving().GameNights {
		return []string{rowsKey, gameNightsKey}
	}
	return []string{rowsKey}
}
