package notify

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
)

// The messages of the service's one call. They are written here and nowhere
// else: CI publishes the document that Contract makes of them to typestry, which
// writes the callers' types from it. So a change here is a change of contract.

// UserID says whom a notification is for (usr.users.user_id).
type UserID int

// TeamID is a team someone saved in Court Vision (usr.teams.team_id).
type TeamID int

// Way is how a notification goes out.
type Way string

const (
	WayPush  Way = "push"
	WayEmail Way = "email"
	WayBoth  Way = "both"
	WayPick  Way = "pick"
)

// Kind is a kind of alert that users pick a way for, as the Notifications table
// lists them. They are cv_core.alert_channels' KINDS.
type Kind string

const (
	KindLineupAlert     Kind = "lineup_alert"
	KindAutoLineup      Kind = "auto_lineup"
	KindDailyActions    Kind = "daily_actions"
	KindScheduledPickup Kind = "scheduled_pickup"
	KindStreamLane      Kind = "stream_lane"
	KindLateScratch     Kind = "late_scratch"
	KindDimePaused      Kind = "dime_paused"
)

// Notification is what a caller asks to have sent.
type Notification struct {
	// A field this build doesn't know is passed over, not refused: a caller that is
	// deployed first still gets its alert through.
	_ struct{} `json:"-" additionalProperties:"true"`

	Key    string  `json:"key" minLength:"1" doc:"Names this one notification. The same key sent to the same user again within a day arrives once, whatever else it says by then (only a restart of the service in between can repeat a push, which replaces the first on the phone). All callers share these names, so start yours with your service's name, such as 'moxie/'"`
	UserID UserID  `json:"user_id" doc:"Who it is for. The service finds the address and the devices"`
	By     Way     `json:"by"`
	Kind   *Kind   `json:"kind,omitempty" doc:"Which kind of alert it is. Needed when it goes by the user's own pick"`
	TeamID *TeamID `json:"team_id,omitempty" doc:"The team it is about, whose own pick and address go before the account's"`
	Title  string  `json:"title" minLength:"1" doc:"The push's title and the email's subject. A push shows its first 120 characters, without a leading 'Court Vision: '"`
	Line   string  `json:"line,omitempty" doc:"What a push shows under the title, its first 240 characters. Left out, that is the first line of body"`
	Body   string  `json:"body" minLength:"1" doc:"The email's text. A push needs it too, since one that no device takes goes by email"`
	URL    string  `json:"url,omitempty" doc:"The page a tap on the push opens: a path on the app, or an https address on courtvision.dev, of at most 1000 characters. Anything else opens the app's start"`
	Tag    string  `json:"tag,omitempty" doc:"A newer push with the same tag replaces the older one on the phone. Left out, it is the key"`
}

// Sent is what went out.
type Sent struct {
	Devices int  `json:"devices" doc:"How many devices a push service took it for. That is no proof that a phone showed it"`
	Email   bool `json:"email" doc:"Whether an email went"`
	Off     bool `json:"off" doc:"The user has this kind of alert switched off, so nothing went out and nothing failed"`
}

func words(r huma.Registry, name, says string, each ...[2]string) *huma.Schema {
	s := &huma.Schema{Type: huma.TypeString, Description: says}
	means := make([]string, len(each))
	for i, word := range each {
		s.Enum = append(s.Enum, word[0])
		means[i] = word[1]
	}
	s.Extensions = map[string]any{"x-enum-descriptions": means}
	return named(r, name, s)
}

func id(r huma.Registry, name, says string) *huma.Schema {
	zero := 0.0
	return named(r, name, &huma.Schema{Type: huma.TypeInteger, ExclusiveMinimum: &zero, Description: says})
}

// named puts a schema in the document under a name of its own, which becomes a
// type in the callers' languages. Huma does that by itself for structs only.
func named(r huma.Registry, name string, s *huma.Schema) *huma.Schema {
	s.PrecomputeMessages()
	r.Map()[name] = s
	return &huma.Schema{Ref: "#/components/schemas/" + name}
}

func (UserID) Schema(r huma.Registry) *huma.Schema {
	return id(r, "UserId", "a Court Vision user (usr.users.user_id)")
}

func (TeamID) Schema(r huma.Registry) *huma.Schema {
	return id(r, "TeamId", "a team someone saved in Court Vision (usr.teams.team_id), not an NBA team")
}

func (Way) Schema(r huma.Registry) *huma.Schema {
	return words(r, "Way", "How a notification goes out.",
		[2]string{string(WayPush), "a push to each of the user's devices, or an email when none takes it"},
		[2]string{string(WayEmail), "an email"},
		[2]string{string(WayBoth), "a push and an email. It counts as sent only when the email went"},
		[2]string{string(WayPick), "the way the user picked for this kind of alert, which may be not at all"},
	)
}

