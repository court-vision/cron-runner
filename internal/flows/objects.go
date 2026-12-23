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
}

// Connect makes the clients for the addresses cfg has. With the data platform's,
// each look and each run of a job is reported to it.
func Connect(cfg Config, log zerolog.Logger) Services {
	var reports *reporter.Reporter
	if cfg.DataPlatformURL != "" {
		reports = reporter.New(strings.TrimRight(cfg.DataPlatformURL, "/"), cfg.Token, log)
	}
	s := Services{Backend: NewBackend(cfg.BackendURL, cfg.Token, reports)}
	if cfg.GameNights() {
		s.DataPlatform = NewDataPlatform(cfg.DataPlatformURL, cfg.Token, reports)
		s.Features = NewFeatures(cfg.FeaturesURL, cfg.FeaturesToken, reports)
	}
	return s
}

func (s Services) gameNights() bool { return s.DataPlatform != nil && s.Features != nil }

// Objects are the definitions this service serves, over those services' steps.
func (s Services) Objects() []restate.ServiceDefinition {
	objects := []restate.ServiceDefinition{
		Pickup{Backend: s.Backend}.Definition(),
		Lane{Backend: s.Backend}.Definition(),
		Ask{Backend: s.Backend}.Definition(),
		Timers{Backend: s.Backend, DataPlatform: s.DataPlatform}.Definition(),
	}
	if s.gameNights() {
		objects = append(objects,
			Night{DataPlatform: s.DataPlatform}.Definition(),
			Morning{DataPlatform: s.DataPlatform}.Definition(),
			Calendar{DataPlatform: s.DataPlatform, Backend: s.Backend}.Definition(),
			Engine{Features: s.Features, DataPlatform: s.DataPlatform}.Definition(),
		)
	}
	return objects
}

// Handlers is each object's handlers, which registration checks Restate lists.
func (s Services) Handlers() map[string][]string {
	handlers := map[string][]string{
		backend.PickupObject: PickupHandlers,
		backend.LaneObject:   LaneHandlers,
		backend.AskObject:    AskHandlers,
		TimersObject:         TimersHandlers,
	}
	if s.gameNights() {
		handlers[dataplatform.NightObject] = NightHandlers
		handlers[MorningObject] = MorningHandlers
		handlers[CalendarObject] = CalendarHandlers
		handlers[dataplatform.EngineObject] = EngineHandlers
	}
	return handlers
}

// TimerLists are the keys of Timers whose lists this service sets its timers from.
func (s Services) TimerLists() []string {
	if s.gameNights() {
		return []string{rowsKey, gameNightsKey}
	}
	return []string{rowsKey}
}
