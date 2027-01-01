// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

// Package boards computes league leaderboard scores from accepted table rows.
package boards

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/limits"
	"github.com/open-bot-poker-league/botpoker/internal/ranking"
	"github.com/open-bot-poker-league/botpoker/internal/scores"
	"github.com/open-bot-poker-league/botpoker/server/accounts"
	"github.com/open-bot-poker-league/botpoker/server/serverlog"
)

const Week = 7 * 24 * time.Hour

// A missing table scores two pooled standard deviations of a table's bb/100
// (Sigma) below 0, or below the issuing bot's mean if that is negative (see
// missingValue); in a coach's row each missing table carries the value of the
// bot it was issued to. Sigma is the within-bot standard deviation of
// returned tables, pooled over every bot (retired ones too) in every session
// the standings read; until those hold SigmaRows tables' rows it is
// SigmaBeforeData, the spread of six Starter Bots' 600-hand tables.
// For Finish Points a missing table is a table of 0 points.
const (
	SigmaBeforeData = 115.0
	SigmaRows       = 100
)

type Snapshot struct {
	views     map[ranking.View][]ranking.Row
	coaches   map[string]Score
	botScores map[string]windows
	turns     map[string][]turn // each bot's sessions, the newest first
	count     map[string]int    // of all of them
	sessions  map[string][]Turn // each account's
	active    map[string]accounts.Bot
	sigma     float64
	// ValidUntil is the first instant an included session leaves the week.
	ValidUntil time.Time
	// Old is when the scores were read, if they could not be read anew since.
	Old time.Time
}

// Rows returns the immutable rows of a view, in rank order.
func (s Snapshot) Rows(v ranking.View) []ranking.Row { return s.views[v] }

func (s Snapshot) Answer(v ranking.View) ranking.Answer {
	return ranking.Answer{Who: v.Who(), What: v.What(), When: v.When(), Rows: s.Rows(v), OldFrom: s.Old.UTC()}
}

// Score is the header's two numbers, without labels or ranking.
type Score struct{ BB100, FinishPoints float64 }

func (s Snapshot) CoachScore(account string) (Score, bool) { v, ok := s.coaches[account]; return v, ok }

func scorePair(r ranking.Row) Score { return Score{BB100: r.BB100, FinishPoints: r.FinishPoints} }

func (s Snapshot) botMean(bot string, weekly bool) float64 {
	w := s.botScores[bot]
	if weekly {
		return w.week.mean()
	}
	return w.recent.mean()
}

func (s Snapshot) score(t totals, r ranking.Row, weekly bool) ranking.Row {
	return t.score(r, s.sigma, func(bot string) float64 { return s.botMean(bot, weekly) })
}

type totals struct {
	chips, hands, units int64
	rows, sessions      int
	sum, sq             float64 // of each table's bb/100
	spread              scores.Tables
	tables, missing     int
	// missingBy is the missing tables by the bot that was issued them:
	// each scores at that bot's own value (see missingValue).
	missingBy map[string]int
}

func (t *totals) add(u totals) {
	t.chips += u.chips
	t.hands += u.hands
	t.units += u.units
	t.rows += u.rows
	t.sum += u.sum
	t.sq += u.sq
	t.spread.Plus(u.spread)
	t.tables += u.tables
	t.missing += u.missing
	for bot, k := range u.missingBy {
		if t.missingBy == nil {
			t.missingBy = make(map[string]int)
		}
		t.missingBy[bot] += k
	}
	t.sessions++
}

// mean is t's bb/100 over the tables returned, 0 with none.
func (t totals) mean() float64 {
	if t.hands == 0 {
		return 0
	}
	return float64(t.chips) * 100 / (float64(t.hands) * limits.BigBlind)
}

// missingValue is the bb/100 a missing table of a bot scores, mean being the
// bot's over its tables returned, 0 with none. A positive mean doesn't raise
// it: the tables returned are the coach's choice, so sending only the best
// would raise the mean and make every missing table cheaper.
func missingValue(mean, sigma float64) float64 { return min(mean, 0) - 2*sigma }

