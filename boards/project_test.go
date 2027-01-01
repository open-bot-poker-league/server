// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package boards

import (
	"context"
	"fmt"
	"math"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/ranking"
	"github.com/open-bot-poker-league/botpoker/server/accounts"
)

func played(id string, issued, close time.Time, hands int, chips [6]int64) accounts.Session {
	// Seats are not in draw order; Team fields two of the defenders.
	seats := []string{"a", "d", "c", "b", "f", "e"}
	r := &accounts.Return{At: close}
	for i, fp := range seats {
		r.Rows = append(r.Rows, accounts.Row{Fingerprint: fp, Chips: chips[i], BB100: 900, BotHands: 1})
	}
	return accounts.Session{ID: id, CreatedAt: issued, Account: "Alice", Challenger: "a", State: accounts.SessionDone, Returned: 1,
		Defenders: []string{"b", "c", "d", "e", "f"}, DefenderAccounts: []string{"Team", "Carol", "Team", "Eve", "Fred"},
		Tables: []accounts.Table{{N: 1, Hands: hands, Seats: seats, Status: accounts.TableReturned, Return: r}}}
}

func testProject(t *testing.T, sessions []accounts.Session, now time.Time) Snapshot {
	t.Helper()
	out, err := project(context.Background(), sessions, map[string]accounts.Bot{
		"a": {Name: "Active", Coach: "Alice", Version: "2"}, "d": {Name: "Defender", Coach: "Team"},
	}, now, func(id string) (string, error) { return id, nil })
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func rowFor(t *testing.T, s Snapshot, v ranking.View, name string) ranking.Row {
	t.Helper()
	for _, r := range s.Rows(v) {
		if r.Coach == name {
			return r
		}
	}
	t.Fatalf("missing %s in %+v", name, s.Rows(v))
	return ranking.Row{}
}

func TestProjectPooledAndSortOnly(t *testing.T) {
	now := time.Now().UTC()
	s := played("1", now, now, 100, [6]int64{400, 200, 100, -300, -101, -299})
	second := played("2", now, now, 200, [6]int64{-100, 0, 120, 100, -60, -60})
	second.State = accounts.SessionAbandoned
	second.Tables = append(second.Tables, accounts.Table{Status: accounts.TableMissing, MissingAt: now})
	out := testProject(t, []accounts.Session{s, second}, now)
	team := rowFor(t, out, ranking.View{}, "Team")
	if team.Hands != 600 || team.Sessions != 2 || math.Abs(team.BB100) > 1e-12 || math.Abs(team.FinishPoints-4.25) > 1e-12 {
		t.Fatalf("pooled team: %+v", team)
	}
	if team.SE2 != nil { // four tables
		t.Fatalf("a ± of %g over too few tables", *team.SE2)
	}
	rows := out.Rows(ranking.View{Bots: true})
	if len(rows) != 2 || rows[0].Version != "2" || rows[0].Fingerprint != "a" || rows[1].Fingerprint != "d" {
		t.Fatalf("active: %+v", rows)
	}
	a := out.Rows(ranking.View{})
	b := out.Rows(ranking.View{Finish: true})
	if a[0].Coach == b[0].Coach {
		t.Fatalf("distinct sort winners expected: %+v / %+v", a, b)
	}
	for _, r := range a {
		other := rowFor(t, out, ranking.View{Finish: true}, r.Coach)
		if r.FinishPoints != other.FinishPoints || r.BB100 != other.BB100 {
			t.Fatalf("sort altered scores: %v %v", r, other)
		}
	}
	one := testProject(t, []accounts.Session{s}, now)
	if rowFor(t, one, ranking.View{Bots: true}, "Alice").SE2 != nil {
		t.Fatal("one observation has no SE")
	}
}

func TestProjectWindows(t *testing.T) {
	now := time.Now().UTC()
	at := now.Add(-Week)
	s := played("boundary", at.Add(-time.Hour), at, 600, [6]int64{})
	s.State, s.ExpiresAt = accounts.SessionExpired, at
	open := played("open", now, now, 600, [6]int64{})
	open.State = accounts.SessionOpen
	zero := played("empty", now, now, 600, [6]int64{})
	zero.Returned = 0
	in := []accounts.Session{s, open, zero}
	for i := 0; i < 30; i++ {
		in = append(in, played(fmt.Sprintf("%02d", i), at, at.Add(time.Second), i+1, [6]int64{}))
	}
	out := testProject(t, in, now)
	recent := rowFor(t, out, ranking.View{}, "Alice")
	weekly := rowFor(t, out, ranking.View{Weekly: true}, "Alice")
	if recent.Sessions != 25 || recent.Hands != 450 || weekly.Sessions != 30 || weekly.Hands != 465 {
		t.Fatalf("windows: recent %+v weekly %+v", recent, weekly)
	}
	if !out.ValidUntil.Equal(now.Add(time.Second)) {
		t.Fatal(out.ValidUntil)
	}
	aged := testProject(t, in, out.ValidUntil)
	if len(aged.Rows(ranking.View{Weekly: true})) != 0 || len(aged.Rows(ranking.View{})) == 0 {
		t.Fatal("age-out must not require a new session")
	}
	prev := testProject(t, in, now.Add(-time.Nanosecond))
	if got := rowFor(t, prev, ranking.View{Weekly: true}, "Alice"); got.Sessions != 31 || !prev.ValidUntil.Equal(now) {
		t.Fatalf("just inside: %+v; expires %s", got, prev.ValidUntil)
	}
}

func TestMalformedSessionDoesNotPoisonBoards(t *testing.T) {
	now := time.Now().UTC()
	good := played("healthy", now, now, 100, [6]int64{5, 4, 3, -5, -4, -3})
	prior := now.Add(-time.Hour)
	bad := played("damaged", prior, prior, 200, [6]int64{100, 50, 0, 0, -50, -100})
	// One valid table was already accumulated locally when the second
	// one fails. No hands or points from either table should escape.
	table := played("damage", prior, prior, 300, [6]int64{}).Tables[0]
	table.N = 2
	table.Return.Rows = table.Return.Rows[:5]
	bad.Tables = append(bad.Tables, table)
	bad.Returned++
	want := testProject(t, []accounts.Session{good}, now)
	got := testProject(t, []accounts.Session{bad, good}, now)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("a damaged session changed the snapshot (rows, ranking or horizon): %+v, want %+v", got, want)
	}
}

