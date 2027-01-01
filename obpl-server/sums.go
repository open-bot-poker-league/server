// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/open-bot-poker-league/botpoker/internal/figures"
	"github.com/open-bot-poker-league/botpoker/internal/limits"
	"github.com/open-bot-poker-league/botpoker/internal/scores"
	"github.com/open-bot-poker-league/botpoker/server/boards"
	"github.com/open-bot-poker-league/botpoker/server/serverlog"
	"github.com/open-bot-poker-league/botpoker/server/site"
	"github.com/open-bot-poker-league/botpoker/server/store"
)

// What a closed session's tables add up to, for its pages. It is worked out
// once, when a page first needs it, and kept as one file: a bot's page is made
// from 25 of those, not from 500 tables.

// sumsFormat is the number of sums' form. Raise it when what is in it, or how
// it is worked out, changes: the next page then makes it again.
const sumsFormat = 1

// sumsForm names the file (store.Store.PutSums): the figures have a number of
// their own.
var sumsForm = fmt.Sprintf("%d-%d", sumsFormat, figures.Format)

// sums are a session's. A bot's place in an array is its number in the session
// (boards.Session), 0 the challenger.
type sums struct {
	Step    int           `json:"step"`   // hands between two points of a line
	Tables  []tableSums   `json:"tables"` // as boards.Session.Tables
	Figures figures.Table `json:"figures"`
	Covered int           `json:"covered"` // how many of the tables are in Figures
}

// tableSums are a table's.
type tableSums struct {
	// Lines are each bot's running total in chips, over the hands it played
	// itself: 0, then after every Step hands and after its last one.
	// Empty if the table's body couldn't be read.
	Lines [boards.Bots][]int64 `json:"lines"`
	// Sq is the sum of the squares of each bot's nets, for the ± of a result
	// over too few tables.
	Sq [boards.Bots]float64 `json:"sq"`

	figures *figures.Table // nil: none, or none that check
}

// linePoints is about how many points a table's line has in a session's sums.
const linePoints = 120

// tableReads holds a place for each table being read for its sums. Bodies are
// large, the server's memory is small, and one bot's page can need 500.
var tableReads = make(chan struct{}, 8)

// errBodyGone is a table whose body isn't in the store as it was returned. Its
// result is in the session's record all the same.
var errBodyGone = errors.New("the body of a table that counted is gone")

// unread logs that a page does without a table's body.
func unread(ss *boards.Session, t boards.Table, err error) {
	serverlog.Problem(slog.LevelError, "pages: reading a table", err, serverlog.Session(ss.ID), serverlog.TableNumber(t.N))
}

// readTable is table t's sums, from the body it was returned with.
func (s *server) readTable(ctx context.Context, t boards.Table, step int) (tableSums, error) {
	select {
	case tableReads <- struct{}{}:
		defer func() { <-tableReads }()
	case <-ctx.Done():
		return tableSums{}, ctx.Err()
	}
	raw, err := s.store.Table(ctx, t.Body)
	if errors.Is(err, store.ErrNotFound) {
		return tableSums{}, errBodyGone
	}
	if err != nil {
		return tableSums{}, err
	}
	var b tableBody
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != t.BodySHA || json.Unmarshal(raw, &b) != nil || len(b.Seats) != boards.Bots {
		return tableSums{}, errBodyGone
	}
	// b is what checkTable took when the table was returned.
	var out tableSums
	var at [boards.Bots]int64
	for n := range out.Lines {
		out.Lines[n] = append(make([]int64, 0, len(b.Nets)/step+2), 0)
	}
	for h, row := range b.Nets {
		for chair, x := range row {
			n := t.Seats[chair]
			at[n] += x
			out.Sq[n] += float64(x) * float64(x)
			if own := b.Seats[chair].BotHands; h < own && ((h+1)%step == 0 || h+1 == own) {
				out.Lines[n] = append(out.Lines[n], at[n])
			}
		}
	}
	if f, err := b.figures(); err == nil {
		out.figures = f
	}
	return out, nil
}

// sumsOf are ss's sums: those kept, or worked out now, and then kept.
func (s *server) sumsOf(ctx context.Context, ss *boards.Session) (*sums, error) {
	raw, err := s.store.Sums(ctx, ss.ID, sumsForm)
	if err == nil {
		out := &sums{}
		if err = json.Unmarshal(raw, out); err == nil && (len(out.Tables) != len(ss.Tables) || out.Step < 1) {
			err = errors.New("a session's sums are of other tables")
		}
		if err == nil {
			return out, nil
		}
		// They can be made again, if not put in the place of these.
		serverlog.Problem(slog.LevelWarn, "pages: reading a session's sums", err, serverlog.Session(ss.ID))
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}

	most := 0
	for _, t := range ss.Tables {
		most = max(most, t.Hands)
	}
	out := &sums{Step: max(1, (most+linePoints-1)/linePoints), Tables: make([]tableSums, len(ss.Tables))}
	errs := make([]error, len(ss.Tables))
	var wg sync.WaitGroup
	for i, t := range ss.Tables {
		wg.Go(func() { out.Tables[i], errs[i] = s.readTable(ctx, t, out.Step) })
	}
	wg.Wait()
	whole := true
	for i, err := range errs {
		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case err != nil: // the page does without it
			whole = false
			unread(ss, ss.Tables[i], err)
		}
	}
	for i, t := range ss.Tables {
		if f := out.Tables[i].figures; f != nil {
			out.Figures.Add(f, t.Seats)
			out.Covered++
		}
	}
	if !whole { // kept, they would stay so: the next page tries again
		return out, nil
	}
	if raw, err = json.Marshal(out); err == nil {
		err = s.store.PutSums(ctx, ss.ID, sumsForm, raw)
	}
	if err != nil && ctx.Err() == nil { // the page needs only what is worked out
		serverlog.Problem(slog.LevelWarn, "pages: keeping a session's sums", err, serverlog.Session(ss.ID))
	}
	return out, nil
}

// se2 is the ± of r, bot n's over all of these tables: from the tables, or
// from the hands if they are too few, as botpoker has it. nil: there is none.
func se2(r boards.Result, tables []tableSums, n int) *float64 {
	if r.SE2 != nil || r.Hands < 2 {
		return r.SE2
	}
	var sq float64
	for _, t := range tables {
		if len(t.Lines[n]) == 0 {
			return nil
		}
		sq += t.Sq[n]
	}
	_, x := scores.Rate(r.Hands, float64(r.Chips), sq, limits.BigBlind)
	return &x
}

// line is bot n's at the table, whose result there is r.
func (t *tableSums) line(n int, r boards.Result) site.Line {
	out := site.Line{Hands: r.Hands - r.StandIn, Points: make([]float64, len(t.Lines[n]))}
	for i, x := range t.Lines[n] {
		out.Points[i] = float64(x) / limits.BigBlind
	}
	return out
}

// spark is bot n's total over the tables, at each hand of theirs, at points
// evenly spaced: a table where it stopped keeps its last total. nil with no table.
func (s *sums) spark(n, points int) []float64 {
	long := 0
	for _, t := range s.Tables {
		long = max(long, len(t.Lines[n]))
	}
	if long < 2 {
		return nil
	}
	points = min(points, long)
	out := make([]float64, points)
	for i := range out {
		at := (i*(long-1) + (points-1)/2) / (points - 1)
		var sum int64
		for _, t := range s.Tables {
			if line := t.Lines[n]; len(line) > 0 {
				sum += line[min(at, len(line)-1)]
			}
		}
		out[i] = float64(sum) / limits.BigBlind
	}
	return out
}
