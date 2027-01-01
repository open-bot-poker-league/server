// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/figures"
	"github.com/open-bot-poker-league/botpoker/internal/fingerprint"
	"github.com/open-bot-poker-league/botpoker/internal/limits"
	"github.com/open-bot-poker-league/botpoker/internal/ranking"
	"github.com/open-bot-poker-league/botpoker/internal/scores/spots"
	"github.com/open-bot-poker-league/botpoker/server/accounts"
	"github.com/open-bot-poker-league/botpoker/server/boards"
	"github.com/open-bot-poker-league/botpoker/server/loginweb"
	"github.com/open-bot-poker-league/botpoker/server/serverlog"
	"github.com/open-bot-poker-league/botpoker/server/site"
)

// The pages about a coach's own bots: My Sessions (GET /sessions), a session
// (GET /sessions/{id}), My Bots (GET /bots) and a bot (GET /bots/{fp}).
//
// Who may open a session's page: the coaches of its six bots, once it has
// closed; and anybody, from the side of a bot in the top 10 of the leaderboards
// whose newest session it is. A bot's page is its own coach's. To everybody
// else the page is not found, in the same words as one that was never there, and
// no failure may tell them more: who may see it is settled before any other read.

// pageLimit is how long a page may take to put together: one that needs many
// sessions for the first time keeps what it has done, so the next try is short.
const pageLimit = 20 * time.Second

// errNoPage is that there is no such page for this visitor.
var errNoPage = errors.New("no such page for this visitor")

// coachPageFunc makes a page for visitor and gives what writes it. Its error is
// errNoPage or a failure.
type coachPageFunc func(w http.ResponseWriter, r *http.Request, visitor loginweb.Visitor) (write func(site.HeaderFunc), err error)

// forCoach serves a page of a coach's own: a visitor not signed in is sent to
// sign in.
func (s *server) forCoach(page coachPageFunc) http.HandlerFunc { return s.pageFor(page, false) }

// pageFor serves page to a signed-in visitor, and to any other if anybody.
func (s *server) pageFor(page coachPageFunc, anybody bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		site.PrivatePage(w.Header())
		if s.origin != "" && !strings.EqualFold(r.Host, s.originHost()) {
			// Only there does the browser send the sign-in cookie.
			http.Redirect(w, r, s.origin+r.URL.RequestURI(), http.StatusSeeOther)
			return
		}
		deadline := time.Now().Add(headerBudget)
		visitor := s.web.Visitor(r, deadline)
		visitor.WriteCookie(w)
		header := func(_ http.ResponseWriter, r *http.Request) site.Header {
			return s.headerFor(r, visitor, time.Now().Add(headerBudget))
		}
		switch {
		case visitor.State == loginweb.Unavailable:
			http.Error(w, "this page is unavailable; try again shortly", http.StatusServiceUnavailable)
			return
		case visitor.State != loginweb.SignedIn && !anybody:
			if s.web.Enabled() {
				http.Redirect(w, r, s.origin+"/signin", http.StatusSeeOther)
				return
			}
			s.site.ServeNotFound(w, r, header)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), pageLimit)
		defer cancel()
		write, err := page(w, r.WithContext(ctx), visitor)
		if errors.Is(err, errNoPage) {
			s.site.ServeNotFound(w, r, header)
			return
		}
		if err != nil {
			var ref *refusal
			if errors.As(err, &ref) {
				logRefusal(r, ref)
			} else {
				serverlog.Failed(r, err)
			}
			http.Error(w, "this page is unavailable; try again shortly", http.StatusServiceUnavailable)
			return
		}
		write(header)
	}
}

// snapshot is standingsSnapshot with a plain error.
func (s *server) snapshot(ctx context.Context) (boards.Snapshot, error) {
	snap, failure := s.standingsSnapshot(ctx)
	if failure != nil {
		return snap, failure
	}
	return snap, nil
}