// score is r scored from t: each missing table is a table at its own bot's
// missingValue, in a coach's row too, botMean giving that bot's mean in the
// same window. The ± is over the tables returned, none if they are too few.
func (t totals) score(r ranking.Row, sigma float64, botMean func(string) float64) ranking.Row {
	n := float64(t.rows)
	r.BB100 = t.mean()
	if t.missing > 0 {
		var charged float64
		for _, bot := range slices.Sorted(maps.Keys(t.missingBy)) {
			charged += float64(t.missingBy[bot]) * missingValue(botMean(bot), sigma)
		}
		r.BB100 = (n*r.BB100 + charged) / (n + float64(t.missing))
	}
	if se2, ok := t.spread.SE2(limits.BigBlind); ok {
		r.SE2 = &se2
	}
	r.FinishPoints = float64(t.units) / (ranking.FinishScale * float64(t.rows+t.missing))
	r.Hands, r.Sessions = t.hands, t.sessions
	r.Tables, r.Missing = t.tables, t.missing
	return r
}

// pooledSigma is Sigma from each bot's returned rows over every session
// read. It adds the bots in a fixed order, or the same sessions would give
// scores that differ in their last bits.
func pooledSigma(bots map[string]totals) float64 {
	var rows int
	var within, df float64
	for _, fp := range slices.Sorted(maps.Keys(bots)) {
		b := bots[fp]
		rows += b.rows
		if b.rows >= 2 {
			n := float64(b.rows)
			within += max(0, b.sq-b.sum*b.sum/n)
			df += n - 1
		}
	}
	if rows < SigmaRows || df == 0 {
		return SigmaBeforeData
	}
	return math.Sqrt(within / df)
}

// Source exposes only the persisted league records and public labels used
// by the projections. In particular there is no return-body store here.
type Source interface {
	BoardSessions(context.Context) ([]accounts.Session, error)
	Pool(context.Context) ([]accounts.Bot, error)
	AccountByID(context.Context, string) (accounts.Account, error)
}