func (Kind) Schema(r huma.Registry) *huma.Schema {
	return words(r, "Kind", "A kind of alert that users pick a way for.",
		[2]string{string(KindLineupAlert), "the lineup moves to make before the first tip"},
		[2]string{string(KindAutoLineup), "auto-lineup set the lineup, or couldn't"},
		[2]string{string(KindDailyActions), "the IR moves and pickups that Daily actions made, or that ESPN refused"},
		[2]string{string(KindScheduledPickup), "what became of a scheduled pickup"},
		[2]string{string(KindStreamLane), "a stream lane's pickup, or that the lane paused or missed a day"},
		[2]string{string(KindLateScratch), "the swap that a late scratch calls for, or made"},
		[2]string{string(KindDimePaused), "Dime stopped itself on a team"},
	)
}

func (Notification) TransformSchema(_ huma.Registry, s *huma.Schema) *huma.Schema {
	s.Description = "One notification for one user, with all its texts."
	// Left out, these read as empty, so a caller in Go gets a string and not a pointer.
	// Huma's own default tag can't say that.
	for _, may := range []string{"line", "url", "tag"} {
		s.Properties[may].Default = ""
	}
	return s
}

func (Sent) TransformSchema(_ huma.Registry, s *huma.Schema) *huma.Schema {
	s.Description = "What went out."
	return s
}

type sendIn struct{ Body Notification }
type sendOut struct{ Body Sent }

// The errors a send can end in. Anything else is a mistake here, and a 500.
var (
	// ErrNobody: no user has this id. Asking again won't help.
	ErrNobody = errors.New("no such user")
	// ErrUnreadable: the database can't be read, and the user isn't one of the owners.
	ErrUnreadable = errors.New("the user can't be looked up: the database can't be read")
	// ErrNotSent: the email that had to go didn't.
	ErrNotSent = errors.New("the email didn't go")
)

type sendFunc = func(context.Context, Notification) (Sent, error)

// newAPI registers the call on mux, for who has the token. send is nil when only the
// document is wanted.
func newAPI(mux *http.ServeMux, token string, send sendFunc) huma.API {
	cfg := huma.DefaultConfig("notifier", "1")
	cfg.Info.Description = "Sends a push or an email to a user, for any service that asks."
	// Only the call itself is served: the contract is in typestry, and what an answer
	// holds is the contract's, without Huma's link to its schema.
	cfg.OpenAPIPath, cfg.DocsPath, cfg.SchemasPath, cfg.CreateHooks = "", "", "", nil
	cfg.Components.SecuritySchemes = map[string]*huma.SecurityScheme{"HTTPBearer": {Type: "http", Scheme: "bearer"}}
	cfg.Security = []map[string][]string{{"HTTPBearer": {}}}
	api := humago.New(mux, cfg)
	api.UseMiddleware(func(ctx huma.Context, next func(huma.Context)) {
		shown, ok := strings.CutPrefix(ctx.Header("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(shown), []byte(token)) != 1 {
			_ = huma.WriteErr(api, ctx, http.StatusUnauthorized, "the token is missing or wrong")
			return
		}
		next(ctx)
	})
	huma.Register(api, huma.Operation{
		OperationID: "send",
		Method:      http.MethodPost,
		Path:        "/v1/send",

		BodyReadTimeout: bodyTimeout,
		Description: "Send one notification to one user. A 2xx says what went out. A 5xx is worth asking again, with the same key, and then only what is still missing goes out: " +
			"502 when nothing could go out (or, by both, the email couldn't), 503 when the user can't be looked up. A 4xx is not: " +
			"401 is the wrong token, 404 a user that doesn't exist, 422 a message this doesn't take.",
		Errors: []int{http.StatusUnauthorized, http.StatusNotFound, http.StatusUnprocessableEntity,
			http.StatusBadGateway, http.StatusServiceUnavailable},
	}, func(ctx context.Context, in *sendIn) (*sendOut, error) {
		if in.Body.By == WayPick && in.Body.Kind == nil {
			return nil, huma.Error422UnprocessableEntity("by the user's pick needs a kind")
		}
		sent, err := send(ctx, in.Body)
		switch {
		case err == nil:
			return &sendOut{Body: sent}, nil
		case errors.Is(err, ErrNobody):
			return nil, huma.Error404NotFound(err.Error())
		case errors.Is(err, ErrUnreadable):
			return nil, huma.Error503ServiceUnavailable(err.Error())
		case errors.Is(err, ErrNotSent):
			return nil, huma.Error502BadGateway(err.Error())
		default:
			return nil, err
		}
	})
	return api
}

// Contract is the service's OpenAPI document, for typestry.
func Contract() ([]byte, error) {
	return json.MarshalIndent(newAPI(http.NewServeMux(), "", nil).OpenAPI(), "", "  ")
}
