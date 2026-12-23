package flows

import (
	"crypto/hmac"
	"errors"
	"strings"

	"gofer/internal/ingress"

	restate "github.com/restatedev/sdk-go"
)

// errUnsigned answers a command none of our services signed (internal/ingress): a
// terminal 401, before any step runs.
var errUnsigned = restate.ToTerminalError(errors.New("a command our services didn't sign"), restate.WithErrorCode(401))

// checkCommand refuses the running command unless the backend signed it, or for
// a night's state the clock. With no token, nothing is accepted.
func checkCommand(ctx restate.ObjectContext, token, object, handler string) error {
	req := ctx.Request()
	got := req.Headers.Get(ingress.CommandHeader)
	if got == "" {
		for name, value := range req.Headers.Iter() { // header names as the ingress kept them
			if strings.EqualFold(name, ingress.CommandHeader) {
				got = value
				break
			}
		}
	}
	want := ingress.SignCommand(token, object, restate.Key(ctx), handler, req.Body)
	if token == "" || got == "" || !hmac.Equal([]byte(got), []byte(want)) {
		ctx.Log().Error("command refused: not signed by our services", "object", object, "key", restate.Key(ctx), "handler", handler)
		return errUnsigned
	}
	return nil
}
