// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package accounts

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/limits"
)

// newSession is a session for account, its challenger fp "ch", tables
// tables of 600 hands, as the server would make it at now.
func newSession(id, account string, tables int, now time.Time) Session {
	s := Session{ID: id, Account: account, Coach: "Big Fish", Challenger: "ch",
		Defenders: []string{"d0", "d1", "d2", "d3", "d4"}, DefenderAccounts: []string{"a0", "a1", "a2", "a3", "a4"},
		DrawSeed: 1 << 63, CreatedAt: now.UTC(), ExpiresAt: now.Add(SessionLife).UTC(), State: SessionOpen, Botpoker: "botpoker/9.9.9"}
	for n := 1; n <= tables; n++ {
		s.Tables = append(s.Tables, Table{N: n, Seed: uint64(n) << 60, Hands: 600, Status: TableIssued,
			Seats: []string{"ch", "d0", "d1", "d2", "d3", "d4"}})
	}
	return s
}

// returned is a body's Return for table seats: chair i won i-2 * 600
// chips (they sum to... whatever: the store doesn't add them up).
func returned(seats []string, sha string, at time.Time) Return {
	r := Return{At: at, Uploader: "x", Botpoker: "botpoker/9.9.9", SDK: "sdk", Digest: sha, Body: "tables/b-" + sha, BodySHA: sha}
	for i, fp := range seats {
		r.Rows = append(r.Rows, Row{Fingerprint: fp, Chips: int64(i-2) * 600, BB100: float64(i - 2), BotHands: 600})
	}
	return r
}

