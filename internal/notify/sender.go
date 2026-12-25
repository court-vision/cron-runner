package notify

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/rs/zerolog"
)

// people is what the sender needs of the database (Store).
type people interface {
	Find(ctx context.Context, user UserID, team *TeamID) (Person, error)
	Record(ctx context.Context, user UserID, devices []Device, outcomes []Outcome) error
}

// Sender sends notifications.
type Sender struct {
	people people
	push   *Pusher
	mail   *Mailer
	once   *once
	log    zerolog.Logger

	// The owners as the database last had them, so that word of it being down still
	// reaches them. One it says is no user is kept as nothing at all.
	owners  []UserID
	mu      sync.Mutex
	kept    map[UserID]Person
	reading sync.Mutex // held by KnowOwners: one at a time reads
}

// NewSender makes a Sender.
func NewSender(people people, push *Pusher, mail *Mailer, owners []UserID, log zerolog.Logger) *Sender {
	return &Sender{people: people, push: push, mail: mail, once: newOnce(), log: log, owners: owners, kept: map[UserID]Person{}}
}

// KnowOwners reads the owners it hasn't read yet, and says whether that is all of them.
// It is asked as the service starts and by each health check. So a new build that can't
// read them isn't healthy, and the one before it, which can still reach them, stays.
func (s *Sender) KnowOwners(ctx context.Context) bool {
	s.reading.Lock()
	defer s.reading.Unlock()
	for _, owner := range s.owners {
		if _, known := s.lastKnown(owner); known {
			continue
		}
		who, err := s.people.Find(ctx, owner, nil)
		if err != nil && !errors.Is(err, ErrNobody) {
			s.log.Error().Err(err).Int("user_id", int(owner)).Msg("owner_unread")
			return false
		}
		s.keep(owner, who)
		if err != nil {
			s.log.Error().Int("user_id", int(owner)).Msg("owner_is_nobody")
			continue
		}
		s.log.Info().Int("user_id", int(owner)).Int("devices", len(who.Devices)).Msg("owner_known")
	}
	return true
}

func (s *Sender) keep(user UserID, who Person) {
	if !slices.Contains(s.owners, user) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	who.TeamPicks, who.TeamsOwn = nil, "" // one team's, and the next send may be about another
	s.kept[user] = who
}

func (s *Sender) lastKnown(user UserID) (Person, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	who, known := s.kept[user]
	return who, known
}

// find is whom to reach, and whether the database said so. When it can't be read, an
// owner is as last known, with the account's picks and address for every team.
func (s *Sender) find(ctx context.Context, n Notification) (Person, bool, error) {
	who, err := s.people.Find(ctx, n.UserID, n.TeamID)
	if err == nil {
		s.keep(n.UserID, who)
		return who, true, nil
	}
	if errors.Is(err, ErrNobody) {
		s.keep(n.UserID, Person{})
		return Person{}, true, err
	}
	who, known := s.lastKnown(n.UserID)
	known = known && (who.Address != "" || len(who.Devices) > 0)
	s.log.Error().Err(err).Int("user_id", int(n.UserID)).Bool("known", known).Msg("user_unreadable")
	if !known {
		return Person{}, false, ErrUnreadable
	}
	return who, false, nil
}

// off is the pick that sends nothing.
const off = "off"

// way is the one the user picked for a kind of alert: the team's own pick, else the
// account's, else the account's one choice for them all, else email. A pick this build
// doesn't know is none.
func (who Person) way(kind Kind) string {
	for _, picks := range []map[string]string{who.TeamPicks, who.Picks} {
		switch pick := picks[string(kind)]; pick {
		case off, string(WayEmail), string(WayPush), string(WayBoth):
			return pick
		}
	}
	switch who.Delivery {
	case string(WayPush), string(WayBoth):
		return who.Delivery
	}
	return string(WayEmail)
}

// Send sends one notification, and says what went out. A push that no device takes goes
// by email, so nothing picked for push is lost for want of a phone. By both, an email
// that fails is a failure whatever the push did: a push service taking a push is no
// proof that a phone showed it.
func (s *Sender) Send(ctx context.Context, n Notification) (Sent, error) {
	log := s.log.With().Str("key", n.Key).Int("user_id", int(n.UserID)).Str("by", string(n.By)).Logger()
	r := s.once.take(n.UserID, n.Key)
	defer r.mu.Unlock()
	if r.done {
		log.Info().Msg("already_sent")
		return r.sent, nil
	}

	who, read, err := s.find(ctx, n)
	if err != nil {
		return Sent{}, err
	}
	way := string(n.By)
	if n.By == WayPick {
		way = who.way(*n.Kind)
	}
	if r.sent.Devices > 0 {
		way = string(WayBoth) // the push went and its email didn't, so that is still owed, whatever the pick is by now
	}
	if way == off {
		log.Info().Str("kind", string(*n.Kind)).Msg("switched_off")
		return Sent{Off: true}, nil
	}

	if way != string(WayEmail) && r.sent.Devices == 0 {
		outcomes := s.push.To(ctx, who.Devices, payload(n))
		for i, o := range outcomes {
			if o.OK {
				r.sent.Devices++
			} else {
				log.Warn().Int("device_id", who.Devices[i].ID).Int("status", o.Status).Bool("gone", o.Gone).Msg("push_failed")
			}
		}
		if read {
			if err := s.people.Record(ctx, n.UserID, who.Devices, outcomes); err != nil {
				log.Warn().Err(err).Msg("push_unrecorded")
			}
		}
	}
	if way != string(WayPush) || r.sent.Devices == 0 {
		to := who.Address
		if who.TeamsOwn != "" {
			to = who.TeamsOwn
		}
		if err := s.mail.Send(ctx, idempotencyKey(n.UserID, n.Key), to, subject(n.Title), n.Body); err != nil {
			log.Error().Err(err).Int("devices", r.sent.Devices).Msg("email_failed")
			return Sent{}, fmt.Errorf("%w: %w (%d devices took the push)", ErrNotSent, err, r.sent.Devices)
		}
		r.sent.Email = true
	}
	r.done = true
	log.Info().Int("devices", r.sent.Devices).Bool("email", r.sent.Email).Msg("sent")
	return r.sent, nil
}

// subject is an email's: a line end in one is refused, or worse.
func subject(title string) string {
	if title = oneLine(title); title != "" {
		return title
	}
	return "Court Vision"
}
