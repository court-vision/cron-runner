package notify

import (
	"sync"
	"time"
)

// keepFor is how long a key is remembered: as long as Resend does.
const keepFor = 24 * time.Hour

// once remembers what each key has had sent, so that one asked for again (its answer
// was lost, or only half of it went) gets what is missing and nothing twice. It is in
// memory: after a restart Resend still knows the email by its key, and a push still
// replaces itself on the phone by its tag.
type once struct {
	mu   sync.Mutex
	seen map[askedFor]*record
	now  func() time.Time
}

type askedFor struct {
	user UserID
	key  string
}

type record struct {
	mu   sync.Mutex // held while it is being sent: a second ask waits for the first
	at   time.Time
	sent Sent
	done bool
}

func newOnce() *once { return &once{seen: map[askedFor]*record{}, now: time.Now} }

// take is what a key has had sent so far, held until its mutex is let go.
func (o *once) take(user UserID, key string) *record {
	o.mu.Lock()
	now := o.now()
	for k, r := range o.seen {
		if now.Sub(r.at) >= keepFor {
			delete(o.seen, k)
		}
	}
	r, ok := o.seen[askedFor{user, key}]
	if !ok {
		r = &record{at: now}
		o.seen[askedFor{user, key}] = r
	}
	o.mu.Unlock()
	r.mu.Lock()
	return r
}