func TestSessionReturnAndAbandon(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		a, _ := signUp(t, e, gh, "Big Fish")
		other, _ := signUp(t, e, Identity{"google", "g"}, "Small Fish")
		s := newSession("s1", a.ID, 4, e.clock.now())
		got, err := e.IssueSession(ctx, s)
		if err != nil || got.ID != "s1" || len(got.Tables) != 4 {
			t.Fatalf("issue: %+v, %v", got, err)
		}
		// Again, as after a lost answer: the session filed, nothing written.
		before := e.dump(t)
		if got, err := e.IssueSession(ctx, s); err != nil || got.ID != "s1" {
			t.Fatalf("issue again: %+v, %v", got, err)
		}
		if e.dump(t) != before {
			t.Fatal("issuing an issued session again wrote")
		}
		var open *OpenSessionError
		if _, err := e.IssueSession(ctx, newSession("s2", a.ID, 4, e.clock.now())); !errors.As(err, &open) || open.Open.ID != "s1" {
			t.Fatalf("a second session while one is open: %v", err)
		}
		if cur, err := e.CurrentSession(ctx, a.ID); err != nil || cur.ID != "s1" {
			t.Fatalf("current: %+v, %v", cur, err)
		}
		if _, err := e.CurrentSession(ctx, other.ID); !errors.Is(err, ErrNoSession) {
			t.Fatalf("current for an account with none: %v", err)
		}

		seats := s.Tables[0].Seats
		e.clock.add(time.Minute)
		for _, c := range []struct {
			account, id string
			n           int
			sha         string
			want        Outcome
			err         error
		}{
			{a.ID, "s1", 1, "aa", Accepted, nil},
			{a.ID, "s1", 1, "aa", Repeated, nil},
			{a.ID, "s1", 1, "bb", Conflict, nil},
			{other.ID, "s1", 2, "aa", 0, ErrNotYours},
			{a.ID, "s1", 0, "aa", 0, ErrNoSession},
			{a.ID, "s1", 5, "aa", 0, ErrNoSession},
			{a.ID, "nope", 1, "aa", 0, ErrNoSession},
			{a.ID, "s1", 2, "cc", Accepted, nil},
		} {
			got, err := e.ReturnTable(ctx, c.account, c.id, c.n, returned(seats, c.sha, e.clock.now()))
			if got != c.want || !errors.Is(err, c.err) {
				t.Fatalf("return %s/%d %s as %s: %v, %v; want %v, %v", c.id, c.n, c.sha, c.account, got, err, c.want, c.err)
			}
		}
		for i, fp := range seats {
			st, err := e.BotStats(ctx, fp)
			want := Stats{Rows: 2, Sum: 2 * float64(i-2), SumSq: 2 * float64((i-2)*(i-2))}
			if i == 0 {
				want.ChallengerRows, want.Issued = 2, 4
			}
			if err != nil || st != want {
				t.Fatalf("stats of %s: %+v, %v; want %+v", fp, st, err, want)
			}
		}

		if k, err := e.AbandonSession(ctx, other.ID, "s1"); k.Missing != 0 || !errors.Is(err, ErrNotYours) {
			t.Fatalf("abandon as another coach: %d, %v", k.Missing, err)
		}
		if k, err := e.AbandonSession(ctx, a.ID, "s1"); k.Missing != 2 || err != nil {
			t.Fatalf("abandon: %d, %v", k.Missing, err)
		}
		before = e.dump(t)
		if k, err := e.AbandonSession(ctx, a.ID, "s1"); k.Missing != 2 || err != nil {
			t.Fatalf("abandon again: %d, %v", k.Missing, err)
		}
		if e.dump(t) != before {
			t.Fatal("abandoning an abandoned session wrote")
		}
		if got, err := e.ReturnTable(ctx, a.ID, "s1", 3, returned(seats, "dd", e.clock.now())); got != TooLate || err != nil {
			t.Fatalf("return after abandon: %v, %v", got, err)
		}
		stored, err := e.Session(ctx, "s1")
		if err != nil || stored.State != SessionAbandoned || stored.Returned != 2 {
			t.Fatalf("the session: %+v, %v", stored, err)
		}
		for _, tb := range stored.Tables[2:] {
			if tb.Status != TableMissing || tb.MissingReason != MissingAbandoned || !tb.MissingAt.Equal(e.clock.now()) {
				t.Fatalf("table %d: %+v", tb.N, tb)
			}
		}
		if r := stored.Tables[0].Return; r == nil || r.BodySHA != "aa" || len(r.Rows) != 6 {
			t.Fatalf("table 1's return: %+v", r)
		}
		if st, _ := e.BotStats(ctx, "ch"); st.Missing != 2 || st.Rows != 2 {
			t.Fatalf("challenger stats: %+v", st)
		}
		if st, _ := e.BotStats(ctx, "d0"); st.Missing != 0 {
			t.Fatalf("a defender's stats count a missing table: %+v", st)
		}
		if _, err := e.CurrentSession(ctx, a.ID); !errors.Is(err, ErrNoSession) {
			t.Fatalf("current after abandon: %v", err)
		}
		if _, err := e.IssueSession(ctx, newSession("s2", a.ID, 4, e.clock.now())); err != nil {
			t.Fatalf("issue after abandon: %v", err)
		}
	})
}

func TestSessionDoneWhenEveryTableIsReturned(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		a, _ := signUp(t, e, gh, "Big Fish")
		s := newSession("s1", a.ID, 3, e.clock.now())
		if _, err := e.IssueSession(ctx, s); err != nil {
			t.Fatal(err)
		}
		for n := 1; n <= 3; n++ {
			if got, err := e.ReturnTable(ctx, a.ID, "s1", n, returned(s.Tables[0].Seats, fmt.Sprint(n), e.clock.now())); got != Accepted || err != nil {
				t.Fatalf("table %d: %v, %v", n, got, err)
			}
		}
		if got, _ := e.Session(ctx, "s1"); got.State != SessionDone || got.Returned != 3 {
			t.Fatalf("the session: %+v", got)
		}
		if _, err := e.CurrentSession(ctx, a.ID); !errors.Is(err, ErrNoSession) {
			t.Fatalf("current: %v", err)
		}
		if k, err := e.AbandonSession(ctx, a.ID, "s1"); k.Missing != 0 || err != nil {
			t.Fatalf("abandon a done session: %d, %v", k.Missing, err)
		}
		if _, err := e.IssueSession(ctx, newSession("s2", a.ID, 3, e.clock.now())); err != nil {
			t.Fatalf("issue after done: %v", err)
		}
	})
}

