// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"context"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/figures"
	"github.com/open-bot-poker-league/botpoker/internal/fingerprint"
	"github.com/open-bot-poker-league/botpoker/internal/limits"
	"github.com/open-bot-poker-league/botpoker/internal/pooldraw"
	"github.com/open-bot-poker-league/botpoker/internal/sessionid"
	"github.com/open-bot-poker-league/botpoker/internal/version"
	"github.com/open-bot-poker-league/botpoker/server/accounts"
	"github.com/open-bot-poker-league/botpoker/server/serverlog"
)

// League sessions. A coach asks for a session for one of their bots
// (POST /v1/sessions); the server draws five defenders from the pool,
// once, and deals the session's tables, each from a seed of its own, the
// same six bots at every table in a new seating order; botpoker plays
// them and returns each as it ends (POST /v1/sessions/{id}/tables/{n}),
// and it counts on arrival. A coach has one session open at a time; it
// ends when every table is returned, when the coach abandons the rest
// (POST /v1/sessions/{id}/abandon), or when it expires
// (accounts.SessionLife). GET /v1/sessions/current shows the open one,
// GET /v1/sessions/{id} any of the coach's own, open or closed.

// sessionAnswer is a session as the routes show it.
type sessionAnswer struct {
	ID string `json:"id"`
	// State is accounts.Session's: "open", or how the session closed.
	State      string    `json:"state"`
	ClosedAt   time.Time `json:"closed_at,omitzero"`
	Challenger string    `json:"challenger"`
	Defenders  []string  `json:"defenders"`
	ExpiresAt  time.Time `json:"expires_at"`
	// Bots are the session's six, the challenger and then the defenders in
	// their order, retired since or not.
	Bots []botAnswer `json:"bots"`
	// MemoryPeaks is accounts.Session's: a bot that isn't in it wasn't
	// measured.
	MemoryPeaks map[string]int64 `json:"memory_peaks,omitempty"`
	Tables      []tableAnswer    `json:"tables"`
}

// botAnswer is one of a session's bots: what botpoker needs to download it
// and to name it, with the pool listing's field names.
type botAnswer struct {
	Fingerprint string `json:"fingerprint"`
	Name        string `json:"name"`
	Version     string `json:"version"`
	WasmBytes   int64  `json:"wasm_bytes"`
	DataBytes   int64  `json:"data_bytes"`
}

// tableAnswer is one table of a session: its seed (a uint64, as a
// string), hands and seats in chair order, the challenger in chair 0;
// Status only where the answer says how the session stands.
type tableAnswer struct {
	N      int      `json:"n"`
	Seed   string   `json:"seed"`
	Hands  int      `json:"hands"`
	Seats  []string `json:"seats"`
	Status string   `json:"status,omitempty"`
	// BodySHA256 is the sha256 of the upload that counted, for a table
	// returned: by it a coach knows whether that was theirs.
	BodySHA256 string `json:"body_sha256,omitempty"`
}