// sessionPage is GET /sessions/{id}: ?bot=N is the bot it is seen from, by its
// number in the session, and ?table=T one table.
func (s *server) sessionPage(w http.ResponseWriter, r *http.Request, visitor loginweb.Visitor) (func(site.HeaderFunc), error) {
	ctx := r.Context()
	id := r.PathValue("id")
	if _, err := hex.DecodeString(id); len(id) != 32 || err != nil {
		return nil, errNoPage
	}
	bot, err := number(r, "bot", 0, boards.Bots-1)
	if err != nil {
		return nil, err
	}
	table, err := number(r, "table", 1, limits.SessionTables)
	if err != nil {
		return nil, err
	}
	account := "" // the visitor's
	if visitor.State == loginweb.SignedIn {
		account = visitor.Account.ID
	}
	// The boards come first: if they fail, they fail for every id.
	snap, err := s.snapshot(ctx)
	if err != nil {
		return nil, err
	}
	stored, err := s.accounts.Session(ctx, id)
	if errors.Is(err, accounts.ErrNoSession) {
		return nil, errNoPage
	}
	if err != nil {
		may := false
		if known := snap.Session(id); known != nil {
			_, _, _, may = sideOf(snap, known, account, bot, table)
		}
		return nil, unreadable(err, may, serverlog.Session(id))
	}
	if stored.State == accounts.SessionOpen {
		if account != stored.Account && !slices.Contains(stored.DefenderAccounts, account) || s.clock().Before(stored.ExpiresAt) {
			return nil, errNoPage
		}
		if stored, err = s.started(ctx, stored.Account, id); err != nil { // which settles it
			return nil, err
		}
		if stored.State == accounts.SessionOpen {
			return nil, errNoPage
		}
	}
	ss, err := boards.SessionOf(stored)
	if err != nil { // the lists leave it out too
		serverlog.Problem(slog.LevelWarn, "pages: a session can't be shown", err, serverlog.Session(id))
		return nil, errNoPage
	}

	me, bot, at, ok := sideOf(snap, ss, account, bot, table)
	if !ok {
		return nil, errNoPage
	}
	p, err := s.sessionData(ctx, snap, ss, me, bot, at)
	if err != nil {
		return nil, err
	}
	return func(h site.HeaderFunc) { s.site.ServeSession(w, r, p, h) }, nil
}

// sideOf is the side of ss that a visitor with that account ("" for none) sees
// from its bot bot (below 0: not named) at that table (0: all of them): me is
// account if one of the six is theirs, n the bot's number and at the table's
// place in ss.Tables, or -1. Without ok, they may not see it or it isn't there.
func sideOf(snap boards.Snapshot, ss *boards.Session, account string, bot, table int) (me string, n, at int, ok bool) {
	if account != "" && slices.Contains(ss.Accounts[:], account) {
		me = account
	}
	may := func(n int) bool { return me != "" || snap.Public(ss.ID, ss.Bots[n]) }
	n = bot
	if n < 0 { // the first of theirs, or that anybody may see
		n = slices.IndexFunc(ss.Bots[:], func(fp string) bool {
			i := ss.Number(fp)
			return may(i) && (me == "" || ss.Accounts[i] == me)
		})
	}
	if n < 0 || !may(n) {
		return "", 0, 0, false
	}
	at = -1
	if table > 0 {
		at = slices.IndexFunc(ss.Tables, func(t boards.Table) bool { return t.N == table })
	}
	return me, n, at, table < 1 || at >= 0
}

// unreadable is the error of a page whose record can't be read, for err. Only
// those who may see the page, as far as the boards know, are told that it
// failed: a record that is damaged would tell anybody else that it is there.
func unreadable(err error, may bool, what serverlog.Field) error {
	if may {
		return err
	}
	serverlog.Problem(slog.LevelError, "pages: reading a record", err, what)
	return errNoPage
}

// number is r's query value name, from least to most, or least-1 for none.
func number(r *http.Request, name string, least, most int) (int, error) {
	q := r.URL.Query()
	if !q.Has(name) {
		return least - 1, nil
	}
	n, err := strconv.Atoi(q.Get(name))
	if err != nil || n < least || n > most || len(q[name]) > 1 {
		return 0, errNoPage
	}
	return n, nil
}

