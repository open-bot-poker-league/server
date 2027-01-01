// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package accounts

import (
	"cmp"
	"fmt"
	"slices"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/limits"
)

// Rest is one bot's rest for one failure at one accepted table. It is
// filed in the same write as the table, so sending the table again files
// no other. A bot that fails at several tables has a rest for each, and
// rests until the last of them ends: they never add up.
//
// Which bot failed is what the reporter's computer said: the server didn't
// see it. So a rest names the reporter, for finding one who reports too
// many, and it can be lifted (Sessions.LiftRests).
type Rest struct {
	Bot      string `json:"bot"`      // fingerprint: this version of the bot, and no other
	Reporter string `json:"reporter"` // the account that sent the table
	Session  string `json:"session"`
	Table    int    `json:"table"` // 1, 2, ...
	Chair    int    `json:"chair"` // 0 for the session's challenger
	Kind     string `json:"kind"`  // the row's fault kind and hand
	Hand     int    `json:"hand"`
	// At is when the table was accepted, Until limits.BotRest later.
	At     time.Time `json:"at"`
	Until  time.Time `json:"until"`
	Lifted time.Time `json:"lifted,omitzero"` // when an operator ended it; zero if none did
}

// id names the rest: one per chair of a session's table.
func (r Rest) id() string { return fmt.Sprintf("%s-%d-%d", r.Session, r.Table, r.Chair) }

// End is when the rest ended or will, for listing it: Until, or when it was
// lifted before then. InForce says whether it still holds.
func (r Rest) End() time.Time {
	if !r.Lifted.IsZero() && r.Lifted.Before(r.Until) {
		return r.Lifted
	}
	return r.Until
}

// InForce says whether the rest keeps its bot out at now. A lift ends it at
// once, even one stamped after now by a computer whose clock is ahead.
func (r Rest) InForce(now time.Time) bool { return r.Lifted.IsZero() && now.Before(r.Until) }

// kindHost is the arena's kind for a failure of botpoker's own.
const kindHost = "host"

// Rests says whether a returned table's row rests its bot: the bot failed,
// in play or by never loading. The one fault that doesn't is botpoker's own
// failure, which no bot caused.
func (r Row) Rests() bool { return r.Fault != "" && r.FaultKind != kindHost }

// Resting is the bots that rests keep out at now, by fingerprint, each with
// the rest of its that ends last.
func Resting(rests []Rest, now time.Time) map[string]Rest {
	out := map[string]Rest{}
	for _, r := range rests {
		if r.InForce(now) && r.Until.After(out[r.Bot].Until) {
			out[r.Bot] = r
		}
	}
	return out
}

// oldestFirst sorts rests by when they began, then by id.
func oldestFirst(rests []Rest) {
	slices.SortFunc(rests, func(a, b Rest) int { return cmp.Or(a.At.Compare(b.At), cmp.Compare(a.id(), b.id())) })
}

// restBots files a rest for each row of table n's return that rests its
// bot.
func (t *sessionTxn) restBots(n int, r Return) {
	for chair, row := range r.Rows {
		if !row.Rests() {
			continue
		}
		at := t.now.UTC().Truncate(time.Microsecond) // as Firestore keeps it
		t.rests = append(t.rests, Rest{Bot: row.Fingerprint, Reporter: r.Uploader, Session: t.session.ID, Table: n, Chair: chair,
			Kind: row.FaultKind, Hand: row.FaultHand, At: at, Until: at.Add(limits.BotRest)})
	}
}
