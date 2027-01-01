// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package boards

import (
	"testing"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/ranking"
	"github.com/open-bot-poker-league/botpoker/server/accounts"
)

func TestProfileRanksOnlyScoredActiveBots(t *testing.T) {
	results := func(chips, units int64) totals {
		return totals{chips: chips, hands: 100, units: units * ranking.FinishScale, rows: 1, sessions: 1}
	}
	s := Snapshot{botScores: map[string]windows{
		"fast":    {recent: results(800, 2), week: results(100, 2)},
		"finish":  {recent: results(200, 10)},
		"retired": {recent: results(900, 10), week: results(900, 10)},
	}}
	roster := []accounts.Bot{{Account: "a", Fingerprint: "retired"}, {Account: "a", Fingerprint: "new", Active: true}, {Account: "a", Fingerprint: "fast", Active: true}, {Account: "a", Fingerprint: "finish", Active: true}}
	for _, c := range []struct {
		v             ranking.View
		first, second string
		ranks         int
	}{
		{ranking.View{}, "fast", "finish", 2},
		{ranking.View{Finish: true}, "finish", "fast", 2},
		{ranking.View{Weekly: true}, "fast", "new", 1},
	} {
		_, rows := s.Profile(c.v, "a", roster)
		if len(rows) != 4 || rows[0].Bot.Fingerprint != c.first || rows[1].Bot.Fingerprint != c.second || rows[3].Bot.Fingerprint != "retired" || rows[3].Result == nil || rows[3].Result.Rank != 0 {
			t.Fatalf("%+v: wrong roster %+v", c.v, rows)
		}
		for i, r := range rows[:3] {
			if i < c.ranks && (r.Result == nil || r.Result.Rank != i+1) || i >= c.ranks && r.Result != nil {
				t.Fatalf("%+v row %d: %+v", c.v, i, r)
			}
		}
	}
}

func TestProfileScoresMissingTables(t *testing.T) {
	now := time.Now().UTC()
	playedA := played("returned", now.Add(-time.Hour), now.Add(-time.Minute), 100, [6]int64{600, 300, 0, -100, -300, -500})
	missingA := missingOnly("missing-a", "Alice", "a", now, 1)
	missingB := missingOnly("missing-b", "Alice", "b2", now, 1)
	snap := testProject(t, []accounts.Session{playedA, missingA, missingB}, now)
	roster := []accounts.Bot{{Account: "Alice", Fingerprint: "a", Active: true}, {Account: "Alice", Fingerprint: "b2"}}
	for _, weekly := range []bool{false, true} {
		for _, finish := range []bool{false, true} {
			v := ranking.View{Weekly: weekly, Finish: finish}
			coach, bots := snap.Profile(v, "Alice", roster)
			want := Score{(6 - 2*SigmaBeforeData - 2*SigmaBeforeData) / 3, 10.0 / 3}
			if coach == nil || scorePair(*coach) != want || scorePair(*coach) != scorePair(rowFor(t, snap, v, "Alice")) {
				t.Fatalf("%+v: coach %+v want %+v", v, coach, want)
			}
			if len(bots) != 2 || bots[0].Result == nil || bots[1].Result == nil || scorePair(*bots[0].Result) != (Score{3 - SigmaBeforeData, 5}) || scorePair(*bots[1].Result) != (Score{-2 * SigmaBeforeData, 0}) || bots[1].Result.Rank != 0 {
				t.Fatalf("%+v: roster %+v", v, bots)
			}
		}
	}
}
