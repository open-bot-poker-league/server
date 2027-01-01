// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package boards

import (
	"cmp"
	"slices"

	"github.com/open-bot-poker-league/botpoker/internal/ranking"
	"github.com/open-bot-poker-league/botpoker/server/accounts"
)

// ProfileBot has a score only when this version has results in the selected window.
type ProfileBot struct {
	Bot    accounts.Bot
	Result *ranking.Row
}

// Profile uses the exact coach-board row and ranks scored active bots among
// this coach's bots. Unscored active versions and all retired versions follow.
func (s Snapshot) Profile(v ranking.View, id string, bots []accounts.Bot) (coach *ranking.Row, roster []ProfileBot) {
	v.Bots = false
	for _, row := range s.Rows(v) {
		if row.CoachID == id {
			coach = &row
			break
		}
	}
	v.Bots = true
	for _, b := range bots {
		if b.Account != id {
			continue
		}
		w := s.botScores[b.Fingerprint]
		t := w.recent
		if v.Weekly {
			t = w.week
		}
		item := ProfileBot{Bot: b}
		if t.sessions > 0 {
			row := s.score(t, ranking.Row{Bot: b.Name, Fingerprint: b.Fingerprint}, v.Weekly)
			item.Result = &row
		}
		roster = append(roster, item)
	}
	group := func(b ProfileBot) int {
		if !b.Bot.Active {
			return 2
		}
		if b.Result == nil {
			return 1
		}
		return 0
	}
	slices.SortStableFunc(roster, func(a, b ProfileBot) int {
		if c := cmp.Compare(group(a), group(b)); c != 0 {
			return c
		}
		if group(a) == 0 {
			return compareRows(v, *a.Result, *b.Result)
		}
		return 0 // Keep publication order for unranked versions.
	})
	for i, b := range roster {
		if group(b) != 0 {
			break
		}
		b.Result.Rank = i + 1
	}
	return coach, roster
}

func compareRows(v ranking.View, a, b ranking.Row) int {
	x, y := a.BB100, b.BB100
	if v.Finish {
		x, y = a.FinishPoints, b.FinishPoints
	}
	if c := cmp.Compare(y, x); c != 0 {
		return c
	}
	if c := cmp.Compare(b.Hands, a.Hands); c != 0 {
		return c
	}
	if v.Bots {
		if c := cmp.Compare(a.Bot, b.Bot); c != 0 {
			return c
		}
		return cmp.Compare(a.Fingerprint, b.Fingerprint)
	}
	if c := cmp.Compare(a.Coach, b.Coach); c != 0 {
		return c
	}
	return cmp.Compare(a.CoachID, b.CoachID)
}
