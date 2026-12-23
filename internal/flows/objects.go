package flows

import (
	"github.com/court-vision/typestry/go/backend"
	restate "github.com/restatedev/sdk-go"
)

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
