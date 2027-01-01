// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"context"
	"net/http"
	"time"

	"github.com/open-bot-poker-league/botpoker/server/boards"
	"github.com/open-bot-poker-league/botpoker/server/loginweb"
	"github.com/open-bot-poker-league/botpoker/server/site"
)

const headerBudget = 1500 * time.Millisecond

func (s *server) pageHeader(w http.ResponseWriter, r *http.Request) site.Header {
	deadline := time.Now().Add(headerBudget)
	visitor := s.web.Visitor(r, deadline)
	visitor.WriteCookie(w)
	return s.headerFor(r, visitor, deadline)
}

// headerFor is the page header for visitor, whose cookie the caller has
// written: its widget is read by deadline.
func (s *server) headerFor(r *http.Request, visitor loginweb.Visitor, deadline time.Time) site.Header {
	switch visitor.State {
	case loginweb.Unavailable:
		return site.Header{Unavailable: true}
	case loginweb.SignedIn:
		h := site.Header{Coach: visitor.Account.Coach, CoachHref: site.CoachPath(visitor.Account.ID)}
		ctx, cancel := context.WithDeadline(r.Context(), deadline)
		defer cancel()
		if ctx.Err() == nil {
			// In particular, a local store lock can outlast the request's context.
			// The worker owns no response writer and can finish after the page.
			done := make(chan site.HeaderWidget, 1)
			go func() { done <- s.latestSession(ctx, visitor.Account.ID) }()
			select {
			case h.Latest = <-done:
				return h
			case <-ctx.Done():
			}
		}
		h.Latest.Unavailable = true
		return h
	default:
		if s.web.Enabled() {
			return site.Header{SignIn: s.origin + "/signin"}
		}
		return site.Header{}
	}
}

// latestSession is the newest closed session that one of account's bots played
// in, with the numbers that the session's page has.
func (s *server) latestSession(ctx context.Context, account string) site.HeaderWidget {
	snap, err := s.boardCache.Get(ctx, s.clock, s.accounts)
	if err != nil {
		return site.HeaderWidget{Unavailable: true}
	}
	list := snap.CoachSessions(account)
	if len(list) == 0 {
		return site.HeaderWidget{}
	}
	newest := list[0]
	fp := newest.Bots[newest.N]
	bot, ok := snap.Playing(fp)
	if !ok { // retired: its record keeps its name
		if bot, err = s.accounts.Bot(ctx, fp); err != nil {
			return site.HeaderWidget{Unavailable: true}
		}
	}
	out := site.HeaderWidget{Bot: bot.Name, Session: newest.ID, Chair: newest.N, Fingerprint: fp}
	if r := newest.Result(); r.Tables > 0 {
		out.Score = &boards.Score{BB100: r.BB100, FinishPoints: r.FinishPoints}
	}
	return out
}
