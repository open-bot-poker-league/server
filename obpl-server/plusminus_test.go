// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/open-bot-poker-league/botpoker/internal/client"
	"github.com/open-bot-poker-league/botpoker/internal/fingerprint"
	"github.com/open-bot-poker-league/botpoker/internal/ranking"
	"github.com/open-bot-poker-league/botpoker/internal/testtier"
)

// After a session every bot's bb/100 and its ± are the same, as printed, in
// botpoker and on the leaderboards. Too few tables have no ± there.
func TestOnePlusMinus(t *testing.T) {
	testtier.Push(t)
	t.Parallel()
	bin := buildCoachTools(t)
	for _, n := range []int{1, 2, 4, 5, 20} {
		t.Run(fmt.Sprint(n, " tables"), func(t *testing.T) {
			t.Parallel()
			s, err := open(t.TempDir(), "")
			if err != nil {
				t.Fatal(err)
			}
			if err := s.setSessions(n, 15); err != nil {
				t.Fatal(err)
			}
			ts := httptest.NewServer(s.routes())
			t.Cleanup(ts.Close)
			// Six coaches with a bot each, filed as they are: publish's own check
			// of each would take most of the test.
			c, err := client.New(ts.URL)
			if err != nil {
				t.Fatal(err)
			}
			var tokens, data []string
			for i := range 6 {
				tok, name := newToken(t), fmt.Sprint("bot", i)
				tokens, data = append(tokens, tok), append(data, dataNamed(t, name))
				signUp(t, s, "Coach "+name, tok)
				print, err := fingerprint.Dir(bin.perch, data[i])
				if err != nil {
					t.Fatal(err)
				}
				// With a peak each bot gets little memory; without one, 1 GiB, and
				// botpoker plays no table unless seven times that is free.
				meta := client.Meta{Name: name, Version: "1.0.0", Fingerprint: print.Hex, MemoryPeak: 16 << 20}
				if _, err := c.WithToken(tok).Publish(t.Context(), meta, bin.perch, data[i]); err != nil {
					t.Fatal(err)
				}
			}
			r := coach{t: t, bin: bin.botpoker, home: t.TempDir(), server: ts.URL, token: tokens[0]}.run("league", bin.perch, "--data", data[0], "--json")
			var run struct {
				Seats []struct {
					Fingerprint string
					BB100, SE2  float64
				}
			}
			if err := json.Unmarshal([]byte(r.stdout), &run); r.code != 0 || err != nil || len(run.Seats) != 6 {
				t.Fatalf("%v: %s", err, r)
			}

			resp, err := http.Get(ts.URL + "/v1/boards?" + ranking.View{Bots: true}.Query())
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			var ans ranking.Answer
			if err := json.NewDecoder(resp.Body).Decode(&ans); err != nil || resp.StatusCode != http.StatusOK {
				t.Fatalf("the board: %s, %v", resp.Status, err)
			}
			board := map[string]ranking.Row{}
			for _, row := range ans.Rows {
				board[row.Fingerprint] = row
			}
			for i, seat := range run.Seats {
				row, ok := board[seat.Fingerprint]
				if !ok {
					t.Fatalf("no row for seat %d", i+1)
				}
				if a, b := fmt.Sprintf("%+.1f", seat.BB100), fmt.Sprintf("%+.1f", row.BB100); a != b {
					t.Errorf("seat %d: %s bb/100, the board has %s", i+1, a, b)
				}
				if few := n < 5; few != (row.SE2 == nil) {
					t.Errorf("seat %d: the board's ± is %v", i+1, row.SE2)
				} else if !few && fmt.Sprintf("%.1f", seat.SE2) != fmt.Sprintf("%.1f", *row.SE2) {
					t.Errorf("seat %d: ± %.1f, the board has ± %.1f", i+1, seat.SE2, *row.SE2)
				}
				if seat.SE2 <= 0 {
					t.Errorf("seat %d has no ±", i+1)
				}
			}
		})
	}
}