// missingOnly is a session of challenger fp's, account's, whose tables
// all went missing: k of them, given up at close.
func missingOnly(id, account, fp string, at time.Time, k int) accounts.Session {
	s := accounts.Session{ID: id, CreatedAt: at.Add(-time.Hour), Account: account, Challenger: fp, State: accounts.SessionAbandoned,
		Defenders: []string{"b", "c", "d", "e", "f"}, DefenderAccounts: []string{"Team", "Carol", "Team", "Eve", "Fred"}, ScoresMissing: true}
	for n := 1; n <= k; n++ {
		s.Tables = append(s.Tables, accounts.Table{N: n, Hands: 600, Seats: []string{fp, "d", "c", "b", "f", "e"},
			Status: accounts.TableMissing, MissingReason: accounts.MissingAbandoned, MissingAt: at})
	}
	return s
}

// A missing table of a challenger with a positive mean scores 2 pooled SDs
// below 0, on the bot's row and its coach's, and 0 Finish Points; the
// defenders' rows are as they would be without it. The fixture's SD is known: every bot's
// 18 tables are its mean plus and minus 120 bb/100 in turn, so each bot's
// within SD, and the pooled one, is 120 * sqrt(18/17).
func TestMissingTablesScoreTwoPooledSDBelowZero(t *testing.T) {
	now := time.Now().UTC()
	mean := [6]int64{30, -10, 5, -15, 0, -10} // chairs a d c b f e; they sum to 0
	var in []accounts.Session
	var units int64
	for i := 0; i < 18; i++ {
		var chips [6]int64
		for c := range chips {
			sign := int64(1 - 2*((c+i)%2))
			chips[c] = (mean[c] + sign*120) * 600 // bb/100 at 600 hands, a 100-chip big blind
		}
		s := played(fmt.Sprintf("p%02d", i), now.Add(-time.Duration(i+2)*time.Hour), now.Add(-time.Duration(i+2)*time.Hour), 600, chips)
		s.ScoresMissing = i%2 == 0 // all returned: the same either way
		units += ranking.FinishUnits(chips)[0]
		in = append(in, s)
	}
	gone := missingOnly("gone", "Alice", "a", now.Add(-time.Hour), 2)
	sigma := 120 * math.Sqrt(18.0/17.0)
	without := testProject(t, in, now)
	with := testProject(t, append(in, gone), now)

	for _, v := range []ranking.View{{}, {Bots: true}} {
		got := rowFor(t, with, v, "Alice")
		want := (18*30 + 2*(0-2*sigma)) / 20
		if math.Abs(got.BB100-want) > 1e-9 || got.Missing != 2 || got.Tables != 20 || got.Hands != 18*600 || got.Sessions != 19 {
			t.Fatalf("%s row: %+v; want bb/100 %g, missing 2 of 20", v.Who(), got, want)
		}
		if wantFP := float64(units) / (ranking.FinishScale * 20); math.Abs(got.FinishPoints-wantFP) > 1e-12 {
			t.Fatalf("%s finish points %g, want %g", v.Who(), got.FinishPoints, wantFP)
		}
		if before := rowFor(t, without, v, "Alice"); *got.SE2 != *before.SE2 {
			t.Fatalf("the ± moved: %g, was %g", *got.SE2, *before.SE2)
		}
	}
	for _, v := range []ranking.View{{}, {Bots: true}} {
		for _, r := range without.Rows(v) {
			if r.Coach == "Alice" {
				continue
			}
			got := rowFor(t, with, v, r.Coach)
			got.Rank = r.Rank
			if !reflect.DeepEqual(got, r) {
				t.Fatalf("a defender's row moved: %+v, was %+v", got, r)
			}
		}
	}
	if got := pooledSigma(map[string]totals{"x": {rows: 99, sum: 1, sq: 1e6}}); got != SigmaBeforeData {
		t.Fatalf("sigma with 99 rows: %g", got)
	}
}

