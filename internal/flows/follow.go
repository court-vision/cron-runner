package flows

import (
	"slices"
	"strconv"
	"time"

	"github.com/court-vision/typestry/go/backend"
	"github.com/court-vision/typestry/go/dataplatform"
	restate "github.com/restatedev/sdk-go"
)

// giveTime gives an object its time (timer.Time). The services that answer the steps
// name the object: one this build doesn't have, or that takes no time, is only logged.
func giveTime(ctx restate.ObjectContext, object, key string, at time.Time) {
	if !takesTime(object) {
		ctx.Log().Error("a time was given to an object this build doesn't have", "object", object, "key", key)
		return
	}
	sendTime(ctx, object, key, at)
}

func takesTime(object string) bool { return slices.Contains(Handlers[object], timeHandler) }

// follow does what a look of the data platform's calls for elsewhere: the engine
// prices again, and each object named hears its time, its late scratch or what came in
// about its players. The caller times the object's own next look after that.
func follow(ctx restate.ObjectContext, object string, answer dataplatform.LookAnswer) {
	if answer.Reprice {
		poke(ctx, object+" "+restate.Key(ctx)+": "+answer.Did)
	}
	for _, due := range answer.Timed {
		giveTime(ctx, string(due.Object), due.Key, due.DueAt)
	}
	for _, change := range answer.LateScratches {
		key := change.GameDate + "-" + strconv.Itoa(int(change.PlayerID))
		restate.ObjectSend(ctx, LateScratchObject, key, changedHandler).Send(scratched(change))
	}
	for _, heard := range answer.Heard {
		restate.ObjectSend(ctx, backend.TeamObject, strconv.Itoa(int(heard.TeamID)), hearHandler).Send(heardOf(heard))
	}
}

// scratched is a late scratch as the backend's step takes it.
func scratched(c dataplatform.LateScratch) backend.ScratchedPlayer {
	return backend.ScratchedPlayer{PlayerID: backend.NBAPlayerID(c.PlayerID), GameDate: c.GameDate, Verdict: string(c.Verdict),
		PreviousVerdict: (*string)(c.PreviousVerdict), Reason: c.Reason, Source: c.Source, ChangedAt: c.ChangedAt}
}

// heardOf is what came in for a team as the backend's step takes it.
func heardOf(h dataplatform.Heard) backend.LookAtTeam {
	verdicts, news := make([]backend.VerdictKey, 0, len(h.Verdicts)), make([]backend.NewsItemID, 0, len(h.News))
	for _, v := range h.Verdicts {
		verdicts = append(verdicts, backend.VerdictKey{PlayerID: backend.NBAPlayerID(v.PlayerID), GameDate: v.GameDate})
	}
	for _, id := range h.News {
		news = append(news, backend.NewsItemID(id))
	}
	return backend.LookAtTeam{Verdicts: verdicts, News: news}
}
