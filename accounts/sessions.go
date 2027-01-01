// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package accounts

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/limits"
)

// A league session: a coach's challenger against five defenders the
// server drew, at tables the server dealt, each played on the coach's
// computer and returned as it ends. The server makes the session (its
// draw, its seats, its seeds) and the store keeps it: one open session
// per account at a time, settled lazily when it expires (no scheduler).
//
// Every change to a session (issuing it, returning a table, abandoning
// it, settling it when it has expired) is one write of everything it
// touches: the session, the account's open session, the stats of each
// bot it gives a row or a missing table, and a rest for each bot that
// failed (Rest).

// SessionLife is how long a session's tables can be returned: after it,
// a table not returned is missing ("expired").
const SessionLife = 24 * time.Hour

// A session's states.
const (
	SessionOpen      = "open"
	SessionDone      = "done"      // every table returned
	SessionAbandoned = "abandoned" // the coach gave up the rest
	SessionExpired   = "expired"   // SessionLife passed with tables not returned
)

// A table's statuses, and why a missing table is.
const (
	TableIssued   = "issued"
	TableReturned = "returned"
	TableMissing  = "missing"

	MissingAbandoned = "abandoned"
	MissingExpired   = "expired"
)

var (
	// ErrNoSession: no such session or table; for CurrentSession, no open
	// session.
	ErrNoSession = errors.New("no such session")
	// ErrNotYours: the session is another account's.
	ErrNotYours = errors.New("the session is another coach's")
)

// OpenSessionError: IssueSession for an account that has a session open
// already. Open is that session.
type OpenSessionError struct{ Open Session }

func (e *OpenSessionError) Error() string { return "session " + e.Open.ID + " is open" }

// CooldownError: IssueSession for an account in its cooldown, which ends
// at Until.
type CooldownError struct{ Until time.Time }

func (e *CooldownError) Error() string { return "in cooldown until " + e.Until.Format(time.RFC3339) }

// Abandoned is what AbandonSession did: the session's missing tables, and
// the end of the account's cooldown (zero when it has none to wait out).
type Abandoned struct {
	Missing       int
	CooldownUntil time.Time
}

// Session is a league session as the store keeps it: everything a rerun
// of its tables needs, too.
type Session struct {
	ID         string `json:"id"`
	Account    string `json:"account"`
	Coach      string `json:"coach"` // the coach name when it was issued
	Challenger string `json:"challenger"`
	// Defenders are the five bots drawn, in the order drawn, and each
	// one's account when it was drawn.
	Defenders        []string  `json:"defenders"`
	DefenderAccounts []string  `json:"defender_accounts"`
	DrawSeed         uint64    `json:"draw_seed"` // never sent to botpoker
	CreatedAt        time.Time `json:"created_at"`
	ExpiresAt        time.Time `json:"expires_at"`
	State            string    `json:"state"`
	Returned         int       `json:"returned"` // tables returned
	Botpoker         string    `json:"botpoker"` // the botpoker that asked for it ("botpoker/1.2.0")
	// ScoresMissing: the session's missing tables score against its
	// challenger and its coach and start the coach's cooldown. Every
	// session issued now has it; one issued before missing tables scored
	// does not, and its missing tables stay as they were: no score, no
	// cooldown.
	ScoresMissing bool `json:"scores_missing,omitempty"`
	// MemoryPeaks is the MemoryPeak of each of the six bots that has one, by
	// fingerprint, as the session was issued: what a bot is allowed doesn't
	// change while the session is played.
	MemoryPeaks map[string]int64 `json:"memory_peaks,omitempty"`
	Tables      []Table          `json:"tables"`
}

// Table is one of a session's tables: its deal and seats, and what became
// of it.
type Table struct {
	N     int      `json:"n"` // 1, 2, ...
	Seed  uint64   `json:"seed"`
	Hands int      `json:"hands"`
	Seats []string `json:"seats"` // fingerprints in chair order, the challenger in chair 0
	// Status is TableIssued until the table is returned or missing.
	Status        string    `json:"status"`
	MissingReason string    `json:"missing_reason,omitempty"`
	MissingAt     time.Time `json:"missing_at,omitzero"`
	Return        *Return   `json:"return,omitempty"`
}

