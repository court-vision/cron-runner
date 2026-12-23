package flows

import (
	"slices"
	"time"

	"github.com/court-vision/typestry/go/backend"
	restate "github.com/restatedev/sdk-go"
)

// Account is a user, keyed by their id: the settings they save, one save at a time,
// since the account's own reach every team of theirs.
//
// save is one step, the backend's write, and then each object whose time the settings
// decide is told to look again (the calendar's pre-game, a team's check-ins). The object
// keeps nothing. A save is good until its caller stops waiting: past that nothing is
// tried again, the answer is late, and the backend writes the settings itself. It does that for
// any save not answered with saved or refused, so settings never depend on this service.
type Account struct {
	Backend *Backend
	Serving Serving
}

// AccountHandlers is every handler the object serves.
var AccountHandlers = slices.Clone(backend.AccountCommands)

// Definition is what the flows service serves.
func (a Account) Definition() restate.ServiceDefinition {
	return restate.NewObject(backend.AccountObject,
		restate.WithDocumentation("A user's settings, keyed by the user's id: stores what they save, and has what follows from "+
			"it look again."),
		persistent,
	).
		Handler(backend.AccountSaveCommand, restate.NewObjectHandler(a.Save))
}

// Save stores the settings and sends on the times that follow. It answers saved,
// refused with why, or late.
func (a Account) Save(ctx restate.ObjectContext, cmd backend.SaveSettings) (backend.SettingsAnswer, error) {
	if err := checkCommand(ctx, a.Backend.Token, backend.AccountObject, backend.AccountSaveCommand); err != nil {
		return backend.SettingsAnswer{}, err
	}
	user, late := restate.Key(ctx), backend.SettingsAnswer{Outcome: backend.SettingsOutcomeLate, Timed: []backend.Timer{}}
	answer, err := restate.Run(ctx, func(rc restate.RunContext) (backend.SettingsAnswer, error) {
		if !time.Now().Before(cmd.GoodUntil) {
			return late, nil
		}
		return a.Backend.SaveSettings(rc, user, cmd)
	}, restate.WithInitialRetryInterval(200*time.Millisecond), restate.WithRetryIntervalFactor(2),
		restate.WithMaxRetryInterval(time.Second), restate.WithName("save"))
	if err != nil {
		if cancelled(err) {
			return backend.SettingsAnswer{}, err
		}
		// The step refused the call itself (a token or a body it can't take): the backend writes them, as for a late one.
		ctx.Log().Error("settings weren't saved", "key", user, "kind", cmd.Kind, "error", err.Error())
		return late, nil
	}
	ctx.Log().Info("settings", "key", user, "kind", cmd.Kind, "outcome", answer.Outcome, "timed", len(answer.Timed))
	for _, due := range answer.Timed {
		a.Serving.time(ctx, string(due.Object), due.Key, due.DueAt)
	}
	return answer, nil
}