// In a coach's row each missing table is worth its issuing bot's value,
// from that bot's mean in the same window, not from the coach's mean; the issuing bot here is retired (no row of its own). Bot
// z's one returned table is 8 days old, so its mean is -50 over the last
// 25 sessions and 0 (no tables) over the week.
func TestMissingTablesOnACoachRowTakeTheirBotsValue(t *testing.T) {
	now := time.Now().UTC()
	a := played("a1", now.Add(-2*time.Hour), now.Add(-2*time.Hour), 600, [6]int64{30 * 600, -30 * 600, 0, 0, 0, 0})
	old := now.Add(-8 * 24 * time.Hour)
	z := played("z1", old, old, 600, [6]int64{-50 * 600, 50 * 600, 0, 0, 0, 0})
	z.Challenger, z.Tables[0].Seats = "z", []string{"z", "d", "c", "b", "f", "e"}
	z.Tables[0].Return.Rows[0].Fingerprint = "z"
	gone := missingOnly("z2", "Alice", "z", now.Add(-time.Hour), 1)
	out := testProject(t, []accounts.Session{a, z, gone}, now)
	recent := (30 - 50 + (-50 - 2*SigmaBeforeData)) / 3.0
	week := (30 + (0 - 2*SigmaBeforeData)) / 2.0
	for _, c := range []struct {
		v    ranking.View
		want float64
	}{{ranking.View{}, recent}, {ranking.View{Weekly: true}, week}} {
		got := rowFor(t, out, c.v, "Alice")
		if math.Abs(got.BB100-c.want) > 1e-9 || got.Missing != 1 || got.Tables != 3-btoi(c.v.Weekly) {
			t.Fatalf("Alice's row, weekly %v: %+v; want bb/100 %g", c.v.Weekly, got, c.want)
		}
	}
	// Bot a's own row is untouched by z's missing table.
	if got := rowFor(t, out, ranking.View{Bots: true}, "Alice"); got.BB100 != 30 || got.Missing != 0 || got.Fingerprint != "a" {
		t.Fatalf("bot a: %+v", got)
	}
	for _, r := range out.Rows(ranking.View{Bots: true}) {
		if r.Fingerprint == "z" {
			t.Fatalf("a retired bot has a row: %+v", r)
		}
	}
	// The defenders' rows don't see the missing table.
	without := testProject(t, []accounts.Session{a, z}, now)
	for _, v := range []ranking.View{{}, {Weekly: true}} {
		for _, r := range without.Rows(v) {
			if r.Coach == "Alice" {
				continue
			}
			got := rowFor(t, out, v, r.Coach)
			got.Rank = r.Rank
			if !reflect.DeepEqual(got, r) {
				t.Fatalf("a defender's row moved: %+v, was %+v", got, r)
			}
		}
	}
}