// Return is a table as it was returned.
type Return struct {
	At       time.Time `json:"at"`
	Uploader string    `json:"uploader"` // the account that sent it
	Botpoker string    `json:"botpoker"`
	SDK      string    `json:"sdk"`
	Digest   string    `json:"digest"`
	// Body names the body as sent (its per-hand nets) in the server's file
	// store; BodySHA is the sha256 of it, hex, which tells a retry of the
	// same body from another body.
	Body    string `json:"body"`
	BodySHA string `json:"body_sha"`
	Rows    []Row  `json:"rows"` // one per chair, in chair order
}

// Row is one chair's result at a returned table.
type Row struct {
	Fingerprint string  `json:"fingerprint"`
	Chips       int64   `json:"chips"` // the chair's net, its sit-out stand-in's hands included
	BB100       float64 `json:"bb100"`
	BotHands    int     `json:"bot_hands"`
	Fault       string  `json:"fault"` // what the fault said; "" for none
	FaultHand   int     `json:"fault_hand"`
	FaultKind   string  `json:"fault_kind"`
}

// Stats are a bot's league rows: their count, sum and sum of squares
// (bb/100), as challenger and as defender; how many of those it played as
// challenger; and the tables issued and gone missing with it as
// challenger.
type Stats struct {
	Rows           int     `json:"rows"`
	Sum            float64 `json:"sum"`
	SumSq          float64 `json:"sumsq"`
	ChallengerRows int     `json:"challenger_rows"`
	Issued         int     `json:"issued"`
	Missing        int     `json:"missing"`
}

// plus is s with o added to it.
func (s Stats) plus(o Stats) Stats {
	return Stats{Rows: s.Rows + o.Rows, Sum: s.Sum + o.Sum, SumSq: s.SumSq + o.SumSq,
		ChallengerRows: s.ChallengerRows + o.ChallengerRows, Issued: s.Issued + o.Issued, Missing: s.Missing + o.Missing}
}

// Outcome is what became of a returned table.
type Outcome int

const (
	// Accepted: the table counts now.
	Accepted Outcome = iota + 1
	// Repeated: it was returned with this same body before (a retry).
	Repeated
	// Conflict: it was returned before with another body.
	Conflict
	// TooLate: it is missing (abandoned or expired).
	TooLate
)

// Sessions is the part of Store that keeps league sessions.
type Sessions interface {
	// IssueSession files s, a session for s.Account made whole by the
	// caller, and makes it the account's open session; the challenger's
	// stats count its tables issued. It settles the account's open session
	// first if that has expired; if one is open still, *OpenSessionError;
	// if the account is in its cooldown, *CooldownError. If a session with
	// s's id is on file, open or closed, that one is given back, settled,
	// and nothing is filed, whatever else s holds: an id made from a start
	// key gives one session, however often it is asked for.
	IssueSession(ctx context.Context, s Session) (Session, error)
	// Session is the session with that id, as stored (not settled), or
	// ErrNoSession.
	Session(ctx context.Context, id string) (Session, error)
	// CurrentSession is the account's open session, settled first:
	// ErrNoSession if it has none (or the one it had has just expired).
	CurrentSession(ctx context.Context, account string) (Session, error)
	// ReturnTable files table n of the account's session id as returned
	// with r, if it can be: Accepted, Repeated (r.BodySHA was returned
	// already), Conflict (another body was), or TooLate (missing; an
	// expired session is settled in the same write). Accepted gives each
	// chair's bot a row (r.Rows, in chair order, must name the table's
	// seats), and a rest (Rest) if it failed; the session is done when all
	// its tables are returned. No other outcome rests a bot.
	// ErrNoSession for no such session or table, ErrNotYours for
	// another account's.
	ReturnTable(ctx context.Context, account, id string, n int, r Return) (Outcome, error)
	// AbandonSession makes every table of the account's open session id
	// that is not returned missing (MissingAbandoned), and closes it. It
	// gives back the session's missing tables and the account's cooldown,
	// the same again for a session closed already (nothing written). An
	// expired session is settled as expired instead. ErrNoSession,
	// ErrNotYours as above.
	AbandonSession(ctx context.Context, account, id string) (Abandoned, error)
	// Rests are the rests whose Until is after after, oldest first. Those
	// lifted are among them, though they ended sooner: see Rest.End, and
	// Resting for the bots kept out.
	Rests(ctx context.Context, after time.Time) ([]Rest, error)
	// LiftRests ends the rests in force that match says to, and gives them
	// back. They stay on file, marked lifted.
	LiftRests(ctx context.Context, match func(Rest) bool) ([]Rest, error)
	// BotStats are the stats of the bot with that fingerprint (zero for
	// one with none).
	BotStats(ctx context.Context, fingerprint string) (Stats, error)
	// BoardSessions reads closed sessions with a table returned, or whose
	// missing tables score, after settling due ones.
	// This is a standings snapshot, not a player-facing session list.
	BoardSessions(ctx context.Context) ([]Session, error)
}

