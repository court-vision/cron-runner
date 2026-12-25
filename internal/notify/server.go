package notify

import (
	"context"
	"net/http"
	"time"
)

// Longest is how long one notification may take: the database twice, the push services,
// which are asked at once, and Resend.
const Longest = 2*dbTimeout + 2*sendTimeout + 5*time.Second

// NewHandler serves the call, to who has the token, and GET /health, to anybody. Health
// says only that the service is up: with the database down it still reaches the owners.
func NewHandler(token string, send sendFunc) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	newAPI(mux, token, func(ctx context.Context, n Notification) (Sent, error) {
		// A caller that hangs up doesn't stop what has begun, so its next ask is told how
		// it went.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), Longest)
		defer cancel()
		return send(ctx, n)
	})
	return mux
}