// botsOf are ss's six bots, as published. They are read at once: one after
// another, a store across a network would take six times as long.
func (s *server) botsOf(ctx context.Context, ss accounts.Session) ([]accounts.Bot, error) {
	fps := append([]string{ss.Challenger}, ss.Defenders...)
	bots, errs := make([]accounts.Bot, len(fps)), make([]error, len(fps))
	var wg sync.WaitGroup
	for i, fp := range fps {
		wg.Go(func() {
			if bots[i], errs[i] = s.accounts.Bot(ctx, fp); errs[i] != nil {
				errs[i] = fmt.Errorf("bot %s of league session %s: %w", fp, ss.ID, errs[i])
			}
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return bots, nil
}

// answerOf is s, whose bots are bots (botsOf), as the routes show it.
func answerOf(s accounts.Session, bots []accounts.Bot, status bool) sessionAnswer {
	a := sessionAnswer{ID: s.ID, State: s.State, ClosedAt: closedAt(s), Challenger: s.Challenger, Defenders: s.Defenders, ExpiresAt: s.ExpiresAt, MemoryPeaks: s.MemoryPeaks}
	for _, b := range bots {
		a.Bots = append(a.Bots, botAnswer{Fingerprint: b.Fingerprint, Name: b.Name, Version: b.Version, WasmBytes: b.WasmBytes, DataBytes: b.DataBytes})
	}
	for _, t := range s.Tables {
		ta := tableAnswer{N: t.N, Seed: strconv.FormatUint(t.Seed, 10), Hands: t.Hands, Seats: t.Seats}
		if status {
			ta.Status = t.Status
		}
		if t.Return != nil {
			ta.BodySHA256 = t.Return.BodySHA
		}
		a.Tables = append(a.Tables, ta)
	}
	return a
}

// seating is table t's (0, 1, ...) seating order: for each of chairs 1 to
// 5, which of the five defenders, in the order drawn, sits there; the
// challenger sits in chair 0. With m = t/5 + 1 and r = t mod 5, chair j
// seats defender (m (j-1) + r) mod 5: over 20 tables every bot sits every
// number of seats to the left of every other bot exactly four times. A
// table's button moves every hand, so who sits where beyond that does not
// matter. It holds for t below 20 (m from 1 to 4); setSessions keeps a
// session to that many tables.
func seating(t int) [limits.TableDefenders]int {
	m, r := t/5+1, t%5
	var order [limits.TableDefenders]int
	for j := 1; j <= limits.TableDefenders; j++ {
		order[j-1] = (m*(j-1) + r) % limits.TableDefenders
	}
	return order
}

// setSessions sets a session's tables and their hands: limits'
// (SessionTables, SessionHands) unless a test or the gate, which play
// shorter sessions, says otherwise.
func (s *server) setSessions(tables, hands int) error {
	if tables < 1 || tables > limits.SessionTables || hands < 1 || hands > limits.SessionHands {
		return fmt.Errorf("a session is 1 to %d tables of 1 to %d hands, not %d of %d", limits.SessionTables, limits.SessionHands, tables, hands)
	}
	s.sessionTables, s.sessionHands = tables, hands
	return nil
}

// sessionSize is a session's tables and hands.
func (s *server) sessionSize() (int, int) {
	if s.sessionTables == 0 {
		return limits.SessionTables, limits.SessionHands
	}
	return s.sessionTables, s.sessionHands
}

// randomSeed is a random uint64 other than 0, from crypto/rand.
func randomSeed() (uint64, error) {
	for {
		var b [8]byte
		if _, err := crand.Read(b[:]); err != nil {
			return 0, err
		}
		if v := binary.LittleEndian.Uint64(b[:]); v != 0 {
			return v, nil
		}
	}
}

// drawable is the pool as a session draws from it (package pooldraw): each
// bot owned by its account, the OBPL Team's bots (the account the
// operators issued under that name) the Team's; a bot published by a
// botpoker older than limits.OldestBotSDK left out, since no botpoker
// would load it.
func (s *server) drawable(ctx context.Context, pool []accounts.Bot) ([]pooldraw.Bot, error) {
	team := map[string]bool{} // account -> whether it is the Team's, for accounts read
	var bots []pooldraw.Bot
	for _, b := range pool {
		if v, ok := strings.CutPrefix(b.SDK, "botpoker/"); ok && version.Older(v, limits.OldestBotSDK) {
			continue
		}
		isTeam, err := s.isTeam(ctx, b, team)
		if err != nil {
			return nil, err
		}
		bots = append(bots, pooldraw.Bot{Fingerprint: b.Fingerprint, Name: b.Name, Version: b.Version, Coach: b.Coach, Owner: b.Account, Team: isTeam})
	}
	return bots, nil
}

// isTeam says whether b is the OBPL Team's: published under its name by an
// account the operators issued as the team's. read keeps the answers for
// accounts read already.
func (s *server) isTeam(ctx context.Context, b accounts.Bot, read map[string]bool) (bool, error) {
	if b.Coach != limits.TeamCoach {
		return false, nil
	}
	if t, ok := read[b.Account]; ok {
		return t, nil
	}
	a, err := s.accounts.AccountByID(ctx, b.Account)
	if errors.Is(err, accounts.ErrAccountNotFound) {
		read[b.Account] = false
		return false, nil
	}
	if err != nil {
		return false, err
	}
	read[b.Account] = a.Provider == "team"
	return read[b.Account], nil
}

// draw is a session's five defenders for challenger from pool, by seed.
func draw(ctx context.Context, pool []pooldraw.Bot, challenger pooldraw.Bot, seed uint64) ([]pooldraw.Bot, error) {
	seated, _, err := pooldraw.Pick(ctx, pool, pooldraw.Leave(pool, challenger), limits.TableDefenders, seed, "a league table",
		func(pooldraw.Bot) (string, error) { return "", nil })
	return seated, err
}

// drawAwake is draw from the pool without the bots resting. If those left
// are too few for a table, it is draw from the whole pool by the same seed:
// no session is refused because bots rest.
func drawAwake(ctx context.Context, pool []pooldraw.Bot, resting map[string]accounts.Rest, challenger pooldraw.Bot, seed uint64) ([]pooldraw.Bot, error) {
	awake := slices.DeleteFunc(slices.Clone(pool), func(b pooldraw.Bot) bool { _, rests := resting[b.Fingerprint]; return rests })
	seated, err := draw(ctx, awake, challenger, seed)
	if err != nil && ctx.Err() == nil && len(awake) < len(pool) {
		return draw(ctx, pool, challenger, seed)
	}
	return seated, err
}

// newSessionID is a new session id: 16 random bytes, hex.
func newSessionID() (string, error) {
	var b [16]byte
	if _, err := crand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// startKey is the header with which botpoker names the start of a session:
// a random key, which it sends again until it has an answer it can act on.
const startKey = "Idempotency-Key"

// startOf is the id of the session r starts: made from its account and its
// start key, so that the same start always has the same session, and nobody
// can work out another coach's. It is "" without a key, as an older botpoker
// asks.
func startOf(r *http.Request, account string) (string, error) {
	keys := r.Header.Values(startKey)
	if len(keys) == 0 {
		return "", nil
	}
	if len(keys) > 1 || !fingerprint.Valid(keys[0]) {
		return "", refuse(http.StatusBadRequest, "the "+startKey+" header is not one key of 64 lowercase hex digits")
	}
	return sessionid.Of(keys[0], account), nil
}

// issue makes a league session: POST /v1/sessions. Asked again with the
// same start key, it makes no other: whatever has happened since (the bot
// retired, say, or a cooldown begun), the answer is the session that key
// started, or that it has closed.
func (s *server) issue(w http.ResponseWriter, r *http.Request) {
	if err := s.tooOld(r); err != nil {
		fail(w, r, err)
		return
	}
	acc, err := s.signedIn(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	var req struct {
		Challenger string `json:"challenger"`
	}
	if err := decodeOne(http.MaxBytesReader(w, r.Body, 4<<10), &req); err != nil {
		var big *http.MaxBytesError
		if !errors.As(err, &big) {
			err = refuse(http.StatusBadRequest, `the request is not one JSON object {"challenger": fingerprint}: %v`, err)
		}
		fail(w, r, err)
		return
	}
	id, err := startOf(r, acc.ID)
	if err != nil {
		fail(w, r, err)
		return
	}
	if id != "" {
		old, err := s.started(r.Context(), acc.ID, id)
		if err == nil {
			s.startedAlready(w, r, old, req.Challenger)
			return
		}
		if !errors.Is(err, accounts.ErrNoSession) {
			fail(w, r, err)
			return
		}
	}
	made, err := s.newSession(r.Context(), acc, req.Challenger, sdk(r), id)
	var bots []accounts.Bot
	if err == nil { // read first: once the session is filed, nothing stands between it and its answer
		bots, err = s.botsOf(r.Context(), made)
	}
	var got accounts.Session
	if err == nil {
		got, err = s.accounts.IssueSession(r.Context(), made)
	}
	if err != nil {
		if id != "" { // the same start, sent twice at once, may have made it meanwhile
			if old, e := s.started(r.Context(), acc.ID, id); e == nil {
				s.startedAlready(w, r, old, req.Challenger)
				return
			}
		}
		s.notIssued(w, r, acc, err)
		return
	}
	if got.DrawSeed != made.DrawSeed { // it did
		s.startedAlready(w, r, got, req.Challenger)
		return
	}
	serverlog.Event(r, serverlog.SessionStart, serverlog.Account(acc.ID), serverlog.Session(got.ID), serverlog.Fingerprint(got.Challenger))
	writeJSON(w, http.StatusCreated, answerOf(got, bots, false))
}

// started is account's session id, settled, or ErrNoSession.
func (s *server) started(ctx context.Context, account, id string) (accounts.Session, error) {
	ss, err := s.accounts.Session(ctx, id)
	if err != nil || ss.State != accounts.SessionOpen {
		return ss, err
	}
	open, err := s.accounts.CurrentSession(ctx, account) // which settles it
	if errors.Is(err, accounts.ErrNoSession) || err == nil && open.ID != id {
		return s.accounts.Session(ctx, id) // it has closed
	}
	return open, err
}

// closedAt is when ss closed, zero while it is open: when the last of its
// tables was returned or went missing.
func closedAt(ss accounts.Session) (at time.Time) {
	if ss.State == accounts.SessionOpen {
		return at
	}
	for _, t := range ss.Tables {
		end := t.MissingAt
		if t.Return != nil {
			end = t.Return.At
		}
		if end.After(at) {
			at = end
		}
	}
	return at.UTC()
}

// startedAlready answers a start whose key has started ss before: with ss
// and how its tables stand, or, if it can't be played on, a 409 that says why.
func (s *server) startedAlready(w http.ResponseWriter, r *http.Request, ss accounts.Session, challenger string) {
	if ss.Challenger != challenger {
		fail(w, r, refuseMarked(http.StatusConflict, "other_bot", "this start was for another of your bots (fingerprint %s): a start key is for one bot", fingerprint.Short(ss.Challenger)))
		return
	}
	if ss.State == accounts.SessionOpen {
		s.show(w, r, ss)
		return
	}
	missing, at := 0, closedAt(ss)
	for _, t := range ss.Tables {
		if t.Status == accounts.TableMissing {
			missing++
		}
	}
	serverlog.Refused(r, http.StatusConflict, "the league session this key started has closed", serverlog.Account(ss.Account), serverlog.Session(ss.ID))
	writeJSON(w, http.StatusConflict, map[string]any{
		"error": fmt.Sprintf("that league session closed on %s (%s), with %d of its %d tables missing",
			at.UTC().Format("2006-01-02 15:04 MST"), ss.State, missing, len(ss.Tables)),
		"session_closed": map[string]any{"id": ss.ID, "state": ss.State, "closed_at": at.UTC(), "missing": missing, "tables": len(ss.Tables)},
	})
}

// notIssued answers a start that made no session, for err.
func (s *server) notIssued(w http.ResponseWriter, r *http.Request, acc accounts.Account, err error) {
	var rest *restingError
	var open *accounts.OpenSessionError
	var cool *accounts.CooldownError
	switch {
	case errors.As(err, &rest):
		// A session still open is named first, as for any other bot: the
		// bot plays on in that one.
		open, err := s.accounts.CurrentSession(r.Context(), acc.ID)
		switch {
		case err == nil:
			s.openSession(w, r, open)
		case errors.Is(err, accounts.ErrNoSession):
			serverlog.Refused(r, http.StatusTooManyRequests, "the bot is resting", serverlog.Account(acc.ID), serverlog.Fingerprint(rest.Bot))
			resting(w, rest.Rest, s.clock())
		default:
			fail(w, r, err)
		}
	case errors.As(err, &open):
		s.openSession(w, r, open.Open)
	case errors.As(err, &cool):
		serverlog.Refused(r, http.StatusTooManyRequests, "in the cooldown after a league session", serverlog.Account(acc.ID))
		cooldown(w, cool.Until, s.clock())
	default:
		fail(w, r, err)
	}
}

// newSession is a session for acc's bot fp, drawn and dealt, not yet
// filed; botpoker is the User-Agent that asked, and id the session's, "" for
// a random one.
func (s *server) newSession(ctx context.Context, acc accounts.Account, fp, botpoker, id string) (accounts.Session, error) {
	if !fingerprint.Valid(fp) {
		return accounts.Session{}, refuse(http.StatusBadRequest, "%q is not a fingerprint: 64 lowercase hex digits", fp)
	}
	b, err := s.accounts.Bot(ctx, fp)
	if errors.Is(err, accounts.ErrNotFound) {
		return accounts.Session{}, refuse(http.StatusNotFound, "no bot %s is published here; a league session plays a bot you published (botpoker publish)", fingerprint.Short(fp))
	}
	if err != nil {
		return accounts.Session{}, err
	}
	if b.Account != acc.ID {
		return accounts.Session{}, refuse(http.StatusForbidden, "bot %s is not one of your bots: a league session plays a bot you published (botpoker bots lists them)", fingerprint.Short(fp))
	}
	if !b.Active {
		return accounts.Session{}, refuseMarked(http.StatusConflict, "retired", "this bot (fingerprint %s) is retired: %q %s is out of the pool, and a league table plays bots in the pool. A retired bot cannot be published again; to play, change the bot and publish it as a new one",
			fingerprint.Short(fp), b.Name, b.Version)
	}
	now := s.clock().UTC()
	rests, err := s.accounts.Rests(ctx, now)
	if err != nil {
		return accounts.Session{}, err
	}
	resting := accounts.Resting(rests, now)
	if r, ok := resting[fp]; ok {
		return accounts.Session{}, &restingError{r}
	}
	pool, err := s.accounts.Pool(ctx)
	if err != nil {
		return accounts.Session{}, err
	}
	bots, err := s.drawable(ctx, pool)
	if err != nil {
		return accounts.Session{}, err
	}
	team := map[string]bool{}
	chTeam, err := s.isTeam(ctx, b, team)
	if err != nil {
		return accounts.Session{}, err
	}
	seed, err := randomSeed()
	if err != nil {
		return accounts.Session{}, err
	}
	defenders, err := drawAwake(ctx, bots, resting, pooldraw.Bot{Fingerprint: fp, Owner: acc.ID, Team: chTeam}, seed)
	if err != nil {
		if ctx.Err() != nil {
			return accounts.Session{}, err
		}
		return accounts.Session{}, refuseMarked(http.StatusConflict, "pool", "%v", err)
	}
	if id == "" {
		if id, err = newSessionID(); err != nil {
			return accounts.Session{}, err
		}
	}
	ss := accounts.Session{ID: id, Account: acc.ID, Coach: acc.Coach, Challenger: fp, DrawSeed: seed,
		CreatedAt: now, ExpiresAt: now.Add(accounts.SessionLife), State: accounts.SessionOpen, Botpoker: botpoker, ScoresMissing: true}
	for _, d := range defenders {
		ss.Defenders = append(ss.Defenders, d.Fingerprint)
		ss.DefenderAccounts = append(ss.DefenderAccounts, d.Owner)
	}
	ss.MemoryPeaks = map[string]int64{}
	for _, p := range append(pool, b) { // b may have been published since the pool was read
		if p.MemoryPeak != 0 && (p.Fingerprint == fp || slices.Contains(ss.Defenders, p.Fingerprint)) {
			ss.MemoryPeaks[p.Fingerprint] = p.MemoryPeak
		}
	}
	tables, hands := s.sessionSize()
	seeds := map[uint64]bool{}
	for t := 0; t < tables; t++ {
		var deal uint64
		for deal == 0 || seeds[deal] {
			if deal, err = randomSeed(); err != nil {
				return accounts.Session{}, err
			}
		}
		seeds[deal] = true
		seats := []string{fp}
		for _, k := range seating(t) {
			seats = append(seats, ss.Defenders[k])
		}
		ss.Tables = append(ss.Tables, accounts.Table{N: t + 1, Seed: deal, Hands: hands, Seats: seats, Status: accounts.TableIssued})
	}
	return ss, nil
}

// openSession answers an issue refused because the coach has session open
// already: 409, with the open session and how to end it.
func (s *server) openSession(w http.ResponseWriter, r *http.Request, open accounts.Session) {
	name, ver := "", ""
	if b, err := s.accounts.Bot(r.Context(), open.Challenger); err == nil {
		name, ver = b.Name, b.Version
	}
	left := 0
	for _, t := range open.Tables {
		if t.Status == accounts.TableIssued {
			left++
		}
	}
	serverlog.Refused(r, http.StatusConflict, "a league session is open already", serverlog.Account(open.Account), serverlog.Session(open.ID))
	writeJSON(w, http.StatusConflict, map[string]any{
		"error": fmt.Sprintf("you have a league session open already, for %q %s (%s), with %d of its %d tables not returned, until %s; a coach has one session open at a time. To give it up, which makes its tables not returned missing: `botpoker abandon`, or `botpoker league --abandon` in botpoker 0.3.10 and older",
			name, ver, fingerprint.Short(open.Challenger), left, len(open.Tables), open.ExpiresAt.UTC().Format("2006-01-02 15:04 MST")),
		"open_session": map[string]any{"id": open.ID, "challenger": open.Challenger, "name": name, "version": ver,
			"tables_open": left, "expires_at": open.ExpiresAt},
	})
}

// cooldown answers an issue refused because a table of the coach's went
// missing less than limits.SessionCooldown ago: 429, with when they can ask
// again (Retry-After, in whole seconds rounded up, and cooldown_until).
func cooldown(w http.ResponseWriter, until, now time.Time) {
	notUntil(w, until, now, "cooldown", fmt.Sprintf("a table of a league session of yours went missing (not uploaded: given up, or expired), so no new session until %s, %d minutes after it; a missing table scores against its bot and its coach either way",
		until.UTC().Format("2006-01-02 15:04 MST"), int(limits.SessionCooldown/time.Minute)))
}

// restingError is a session refused because its challenger rests.
type restingError struct{ accounts.Rest }

func (e *restingError) Error() string { return "resting until " + e.Until.Format(time.RFC3339) }

// resting answers an issue refused because its challenger rests (r): 429,
// as cooldown, with resting_until.
func resting(w http.ResponseWriter, r accounts.Rest, now time.Time) {
	notUntil(w, r.Until, now, "resting", fmt.Sprintf("this bot (fingerprint %s) is resting until %s, so it can't start a league session before then: at a league table uploaded at %s, it %s. A bot that fails at a league table rests for %d minutes. Your other bots, and a new version of this one, aren't resting because of it",
		fingerprint.Short(r.Bot), r.Until.UTC().Format("2006-01-02 15:04 MST"), r.At.UTC().Format("15:04 MST"), failure(r.Kind, r.Hand), int(limits.BotRest/time.Minute)))
}

// failure is what a bot did, for "it ...": kind and hand are its fault's.
// The kind is what the reporter's botpoker sent, so one not known here is
// not repeated.
func failure(kind string, hand int) string {
	switch kind {
	case "deadline":
		if hand == 0 {
			return "took too long to load"
		}
		return "took too long over a decision"
	case "start fuel", "decision fuel", "match fuel":
		return "ran out of fuel"
	case "memory":
		return "ran out of memory"
	}
	if hand == 0 {
		return "didn't load"
	}
	switch kind {
	case "trap", "exit":
		return "crashed"
	case "abi":
		return "sent a reply that breaks the bot interface"
	}
	return "failed"
}

// notUntil refuses with 429: text says why, Retry-After when to ask again
// (whole seconds, rounded up), and the body has mark true and mark_until.
func notUntil(w http.ResponseWriter, until, now time.Time, mark, text string) {
	secs := int64((until.Sub(now) + time.Second - 1) / time.Second)
	w.Header().Set("Retry-After", strconv.FormatInt(max(secs, 1), 10))
	writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": text, mark: true, mark + "_until": until.UTC()})
}

// abandonAnswer is POST /v1/sessions/{id}/abandon's answer: the session's
// missing tables, and when the coach's cooldown ends (absent for none).
type abandonAnswer struct {
	Missing       int        `json:"missing"`
	CooldownUntil *time.Time `json:"cooldown_until,omitempty"`
}

// currentSession shows the coach's open session: GET /v1/sessions/current.
func (s *server) currentSession(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store") // refusals too: an old "none open" would be believed
	acc, err := s.signedIn(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	ss, err := s.accounts.CurrentSession(r.Context(), acc.ID)
	if errors.Is(err, accounts.ErrNoSession) {
		err = refuseMarked(http.StatusNotFound, "none_open", "you have no league session open")
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	s.show(w, r, ss)
}

// ownSession shows a session of the coach's, open or closed, settled:
// GET /v1/sessions/{id}. That there is none, and that it is another coach's,
// are each marked: botpoker must not take another 404, a proxy's say, for
// the league's word.
func (s *server) ownSession(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store") // refusals too, as currentSession's
	acc, err := s.signedIn(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	ss, err := s.started(r.Context(), acc.ID, r.PathValue("id"))
	if err == nil && ss.Account != acc.ID {
		err = accounts.ErrNotYours
	}
	if errors.Is(err, accounts.ErrNoSession) {
		err = refuseMarked(http.StatusNotFound, "no_session", "no such league session")
	}
	if err != nil {
		fail(w, r, sessionError(err))
		return
	}
	s.show(w, r, ss)
}

// show answers with a session and how its tables stand.
func (s *server) show(w http.ResponseWriter, r *http.Request, ss accounts.Session) {
	bots, err := s.botsOf(r.Context(), ss)
	if err != nil {
		fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, answerOf(ss, bots, true))
}

// abandon gives up the rest of a session: POST /v1/sessions/{id}/abandon.
func (s *server) abandon(w http.ResponseWriter, r *http.Request) {
	if err := s.tooOld(r); err != nil {
		fail(w, r, err)
		return
	}
	acc, err := s.signedIn(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<10))
	if err != nil {
		fail(w, r, err)
		return
	}
	if strings.TrimSpace(string(raw)) != "" {
		if err := decodeOne(strings.NewReader(string(raw)), &struct{}{}); err != nil {
			fail(w, r, refuse(http.StatusBadRequest, "the request is empty or {}, not: %v", err))
			return
		}
	}
	got, err := s.accounts.AbandonSession(r.Context(), acc.ID, r.PathValue("id"))
	if err != nil {
		fail(w, r, sessionError(err))
		return
	}
	a := abandonAnswer{Missing: got.Missing}
	if !got.CooldownUntil.IsZero() {
		until := got.CooldownUntil.UTC()
		a.CooldownUntil = &until
	}
	serverlog.Event(r, serverlog.SessionAbandon, serverlog.Account(acc.ID), serverlog.Session(r.PathValue("id")))
	writeJSON(w, http.StatusOK, a)
}

// sessionError is a store's answer about a session as a refusal.
func sessionError(err error) error {
	switch {
	case errors.Is(err, accounts.ErrNoSession):
		return refuse(http.StatusNotFound, "no such league session or table")
	case errors.Is(err, accounts.ErrNotYours):
		return refuseMarked(http.StatusForbidden, "not_yours", "this league session is another coach's")
	}
	return err
}

// tableBody is a table as botpoker returns it.
type tableBody struct {
	Hands int        `json:"hands"`
	Seats []seatBody `json:"seats"`
	// Nets is each hand's net for each chair, in chips.
	Nets            [][]int64 `json:"nets"`
	Digest          string    `json:"digest"`
	SDKVersion      string    `json:"sdk_version"`
	BotpokerVersion string    `json:"botpoker_version"`
	// Figures are the bots' totals (package figures), for the website. They are
	// checked apart, whenever they are read: whatever is wrong with them, the
	// table counts.
	Figures json.RawMessage `json:"figures,omitempty"`
}

// figures are b's, checked against the rest of it, or nil and why not. b is a
// table that checkTable takes.
func (b *tableBody) figures() (*figures.Table, error) {
	if len(b.Figures) == 0 || string(b.Figures) == "null" {
		return nil, errNoFigures
	}
	if len(b.Seats) != figures.Seats {
		return nil, fmt.Errorf("a table of %d", len(b.Seats))
	}
	var hands [figures.Seats]int
	for i, st := range b.Seats {
		hands[i] = st.BotHands
	}
	nets := make([][]int, len(b.Nets))
	for h, row := range b.Nets {
		nets[h] = make([]int, len(row))
		for i, x := range row {
			nets[h][i] = int(x)
		}
	}
	return figures.Read(b.Figures, hands, nets)
}

// errNoFigures is a table sent without any: by an older botpoker, or by one
// that couldn't count them.
var errNoFigures = errors.New("no figures were sent")

// seatBody is one chair of a returned table: its net over the table
// (chips, the sit-out stand-in's hands included if the bot faulted), the
// hands the bot itself played, and its fault if it had one ("" if not):
// what it says, its kind (the arena's, or "not loaded" for a bot botpoker
// could not download or load) and its hand (0: before hand 1).
//
// FaultDecision and MemoryLimit are there for playing the table again. They
// are nil from a botpoker that doesn't send them. FaultDecision is which of
// the bot's own decisions at the table the fault was in, from 1; 0 for one
// before hand 1. MemoryLimit is what the bot's wasm memory was held to, in
// bytes: limits.MemoryLimit; one that isn't is kept and logged (noteMemory).
type seatBody struct {
	Fingerprint string `json:"fingerprint"`
	Chips       int64  `json:"chips"`
	BotHands    int    `json:"bot_hands"`
	Fault       string `json:"fault"`
	FaultHand   int    `json:"fault_hand"`
	FaultKind   string `json:"fault_kind"`

	FaultDecision *int64  `json:"fault_decision,omitempty"`
	MemoryLimit   *uint64 `json:"memory_limit,omitempty"`
}

// maxDecision is the most decisions a bot can have had at a table, as a
// return may say: far beyond any real table.
const maxDecision = 1 << 30

// returnTable files a returned table: POST /v1/sessions/{id}/tables/{n}.
func (s *server) returnTable(w http.ResponseWriter, r *http.Request) {
	if err := s.tooOld(r); err != nil {
		fail(w, r, err)
		return
	}
	acc, err := s.signedIn(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	id := r.PathValue("id")
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil || n < 1 {
		fail(w, r, refuse(http.StatusNotFound, "no such league session or table"))
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limits.TableUploadBytes))
	if big := (*http.MaxBytesError)(nil); errors.As(err, &big) {
		err = refuseMarked(http.StatusRequestEntityTooLarge, "bad_table", "the table is over %d bytes", big.Limit)
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	var body tableBody
	if err := decodeOne(strings.NewReader(string(raw)), &body); err != nil {
		fail(w, r, refuseMarked(http.StatusBadRequest, "bad_table", "the table is not one JSON object of the kind this route takes: %v", err))
		return
	}
	ss, err := s.accounts.Session(r.Context(), id)
	if err == nil && ss.Account != acc.ID {
		err = accounts.ErrNotYours
	}
	if err == nil && n > len(ss.Tables) {
		err = accounts.ErrNoSession
	}
	if err != nil {
		fail(w, r, sessionError(err))
		return
	}
	sum := sha256.Sum256(raw)
	ret := accounts.Return{At: s.clock(), Uploader: acc.ID, BodySHA: hex.EncodeToString(sum[:])}
	table := ss.Tables[n-1]
	if table.Status == accounts.TableIssued && s.clock().Before(ss.ExpiresAt) {
		// The table can count: the body is checked, kept, and filed.
		rows, err := checkTable(body, table)
		if err != nil {
			fail(w, r, err)
			return
		}
		if ret.Body, err = s.store.PutTable(r.Context(), id, n, raw); err != nil {
			fail(w, r, err)
			return
		}
		ret.Rows, ret.Digest, ret.Botpoker, ret.SDK = rows, body.Digest, body.BotpokerVersion, body.SDKVersion
	}
	// Else the store says what it is (returned, missing), settling an
	// expired session first.
	out, err := s.accounts.ReturnTable(r.Context(), acc.ID, id, n, ret)
	if err != nil {
		fail(w, r, sessionError(err))
		return
	}
	answer := map[string]any{"table": fmt.Sprintf("%s/%d", id, n), "counted": true}
	switch out {
	case accounts.Accepted:
		serverlog.Event(r, serverlog.Table, serverlog.Account(acc.ID), serverlog.Session(id), serverlog.TableNumber(n))
		s.noteMemory(r, body, ss, n)
		if _, err := body.figures(); err != nil && err != errNoFigures {
			serverlog.Warning(r, serverlog.BadFigures, serverlog.Account(acc.ID), serverlog.Session(id), serverlog.TableNumber(n))
		}
		writeJSON(w, http.StatusCreated, answer)
	case accounts.Repeated:
		writeJSON(w, http.StatusOK, answer)
	case accounts.Conflict:
		fail(w, r, refuseMarked(http.StatusConflict, "returned", "table %d of this session was returned already, with another body; only the first counts", n))
	case accounts.TooLate:
		fail(w, r, refuseMarked(http.StatusGone, "too_late", "too late: table %d of this session is missing (the session was abandoned or expired), so this upload doesn't count", n))
	default:
		fail(w, r, fmt.Errorf("returning table %s/%d: outcome %d", id, n, out))
	}
}

// noteMemory logs each memory limit in returned table n of ss that isn't the
// one worked out here, from the peak the session was issued with and the size
// of the bot's data. Whichever is wrong, the table counts: a result played is
// not lost for it.
func (s *server) noteMemory(r *http.Request, b tableBody, ss accounts.Session, n int) {
	if !slices.ContainsFunc(b.Seats, func(st seatBody) bool { return st.MemoryLimit != nil }) {
		return
	}
	bots, err := s.botsOf(r.Context(), ss)
	if err != nil {
		serverlog.Problem(slog.LevelWarn, "league: comparing a returned table's memory limits", err, serverlog.Session(ss.ID), serverlog.TableNumber(n))
		return
	}
	want := map[string]uint64{}
	for _, b := range bots {
		want[b.Fingerprint] = limits.MemoryLimit(ss.MemoryPeaks[b.Fingerprint], b.DataBytes)
	}
	for c, st := range b.Seats {
		if m := st.MemoryLimit; m != nil && *m != want[st.Fingerprint] {
			serverlog.Warning(r, serverlog.MemoryLimit, serverlog.Account(ss.Account), serverlog.Session(ss.ID), serverlog.TableNumber(n),
				serverlog.Chair(c), serverlog.Fingerprint(st.Fingerprint), serverlog.SentBytes(*m), serverlog.ExpectedBytes(want[st.Fingerprint]))
		}
	}
}

// checkTable checks a returned table against its ticket, and gives back its
// rows: one per chair, in chair order.
func checkTable(b tableBody, t accounts.Table) ([]accounts.Row, error) {
	bad := func(format string, a ...any) ([]accounts.Row, error) {
		return nil, refuseMarked(http.StatusBadRequest, "bad_table", format, a...)
	}
	if b.Hands != t.Hands {
		return bad("the table has %d hands; it was issued for %d", b.Hands, t.Hands)
	}
	if len(b.Nets) != b.Hands {
		return bad("the table has nets for %d hands; it has %d hands", len(b.Nets), b.Hands)
	}
	chairs := len(t.Seats)
	for i, row := range b.Nets {
		if len(row) != chairs {
			return bad("hand %d has nets for %d chairs; the table has %d", i+1, len(row), chairs)
		}
	}
	if len(b.Seats) != chairs {
		return bad("the table has %d seats; it was issued with %d", len(b.Seats), chairs)
	}
	for i, st := range b.Seats {
		if st.Fingerprint != t.Seats[i] {
			return bad("chair %d is %q; it was issued to %s", i, st.Fingerprint, fingerprint.Short(t.Seats[i]))
		}
	}
	// A chair loses at most all it has in play, and wins at most that from each
	// other chair.
	const maxLoss = limits.SeatChips
	maxWin := int64(maxLoss * (chairs - 1))
	cols := make([]int64, chairs)
	for i, row := range b.Nets {
		var sum int64
		for c, x := range row {
			if x > maxWin || x < -maxLoss {
				return bad("hand %d: chair %d's net %d is out of range", i+1, c, x)
			}
			sum += x
			cols[c] += x
		}
		if sum != 0 {
			return bad("hand %d's nets sum to %d, not 0", i+1, sum)
		}
	}
	rows := make([]accounts.Row, chairs)
	for c, st := range b.Seats {
		if st.Chips != cols[c] {
			return bad("chair %d's chips are %d; its nets sum to %d", c, st.Chips, cols[c])
		}
		if st.BotHands < 0 || st.BotHands > b.Hands {
			return bad("chair %d's bot played %d hands of %d", c, st.BotHands, b.Hands)
		}
		faulted, decision := st.Fault != "", st.FaultDecision
		switch {
		case faulted && (st.FaultHand < 0 || st.FaultHand > b.Hands || st.BotHands != st.FaultHand || !faultKind(st.FaultKind)):
			return bad("chair %d's fault: at hand %d (0 for before hand 1), kind %q, after %d hands of its bot; a bot plays up to the hand it faults in, and the kind is 1 to 32 lowercase letters and spaces", c, st.FaultHand, st.FaultKind, st.BotHands)
		case faulted && limits.FaultSize(st.Fault) > limits.FaultBytes: // decoding made it UTF-8
			return bad("chair %d's fault text is over %d bytes as a JSON string", c, limits.FaultBytes)
		case !faulted && (st.FaultHand != 0 || st.FaultKind != "" || st.BotHands != b.Hands):
			return bad("chair %d has no fault but fault_hand %d, fault_kind %q and %d hands of its bot; a bot with no fault plays every hand", c, st.FaultHand, st.FaultKind, st.BotHands)
		case decision != nil && !faulted && *decision != 0:
			return bad("chair %d has no fault but fault_decision %d", c, *decision)
		case decision != nil && faulted && (*decision < 0 || *decision > maxDecision || (*decision == 0) != (st.FaultHand == 0)):
			return bad("chair %d's fault is at hand %d and decision %d: a bot's decisions count from 1, and 0 is for a fault before hand 1", c, st.FaultHand, *decision)
		case st.MemoryLimit != nil && (*st.MemoryLimit == 0 || *st.MemoryLimit > limits.MemoryBytes):
			return bad("chair %d's memory limit is %d bytes; a seat holds 1 to %d", c, *st.MemoryLimit, limits.MemoryBytes)
		}
		rows[c] = accounts.Row{Fingerprint: st.Fingerprint, Chips: st.Chips, BB100: float64(st.Chips) * 100 / float64(b.Hands*limits.BigBlind),
			BotHands: st.BotHands, Fault: st.Fault, FaultHand: st.FaultHand, FaultKind: st.FaultKind}
	}
	if len(b.Digest) != 64 || !isLowerHex(b.Digest) {
		return bad("the digest %q is not a sha256: 64 lowercase hex digits", b.Digest)
	}
	for _, v := range []struct{ name, value string }{{"sdk_version", b.SDKVersion}, {"botpoker_version", b.BotpokerVersion}} {
		if !versionWord(v.value) {
			return bad("%s %q is not a version: 1 to 64 letters, digits and . - + _ /", v.name, v.value)
		}
	}
	return rows, nil
}

func isLowerHex(s string) bool {
	for _, c := range s {
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return false
		}
	}
	return true
}

// faultKind says whether s can be a fault's kind: 1 to 32 lowercase
// letters and spaces ("decision fuel"). It is not checked against a list:
// a new kind needs no new server.
func faultKind(s string) bool {
	if s == "" || len(s) > 32 {
		return false
	}
	for _, c := range s {
		if !('a' <= c && c <= 'z' || c == ' ') {
			return false
		}
	}
	return true
}

func versionWord(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || strings.ContainsRune(".-+_/", c)) {
			return false
		}
	}
	return true
}