// An expired session is settled by whatever reads it next: tables not
// returned are missing at its expiry, and it is closed.
func TestSessionExpires(t *testing.T) {
	for _, via := range []string{"current", "return", "issue", "abandon"} {
		t.Run(via, func(t *testing.T) {
			stores(t, func(t *testing.T, e *env) {
				a, _ := signUp(t, e, gh, "Big Fish")
				s := newSession("s1", a.ID, 3, e.clock.now())
				if _, err := e.IssueSession(ctx, s); err != nil {
					t.Fatal(err)
				}
				if got, err := e.ReturnTable(ctx, a.ID, "s1", 1, returned(s.Tables[0].Seats, "aa", e.clock.now())); got != Accepted || err != nil {
					t.Fatalf("return: %v, %v", got, err)
				}
				e.clock.add(SessionLife - time.Second)
				if cur, err := e.CurrentSession(ctx, a.ID); err != nil || cur.ID != "s1" {
					t.Fatalf("a second before expiry: %v", err)
				}
				e.clock.add(time.Second)
				switch via {
				case "current":
					if _, err := e.CurrentSession(ctx, a.ID); !errors.Is(err, ErrNoSession) {
						t.Fatalf("current: %v", err)
					}
				case "return":
					if got, err := e.ReturnTable(ctx, a.ID, "s1", 2, returned(s.Tables[0].Seats, "bb", e.clock.now())); got != TooLate || err != nil {
						t.Fatalf("return: %v, %v", got, err)
					}
				case "issue":
					if _, err := e.IssueSession(ctx, newSession("s2", a.ID, 3, e.clock.now())); err != nil {
						t.Fatalf("issue: %v", err)
					}
				case "abandon":
					if k, err := e.AbandonSession(ctx, a.ID, "s1"); k.Missing != 2 || err != nil {
						t.Fatalf("abandon: %d, %v", k.Missing, err)
					}
				}
				got, _ := e.Session(ctx, "s1")
				if got.State != SessionExpired || got.Tables[0].Status != TableReturned {
					t.Fatalf("the session: %+v", got)
				}
				for _, tb := range got.Tables[1:] {
					if tb.Status != TableMissing || tb.MissingReason != MissingExpired || !tb.MissingAt.Equal(s.ExpiresAt) {
						t.Fatalf("table %d: %+v", tb.N, tb)
					}
				}
				if st, _ := e.BotStats(ctx, "ch"); st.Missing != 2 {
					t.Fatalf("challenger stats: %+v", st)
				}
			})
		})
	}
}

// Two issues for one account at once: one is filed, the other finds it
// open.
func TestConcurrentIssue(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		a, _ := signUp(t, e, gh, "Big Fish")
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = e.IssueSession(ctx, newSession(fmt.Sprintf("s%d", i), a.ID, 2, e.clock.now()))
			}()
		}
		wg.Wait()
		var open *OpenSessionError
		if (errs[0] == nil) == (errs[1] == nil) || !errors.As(errors.Join(errs...), &open) {
			t.Fatalf("two issues at once: %v", errs)
		}
		if st, _ := e.BotStats(ctx, "ch"); st.Issued != 2 {
			t.Fatalf("challenger stats: %+v", st)
		}
	})
}