// A missing table is charged from 0, or from its bot's mean if that is
// negative: on the bot's row, and on the row of a coach with several bots,
// where each bot's missing tables have that bot's own value. Rows without a
// missing table are the plain mean.
func TestMissingTablesAreChargedFromZeroOrBelow(t *testing.T) {
	now := time.Now().UTC()
	at := now.Add(-2 * time.Hour)
	const charge = 2 * SigmaBeforeData
	for _, c := range []struct {
		name         string
		mean         int64 // of a's one table
		returned     bool
		bot, coach   float64 // with 1 of a's tables missing, and 2 of z's, whose one table was -50
		bot0, coach0 float64 // with none missing
	}{
		{"positive", 80, true, (80 - charge) / 2, (80 - charge - 50 + 2*(-50-charge)) / 5, 80, 15},
		{"zero", 0, true, (0 - charge) / 2, (0 - charge - 50 + 2*(-50-charge)) / 5, 0, -25},
		{"negative", -30, true, (-30 + (-30 - charge)) / 2, (-30 + (-30 - charge) - 50 + 2*(-50-charge)) / 5, -30, -40},
		{"no table returned", 0, false, -charge, (0 - charge - 50 + 2*(-50-charge)) / 4, 0, -50},
	} {
		z := played("z1", at, at, 600, [6]int64{-50 * 600, 50 * 600})
		z.Challenger, z.Tables[0].Seats = "z", []string{"z", "d", "c", "b", "f", "e"}
		z.Tables[0].Return.Rows[0].Fingerprint = "z"
		whole := []accounts.Session{z}
		if c.returned {
			whole = append(whole, played("a1", at, at, 600, [6]int64{c.mean * 600, -c.mean * 600}))
		}
		short := append(slices.Clone(whole), missingOnly("a2", "Alice", "a", now.Add(-time.Hour), 1), missingOnly("z2", "Alice", "z", now.Add(-time.Hour), 2))
		for _, weekly := range []bool{false, true} {
			for _, s := range []struct {
				in         []accounts.Session
				bot, coach float64
			}{{short, c.bot, c.coach}, {whole, c.bot0, c.coach0}} {
				out := testProject(t, s.in, now)
				if got := rowFor(t, out, ranking.View{Weekly: weekly}, "Alice"); math.Abs(got.BB100-s.coach) > 1e-9 {
					t.Errorf("%s, weekly %t, %d missing: the coach has %g, want %g", c.name, weekly, got.Missing, got.BB100, s.coach)
				}
				if len(s.in) == 1 {
					continue // no table of a's at all: it has no row
				}
				if got := rowFor(t, out, ranking.View{Bots: true, Weekly: weekly}, "Alice"); math.Abs(got.BB100-s.bot) > 1e-9 {
					t.Errorf("%s, weekly %t, %d missing: the bot has %g, want %g", c.name, weekly, got.Missing, got.BB100, s.bot)
				}
			}
		}
	}
}

// bestOnly is sessions of 20 tables each, given as bb/100 with the best table
// first, of which bot a's coach returned only the first keep.
func bestOnly(at time.Time, keep int, sessions [][20]int64) []accounts.Session {
	var in []accounts.Session
	for i, tables := range sessions {
		s := missingOnly(fmt.Sprint("s", i), "Alice", "a", at, 20-keep)
		for _, bb := range tables[:keep] {
			tb := played("", at, at, 600, [6]int64{bb * 600, -bb * 600}).Tables[0]
			s.Tables = append(s.Tables, tb)
		}
		s.Returned = keep
		if keep == 20 {
			s.State = accounts.SessionDone
		}
		in = append(in, s)
	}
	return in
}

