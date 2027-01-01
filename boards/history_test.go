// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package boards

import (
	"context"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/ranking"
	"github.com/open-bot-poker-league/botpoker/server/accounts"
)

// league is n sessions, an hour apart, the newest last: "a", Alice's, plays
// them all as challenger, tables at a time, some of them missing. In every
// third bot "b" of Team's sits as a defender, else its "b2" does.
func leagueOf(n, tables int, start time.Time) (out []accounts.Session) {
	r := rand.New(rand.NewPCG(1, 2))
	for i := range n {
		at := start.Add(time.Duration(i) * time.Hour)
		b := "b2"
		if i%3 == 0 {
			b = "b"
		}
		s := accounts.Session{ID: fmt.Sprintf("s%02d", i), CreatedAt: at, Account: "Alice", Challenger: "a", State: accounts.SessionAbandoned, ScoresMissing: true,
			Defenders: []string{b, "c", "d", "e", "f"}, DefenderAccounts: []string{"Team", "Carol", "Team", "Eve", "Fred"}}
		for n := range tables {
			t := accounts.Table{N: n + 1, Hands: 600, Status: accounts.TableMissing, MissingAt: at.Add(time.Minute)}
			t.Seats = append([]string{"a"}, s.Defenders...)
			r.Shuffle(5, func(i, j int) { t.Seats[i+1], t.Seats[j+1] = t.Seats[j+1], t.Seats[i+1] })
			if n < tables-i%2 {
				t.Status, t.MissingAt = accounts.TableReturned, time.Time{}
				t.Return = &accounts.Return{At: at.Add(time.Minute), Body: "body", BodySHA: "sha"}
				sum := int64(0)
				for c, fp := range t.Seats {
					x := int64(r.IntN(200_001) - 100_000)
					if c == 5 {
						x = -sum
					}
					sum += x
					t.Return.Rows = append(t.Return.Rows, accounts.Row{Fingerprint: fp, Chips: x, BotHands: 600})
				}
				s.Returned++
			}
			s.Tables = append(s.Tables, t)
		}
		if s.Returned == tables { // a session done has no missing table
			s.State = accounts.SessionDone
		}
		out = append(out, s)
	}
	return out
}

func projectAll(t *testing.T, sessions []accounts.Session, now time.Time) Snapshot {
	t.Helper()
	active := map[string]accounts.Bot{}
	for _, fp := range []string{"a", "b", "b2", "c", "d", "e", "f"} {
		active[fp] = accounts.Bot{Fingerprint: fp, Name: fp, Active: true}
	}
	out, err := project(context.Background(), sessions, active, now, func(id string) (string, error) { return id, nil })
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// The last point of a bot's band is exactly its row on the board, and each
// point is what the board said when no later session had been played.
func TestTheBandIsTheBoards(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	all := leagueOf(60, 6, start)
	now := start.Add(60 * time.Hour)
	snap := projectAll(t, all, now)
	board := func(s Snapshot, bot string) ranking.Row {
		for _, r := range s.Rows(ranking.View{Bots: true}) {
			if r.Fingerprint == bot {
				return r
			}
		}
		t.Fatalf("%s isn't on the board", bot)
		return ranking.Row{}
	}
	scores := func(r ranking.Row) ranking.Row {
		r.Rank, r.CoachID, r.Coach, r.Bot, r.Version, r.Fingerprint = 0, "", "", "", "", ""
		return r
	}
	for _, bot := range []string{"a", "b", "c"} {
		band := snap.Band(bot)
		if want := map[string]int{"a": 25, "b": 20, "c": 25}[bot]; len(band) != want {
			t.Fatalf("%s: %d points, want %d", bot, len(band), want)
		}
		if n := band[len(band)-1].Session; n != map[string]int{"a": 60, "b": 20, "c": 60}[bot] {
			t.Errorf("%s: the last is session %d", bot, n)
		}
		if got, want := band[len(band)-1].Row, scores(board(snap, bot)); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: the last point is %+v and its row %+v", bot, got, want)
		}
	}
	// 40 sessions in: Sigma was another then, so compare a defender's, which
	// no missing table counts against.
	then := projectAll(t, all[:40], now)
	at := snap.Band("c")[len(snap.Band("c"))-21]
	if want := scores(board(then, "c")); !reflect.DeepEqual(at.Row, want) || at.Session != 40 {
		t.Errorf("after 40 sessions: %+v after %d, want %+v", at.Row, at.Session, want)
	}
}