// sessionData is ss seen from its bot n, at ss.Tables[at], or over all its
// tables if at is -1. me is the account of a visitor who had a bot in it, ""
// for anybody.
func (s *server) sessionData(ctx context.Context, snap boards.Snapshot, ss *boards.Session, me string, n, at int) (site.SessionPage, error) {
	names, err := s.namesOf(ctx, snap, ss.Bots[:])
	if err != nil {
		return site.SessionPage{}, err
	}
	by, err := s.coachOf(ctx, ss.Coach, me)
	if err != nil {
		return site.SessionPage{}, err
	}
	all := &sums{Step: 1}
	shown := ss.Tables // the tables that are shown
	if at < 0 {
		if all, err = s.sumsOf(ctx, ss); err != nil {
			return site.SessionPage{}, err
		}
	} else {
		shown = ss.Tables[at : at+1]
		one, err := s.readTable(ctx, shown[0], all.Step)
		if ctx.Err() != nil {
			return site.SessionPage{}, ctx.Err()
		}
		if err != nil {
			unread(ss, shown[0], err)
		}
		all.Tables = []tableSums{one}
		if one.figures != nil {
			all.Figures.Add(one.figures, shown[0].Seats)
			all.Covered = 1
		}
	}

	p := site.SessionPage{ID: ss.ID, Started: ss.Started, By: by, Public: me == "", Chair: n, Issued: ss.Issued, Step: all.Step}
	for i, fp := range ss.Bots {
		p.Bots[i] = site.SessionBot{Name: names[fp].Name, Version: names[fp].Version, Yours: me != "" && ss.Accounts[i] == me}
		if i == n || !p.Public {
			p.Bots[i].Scored = scored(ss.Results[i], ss.Results[i].SE2)
		}
	}
	for _, t := range ss.Tables {
		p.Tables = append(p.Tables, site.SessionTable{Number: t.N, Place: t.Results[n].Place, Scored: scored(t.Results[n], nil)})
	}
	// The ± from hands is known only of what is shown.
	if at < 0 {
		for i := range p.Bots {
			if i == n || !p.Public {
				p.Bots[i].SE2 = se2(ss.Results[i], all.Tables, i)
			}
		}
	} else {
		p.Table = shown[0].N
		p.Tables[at].SE2 = se2(shown[0].Results[n], all.Tables, n)
	}
	for i, t := range shown {
		p.Lines = append(p.Lines, all.Tables[i].line(n, t.Results[n]))
		p.StandIn += t.Results[n].StandIn
	}
	if p.Panels = panels(&all.Figures.Bots[n], all.Covered, ss.Bots[:], n, names); p.Panels != nil && at < 0 {
		k := 0
		for i, r := range ss.Results {
			if i == n {
				continue
			}
			// The figures are of the hands both played themselves: r is of the
			// same ones only if they played them all.
			if r.SE2 != nil && all.Covered == len(ss.Tables) && r.StandIn == 0 && p.StandIn == 0 {
				own := scored(r, r.SE2)
				p.Panels.Opponents[k].Result = &own
			}
			k++
		}
	}
	return p, nil
}

// panels are what bot's figures over so many tables show, nil over none.
// opponents are the fingerprints in the order of its Against, its own place
// among them, me, left out (-1 for none).
func panels(bot *figures.Bot, tables int, opponents []string, me int, names map[string]accounts.Bot) *site.Panels {
	if tables == 0 {
		return nil
	}
	p := &site.Panels{Tables: tables, Sums: spots.SumsOf(bot, limits.BigBlind)}
	all := p.Sums.Opponents
	p.Sums.Opponents = nil
	for i, fp := range opponents {
		if i == me {
			continue
		}
		var o spots.OpponentSum // one it never met, if none is there
		if i < len(all) {
			o = all[i]
		}
		p.Sums.Opponents = append(p.Sums.Opponents, o)
		p.Opponents = append(p.Opponents, site.Opponent{Name: names[fp].Name, Version: names[fp].Version})
	}
	return p
}

// scored is r as the pages have it, with ± se2.
func scored(r boards.Result, se2 *float64) site.Scored {
	out := site.Scored{BB100: r.BB100, SE2: se2, Hands: r.Hands, Net: float64(r.Chips) / limits.BigBlind, Firsts: r.Firsts, Tables: r.Tables}
	if r.Tables > 0 {
		out.Points = &r.FinishPoints
	}
	return out
}