// A coach who sees all 20 results before he returns any, and returns only the
// best of each session, has no better mean for it. The tables are real: four
// bots' sessions of 20 tables of 600 hands. When a missing table was charged
// from the mean of the tables returned, the last bot rose by 294 bb/100 with
// sigma at 115 and by 246 at 140, the spread of those bots, and the third by
// 24 at 115.
func TestReturningOnlyTheBestTablesGainsNothing(t *testing.T) {
	now := time.Now().UTC()
	for i, bot := range [][][20]int64{
		{ // a mean of +30
			{104, 103, 64, 56, 44, 38, 27, 17, 17, 16, 15, 15, 10, 9, 8, -9, -16, -18, -33, -47},
			{236, 172, 145, 100, 78, 71, 61, 58, 57, 35, 32, 18, 17, 12, -4, -30, -44, -53, -80, -94},
			{86, 64, 53, 53, 37, 25, 25, 22, 20, 5, -19, -19, -23, -25, -27, -33, -35, -59, -109, -134},
			{246, 183, 163, 122, 116, 116, 98, 90, 86, 72, 72, 64, 51, 42, 35, 18, -2, -16, -28, -38},
			{254, 209, 142, 96, 70, 29, 9, 5, 3, 3, -2, -6, -22, -29, -31, -35, -55, -66, -71, -77},
		},
		{ // a mean of +18
			{51, 49, 22, 19, 17, 8, 4, -1, -12, -14, -19, -32, -42, -45, -65, -67, -75, -82, -89, -105},
			{284, 224, 180, 95, 95, 89, 81, 70, 67, 57, 28, 25, 10, -6, -29, -45, -54, -55, -73, -74},
			{67, 53, 52, 32, 27, 18, 16, 16, 12, 6, -28, -37, -38, -48, -55, -68, -89, -90, -109, -135},
			{386, 298, 289, 210, 170, 163, 130, 109, 93, 16, 6, -1, -8, -13, -15, -19, -49, -160, -162, -174},
			{274, 191, 166, 117, 106, 98, 76, 59, 57, 56, 13, -4, -6, -46, -48, -79, -103, -117, -127, -196},
		},
		{ // a mean of +112
			{348, 301, 289, 153, 139, 133, 80, 76, 76, 68, 59, 57, 27, 25, 13, -20, -81, -84, -90, -248},
			{307, 264, 251, 235, 217, 206, 184, 156, 142, 120, 120, 116, 103, 81, 70, -1, -19, -31, -40, -42},
			{428, 368, 365, 294, 250, 247, 200, 127, 81, 48, 16, 7, -24, -52, -58, -69, -82, -155, -155, -233},
			{249, 210, 195, 179, 176, 175, 170, 169, 169, 150, 148, 142, 142, 137, 112, 89, 80, 40, -96, -103},
			{441, 352, 336, 328, 321, 306, 281, 263, 254, 231, 178, 87, 80, 69, 25, 0, -38, -48, -56, -126},
		},
		{ // a mean of +186
			{532, 507, 441, 425, 357, 335, 331, 290, 264, 262, 251, 219, 191, 188, 182, 149, 140, 119, 98, -36},
			{875, 626, 292, 253, 230, 219, 196, 167, 151, 114, 22, 1, -13, -45, -74, -108, -124, -151, -156, -174},
			{1006, 928, 895, 650, 563, 556, 506, 425, 417, 298, 293, 265, 233, 152, 143, 137, 101, 82, 55, 13},
			{379, 315, 243, 163, 93, 91, 62, 43, 6, 2, -13, -88, -89, -132, -172, -186, -208, -208, -328, -386},
		},
	} {
		for _, sigma := range []float64{SigmaBeforeData, 140} {
			score := func(keep int) float64 {
				var all totals
				for _, s := range bestOnly(now, keep, bot) {
					per, err := sessionTotals(s)
					if err != nil {
						t.Fatal(err)
					}
					all.add(per[entity{id: s.Challenger, bot: true}])
				}
				return all.score(ranking.Row{}, sigma, func(string) float64 { return all.mean() }).BB100
			}
			honest := score(20)
			for keep := range 20 {
				if got := score(keep); got > honest {
					t.Errorf("bot %d, sigma %g: the best %d of 20 give %+.1f, all 20 give %+.1f", i, sigma, keep, got, honest)
				}
			}
		}
	}
	// Through the standings: a session worth +20, +400 down to -360 by table.
	// The best table alone gave more than +180.
	var made [20]int64
	for i := range made {
		made[i] = int64(400 - 40*i)
	}
	for _, v := range []ranking.View{{}, {Bots: true}} {
		all := rowFor(t, testProject(t, bestOnly(now, 20, [][20]int64{made}), now), v, "Alice")
		one := rowFor(t, testProject(t, bestOnly(now, 1, [][20]int64{made}), now), v, "Alice")
		if math.Abs(all.BB100-20) > 1e-9 || one.BB100 >= 0 {
			t.Errorf("%s: all 20 tables give %g, the best alone %g", v.Who(), all.BB100, one.BB100)
		}
	}
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Before the standings hold SigmaRows rows, sigma is SigmaBeforeData; a
// bot with no table returned scores from a mean of 0.
func TestMissingTablesBeforeData(t *testing.T) {
	now := time.Now().UTC()
	one := played("one", now.Add(-2*time.Hour), now.Add(-2*time.Hour), 600, [6]int64{600, 0, 0, 0, 0, -600}) // Alice +1 bb/100
	gone := missingOnly("gone", "Alice", "a", now.Add(-time.Hour), 2)
	bob := missingOnly("bob", "Bob", "z", now.Add(-time.Hour), 3)
	out := testProject(t, []accounts.Session{one, gone, bob}, now)
	if got, want := rowFor(t, out, ranking.View{Bots: true}, "Alice"), (1-2*2*SigmaBeforeData)/3; math.Abs(got.BB100-want) > 1e-9 || got.Missing != 2 || got.Tables != 3 {
		t.Fatalf("Alice's bot: %+v; want %g", got, want)
	}
	got := rowFor(t, out, ranking.View{}, "Bob")
	if got.BB100 != -2*SigmaBeforeData || got.Missing != 3 || got.Tables != 3 || got.Hands != 0 || got.SE2 != nil || got.FinishPoints != 0 || got.Sessions != 1 {
		t.Fatalf("Bob, no table returned: %+v", got)
	}
	for _, r := range out.Rows(ranking.View{Bots: true}) {
		if r.Fingerprint == "z" {
			t.Fatalf("a bot not in the pool has a row: %+v", r)
		}
	}
}

// A session issued before missing tables scored (no ScoresMissing) gives
// the standings it gave before: its missing tables count for nothing, as
// if they were not there, and one with none returned is not read.
func TestMissingTablesOfASessionFromBeforeChangeNothing(t *testing.T) {
	now := time.Now().UTC()
	var with, without []accounts.Session
	for i := 0; i < 4; i++ {
		at := now.Add(-time.Duration(i+1) * time.Hour)
		s := played(fmt.Sprint(i), at, at, 600, [6]int64{int64(100 * i), -50, 25, 0, -75, 0})
		without = append(without, s)
		s.State = accounts.SessionAbandoned
		s.Tables = append(s.Tables, accounts.Table{N: 2, Hands: 600, Seats: s.Tables[0].Seats, Status: accounts.TableMissing,
			MissingReason: accounts.MissingAbandoned, MissingAt: at})
		with = append(with, s)
	}
	old := missingOnly("old", "Alice", "a", now, 5)
	old.ScoresMissing = false
	with = append(with, old)
	got, want := testProject(t, with, now), testProject(t, without, now)
	if !reflect.DeepEqual(got.views, want.views) || !got.ValidUntil.Equal(want.ValidUntil) {
		t.Fatalf("missing tables of sessions from before changed the standings:\n%+v\nwant\n%+v", got.views, want.views)
	}
}

func TestHeaderScores(t *testing.T) {
	now := time.Now().UTC()
	old := played("old", now.Add(-time.Hour), now.Add(-time.Minute), 100, [6]int64{600, 300, 0, -100, -300, -500})
	latest := played("latest", now.Add(-2*time.Hour), now, 200, [6]int64{-400, 200, 100, 50, 30, 20})
	latest.Challenger = "retired"
	latest.Tables[0].Seats[0], latest.Tables[0].Return.Rows[0].Fingerprint = "retired", "retired"
	latest.State, latest.ExpiresAt = accounts.SessionExpired, now
	latest.Tables = append(latest.Tables, accounts.Table{Status: accounts.TableMissing, Hands: 1, Return: old.Tables[0].Return})
	out := testProject(t, []accounts.Session{latest, old}, now)
	coach, ok := out.CoachScore("Alice")
	row := rowFor(t, out, ranking.View{}, "Alice")
	if !ok || coach != (Score{BB100: row.BB100, FinishPoints: row.FinishPoints}) || row.Hands != 300 || row.Sessions != 2 {
		t.Fatalf("coach score: %+v / board %+v", coach, row)
	}
	empty := accounts.Session{ID: "empty", Account: "Alice", Challenger: "empty-bot", State: accounts.SessionExpired, ExpiresAt: now.Add(time.Second)}
	out = testProject(t, []accounts.Session{latest, old, empty}, now.Add(time.Second))
	if got, _ := out.CoachScore("Alice"); got != coach {
		t.Fatalf("empty close changed public score: %+v", got)
	}
}

func TestHeaderScoresMissingTables(t *testing.T) {
	now := time.Now().UTC()
	old := played("old", now.Add(-time.Hour), now.Add(-time.Minute), 100, [6]int64{600, 300, 0, -100, -300, -500})
	last := missingOnly("missing", "Alice", "a", now, 2)
	alone := missingOnly("alone", "No returns", "z", now, 1)
	out := testProject(t, []accounts.Session{old, last, alone}, now)
	for _, id := range []string{"Alice", "No returns"} {
		row := rowFor(t, out, ranking.View{}, id)
		coach, ok := out.CoachScore(id)
		if !ok || coach != scorePair(row) || math.IsNaN(coach.BB100) || math.IsNaN(coach.FinishPoints) {
			t.Fatalf("%s: header %+v / board %+v", id, coach, row)
		}
	}
}

// The ± is 2 standard errors from the spread between the tables returned, none
// for too few of them; missing tables don't change it.
func TestThePlusMinusByTables(t *testing.T) {
	now := time.Now().UTC()
	for _, n := range []int{1, 2, 4, 5, 20} {
		for _, missing := range []int{0, 1} {
			s := played("s", now, now, 600, [6]int64{})
			s.Tables, s.Returned, s.ScoresMissing, s.State = nil, n, true, accounts.SessionDone
			var rates []float64
			var sum float64
			for i := range n {
				chips := int64(i*i%7-3) * 60_000
				one := played("s", now, now, 600, [6]int64{chips, -chips}).Tables[0]
				one.N = i + 1
				s.Tables = append(s.Tables, one)
				rates = append(rates, float64(chips)/600) // a 100-chip big blind
				sum += float64(chips) / 600
			}
			if missing > 0 {
				s.State = accounts.SessionAbandoned
				s.Tables = append(s.Tables, accounts.Table{N: n + 1, Status: accounts.TableMissing, MissingAt: now})
			}
			var squares float64
			for _, x := range rates {
				squares += (x - sum/float64(n)) * (x - sum/float64(n))
			}
			for _, bots := range []bool{false, true} {
				got := rowFor(t, testProject(t, []accounts.Session{s}, now), ranking.View{Bots: bots}, "Alice").SE2
				if n < 5 {
					if got != nil {
						t.Errorf("%d tables: ± %g", n, *got)
					}
					continue
				}
				if want := 2 * math.Sqrt(squares/float64(n-1)/float64(n)); got == nil || math.Abs(*got-want) > 1e-9*want {
					t.Errorf("%d tables, %d missing: ± %v, want %g", n, missing, got, want)
				}
			}
		}
	}
}

// The same sessions give the same scores to the last bit, whatever order the
// bots come in.
func TestSigmaIsTheSameEveryTime(t *testing.T) {
	bots := map[string]totals{}
	for i := range 40 {
		x := float64(i + 1)
		bots[fmt.Sprint("bot", i)] = totals{rows: 10 + i, sum: 7 / x, sq: 1e5 * x / 3}
	}
	want := pooledSigma(bots)
	for range 100 {
		if got := pooledSigma(bots); got != want {
			t.Fatalf("%v, then %v", want, got)
		}
	}
}
