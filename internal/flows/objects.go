package flows

import (
	"time"

	"github.com/court-vision/typestry/go/backend"
	restate "github.com/restatedev/sdk-go"
)

// persistent is every object's rule for a call to this service that fails (it is
// down, or crashed): Restate tries again for as long as it takes. Restate's own
// rule gives up after 70 tries, about an hour, and then parks the call; a parked
// call keeps its key, so everything after it for that team (commands, timers, the
// list Timers reads at startup) would wait until someone resumed it by hand.
var persistent = restate.WithInvocationRetryPolicy(
	restate.WithInitialRetryInterval(200*time.Millisecond), restate.WithRetryIntervalFactor(2),
	restate.WithMaxRetryInterval(30*time.Second), restate.WithMaxRetryAttempts(1_000_000_000))

// Objects are the definitions this service serves, over the backend's steps.
func Objects(b *Backend) []restate.ServiceDefinition {
	return []restate.ServiceDefinition{
		Pickup{Backend: b}.Definition(),
		Lane{Backend: b}.Definition(),
		Ask{Backend: b}.Definition(),
		Timers{Backend: b}.Definition(),
	}
}

// Handlers is each object's handlers, which registration checks Restate lists.
func Handlers() map[string][]string {
	return map[string][]string{
		backend.PickupObject: PickupHandlers,
		backend.LaneObject:   LaneHandlers,
		backend.AskObject:    AskHandlers,
		TimersObject:         TimersHandlers,
	}
}
