// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"context"
	"encoding/hex"
	"errors"
	"net/http"

	"github.com/open-bot-poker-league/botpoker/server/accounts"
	"github.com/open-bot-poker-league/botpoker/server/boards"
	"github.com/open-bot-poker-league/botpoker/server/serverlog"
	"github.com/open-bot-poker-league/botpoker/server/site"
)

func (s *server) coachPage(w http.ResponseWriter, r *http.Request) {
	site.PrivatePage(w.Header())
	id := r.PathValue("id")
	if _, err := hex.DecodeString(id); len(id) != 16 || err != nil {
		http.NotFound(w, r)
		return
	}
	v, invalid := standingsView(r)
	if invalid != nil {
		logRefusal(r, invalid)
		http.Error(w, invalid.msg, invalid.status)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), boards.RefreshLimit)
	defer cancel()
	a, err := s.accounts.AccountByID(ctx, id)
	if errors.Is(err, accounts.ErrAccountNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		coachUnavailable(w, r, err)
		return
	}
	bots, err := s.accounts.Bots(ctx, id)
	if err != nil {
		coachUnavailable(w, r, err)
		return
	}
	snap, failure := s.standingsSnapshot(ctx)
	if failure != nil {
		logRefusal(r, failure)
		http.Error(w, failure.msg, failure.status)
		return
	}
	row, roster := snap.Profile(v, id, bots)
	_, scored := snap.CoachScore(id)
	s.site.ServeCoach(w, r, a.Coach, v, row, roster, scored, s.old(snap), s.pageHeader)
}

func coachUnavailable(w http.ResponseWriter, r *http.Request, err error) {
	serverlog.Failed(r, err)
	http.Error(w, "coach profile is unavailable; try again shortly", http.StatusServiceUnavailable)
}
