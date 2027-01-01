// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/ranking"
	"github.com/open-bot-poker-league/botpoker/server/boards"
	"github.com/open-bot-poker-league/botpoker/server/site"
)

func standingsView(r *http.Request) (ranking.View, *refusal) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return ranking.View{}, &refusal{status: http.StatusBadRequest, msg: "invalid standings query", reason: "invalid standings query"}
	}
	view, err := ranking.ParseView(q)
	if err != nil {
		return view, &refusal{status: http.StatusBadRequest, msg: err.Error(), reason: "invalid standings view"}
	}
	return view, nil
}

func (s *server) standings(r *http.Request) (ranking.View, boards.Snapshot, *refusal) {
	view, err := standingsView(r)
	if err != nil {
		return view, boards.Snapshot{}, err
	}
	snap, failure := s.standingsSnapshot(r.Context())
	return view, snap, failure
}

func (s *server) standingsSnapshot(ctx context.Context) (boards.Snapshot, *refusal) {
	// Bound how long this request waits, independently of the shared refresh.
	ctx, cancel := context.WithTimeout(ctx, boards.RefreshLimit)
	defer cancel()
	snap, err := s.boardCache.Get(ctx, s.clock, s.accounts)
	if err != nil {
		return snap, &refusal{status: http.StatusServiceUnavailable, msg: "standings are unavailable; try again shortly", cause: fmt.Errorf("reading standings: %w", err)}
	}
	return snap, nil
}

func (s *server) boardAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	v, snap, err := s.standings(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, snap.Answer(v))
}

func (s *server) boardPage(w http.ResponseWriter, r *http.Request) {
	site.PrivatePage(w.Header())
	v, snap, err := s.standings(r)
	if err != nil {
		logRefusal(r, err)
		http.Error(w, err.msg, err.status)
		return
	}
	s.site.ServeBoard(w, r, v, snap.Rows(v), sessionLinks(snap, v), oldFrom(snap.Old, s.clock()), s.pageHeader)
}

// oldFrom is the time old as the boards give it, with the date if that isn't
// now's; "" for the zero time.
func oldFrom(old, now time.Time) string {
	if old.IsZero() {
		return ""
	}
	old, now = old.UTC(), now.UTC()
	if old.Format(time.DateOnly) != now.Format(time.DateOnly) {
		return old.Format("15:04 UTC on Jan 2, 2006")
	}
	return old.Format("15:04 UTC")
}

// sessionLinks are the addresses of the sessions that view v of the boards
// links to, by their bots' fingerprints: anybody may open them.
func sessionLinks(snap boards.Snapshot, v ranking.View) map[string]string {
	out := map[string]string{}
	for _, r := range snap.Rows(v) {
		if t, ok := snap.Linked(v, r.Fingerprint); ok {
			out[r.Fingerprint] = site.SessionPath(t.ID, t.N)
		}
	}
	return out
}