// Issues of one id at once, each drawn by itself: one is filed and all get
// it. Once it has closed, by whatever way, its id still gives it, and files
// and counts nothing more.
func TestIssueOfAnIDOnFile(t *testing.T) {
	for _, how := range []string{SessionDone, SessionAbandoned, SessionExpired} {
		t.Run(how, func(t *testing.T) {
			stores(t, func(t *testing.T, e *env) {
				a, _ := signUp(t, e, gh, "Big Fish")
				made := func(seed uint64) Session {
					s := newSession("s1", a.ID, 2, e.clock.now())
					s.DrawSeed = seed
					return s
				}
				var wg sync.WaitGroup
				got, errs := make([]Session, 4), make([]error, 4)
				for i := range got {
					wg.Go(func() { got[i], errs[i] = e.IssueSession(ctx, made(uint64(i+1))) })
				}
				wg.Wait()
				for i := range got {
					if errs[i] != nil || got[i].ID != "s1" || got[i].DrawSeed != got[0].DrawSeed {
						t.Fatalf("at once: %+v, %v", got[i], errs[i])
					}
				}
				switch how {
				case SessionDone:
					for n := 1; n <= 2; n++ {
						if o, err := e.ReturnTable(ctx, a.ID, "s1", n, returned(got[0].Tables[0].Seats, fmt.Sprint(n), e.clock.now())); o != Accepted || err != nil {
							t.Fatal(o, err)
						}
					}
				case SessionAbandoned:
					if _, err := e.AbandonSession(ctx, a.ID, "s1"); err != nil {
						t.Fatal(err)
					}
				case SessionExpired:
					e.clock.add(SessionLife)
				}
				for range 2 { // the first settles an expired one
					if s, err := e.IssueSession(ctx, made(9)); err != nil || s.State != how || s.DrawSeed != got[0].DrawSeed {
						t.Fatalf("once closed: %+v, %v", s, err)
					}
				}
				before := e.dump(t)
				if _, err := e.IssueSession(ctx, made(9)); err != nil || e.dump(t) != before {
					t.Fatalf("it wrote, or %v", err)
				}
				if _, err := e.CurrentSession(ctx, a.ID); !errors.Is(err, ErrNoSession) {
					t.Fatalf("one is open: %v", err)
				}
				if st, _ := e.BotStats(ctx, "ch"); st.Issued != 2 {
					t.Fatalf("%d tables issued", st.Issued)
				}
			})
		})
	}
}

// A session's tables returned all at once: every one counts, once, and
// each of the six bots has a row from each.
// Twenty tables of each of three sessions returned at once, the
// sessions sharing their five defenders as the Starter Bots do: every
// return is counted, and no session's returns void another's. On
// Firestore with the store's own pauses between tries, as served.
func TestManyReturnsAtOnce(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		if f, ok := e.Store.(*Firestore); ok {
			f.pause = pause
		}
		const sessions, tables = 3, 20
		var all []Session
		for k := range sessions {
			a, _ := signUp(t, e, Identity{"github", fmt.Sprint(7000 + k)}, fmt.Sprintf("Fish %d", k))
			s := newSession(fmt.Sprintf("s%d", k), a.ID, tables, e.clock.now())
			s.Challenger = fmt.Sprintf("ch%d", k)
			for i := range s.Tables {
				s.Tables[i].Seats[0] = s.Challenger
			}
			if _, err := e.IssueSession(ctx, s); err != nil {
				t.Fatal(err)
			}
			all = append(all, s)
		}
		start := time.Now()
		var wg sync.WaitGroup
		got := make([]Outcome, sessions*tables)
		errs := make([]error, sessions*tables)
		for k, s := range all {
			for i := range tables {
				wg.Add(1)
				go func() {
					defer wg.Done()
					n := k*tables + i
					got[n], errs[n] = e.ReturnTable(ctx, s.Account, s.ID, i+1, returned(s.Tables[i].Seats, fmt.Sprint(n), e.clock.now()))
				}()
			}
		}
		wg.Wait()
		t.Logf("%d returns at once: %v", sessions*tables, time.Since(start))
		for n := range got {
			if got[n] != Accepted || errs[n] != nil {
				t.Fatalf("session %d table %d: %v, %v", n/tables, n%tables+1, got[n], errs[n])
			}
		}
		closed, err := e.BoardSessions(ctx)
		if err != nil || len(closed) != sessions {
			t.Fatalf("board reads %d closed sessions: %v", len(closed), err)
		}
		for _, s := range closed {
			for _, table := range s.Tables {
				if table.Status != TableReturned || table.Return == nil || len(table.Return.Rows) != 6 {
					t.Fatalf("board did not read the full accepted table %s/%d", s.ID, table.N)
				}
			}
		}
		for _, s := range all {
			if got, _ := e.Session(ctx, s.ID); got.State != SessionDone || got.Returned != tables {
				t.Fatalf("%s: %s %d", s.ID, got.State, got.Returned)
			}
			// returned gives chair i bb/100 i-2: the challenger -2 a table.
			if st, _ := e.BotStats(ctx, s.Challenger); st != (Stats{Rows: tables, Sum: -2 * tables, SumSq: 4 * tables, ChallengerRows: tables, Issued: tables}) {
				t.Fatalf("%s: %+v", s.Challenger, st)
			}
		}
		for i, fp := range all[0].Defenders {
			x := float64(i - 1)
			if st, _ := e.BotStats(ctx, fp); st != (Stats{Rows: sessions * tables, Sum: x * sessions * tables, SumSq: x * x * sessions * tables}) {
				t.Fatalf("%s: %+v", fp, st)
			}
		}
	})
}

