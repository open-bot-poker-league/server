// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package accounts

import (
	"reflect"
	"testing"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/limits"
)

// failed is r with chair's bot failed: kind at hand.
func failed(r Return, chair int, kind string, hand int) Return {
	r.Rows = append([]Row(nil), r.Rows...)
	row := &r.Rows[chair]
	row.Fault, row.FaultKind, row.FaultHand, row.BotHands = kind+" at somewhere", kind, hand, hand
	return r
}

// An accepted table rests each bot that failed at it, for limits.BotRest from
// then. Sent again it rests none; a later failure rests the bot until
// limits.BotRest after that one, and an earlier end never replaces a later.
func TestAFailedBotRests(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		a, _ := signUp(t, e, gh, "Big Fish")
		s := newSession("s1", a.ID, 4, e.clock.now())
		if _, err := e.IssueSession(ctx, s); err != nil {
			t.Fatal(err)
		}
		seats := s.Tables[0].Seats
		start := e.clock.now()
		all := func() []Rest {
			t.Helper()
			rests, err := e.Rests(ctx, start)
			if err != nil {
				t.Fatal(err)
			}
			return rests
		}
		resting := func(want map[string]time.Time) {
			t.Helper()
			rests, err := e.Rests(ctx, e.clock.now())
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]time.Time{}
			for fp, r := range Resting(rests, e.clock.now()) {
				got[fp] = r.Until
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("resting: %v; want %v", got, want)
			}
			if again := Resting(all(), e.clock.now()); len(again) != len(want) {
				t.Fatalf("resting, of every rest on file: %v; want %v", again, want)
			}
		}
		ret := func(n int, r Return, want Outcome) {
			t.Helper()
			if got, err := e.ReturnTable(ctx, a.ID, "s1", n, r); got != want || err != nil {
				t.Fatalf("return %d: %v, %v; want %v", n, got, err, want)
			}
		}
		ret(1, returned(seats, "aa", e.clock.now()), Accepted)
		resting(map[string]time.Time{})

		// Table 2, a clock between two microseconds: the challenger and two
		// opponents failed.
		e.clock.add(1234 * time.Nanosecond)
		at := e.clock.now().Truncate(time.Microsecond)
		until := at.Add(limits.BotRest)
		two := failed(failed(failed(returned(seats, "bb", e.clock.now()), 0, "deadline", 5), 2, "not loaded", 0), 4, "trap", 600)
		ret(2, two, Accepted)
		want := []Rest{
			{Bot: "ch", Reporter: "x", Session: "s1", Table: 2, Chair: 0, Kind: "deadline", Hand: 5, At: at, Until: until},
			{Bot: "d1", Reporter: "x", Session: "s1", Table: 2, Chair: 2, Kind: "not loaded", Hand: 0, At: at, Until: until},
			{Bot: "d3", Reporter: "x", Session: "s1", Table: 2, Chair: 4, Kind: "trap", Hand: 600, At: at, Until: until},
		}
		if got := all(); !reflect.DeepEqual(got, want) {
			t.Fatalf("rests:\n%+v\nwant\n%+v", got, want)
		}
		resting(map[string]time.Time{"ch": until, "d1": until, "d3": until})

		// The same table again, and another body for it: nothing is written.
		e.clock.add(10 * time.Minute)
		before := e.dump(t)
		ret(2, two, Repeated)
		ret(2, failed(returned(seats, "cc", e.clock.now()), 5, "trap", 1), Conflict)
		if e.dump(t) != before {
			t.Fatal("a table sent again wrote")
		}

		// d1 fails again: 30 minutes from this table, not 30 more.
		again := e.clock.now().Truncate(time.Microsecond).Add(limits.BotRest)
		ret(3, failed(returned(seats, "dd", e.clock.now()), 2, "exit", 40), Accepted)
		resting(map[string]time.Time{"ch": until, "d1": again, "d3": until})
		// And by a server whose clock is behind: its earlier end doesn't count.
		e.clock.add(-5 * time.Minute)
		ret(4, failed(returned(seats, "ee", e.clock.now()), 2, "memory", 7), Accepted)
		resting(map[string]time.Time{"ch": until, "d1": again, "d3": until})
		e.clock.add(5 * time.Minute)

		// A rest is over at its end.
		e.clock.add(until.Sub(e.clock.now()) - time.Microsecond)
		resting(map[string]time.Time{"ch": until, "d1": again, "d3": until})
		e.clock.add(time.Microsecond)
		resting(map[string]time.Time{"d1": again})
		e.clock.add(again.Sub(e.clock.now()))
		resting(map[string]time.Time{})
		if got := all(); len(got) != 5 {
			t.Fatalf("%d rests on file, want 5", len(got))
		}
	})
}

