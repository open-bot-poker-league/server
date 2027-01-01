// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package site

import (
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/scores/spots"
)

// What the server hands over for the signed-in pages: a session, My Sessions,
// My Bots and a bot. Names are as published, so text other people wrote; the
// templates escape them. Every number is in big blinds, and every SE2 is 2
// standard errors by the boards' formula, nil where there is none.

// Scored is a bot's result: in a session, at a table, or over its sessions.
type Scored struct {
	BB100    float64
	SE2      *float64
	Points   *float64 // Finish Points a table
	Hands    int
	Net      float64
	Firsts   int // tables it came first at
	Tables   int
	Sessions int // on a bot's page and in My Bots
	Missing  int // there too: tables that never came in, which count against the bot
}

// Coach is who a bot belongs to or who started a session. A deleted coach has
// no name.
type Coach struct {
	ID, Name string
	You      bool
}

// SessionBot is one of a session's six.
type SessionBot struct {
	Name, Version string // no name: a deleted bot
	Yours         bool
	Scored
}

// SessionTable is one table of a session, from the picked bot's side.
type SessionTable struct {
	Number int
	Place  int // 1 is best
	Scored
}

// SessionPage is a closed session from one bot's side, whole or one table.
type SessionPage struct {
	ID      string
	Started time.Time
	By      Coach
	Public  bool           // reached through the top 10: no switch, "it" for "you"
	Bots    [6]SessionBot  // by chair, each over the whole session
	Chair   int            // the picked bot's
	Table   int            // the picked table's number; 0 is all of them
	Tables  []SessionTable // all of the session's, by number, whatever Table is
	Issued  int            // tables the session was made of; above len(Tables), some are missing
	Step    int            // hands between two points of a line
	Lines   []Line         // of what is shown, a table each
	StandIn int            // hands of what is shown that a stand-in played for the bot: the result has them, the lines and panels don't
	Panels  *Panels        // of what is shown; nil if nothing was uploaded for them
}

// Line is a table's running total for the picked bot over the hands it played
// itself: point i is after hand i*Step, and the last one after its last hand.
// So the first is 0.
type Line struct {
	Hands  int
	Points []float64
}

// Panels are the figures below the chart.
type Panels struct {
	Tables    int         // that they cover
	Sums      *spots.Sums // the picked bot's, added up over them
	Opponents []Opponent  // as Sums.Opponents
}

// Opponent is another bot in the figures.
type Opponent struct {
	Name, Version string  // no name: a deleted bot
	Result        *Scored // of what is shown, if the board's formula gives it a ±; nil on a bot's page
}

// SessionRow is one line of My Sessions, or of a bot's page.
type SessionRow struct {
	ID        string
	Chair     int // the bot's
	Started   time.Time
	Bot       string
	Opponents []string // on a bot's page, by chair
	By        Coach
	Result    Scored
	Spark     []float64 // the bold line, at most about 40 points
}

// BotState is what a bot is doing.
type BotState int

const (
	Playing BotState = iota
	Resting
	Retired
)

// BotRow is one line of My Bots.
type BotRow struct {
	Fingerprint, Name, Version string
	State                      BotState
	Until                      time.Time // Resting
	Rank                       int       // on the bots board, by bb/100; 0 is none
	Result                     *Scored   // over its last 25 sessions, the board's own; nil: none yet
}

// BotPage is one of the coach's own bots.
type BotPage struct {
	BotRow
	Published time.Time
	Sessions  []SessionRow // its last 25, the newest first
	Band      []BandPoint  // after each of Sessions, the oldest first
	Panels    *Panels      // over Sessions
	Old       string       // as ServeBoard's
}

// BandPoint is the bot's result over its last 25 sessions up to its Nth.
type BandPoint struct {
	N     int
	BB100 float64
	SE2   *float64
}
