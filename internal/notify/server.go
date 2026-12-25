package notify

import (
	"context"
	"net/http"
	"time"
)

const (
	// sendingTimeout bounds one notification: the database twice, the push services,
	// which are asked at once, and Resend.
	sendingTimeout = 2*dbTimeout + 2*sendTimeout + 5*time.Second

	// bodyTimeout bounds the reading of what is asked, which comes before that.
	bodyTimeout = 5 * time.Second

	// Longest is how long one call may take.
	Longest = bodyTimeout + sendingTimeout
)

// NewHandler serves the call, to who has the token, and GET /health, to anybody. The
// service is healthy once it can reach the owners with the database down (ready, which
// is Sender.KnowOwners), and stays so when the database goes.
func NewHandler(token string, send sendFunc, ready func(context.Context) bool) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !ready(r.Context()) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"status":"the owners can't be read"}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	newAPI(mux, token, func(ctx context.Context, n Notification) (Sent, error) {
		// A caller that hangs up doesn't stop what has begun, so its next ask is told how
		// it went.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sendingTimeout)
		defer cancel()
		return send(ctx, n)
	})
	return mux
}
