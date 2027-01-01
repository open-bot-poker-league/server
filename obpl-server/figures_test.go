// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"reflect"
	"testing"

	"github.com/open-bot-poker-league/botpoker/internal/figures"
	"github.com/open-bot-poker-league/botpoker/internal/limits"
)

// figuresOf are figures that check for b: whatever a hand was, its bot was
// dealt rags, and folded before the flop.
func figuresOf(t *testing.T, b tableBody) json.RawMessage {
	t.Helper()
	f := figures.Table{Format: figures.Format}
	for i, st := range b.Seats {
		bot := &f.Bots[i]
		bot.Hands, bot.Against = st.BotHands, make([]figures.Opponent, figures.Seats)
		for h, row := range b.Nets[:st.BotHands] {
			for _, s := range []*figures.Sum{&bot.Dealt[6], &bot.Did[0][0], &bot.Positions[(h+i)%6], &bot.Endings[0]} {
				s.Hand(row[i], 250)
			}
			for j := range b.Seats {
				if j != i && h < b.Seats[j].BotHands {
					bot.Against[j].Net.Hand(row[j], 0)
					bot.Against[j].From.Hand(0)
				}
			}
		}
	}
	return encode(t, f)
}

// Whatever a table has for figures, it counts, and is kept as it was sent. Its
// own log line says if they don't check, once, and not if there are none.
func TestATableCountsWhateverItsFigures(t *testing.T) {
	t.Parallel()
	l := startLeague(t)
	var logs *logBuf
	l.url, logs = logged(t, l.s)
	_, a, _ := l.issue(t, "ann", "ann0")
	other := tableOf(a.Tables[0].Seats, limits.SessionHands, 99)
	for i, c := range []struct {
		name string
		raw  func(b tableBody) json.RawMessage
		bad  bool
	}{
		{"none", func(tableBody) json.RawMessage { return nil }, true},
		{"good", func(b tableBody) json.RawMessage { return figuresOf(t, b) }, false},
		{"null", func(tableBody) json.RawMessage { return json.RawMessage("null") }, true},
		{"a string", func(tableBody) json.RawMessage { return json.RawMessage(`"x"`) }, true},
		{"another format", func(b tableBody) json.RawMessage {
			return bytes.Replace(figuresOf(t, b), []byte(`"format":1`), []byte(`"format":2`), 1)
		}, true},
		{"another table's", func(tableBody) json.RawMessage { return figuresOf(t, other) }, true},
		{"too large", func(tableBody) json.RawMessage {
			return encode(t, bytes.Repeat([]byte("x"), figures.MaxBytes))
		}, true},
	} {
		b := tableOf(a.Tables[i].Seats, limits.SessionHands, uint64(i+1))
		b.Figures = c.raw(b)
		raw := encode(t, b)
		if status, got := l.upload(t, "ann", a.ID, i+1, raw); status != http.StatusCreated {
			t.Fatalf("%s: %d %s", c.name, status, got)
		}
		var warned []map[string]any
		for _, line := range logs.take(t) {
			if line["event"] == "bad_figures" || line["severity"] != "INFO" {
				warned = append(warned, line)
			}
		}
		var want []map[string]any
		if c.bad && c.name != "none" && c.name != "null" {
			want = []map[string]any{event("bad_figures", "POST /v1/sessions/{id}/tables/{n}",
				"severity", "WARNING", "account", l.ann.ID, "session", a.ID, "table", float64(i+1))}
		}
		if !reflect.DeepEqual(warned, want) {
			t.Errorf("%s: logged %v, want %v", c.name, warned, want)
		}
		if status, _ := l.upload(t, "ann", a.ID, i+1, raw); status != http.StatusOK {
			t.Fatalf("%s, sent again: %d", c.name, status)
		}
		if again := logs.take(t); len(again) != 0 {
			t.Errorf("%s, sent again: logged %v", c.name, again)
		}
		ss, err := l.s.accounts.Session(t.Context(), a.ID)
		if err != nil {
			t.Fatal(err)
		}
		kept, err := l.s.store.Table(t.Context(), ss.Tables[i].Return.Body)
		if err != nil || !bytes.Equal(kept, raw) {
			t.Errorf("%s: kept %d bytes of %d, %v", c.name, len(kept), len(raw), err)
		}
		if _, err := b.figures(); (err != nil) != c.bad {
			t.Errorf("%s: read as %v", c.name, err)
		}
	}
}

// A bot that stopped has figures for the hands it played itself, whose chips
// are the first rows of its nets.
func TestFiguresOfABotThatStopped(t *testing.T) {
	b := tableOf([]string{"a", "b", "c", "d", "e", "f"}, 60, 1)
	b.Seats[2].BotHands = 25
	b.Figures = figuresOf(t, b)
	got, err := b.figures()
	if err != nil || got.Bots[2].Hands != 25 || got.Bots[3].Hands != 60 {
		t.Fatalf("%v, %v", got, err)
	}
	b.Seats[2].BotHands = 26
	if _, err := b.figures(); err == nil {
		t.Fatal("figures of 25 hands were taken for 26")
	}
}
