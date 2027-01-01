// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package boards

import (
	"fmt"
	"slices"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/limits"
	"github.com/open-bot-poker-league/botpoker/internal/ranking"
	"github.com/open-bot-poker-league/botpoker/internal/scores"
	"github.com/open-bot-poker-league/botpoker/server/accounts"
)

// Recent is how many of its newest sessions an entity's score is over, and how
// many a list of sessions has.
const Recent = 25

// LinkedPlaces is how many places at the top of a board of bots link to a
// session of their bot's.
const LinkedPlaces = 10

// Bots is how many a session has, and seats at each of its tables.
const Bots = 6

// Session is a closed session as its page and the lists of sessions show it.
// Its six bots have numbers: the challenger is 0, the defenders follow in
// their order.
type Session struct {
	ID       string
	Started  time.Time
	Coach    string       // the challenger's account
	Bots     [Bots]string // fingerprints
	Accounts [Bots]string // each bot's, as the session was issued
	Results  [Bots]Result // over the tables returned
	Issued   int          // tables
	Tables   []Table      // those returned, by number
}

// Missing is how many of the session's tables the league never got.
func (s *Session) Missing() int { return s.Issued - len(s.Tables) }

// Number is bot's number in s, -1 if it isn't in it.
func (s *Session) Number(bot string) int { return slices.Index(s.Bots[:], bot) }

// Table is a returned table of a session.
type Table struct {
	N, Hands int
	Body     string       // where its body is filed, and
	BodySHA  string       // the body's sha256
	Seats    [Bots]int    // by chair, the number of the bot there
	Results  [Bots]Result // by number
}

// Result is how a bot did over some tables, its stand-ins' hands counted with
// its own: the six results of a table add up to 0.
type Result struct {
	Tables, Hands int
	StandIn       int // the hands of Hands that a stand-in played for it
	Chips         int64
	BB100         float64
	SE2           *float64 // from the tables: nil if they are too few
	FinishPoints  float64  // a table
	Firsts        int
	Place         int // at one table: 1 is best, a tie shares the better place

	units  int64
	spread scores.Tables
}

func (r *Result) add(t Result) {
	r.Tables += t.Tables
	r.Hands += t.Hands
	r.StandIn += t.StandIn
	r.Chips += t.Chips
	r.Firsts += t.Firsts
	r.units += t.units
	r.spread.Plus(t.spread)
	r.work()
}

// work works out what follows from r's sums.
func (r *Result) work() {
	if r.Tables == 0 || r.Hands == 0 {
		return
	}
	r.BB100 = float64(r.Chips) * 100 / (float64(r.Hands) * limits.BigBlind)
	r.FinishPoints = float64(r.units) / float64(ranking.FinishScale*r.Tables)
	r.SE2 = nil
	if se2, ok := r.spread.SE2(limits.BigBlind); ok {
		r.SE2 = &se2
	}
}

// SessionOf is s, which has closed, for its page. Its error is that of a
// damaged record, which the boards leave out too.
func SessionOf(s accounts.Session) (*Session, error) {
	if len(s.Defenders) != Bots-1 || len(s.DefenderAccounts) != Bots-1 {
		return nil, fmt.Errorf("%d defenders with %d owners", len(s.Defenders), len(s.DefenderAccounts))
	}
	out := &Session{ID: s.ID, Started: s.CreatedAt, Coach: s.Account, Issued: len(s.Tables)}
	out.Bots[0], out.Accounts[0] = s.Challenger, s.Account
	copy(out.Bots[1:], s.Defenders)
	copy(out.Accounts[1:], s.DefenderAccounts)
	for _, t := range s.Tables {
		if t.Status != accounts.TableReturned {
			continue
		}
		if t.Return == nil || len(t.Return.Rows) != Bots || len(t.Seats) != Bots || t.Hands <= 0 {
			return nil, fmt.Errorf("invalid accepted table %d", t.N)
		}
		var chips [Bots]int64
		for i, row := range t.Return.Rows {
			chips[i] = row.Chips
		}
		units := ranking.FinishUnits(chips)
		one := Table{N: t.N, Hands: t.Hands, Body: t.Return.Body, BodySHA: t.Return.BodySHA}
		seen := [Bots]bool{}
		for i, fp := range t.Seats {
			n := out.Number(fp)
			if n < 0 || seen[n] || t.Return.Rows[i].Fingerprint != fp {
				return nil, fmt.Errorf("invalid chair %d at table %d", i, t.N)
			}
			seen[n], one.Seats[i] = true, n
			r := Result{Tables: 1, Hands: t.Hands, Chips: chips[i], Place: 1, units: units[i]}
			if row := t.Return.Rows[i]; row.Fault != "" {
				r.StandIn = t.Hands - row.BotHands
			}
			for _, c := range chips {
				if c > chips[i] {
					r.Place++
				}
			}
			if r.Place == 1 {
				r.Firsts = 1
			}
			r.spread.Add(t.Hands, chips[i])
			r.work()
			one.Results[n] = r
			out.Results[n].add(r)
		}
		out.Tables = append(out.Tables, one)
	}
	slices.SortFunc(out.Tables, func(a, b Table) int { return a.N - b.N })
	return out, nil
}

