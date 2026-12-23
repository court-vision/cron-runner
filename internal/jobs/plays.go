package jobs

import (
	"context"
	"encoding/json"
	"time"

	"gofer/internal/pipeline"
	"gofer/internal/reporter"
	"gofer/internal/task"

	"github.com/court-vision/typestry/go/dataplatform"
	"github.com/rs/zerolog"
)

// livePlaysTimeout bounds one call for the plays, retries included. The
// data-platform gives each game's file 8 s and reads eight at a time, so a full
// night on a bad connection still answers in time.
const livePlaysTimeout = 20 * time.Second

// PlaysReader reads the plays of the games a live-stats answer says are due
// (data.plays_due). The plays are an outside source like the box scores, so
// they are read on the same beat; but beside it, not in it: a slow read of the
// plays holds up no stat line. One call runs at a time. Asks that come while
// one runs replace each other, since the newest names every game still due.
type PlaysReader struct {
	call *task.TriggerTask
	next chan []byte // holds the newest ask not yet made
}

// NewPlaysReader makes a reader that calls the data-platform through client.
// changed gets each answer that succeeded, for the live wire.
func NewPlaysReader(client *pipeline.Client, rep *reporter.Reporter, changed func(answer string), log zerolog.Logger) *PlaysReader {
	return &PlaysReader{
		call: &task.TriggerTask{
			Client:      client,
			Endpoint:    dataplatform.ReadLivePlaysPath(),
			JobName:     "live-plays",
			Log:         log.With().Str("job", "live-plays").Logger(),
			Reporter:    rep,
			CheckStatus: true, // it answers 200 with status "error" when no file could be read
			Then:        changed,
		},
		next: make(chan []byte, 1),
	}
}

// Offer takes a live-stats answer, and asks for the plays it says are due. It
// returns at once: the live-stats run waits for it. One goroutine offers.
func (p *PlaysReader) Offer(answer string) {
	var got dataplatform.LiveStatsResponse
	if json.Unmarshal([]byte(answer), &got) != nil {
		return
	}
	select {
	case <-p.next: // an older ask nobody has made yet: this answer knows better, also when nothing is due
	default:
	}
	// Games are only ever named with the sheet they were read from, which has the night's date.
	if got.Data.Sheet == nil || len(got.Data.PlaysDue) == 0 {
		return
	}
	ask, _ := json.Marshal(dataplatform.LivePlaysRequest{GameDate: got.Data.Sheet.GameDate, Games: got.Data.PlaysDue})
	p.next <- ask
}

// Run makes the calls until ctx ends.
func (p *PlaysReader) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case ask := <-p.next:
			p.read(ctx, ask)
		}
	}
}

func (p *PlaysReader) read(ctx context.Context, ask []byte) {
	ctx, cancel := context.WithTimeout(ctx, livePlaysTimeout)
	defer cancel()
	_ = p.call.RunWith(ctx, ask) // logged and reported by the run; the next beat asks again
}