// The largest session the server takes fits its record: every table
// returned, every chair faulted with the longest text FaultBytes lets
// through, of the character JSON escapes longest, and every other field
// its longest.
func TestTheLargestSessionFits(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		a, _ := signUp(t, e, gh, strings.Repeat("F", 24))
		fp := func(c byte) string { return strings.Repeat(string(c), 64) }
		s := newSession("s1", a.ID, limits.SessionTables, e.clock.now())
		s.Coach, s.Challenger, s.Botpoker = strings.Repeat("F", 24), fp('c'), strings.Repeat("v", 64)
		for i := range s.Defenders {
			s.Defenders[i] = fp(byte('0' + i))
		}
		for i := range s.Tables {
			s.Tables[i].Seats = append([]string{s.Challenger}, s.Defenders...)
		}
		if _, err := e.IssueSession(ctx, s); err != nil {
			t.Fatal(err)
		}
		fault := strings.Repeat("<", (limits.FaultBytes-2)/6)
		if limits.FaultSize(fault) != limits.FaultBytes {
			t.Fatalf("the fault takes %d bytes", limits.FaultSize(fault))
		}
		for _, tb := range s.Tables {
			r := returned(tb.Seats, fmt.Sprintf("%064x", tb.N), e.clock.now())
			r.Uploader, r.Botpoker, r.SDK = a.ID, strings.Repeat("v", 64), strings.Repeat("v", 64)
			for i := range r.Rows {
				r.Rows[i].Chips, r.Rows[i].BB100 = -1<<40, -1.0/3
				r.Rows[i].Fault, r.Rows[i].FaultKind, r.Rows[i].FaultHand, r.Rows[i].BotHands = fault, strings.Repeat("k", 32), 600, 600
			}
			if o, err := e.ReturnTable(ctx, a.ID, s.ID, tb.N, r); o != Accepted || err != nil {
				t.Fatalf("table %d: %v, %v", tb.N, o, err)
			}
		}
		got, err := e.Session(ctx, s.ID)
		if err != nil || got.State != SessionDone || got.Returned != limits.SessionTables {
			t.Fatalf("%s %d, %v", got.State, got.Returned, err)
		}
		raw, _ := json.Marshal(got)
		t.Logf("the record is %d bytes", len(raw))
	})
}

// scoring is newSession as the server makes it now: its missing tables
// score and start the coach's cooldown.
func scoring(id, account string, tables int, now time.Time) Session {
	s := newSession(id, account, tables, now)
	s.ScoresMissing = true
	return s
}

