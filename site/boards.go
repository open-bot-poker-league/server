// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package site

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/open-bot-poker-league/botpoker/internal/ranking"
)

type boardChoice struct {
	Label, Href string
	Active      bool
}
type boardSegment struct {
	Label   string
	Choices [2]boardChoice
}
type boardData struct {
	View         ranking.View
	Title, Query string
	Segments     []boardSegment
	Rows         []ranking.Row
	Newest       map[string]string
	Old          string
}

func boardSegmentFor(label, left, right string, active, alternate ranking.View, second bool) boardSegment {
	a := boardChoice{Label: left, Href: "?" + active.Query(), Active: true}
	b := boardChoice{Label: right, Href: "?" + alternate.Query()}
	if second {
		a.Label, b.Label = b.Label, a.Label
		a, b = b, a
	}
	return boardSegment{label, [2]boardChoice{a, b}}
}

func boardCount(n int64) string {
	raw := strconv.FormatInt(n, 10)
	var b strings.Builder
	for i, c := range raw {
		if i > 0 && (len(raw)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	return b.String()
}

func scoreSegments(v ranking.View) []boardSegment {
	return []boardSegment{
		boardSegmentFor("What", "bb/100", "Finish Points", v, ranking.View{Bots: v.Bots, Finish: !v.Finish, Weekly: v.Weekly}, v.Finish),
		boardSegmentFor("When", "Last 25 sessions", "Last 7 days", v, ranking.View{Bots: v.Bots, Finish: v.Finish, Weekly: !v.Weekly}, v.Weekly),
	}
}

// ServeBoard renders an already ranked view inside the shared site frame.
// sessions has, by a bot's fingerprint, the address of its newest closed
// session, for the bots whose rows link to one. old is what the page
// says if the scores can't be updated (ranking.OldScores), "" if they are
// current.
func (s *Site) ServeBoard(w http.ResponseWriter, r *http.Request, v ranking.View, rows []ranking.Row, sessions map[string]string, old string, header HeaderFunc) {
	variants := append([]boardSegment{
		boardSegmentFor("Who", "Coaches", "Bots", v, ranking.View{Bots: !v.Bots, Finish: v.Finish, Weekly: v.Weekly}, v.Bots),
	}, scoreSegments(v)...)
	s.servePage(w, r, pageData{Title: "Leaderboards", Here: "/boards/", Layout: "board-page", Nav: s.nav, Board: &boardData{
		View: v, Rows: rows, Newest: sessions, Title: boardTitle(v), Query: v.Query(), Segments: variants, Old: old,
	}}, header)
}

func boardTitle(v ranking.View) string {
	who, what, when := "Coaches", "bb/100", "Last 25 sessions"
	if v.Bots {
		who = "Bots"
	}
	if v.Finish {
		what = "Finish Points"
	}
	if v.Weekly {
		when = "Last 7 days"
	}
	return who + " · " + what + " · " + strings.ToLower(when)
}
