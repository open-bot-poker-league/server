// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"testing"

	"github.com/open-bot-poker-league/botpoker/internal/arena"
	"github.com/open-bot-poker-league/botpoker/internal/play"
	"github.com/open-bot-poker-league/botpoker/server/accounts"
)

// Every way a bot can fail at a league table rests it, by the kinds a return
// carries. Botpoker's own failure never does, before hand 1 or in play.
func TestKindsThatRestABot(t *testing.T) {
	for _, k := range []arena.FaultKind{arena.FaultDecisionFuel, arena.FaultMatchFuel, arena.FaultStartFuel, arena.FaultDeadline, arena.FaultMemory,
		arena.FaultExit, arena.FaultTrap, arena.FaultABI, arena.FaultStart, play.FaultNotLoaded, arena.FaultHost} {
		for _, hand := range []int{0, 1, 600} {
			got := accounts.Row{Fault: "it failed", FaultKind: string(k), FaultHand: hand}.Rests()
			if want := k != arena.FaultHost; got != want {
				t.Errorf("%s at hand %d rests the bot: %v, want %v", k, hand, got, want)
			}
		}
	}
	if (accounts.Row{}).Rests() {
		t.Error("a bot with no fault rests")
	}
}