// sessionTxn is one session operation's view of the records it may
// change, read by a store, changed by the operation, and written back by
// the store: every record it marks changed, in one write.
type sessionTxn struct {
	now     time.Time
	account string // the caller's account
	// open is the account's open session's id ("" for none); openSet
	// marks it changed.
	open    string
	openSet bool
	// cooldown is the end of the account's cooldown (zero for none);
	// cooldownSet marks it changed.
	cooldown    time.Time
	cooldownSet bool
	// session is the session the operation is about, as read (nil for
	// none); sessionSet marks it changed. created is a session to make.
	session    *Session
	sessionSet bool
	created    *Session
	// filed reads the session with that id, nil for none.
	filed func(id string) (*Session, error)
	// added is what the operation adds to bots' stats, by fingerprint.
	// Stats are only ever added to, never read here: a store adds these
	// to what it holds in the same write as the session's change, without
	// reading them first, so sessions that share a bot (the Starter Bots
	// sit in nearly every one) never race on its stats. A store writes
	// added only together with a change to the session or the account,
	// which it writes on the version it read: an operation repeated after
	// a lost answer finds that change made and adds nothing again.
	added map[string]*Stats
	// rests are the rests to file. A store writes them only with a change
	// to the session, as added, so a repeated operation files none again.
	rests []Rest
}

// add is what the operation adds to the bot's stats.
func (t *sessionTxn) add(fp string) *Stats {
	if t.added == nil {
		t.added = map[string]*Stats{}
	}
	st, ok := t.added[fp]
	if !ok {
		st = &Stats{}
		t.added[fp] = st
	}
	return st
}

// closeSession closes t.session: it is the account's open session no
// more.
func (t *sessionTxn) closeSession() {
	if t.open == t.session.ID {
		t.open, t.openSet = "", true
	}
}

// missingTables makes every issued table of t.session missing for
// reason at at, the challenger's stats counting them.
func (t *sessionTxn) missingTables(reason string, at time.Time) {
	s := t.session
	k := 0
	for i := range s.Tables {
		if tb := &s.Tables[i]; tb.Status == TableIssued {
			tb.Status, tb.MissingReason, tb.MissingAt = TableMissing, reason, at.UTC()
			k++
		}
	}
	t.sessionSet = true
	if k > 0 {
		t.add(s.Challenger).Missing += k
	}
	if k > 0 && s.ScoresMissing {
		// To the microsecond, as Firestore keeps it: the abandon's answer
		// and every later refusal name the same instant.
		if until := at.UTC().Add(limits.SessionCooldown).Truncate(time.Microsecond); until.After(t.cooldown) {
			t.cooldown, t.cooldownSet = until, true
		}
	}
}

// cooldownUntil is the end of the account's cooldown, zero if it has
// passed.
func (t *sessionTxn) cooldownUntil() time.Time {
	if t.now.Before(t.cooldown) {
		return t.cooldown
	}
	return time.Time{}
}

