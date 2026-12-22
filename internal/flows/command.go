package flows

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"

	"github.com/court-vision/archetype/go/backend"
	restate "github.com/restatedev/sdk-go"
)

// CommandHeader carries the backend's signature on a command (schedule,
// cancel). Restate's ingress has no authentication of its own, and anything on
// the private network can reach it, so a handler a command starts runs only for
// one the backend signed: it holds the pipeline token, which the flows service
// also holds for its step calls. Restate keeps the headers with the
// invocation, so a replay checks the same signature again.
const CommandHeader = "x-cv-command"

// SignCommand is the signature the backend sends in CommandHeader: "v1=" and
// the hex HMAC-SHA256, keyed by the pipeline token, of "{object}/{key}/{handler}"
// and a newline, then the body exactly as sent. Bound to the key and handler, a
// signature can't be moved to another pickup or another command.
func SignCommand(token, object, key, handler string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write([]byte(object + "/" + key + "/" + handler + "\n"))
	mac.Write(body)
	return "v1=" + hex.EncodeToString(mac.Sum(nil))
}

// errUnsigned answers a command the backend didn't sign: a terminal 401, before
// any step runs.
var errUnsigned = restate.ToTerminalError(errors.New("a command the backend didn't sign"), restate.WithErrorCode(401))

// checkCommand refuses the running command unless the backend signed it. With no
// token, nothing is accepted.
func checkCommand(ctx restate.ObjectContext, token, handler string) error {
	req := ctx.Request()
	got := req.Headers.Get(CommandHeader)
	if got == "" {
		for name, value := range req.Headers.Iter() { // header names as the ingress kept them
			if strings.EqualFold(name, CommandHeader) {
				got = value
				break
			}
		}
	}
	want := SignCommand(token, backend.PickupObject, restate.Key(ctx), handler, req.Body)
	if token == "" || got == "" || !hmac.Equal([]byte(got), []byte(want)) {
		ctx.Log().Error("command refused: not signed by the backend", "pickup", restate.Key(ctx), "handler", handler)
		return errUnsigned
	}
	return nil
}
