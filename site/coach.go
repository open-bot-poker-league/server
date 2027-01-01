// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package site

import (
	"net/http"
	"net/url"

	"github.com/open-bot-poker-league/botpoker/internal/ranking"
	"github.com/open-bot-poker-league/botpoker/server/boards"
)

// CoachPath is the public, stable URL of a coach profile.
func CoachPath(id string) string { return "/coaches/" + url.PathEscape(id) }

type coachData struct {
	Name, Title, BoardsHref string
	View                    ranking.View
	Segments                []boardSegment
	Score                   *ranking.Row
	Roster                  []boards.ProfileBot
	HasScore                bool
	Old                     string // as ServeBoard's
}

// ServeCoach uses the same page shell and private headers as the boards.
func (s *Site) ServeCoach(w http.ResponseWriter, r *http.Request, name string, v ranking.View, row *ranking.Row, roster []boards.ProfileBot, hasScore bool, old string, header HeaderFunc) {
	v.Bots = false
	s.servePage(w, r, pageData{Title: name, Here: r.URL.Path, Layout: "board-page coach-page", Nav: s.nav, Coach: &coachData{
		Name: name, Title: boardTitle(v), BoardsHref: "/boards/?" + v.Query(), View: v, Segments: scoreSegments(v), Score: row, Roster: roster, HasScore: hasScore, Old: old,
	}}, header)
}