// settle settles t.session if it is open and has expired: its tables not
// returned are missing, at its expiry, and it is closed. It says whether
// it did.
func (t *sessionTxn) settle() bool {
	s := t.session
	if s == nil || s.State != SessionOpen || t.now.Before(s.ExpiresAt) {
		return false
	}
	t.missingTables(MissingExpired, s.ExpiresAt)
	s.State = SessionExpired
	t.closeSession()
	return true
}

// issue: t.session is the account's open session (nil for none). A
// refusal (*OpenSessionError, *CooldownError) is the operation's answer,
// not its failure: a settle made on the way is written all the same.
func (t *sessionTxn) issue(s Session) (Session, error) {
	t.settle()
	if t.session != nil && t.session.ID == s.ID {
		return *t.session, nil
	}
	if old, err := t.filed(s.ID); err != nil || old != nil {
		if err != nil {
			return Session{}, err
		}
		return *old, nil
	}
	if t.session != nil && t.session.State == SessionOpen {
		return Session{}, &OpenSessionError{*t.session}
	}
	if until := t.cooldownUntil(); !until.IsZero() {
		return Session{}, &CooldownError{until}
	}
	t.add(s.Challenger).Issued += len(s.Tables)
	t.created = &s
	t.open, t.openSet = s.ID, true
	return s, nil
}

// current: t.session is the account's open session (nil for none). ok
// is false for none: not an error, so a settle it made is written.
func (t *sessionTxn) current() (s Session, ok bool, err error) {
	t.settle()
	if t.session == nil || t.session.State != SessionOpen {
		return Session{}, false, nil
	}
	return *t.session, true, nil
}

// returnTable: t.session is the session named (nil for none).
func (t *sessionTxn) returnTable(n int, r Return) (Outcome, error) {
	s := t.session
	if s == nil {
		return 0, ErrNoSession
	}
	if s.Account != t.account {
		return 0, ErrNotYours
	}
	if n < 1 || n > len(s.Tables) {
		return 0, ErrNoSession
	}
	tb := &s.Tables[n-1]
	switch tb.Status {
	case TableReturned:
		if tb.Return.BodySHA == r.BodySHA {
			return Repeated, nil
		}
		return Conflict, nil
	case TableMissing:
		return TooLate, nil
	}
	if t.settle() {
		return TooLate, nil
	}
	if len(r.Rows) != len(tb.Seats) {
		return 0, fmt.Errorf("accounts: table %s/%d has %d seats; the return has %d rows", s.ID, n, len(tb.Seats), len(r.Rows))
	}
	for i, row := range r.Rows {
		if row.Fingerprint != tb.Seats[i] {
			return 0, fmt.Errorf("accounts: table %s/%d: row %d is %s, the seat %s", s.ID, n, i, row.Fingerprint, tb.Seats[i])
		}
	}
	for i, row := range r.Rows {
		st := t.add(row.Fingerprint)
		st.Rows++
		st.Sum += row.BB100
		st.SumSq += row.BB100 * row.BB100
		if i == 0 {
			st.ChallengerRows++
		}
	}
	t.restBots(n, r)
	r.At = r.At.UTC()
	tb.Status, tb.Return = TableReturned, &r
	s.Returned++
	t.sessionSet = true
	if s.Returned == len(s.Tables) {
		s.State = SessionDone
		t.closeSession()
	}
	return Accepted, nil
}

// abandon: t.session is the session named (nil for none).
func (t *sessionTxn) abandon() (Abandoned, error) {
	s := t.session
	if s == nil {
		return Abandoned{}, ErrNoSession
	}
	if s.Account != t.account {
		return Abandoned{}, ErrNotYours
	}
	if !t.settle() && s.State == SessionOpen {
		t.missingTables(MissingAbandoned, t.now)
		s.State = SessionAbandoned
		t.closeSession()
	}
	k := 0
	for _, tb := range s.Tables {
		if tb.Status == TableMissing {
			k++
		}
	}
	return Abandoned{Missing: k, CooldownUntil: t.cooldownUntil()}, nil
}

// checkSessionID keeps a session id from being a path.
func checkSessionID(id string) error {
	if id == "" || len(id) > 64 || strings.ContainsAny(id, `/\.:`) {
		return ErrNoSession
	}
	return nil
}