// Project derives all eight views from one scan. The newest-25 cap is per
// entity; the weekly aggregate is independent and can exceed that cap.
func Project(ctx context.Context, src Source, now time.Time) (Snapshot, error) {
	sessions, err := src.BoardSessions(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	pool, err := src.Pool(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	active := make(map[string]accounts.Bot, len(pool))
	for _, b := range pool {
		active[b.Fingerprint] = b
	}
	return project(ctx, sessions, active, now, func(id string) (string, error) {
		a, err := src.AccountByID(ctx, id)
		return a.Coach, err
	})
}

type entity struct {
	id  string
	bot bool
}
type windows struct{ recent, week totals }

func project(ctx context.Context, sessions []accounts.Session, active map[string]accounts.Bot, now time.Time, coach func(string) (string, error)) (Snapshot, error) {
	sessions = slices.Clone(sessions)
	slices.SortFunc(sessions, func(a, b accounts.Session) int {
		if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
			return c
		}
		return cmp.Compare(b.ID, a.ID)
	})
	results := make(map[entity]windows)
	pooled := make(map[string]totals) // each bot's rows over every session read, for Sigma
	out := Snapshot{views: make(map[ranking.View][]ranking.Row, 8), coaches: make(map[string]Score), botScores: make(map[string]windows),
		turns: make(map[string][]turn), count: make(map[string]int), sessions: make(map[string][]Turn), active: active}
	for _, s := range sessions {
		if err := ctx.Err(); err != nil {
			return Snapshot{}, err
		}
		if s.State == accounts.SessionOpen {
			continue
		}
		close := closedAt(s)
		if close.IsZero() {
			slog.Warn("standings: skipping a session with no effective close time", "session", s.ID)
			continue
		}
		if close.After(now) {
			continue
		}
		until := close.Add(Week)
		weekly := now.Before(until)
		var per map[entity]totals
		var err error
		if s.Returned > 0 || s.ScoresMissing {
			per, err = sessionTotals(s)
		}
		if err != nil {
			// Do not count even the valid tables from a damaged session.
			serverlog.Problem(slog.LevelWarn, "standings: skipping a session", err, serverlog.Session(s.ID))
			continue
		}
		for id, t := range per {
			if id.bot {
				p := pooled[id.id]
				p.rows += t.rows
				p.sum += t.sum
				p.sq += t.sq
				pooled[id.id] = p
			}
			// A retired bot gets no row, but its totals still give its
			// missing tables their value in its coach's row.
			w := results[id]
			if w.recent.sessions < Recent {
				w.recent.add(t)
			}
			if weekly {
				w.week.add(t)
			}
			results[id] = w
		}
		if len(per) > 0 {
			if ss, err := SessionOf(s); err != nil { // it scores all the same
				serverlog.Problem(slog.LevelWarn, "standings: a session can't be listed", err, serverlog.Session(s.ID))
			} else {
				out.keep(ss, per)
			}
		}
		if len(per) > 0 && weekly && (out.ValidUntil.IsZero() || until.Before(out.ValidUntil)) {
			out.ValidUntil = until
		}
	}
	out.sigma = pooledSigma(pooled)
	for e, w := range results {
		if e.bot {
			out.botScores[e.id] = w
		}
	}
	lists := make(map[ranking.View][]ranking.Row, 4)
	for e, w := range results {
		if err := ctx.Err(); err != nil {
			return Snapshot{}, err
		}
		if _, ok := active[e.id]; e.bot && !ok {
			continue // retired: no row of its own
		}
		var label ranking.Row
		if e.bot {
			b := active[e.id]
			label = ranking.Row{Bot: b.Name, Version: b.Version, Coach: b.Coach, CoachID: b.Account, Fingerprint: e.id}
		} else {
			var err error
			label.CoachID = e.id
			label.Coach, err = coach(e.id)
			if err != nil {
				return Snapshot{}, err
			}
		}
		for week, t := range [2]totals{w.recent, w.week} {
			if t.sessions == 0 {
				continue
			}
			v := ranking.View{Bots: e.bot, Weekly: week == 1}
			row := out.score(t, label, v.Weekly)
			if !e.bot && !v.Weekly {
				out.coaches[e.id] = scorePair(row)
			}
			lists[v] = append(lists[v], row)
		}
	}
	for _, bots := range []bool{false, true} {
		for _, weekly := range []bool{false, true} {
			for _, finish := range []bool{false, true} {
				v := ranking.View{Bots: bots, Weekly: weekly, Finish: finish}
				list := lists[ranking.View{Bots: bots, Weekly: weekly}]
				slices.SortFunc(list, func(a, b ranking.Row) int { return compareRows(v, a, b) })
				rows := make([]ranking.Row, len(list))
				for i, r := range list {
					rows[i] = r
					rows[i].Rank = i + 1
				}
				out.views[v] = rows
			}
		}
	}
	return out, nil
}

func closedAt(s accounts.Session) time.Time {
	var at time.Time
	switch s.State {
	case accounts.SessionExpired:
		return s.ExpiresAt
	case accounts.SessionDone:
		for _, t := range s.Tables {
			if t.Status == accounts.TableReturned && t.Return != nil && t.Return.At.After(at) {
				at = t.Return.At
			}
		}
	case accounts.SessionAbandoned:
		for _, t := range s.Tables {
			if t.Status == accounts.TableMissing && t.MissingAt.After(at) {
				at = t.MissingAt
			}
		}
	}
	return at
}

func sessionTotals(s accounts.Session) (map[entity]totals, error) {
	if len(s.Defenders) != len(s.DefenderAccounts) {
		return nil, fmt.Errorf("missing issued owners")
	}
	owners := map[string]string{s.Challenger: s.Account}
	for i, fp := range s.Defenders {
		owners[fp] = s.DefenderAccounts[i]
	}
	out := make(map[entity]totals, 12)
	for _, t := range s.Tables {
		if t.Status != accounts.TableReturned {
			continue
		}
		if t.Return == nil || len(t.Return.Rows) != 6 || len(t.Seats) != 6 || t.Hands <= 0 {
			return nil, fmt.Errorf("invalid accepted table %d", t.N)
		}
		var chips [6]int64
		for i, row := range t.Return.Rows {
			chips[i] = row.Chips
		}
		units := ranking.FinishUnits(chips)
		for i, fp := range t.Seats {
			if owners[fp] == "" || t.Return.Rows[i].Fingerprint != fp {
				return nil, fmt.Errorf("invalid chair %d at table %d", i, t.N)
			}
			rate := float64(chips[i]) * 100 / (float64(t.Hands) * limits.BigBlind)
			add := func(a totals) totals {
				a.chips += chips[i]
				a.hands += int64(t.Hands)
				a.units += units[i]
				a.rows++
				a.sum += rate
				a.sq += rate * rate
				a.spread.Add(t.Hands, chips[i])
				return a
			}
			owner, bot := entity{id: owners[fp]}, entity{id: fp, bot: true}
			out[owner], out[bot] = add(out[owner]), add(out[bot])
		}
	}
	// The challenger's tables: in a session whose missing tables score,
	// every table issued; in one from before, the ones returned.
	tables, missing := s.Returned, 0
	if s.ScoresMissing {
		tables = len(s.Tables)
		for _, t := range s.Tables {
			if t.Status == accounts.TableMissing {
				missing++
			}
		}
	}
	for _, e := range []entity{{id: s.Account}, {id: s.Challenger, bot: true}} {
		a := out[e]
		a.tables += tables
		a.missing += missing
		if missing > 0 {
			a.missingBy = map[string]int{s.Challenger: missing}
		}
		out[e] = a
	}
	return out, nil
}

// renew is s with the bots and the coaches' names that src has now: a bot
// retired since has no row, nor a coach whose account is gone, and those below
// move up. The scores are s's. What can't be read stays as it was in s, and the
// error says why; the bots are in force even if a name can't be read.
func (s Snapshot) renew(ctx context.Context, src Source) (Snapshot, error) {
	pool, err := src.Pool(ctx)
	if err != nil {
		return s, err
	}
	s.active = make(map[string]accounts.Bot, len(pool))
	names := map[string]string{} // the coaches'
	for _, b := range pool {
		s.active[b.Fingerprint] = b
		names[b.Account] = b.Coach
	}
	gone := map[string]bool{}
	var failed error // the first
	coach := func(r ranking.Row) string {
		if name, ok := names[r.CoachID]; ok {
			return name
		}
		name := r.Coach
		switch a, err := src.AccountByID(ctx, r.CoachID); {
		case err == nil:
			name = a.Coach
		case errors.Is(err, accounts.ErrAccountNotFound):
			gone[r.CoachID] = true
		case failed == nil:
			failed = err
		}
		names[r.CoachID] = name
		return name
	}
	views := make(map[ranking.View][]ranking.Row, len(s.views))
	for v, old := range s.views {
		rows := make([]ranking.Row, 0, len(old))
		for _, r := range old {
			if v.Bots {
				b, ok := s.active[r.Fingerprint]
				if !ok {
					continue
				}
				r.Bot, r.Version, r.Coach, r.CoachID = b.Name, b.Version, b.Coach, b.Account
			} else if r.Coach = coach(r); gone[r.CoachID] {
				continue
			}
			rows = append(rows, r)
		}
		slices.SortFunc(rows, func(a, b ranking.Row) int { return compareRows(v, a, b) })
		for i := range rows {
			rows[i].Rank = i + 1
		}
		views[v] = rows
	}
	s.views = views
	return s, failed
}
