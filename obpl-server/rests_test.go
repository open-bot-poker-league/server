// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/limits"
	"github.com/open-bot-poker-league/botpoker/internal/pooldraw"
	"github.com/open-bot-poker-league/botpoker/server/accounts"
)

// failedAt is b with chair's bot failed: kind at hand.
func failedAt(b tableBody, chair int, kind string, hand int) tableBody {
	b.Seats = append([]seatBody(nil), b.Seats...)
	s := &b.Seats[chair]
	s.Fault, s.FaultKind, s.FaultHand, s.BotHands = kind+" at somewhere", kind, hand, hand
	return b
}

// A bot that fails at a returned table rests: no session of its own and no
// seat in a draw, for 30 minutes. The session it failed in plays on, and its
// coach's other bots play.
func TestAFailedBotRests(t *testing.T) {
	t.Parallel()
	l := startLeague(t)
	ctx := context.Background()
	_, a, raw := l.issue(t, "ann", "ann0")
	if len(a.Tables) == 0 {
		t.Fatalf("issue: %s", raw)
	}
	send := func(n int, b tableBody, want int) {
		t.Helper()
		if status, raw := l.upload(t, "ann", a.ID, n, encode(t, b)); status != want {
			t.Fatalf("upload %d: %d %s", n, status, raw)
		}
	}
	seats := a.Tables[0].Seats
	trapped := seats[1]
	one := failedAt(failedAt(tableOf(seats, limits.SessionHands, 1), 0, "deadline", 4), 1, "trap", 9)
	soonest := l.clock.now().Add(limits.BotRest)
	send(1, one, http.StatusCreated)
	latest := l.clock.now().Add(limits.BotRest)
	l.clock.add(10 * time.Minute)
	send(1, one, http.StatusOK) // sent again: the rests don't move

	// While its session is open, the answer is that, as for any other bot.
	status, _, raw := l.issue(t, "ann", "ann0")
	if status != http.StatusConflict || !strings.Contains(string(raw), `"open_session"`) {
		t.Fatalf("issue with a session open: %d %s", status, raw)
	}
	for n := 2; n <= len(a.Tables); n++ {
		send(n, tableOf(a.Tables[n-1].Seats, limits.SessionHands, uint64(n)), http.StatusCreated)
	}

	status, raw = l.do(t, "ann", http.MethodPost, "/v1/sessions", []byte(`{"challenger":"`+l.fps["ann0"]+`"}`))
	var said struct {
		Resting  bool      `json:"resting"`
		Until    time.Time `json:"resting_until"`
		Cooldown bool      `json:"cooldown"`
	}
	json.Unmarshal(raw, &said)
	until := said.Until
	if status != http.StatusTooManyRequests || !said.Resting || said.Cooldown || until.Before(soonest) || until.After(latest) ||
		!strings.Contains(errorOf(raw), "is resting until "+until.UTC().Format("2006-01-02 15:04 MST")) || !strings.Contains(errorOf(raw), "it took too long over a decision.") {
		t.Fatalf("issue for a resting bot: %d %s; want until %s to %s", status, raw, soonest, latest)
	}
	draws := func() map[string]bool {
		t.Helper()
		drawn := map[string]bool{}
		for range 60 {
			s, err := l.s.newSession(ctx, l.ann, l.fps["ann1"], "botpoker/9.9.9", "")
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range s.Defenders {
				drawn[d] = true
			}
		}
		return drawn
	}
	if drawn := draws(); drawn[trapped] || len(drawn) != 10 { // 8 coaches' and 3 of the team's, less it
		t.Fatalf("drew %d bots; the resting one: %v", len(drawn), drawn[trapped])
	}
	l.clock.add(until.Sub(l.clock.now()))
	if drawn := draws(); !drawn[trapped] {
		t.Fatal("never drawn after its rest")
	}
	if status, _, raw := l.issue(t, "ann", "ann0"); status != http.StatusCreated {
		t.Fatalf("issue when the rest ends: %d %s", status, raw)
	}
}

// Bots resting are drawn after all if the others can't fill a table: the
// whole pool's draw by the same seed.
func TestDrawAwake(t *testing.T) {
	ctx := context.Background()
	var pool []pooldraw.Bot
	for i := range 12 {
		pool = append(pool, pooldraw.Bot{Fingerprint: fpFor(fmt.Sprint("b", i)), Owner: fmt.Sprint("o", i)})
	}
	me := pooldraw.Bot{Fingerprint: fpFor("me"), Owner: "me"}
	for _, resting := range []int{0, 5, 7, 8, 12} {
		rests := map[string]accounts.Rest{}
		for _, b := range pool[:resting] {
			rests[b.Fingerprint] = accounts.Rest{}
		}
		from := pool[resting:]
		if len(from) < limits.TableDefenders {
			from = pool
		}
		for seed := uint64(1); seed < 40; seed++ {
			got, err := drawAwake(ctx, pool, rests, me, seed)
			want, _ := draw(ctx, from, me, seed)
			if err != nil || len(got) != limits.TableDefenders || fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("%d of 12 resting, seed %d: %v, %v; want %v", resting, seed, got, err, want)
			}
		}
	}
}

// The refusal says what the bot did, and never repeats a kind it doesn't
// know: that is whatever the reporter sent.
func TestFailure(t *testing.T) {
	for _, c := range []struct {
		kind string
		hand int
		want string
	}{
		{"deadline", 0, "took too long to load"}, {"deadline", 1, "took too long over a decision"}, {"start fuel", 0, "ran out of fuel"},
		{"match fuel", 3, "ran out of fuel"}, {"memory", 0, "ran out of memory"}, {"not loaded", 0, "didn't load"}, {"trap", 0, "didn't load"},
		{"trap", 2, "crashed"}, {"exit", 2, "crashed"}, {"abi", 2, "sent a reply that breaks the bot interface"}, {"visit my site", 2, "failed"},
	} {
		if got := failure(c.kind, c.hand); got != c.want {
			t.Errorf("%s at hand %d: %q, want %q", c.kind, c.hand, got, c.want)
		}
	}
}