// A missing table starts the coach's cooldown, whether the session was
// given up or expired: no session is issued until limits.SessionCooldown after the table
// went missing, and the refusal says until when.
func TestMissingTablesStartTheCooldown(t *testing.T) {
	for _, how := range []string{MissingAbandoned, MissingExpired} {
		t.Run(how, func(t *testing.T) {
			stores(t, func(t *testing.T, e *env) {
				a, _ := signUp(t, e, gh, "Big Fish")
				s := scoring("s1", a.ID, 3, e.clock.now())
				if _, err := e.IssueSession(ctx, s); err != nil {
					t.Fatal(err)
				}
				if got, err := e.ReturnTable(ctx, a.ID, "s1", 1, returned(s.Tables[0].Seats, "aa", e.clock.now())); got != Accepted || err != nil {
					t.Fatalf("return: %v, %v", got, err)
				}
				var missingAt time.Time
				switch how {
				case MissingAbandoned:
					// A clock between microseconds: the answer names the
					// microsecond every later refusal names.
					e.clock.add(time.Hour + 1234*time.Nanosecond)
					missingAt = e.clock.now()
					got, err := e.AbandonSession(ctx, a.ID, "s1")
					if want := (Abandoned{2, missingAt.Add(limits.SessionCooldown).UTC().Truncate(time.Microsecond)}); err != nil || got != want {
						t.Fatalf("abandon: %+v, %v; want %+v", got, err, want)
					}
					before := e.dump(t)
					if again, err := e.AbandonSession(ctx, a.ID, "s1"); err != nil || again != got {
						t.Fatalf("abandon again: %+v, %v; want %+v", again, err, got)
					}
					if e.dump(t) != before {
						t.Fatal("abandoning again wrote")
					}
				case MissingExpired:
					e.clock.add(SessionLife)
					missingAt = s.ExpiresAt
				}
				// At expiry the issue settles the session: its write stands,
				// refused or not.
				var cool *CooldownError
				until := missingAt.Add(limits.SessionCooldown).UTC().Truncate(time.Microsecond)
				if _, err := e.IssueSession(ctx, scoring("s2", a.ID, 3, e.clock.now())); !errors.As(err, &cool) || cool.Until.UTC() != until {
					t.Fatalf("issue in the cooldown: %v; want until %s", err, until)
				}
				if got, _ := e.Session(ctx, "s1"); got.State == SessionOpen || got.Tables[2].Status != TableMissing || got.Tables[2].MissingReason != how {
					t.Fatalf("the session, after a refused issue: %+v", got)
				}
				if _, err := e.CurrentSession(ctx, a.ID); !errors.Is(err, ErrNoSession) {
					t.Fatalf("current: %v", err)
				}
				e.clock.add(missingAt.Add(limits.SessionCooldown - time.Second).Sub(e.clock.now()))
				if _, err := e.IssueSession(ctx, scoring("s2", a.ID, 3, e.clock.now())); !errors.As(err, &cool) {
					t.Fatalf("a second before the cooldown ends: %v", err)
				}
				e.clock.add(time.Second)
				if _, err := e.IssueSession(ctx, scoring("s2", a.ID, 3, e.clock.now())); err != nil {
					t.Fatalf("issue when the cooldown has ended: %v", err)
				}
				if st, _ := e.BotStats(ctx, "d0"); st.Missing != 0 || st.Rows != 1 {
					t.Fatalf("a defender's stats: %+v", st)
				}
			})
		})
	}
}

// No cooldown without a missing table, nor for a session issued before
// missing tables scored (one without ScoresMissing).
func TestNoCooldownWithoutAScoringMissingTable(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		a, _ := signUp(t, e, gh, "Big Fish")
		s := scoring("s1", a.ID, 1, e.clock.now())
		if _, err := e.IssueSession(ctx, s); err != nil {
			t.Fatal(err)
		}
		if got, err := e.ReturnTable(ctx, a.ID, "s1", 1, returned(s.Tables[0].Seats, "aa", e.clock.now())); got != Accepted || err != nil {
			t.Fatalf("return: %v, %v", got, err)
		}
		if got, err := e.AbandonSession(ctx, a.ID, "s1"); err != nil || got != (Abandoned{}) {
			t.Fatalf("abandon a done session: %+v, %v", got, err)
		}
		old := newSession("s2", a.ID, 2, e.clock.now())
		if _, err := e.IssueSession(ctx, old); err != nil {
			t.Fatal(err)
		}
		if got, err := e.AbandonSession(ctx, a.ID, "s2"); err != nil || got != (Abandoned{Missing: 2}) {
			t.Fatalf("abandon a session from before: %+v, %v", got, err)
		}
		if _, err := e.IssueSession(ctx, scoring("s3", a.ID, 1, e.clock.now())); err != nil {
			t.Fatalf("issue: %v", err)
		}
	})
}