// namesOf are the bots under these fingerprints: one that is gone has no name.
func (s *server) namesOf(ctx context.Context, snap boards.Snapshot, fps []string) (map[string]accounts.Bot, error) {
	out := map[string]accounts.Bot{}
	var retired []string
	for _, fp := range fps {
		if _, ok := out[fp]; ok {
			continue
		}
		b, ok := snap.Playing(fp)
		if out[fp] = b; !ok {
			retired = append(retired, fp)
		}
	}
	got, err := each(retired, func(fp string) (accounts.Bot, error) {
		b, err := s.accounts.Bot(ctx, fp)
		if errors.Is(err, accounts.ErrNotFound) {
			return accounts.Bot{}, nil
		}
		return b, err
	})
	if err != nil {
		return nil, err
	}
	for i, fp := range retired {
		out[fp] = got[i]
	}
	return out, nil
}

// each is f of every one of in, a few at a time, or its first error.
func each[A, B any](in []A, f func(A) (B, error)) ([]B, error) {
	out, errs := make([]B, len(in)), make([]error, len(in))
	places := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i, x := range in {
		wg.Go(func() {
			places <- struct{}{}
			defer func() { <-places }()
			out[i], errs[i] = f(x)
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// coachOf is the coach with that account, by the name they have now; without
// one if they are gone. me is the visitor's account.
func (s *server) coachOf(ctx context.Context, account, me string) (site.Coach, error) {
	a, err := s.accounts.AccountByID(ctx, account)
	if errors.Is(err, accounts.ErrAccountNotFound) {
		return site.Coach{}, nil
	}
	return site.Coach{ID: account, Name: a.Coach, You: me != "" && account == me}, err
}

// rowsOf are the lines of a list of sessions, seen by account me, and their
// sums, in the order of turns.
func (s *server) rowsOf(ctx context.Context, snap boards.Snapshot, turns []boards.Turn, me string) ([]site.SessionRow, []*sums, map[string]accounts.Bot, error) {
	var fps, coaches []string
	for _, t := range turns {
		fps = append(fps, t.Bots[:]...)
		if !slices.Contains(coaches, t.Coach) {
			coaches = append(coaches, t.Coach)
		}
	}
	names, err := s.namesOf(ctx, snap, fps)
	if err != nil {
		return nil, nil, nil, err
	}
	who, err := each(coaches, func(id string) (site.Coach, error) { return s.coachOf(ctx, id, me) })
	if err != nil {
		return nil, nil, nil, err
	}
	all, err := each(turns, func(t boards.Turn) (*sums, error) { return s.sumsOf(ctx, t.Session) })
	if err != nil {
		return nil, nil, nil, err
	}
	rows := []site.SessionRow{}
	for i, t := range turns {
		r := t.Result()
		row := site.SessionRow{ID: t.ID, Chair: t.N, Started: t.Started, Bot: names[t.Bots[t.N]].Name, By: who[slices.Index(coaches, t.Coach)],
			Result: scored(r, se2(r, all[i].Tables, t.N)), Spark: all[i].spark(t.N, 40)}
		for k, fp := range t.Bots {
			if k != t.N {
				row.Opponents = append(row.Opponents, names[fp].Name)
			}
		}
		rows = append(rows, row)
	}
	return rows, all, names, nil
}

// mySessions is GET /sessions.
func (s *server) mySessions(w http.ResponseWriter, r *http.Request, visitor loginweb.Visitor) (func(site.HeaderFunc), error) {
	ctx := r.Context()
	snap, err := s.snapshot(ctx)
	if err != nil {
		return nil, err
	}
	rows, _, _, err := s.rowsOf(ctx, snap, snap.CoachSessions(visitor.Account.ID), visitor.Account.ID)
	if err != nil {
		return nil, err
	}
	return func(h site.HeaderFunc) { s.site.ServeSessions(w, r, rows, h) }, nil
}

// myBotsPage is GET /bots.
func (s *server) myBotsPage(w http.ResponseWriter, r *http.Request, visitor loginweb.Visitor) (func(site.HeaderFunc), error) {
	ctx := r.Context()
	bots, err := s.accounts.Bots(ctx, visitor.Account.ID)
	if err != nil {
		return nil, err
	}
	snap, err := s.snapshot(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.botRows(ctx, snap, visitor.Account.ID, bots)
	if err != nil {
		return nil, err
	}
	return func(h site.HeaderFunc) { s.site.ServeBots(w, r, rows, s.old(snap), h) }, nil
}

// botRows are bots, all of account's: those with a score by their place on the
// board, then those without, then those retired.
func (s *server) botRows(ctx context.Context, snap boards.Snapshot, account string, bots []accounts.Bot) ([]site.BotRow, error) {
	now := s.clock()
	rests, err := s.accounts.Rests(ctx, now)
	if err != nil {
		return nil, err
	}
	resting := accounts.Resting(rests, now)
	_, roster := snap.Profile(ranking.View{}, account, bots)
	rows := []site.BotRow{}
	for _, b := range roster {
		row := site.BotRow{Fingerprint: b.Bot.Fingerprint, Name: b.Bot.Name, Version: b.Bot.Version}
		if !b.Bot.Active {
			row.State = site.Retired
		} else {
			row.Rank = snap.Rank(b.Bot.Fingerprint)
			if rest, ok := resting[b.Bot.Fingerprint]; ok {
				row.State, row.Until = site.Resting, rest.Until
			}
		}
		if x := b.Result; x != nil {
			row.Result = &site.Scored{BB100: x.BB100, SE2: x.SE2, Points: &x.FinishPoints, Hands: int(x.Hands), Sessions: x.Sessions, Missing: x.Missing}
			for _, t := range snap.BotSessions(b.Bot.Fingerprint) {
				r := t.Result()
				row.Result.Firsts += r.Firsts
				row.Result.Tables += r.Tables
				row.Result.Net += float64(r.Chips) / limits.BigBlind
			}
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// botPage is GET /bots/{fp}, a bot of the visitor's own.
func (s *server) botPage(w http.ResponseWriter, r *http.Request, visitor loginweb.Visitor) (func(site.HeaderFunc), error) {
	ctx := r.Context()
	fp, me := r.PathValue("fp"), visitor.Account.ID
	if !fingerprint.Valid(fp) {
		return nil, errNoPage
	}
	// The boards come first: if they fail, they fail for every bot.
	snap, err := s.snapshot(ctx)
	if err != nil {
		return nil, err
	}
	bot, err := s.accounts.Bot(ctx, fp)
	if errors.Is(err, accounts.ErrNotFound) || err == nil && bot.Account != me {
		return nil, errNoPage
	}
	if err != nil {
		known, ok := snap.Playing(fp)
		return nil, unreadable(err, ok && known.Account == me, serverlog.Fingerprint(fp))
	}
	rows, err := s.botRows(ctx, snap, me, []accounts.Bot{bot})
	if err != nil {
		return nil, err
	}
	p := site.BotPage{BotRow: rows[0], Published: bot.PublishedAt, Old: s.old(snap)}
	for _, b := range snap.Band(fp) {
		p.Band = append(p.Band, site.BandPoint{N: b.Session, BB100: b.Row.BB100, SE2: b.Row.SE2})
	}
	turns := snap.BotSessions(fp)
	all, names := []*sums(nil), map[string]accounts.Bot(nil)
	if p.Sessions, all, names, err = s.rowsOf(ctx, snap, turns, me); err != nil {
		return nil, err
	}
	p.Panels = botPanels(turns, all, names)
	return func(h site.HeaderFunc) { s.site.ServeBot(w, r, p, h) }, nil
}

// botPanels are a bot's over its sessions, turns, whose sums are all. An
// opponent is one bot over all of them; the one met at most tables is first.
func botPanels(turns []boards.Turn, all []*sums, names map[string]accounts.Bot) *site.Panels {
	met := map[string]int{}
	var opponents []string
	covered := 0
	for i, t := range turns {
		covered += all[i].Covered
		for k, fp := range t.Bots {
			if k == t.N || all[i].Covered == 0 {
				continue
			}
			if met[fp] == 0 {
				opponents = append(opponents, fp)
			}
			met[fp] += all[i].Covered
		}
	}
	slices.SortStableFunc(opponents, func(a, b string) int {
		return cmp.Or(cmp.Compare(met[b], met[a]), cmp.Compare(names[a].Name, names[b].Name))
	})
	var bot figures.Bot
	for i, t := range turns {
		if all[i].Covered == 0 {
			continue
		}
		var to [boards.Bots]int
		for k, fp := range t.Bots {
			to[k] = slices.Index(opponents, fp) // -1 for the bot itself
		}
		bot.Add(&all[i].Figures.Bots[t.N], to[:])
	}
	return panels(&bot, covered, opponents, -1, names)
}