func TestSessionLists(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	all := leagueOf(60, 3, start)
	snap := projectAll(t, all, start.Add(60*time.Hour))
	mine := snap.CoachSessions("Alice")
	if len(mine) != Recent || mine[0].ID != "s59" || mine[24].ID != "s35" || mine[0].N != 0 {
		t.Fatalf("Alice's: %d, first %+v", len(mine), mine[0])
	}
	// Two of Team's bots sit in each: a line for each.
	team := snap.CoachSessions("Team")
	if len(team) != Recent || team[0].ID != "s59" || team[1].ID != "s59" || team[0].N == team[1].N || team[2].ID != "s58" {
		t.Fatalf("Team's: %d, %v %v %v", len(team), team[0], team[1], team[2])
	}
	b := snap.BotSessions("b")
	if len(b) != 20 || b[0].ID != "s57" || b[0].Bots[b[0].N] != "b" {
		t.Fatalf("b's: %d, %+v", len(b), b[0])
	}
	if x := snap.CoachSessions("Nobody"); x != nil {
		t.Fatalf("nobody's: %v", x)
	}
	for _, s := range mine {
		var chips, tables int64
		for _, r := range s.Results {
			chips += r.Chips
			tables += int64(r.Tables)
		}
		if chips != 0 || tables != int64(6*len(s.Tables)) || s.Missing() != 3-len(s.Tables) {
			t.Fatalf("%s: %d chips over %d tables, %d missing", s.ID, chips, tables, s.Missing())
		}
	}
	row := snap.Rows(ranking.View{Bots: true})
	hands := int64(0)
	for _, s := range snap.BotSessions("a") {
		hands += int64(s.Result().Hands)
	}
	for _, r := range row {
		if r.Fingerprint == "a" && (r.Hands != hands || snap.Rank("a") != r.Rank) {
			t.Fatalf("a's sessions have %d hands and its row %+v", hands, r)
		}
	}
}

// Anybody may see a bot's newest session, from its side, while the bot is in
// the top 10 of a board of bots.
func TestPublicSessions(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	var all []accounts.Session
	active := map[string]accounts.Bot{}
	for i := range 12 { // the bots x00 to x11, each a session, each better than the next
		s := leagueOf(1, 1, start.Add(time.Duration(i)*time.Hour))[0]
		name := fmt.Sprintf("x%02d", i)
		s.ID, s.Challenger, s.Tables[0].Seats[0] = "of-"+name, name, name
		rows := s.Tables[0].Return.Rows
		rows[0].Fingerprint = name
		for c := range rows {
			rows[c].Chips = int64(100 * (12 - i))
			if c > 0 {
				rows[c].Chips = int64(-20 * (12 - i))
			}
		}
		active[name] = accounts.Bot{Fingerprint: name, Name: name}
		all = append(all, s)
	}
	again := all[2]
	again.ID, again.CreatedAt = "x02-again", start.Add(20*time.Hour)
	all = append(all, again)
	at := func(now time.Time) Snapshot {
		out, err := project(context.Background(), all, active, now, func(id string) (string, error) { return id, nil })
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	snap := at(start.Add(30 * time.Hour))
	for _, c := range []struct {
		id, bot string
		want    bool
	}{
		{"of-x00", "x00", true}, {"of-x09", "x09", true},
		{"of-x11", "x11", true},    // tenth or better by Finish Points: all tie, and the hands and the name decide
		{"of-x02", "x02", false},   // not its newest
		{"x02-again", "x02", true}, // its newest
		{"of-x00", "x01", false}, {"of-x00", "b2", false}, {"of-x00", "c", false}, {"nosuch", "x00", false}, {"of-x00", "", false},
	} {
		if c.bot == "x11" {
			v := ranking.View{Bots: true, Finish: true}
			c.want = slices.ContainsFunc(snap.Rows(v)[:LinkedPlaces], func(r ranking.Row) bool { return r.Fingerprint == "x11" })
		}
		if got := snap.Public(c.id, c.bot); got != c.want {
			t.Errorf("Public(%s, %s) = %v", c.id, c.bot, got)
		}
	}
	if _, ok := snap.Linked(ranking.View{}, "x00"); ok {
		t.Error("a board of coaches links to a session")
	}
	if _, ok := snap.Linked(ranking.View{Bots: true}, "x10"); ok {
		t.Error("the eleventh place has a link")
	}
	delete(active, "x00") // retired
	if snap := at(start.Add(31 * time.Hour)); snap.Public("of-x00", "x00") {
		t.Error("a retired bot's session is public")
	}
}

func TestSessionOfADamagedRecord(t *testing.T) {
	good := leagueOf(1, 2, time.Now())[0]
	if _, err := SessionOf(good); err != nil {
		t.Fatal(err)
	}
	for name, spoil := range map[string]func(*accounts.Session){
		"four defenders":  func(s *accounts.Session) { s.Defenders = s.Defenders[:4] },
		"no owners":       func(s *accounts.Session) { s.DefenderAccounts = nil },
		"no return":       func(s *accounts.Session) { s.Tables[0].Return = nil },
		"another's row":   func(s *accounts.Session) { s.Tables[0].Return.Rows[1].Fingerprint = "z" },
		"a bot twice":     func(s *accounts.Session) { s.Tables[0].Seats[1] = s.Tables[0].Seats[2] },
		"a bot not in it": func(s *accounts.Session) { s.Tables[0].Seats[1] = "z"; s.Tables[0].Return.Rows[1].Fingerprint = "z" },
	} {
		s := leagueOf(1, 2, time.Now())[0]
		spoil(&s)
		if out, err := SessionOf(s); err == nil {
			t.Errorf("%s: %+v", name, out)
		}
	}
}