// turn is a bot's part in a session: what counts for it on the boards.
type turn struct {
	session *Session
	t       totals
}

// keep files s, whose totals are per, under its bots and their coaches. s is
// older than every session kept before it.
func (s *Snapshot) keep(ss *Session, per map[entity]totals) {
	for i, bot := range ss.Bots {
		t, ok := per[entity{id: bot, bot: true}]
		if !ok {
			continue
		}
		s.count[bot]++
		// A band's oldest point is over the sessions before it too.
		if h := s.turns[bot]; len(h) < 2*Recent-1 {
			s.turns[bot] = append(h, turn{ss, t})
		}
		account := ss.Accounts[i]
		if l := s.sessions[account]; len(l) < Recent {
			s.sessions[account] = append(l, Turn{ss, i})
		}
	}
}

// Turn is a bot in a session, by its number there.
type Turn struct {
	*Session
	N int
}

// Result is how the bot did in the session.
func (t Turn) Result() Result { return t.Results[t.N] }

// CoachSessions are the newest closed sessions that account's bots played in,
// the newest first, at most Recent. One with two of its bots is there twice.
func (s Snapshot) CoachSessions(account string) []Turn { return s.sessions[account] }

// BotSessions are the sessions bot's score is over, the newest first: at most
// Recent.
func (s Snapshot) BotSessions(bot string) (out []Turn) {
	for _, h := range s.turns[bot][:min(Recent, len(s.turns[bot]))] {
		out = append(out, Turn{h.session, h.session.Number(bot)})
	}
	return out
}

// BandPoint is what the boards said of a bot after a session.
type BandPoint struct {
	Session int         // the bot's first is 1
	Row     ranking.Row // with its scores alone
}

// Band is bot's score over the last 25 sessions after each of BotSessions, the
// oldest first, all with today's Sigma: so the last is its score now.
func (s Snapshot) Band(bot string) []BandPoint {
	h := s.turns[bot]
	out := make([]BandPoint, min(Recent, len(h)))
	for i := range out {
		var t totals
		for _, x := range h[i:min(i+Recent, len(h))] {
			t.add(x.t)
		}
		row := t.score(ranking.Row{}, s.sigma, func(string) float64 { return t.mean() })
		out[len(out)-1-i] = BandPoint{s.count[bot] - i, row}
	}
	return out
}

// Linked is bot's newest session, if bot is in one of the first LinkedPlaces of
// view v, a board of bots.
func (s Snapshot) Linked(v ranking.View, bot string) (Turn, bool) {
	rows := s.Rows(v)
	if !v.Bots || !slices.ContainsFunc(rows[:min(LinkedPlaces, len(rows))], func(r ranking.Row) bool { return r.Fingerprint == bot }) {
		return Turn{}, false
	}
	list := s.BotSessions(bot)
	if len(list) == 0 {
		return Turn{}, false
	}
	return list[0], true
}

// Public says whether anybody may see session id from its bot bot's side: it is
// that bot's newest, and the bot is Linked on one of the boards of bots.
func (s Snapshot) Public(id, bot string) bool {
	for _, finish := range []bool{false, true} {
		for _, weekly := range []bool{false, true} {
			if t, ok := s.Linked(ranking.View{Bots: true, Finish: finish, Weekly: weekly}, bot); ok && t.ID == id {
				return true
			}
		}
	}
	return false
}

// Session is the closed session with that id, nil if the boards don't have it.
func (s Snapshot) Session(id string) *Session {
	for _, h := range s.turns {
		for _, x := range h {
			if x.session.ID == id {
				return x.session
			}
		}
	}
	return nil
}

// Rank is bot's place on the board of bots by bb/100 over its last sessions, 0
// if it isn't there.
func (s Snapshot) Rank(bot string) int {
	for _, r := range s.Rows(ranking.View{Bots: true}) {
		if r.Fingerprint == bot {
			return r.Rank
		}
	}
	return 0
}

// Playing is the active bot under fingerprint, as the snapshot was taken.
func (s Snapshot) Playing(fingerprint string) (accounts.Bot, bool) {
	b, ok := s.active[fingerprint]
	return b, ok
}