// An operator lifts the rests they pick, all of a bot's or a reporter's. They
// stay on file, and sending the table again brings none back.
func TestLiftRests(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		start := e.clock.now()
		var tables []Return
		var coaches []Account
		for i, id := range []Identity{gh, {"google", "g"}} {
			a, _ := signUp(t, e, id, []string{"Big Fish", "Small Fish"}[i])
			s := newSession([]string{"s1", "s2"}[i], a.ID, 1, e.clock.now())
			if _, err := e.IssueSession(ctx, s); err != nil {
				t.Fatal(err)
			}
			r := failed(failed(returned(s.Tables[0].Seats, "aa", e.clock.now()), 1, "trap", 3), 2+i, "deadline", 9)
			r.Uploader = a.ID
			if got, err := e.ReturnTable(ctx, a.ID, s.ID, 1, r); got != Accepted || err != nil {
				t.Fatal(got, err)
			}
			tables, coaches = append(tables, r), append(coaches, a)
			e.clock.add(time.Minute)
		}
		resting := func(want ...string) {
			t.Helper()
			rests, err := e.Rests(ctx, start)
			if err != nil || len(rests) != 4 {
				t.Fatalf("on file: %+v, %v", rests, err)
			}
			got := Resting(rests, e.clock.now())
			for _, fp := range want {
				if _, ok := got[fp]; !ok || len(got) != len(want) {
					t.Fatalf("resting: %v; want %v", got, want)
				}
			}
			if len(want) == 0 && len(got) > 0 {
				t.Fatalf("resting: %v; want none", got)
			}
		}
		lift := func(n int, match func(Rest) bool) {
			t.Helper()
			got, err := e.LiftRests(ctx, match)
			if err != nil || len(got) != n {
				t.Fatalf("lifted %+v, %v; want %d", got, err, n)
			}
			for _, r := range got {
				if !match(r) || !r.Lifted.Equal(e.clock.now()) {
					t.Fatalf("lifted %+v at %s", r, e.clock.now())
				}
			}
		}
		resting("d0", "d1", "d2")
		// What the second coach reported: d0 rests on for the first's report.
		lift(2, func(r Rest) bool { return r.Reporter == coaches[1].ID })
		resting("d0", "d1")
		before := e.dump(t)
		lift(0, func(r Rest) bool { return r.Reporter == coaches[1].ID })
		if got, err := e.ReturnTable(ctx, coaches[1].ID, "s2", 1, tables[1]); got != Repeated || err != nil {
			t.Fatal(got, err)
		}
		if e.dump(t) != before {
			t.Fatal("lifting nothing, or a table sent again, wrote")
		}
		lift(1, func(r Rest) bool { return r.Bot == "d0" })
		// Read by a clock a second behind the operator's, it is over too.
		e.clock.add(-time.Second)
		resting("d1")
		lift(0, func(r Rest) bool { return r.Bot == "d0" })
		e.clock.add(time.Second)
		resting("d1")
		e.clock.add(limits.BotRest)
		lift(0, func(Rest) bool { return true }) // over: nothing to lift
	})
}

// A returned table whose answer is lost is tried again and rests the bot once,
// from the try that was filed; so is a lift.
func TestFirestoreRestWhoseAnswerIsLost(t *testing.T) {
	for _, op := range []string{"return", "lift"} {
		t.Run(op, func(t *testing.T) {
			f := &fault{match: map[string]string{"return": "bot_rests/", "lift": "lifted_at"}[op]}
			s, direct := faulty(t, f)
			c := &clock{t: time.Date(2027, 1, 4, 12, 0, 0, 0, time.UTC)}
			s.now, direct.now = c.now, c.now
			a, _ := signUp(t, direct, gh, "Big Fish")
			ss := newSession("s1", a.ID, 1, c.now())
			if _, err := direct.IssueSession(ctx, ss); err != nil {
				t.Fatal(err)
			}
			at := c.now()
			f.before = func() { c.add(time.Minute) } // the retry comes later
			if op == "lift" {
				f.before = nil
			}
			if got, err := s.ReturnTable(ctx, a.ID, "s1", 1, failed(returned(ss.Tables[0].Seats, "aa", c.now()), 1, "trap", 3)); err != nil || got != map[string]Outcome{"return": Repeated, "lift": Accepted}[op] {
				t.Fatal(got, err)
			}
			if op == "lift" {
				if got, err := s.LiftRests(ctx, func(Rest) bool { return true }); err != nil || len(got) != 1 {
					t.Fatalf("lifted %+v, %v", got, err)
				}
			}
			rests, err := direct.Rests(ctx, at)
			if err != nil || !f.fired.Load() || len(rests) != 1 || !rests[0].Until.Equal(at.Add(limits.BotRest)) || rests[0].Lifted.IsZero() != (op == "return") {
				t.Fatalf("on file: %+v, %v (fired %v)", rests, err, f.fired.Load())
			}
		})
	}
}
