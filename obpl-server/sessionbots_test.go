// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/open-bot-poker-league/botpoker/internal/limits"
	"github.com/open-bot-poker-league/botpoker/internal/token"
	"github.com/open-bot-poker-league/botpoker/server/accounts"
)

// startSized is startLeague where every bot that can sit at a table of
// "mine" (ann's) has a name, a version, sizes and, but for mine, a peak of
// its own.
func startSized(t *testing.T) *league {
	t.Helper()
	l := startLeague(t)
	account := func(coach string) string {
		t.Helper()
		acc, err := l.s.accounts.Account(t.Context(), token.Hash(l.toks[coach]))
		if err != nil {
			t.Fatal(err)
		}
		return acc.ID
	}
	retire := func(coach, name string) {
		t.Helper()
		if _, _, err := l.s.accounts.Retire(t.Context(), account(coach), l.fps[name]); err != nil {
			t.Fatal(err)
		}
	}
	publish := func(coach, name string, k int64) {
		t.Helper()
		l.fps[name] = fpFor(name)
		b := accounts.Bot{Fingerprint: fpFor(name), Name: name, Version: fmt.Sprintf("1.0.%d", k), Upload: "up-" + name,
			WasmBytes: 1000 + k, DataBytes: k * 100 << 20, MemoryPeak: (300 + k) << 20}
		if name == "mine" {
			b.MemoryPeak = 0
		}
		if _, _, err := l.s.accounts.Publish(t.Context(), account(coach), b); err != nil {
			t.Fatal(err)
		}
	}
	publish("ann", "mine", 0)
	for i := int64(1); i <= 8; i++ {
		coach := fmt.Sprintf("coach%d", i)
		publish(coach, fmt.Sprintf("sized%d", i), i)
		retire(coach, fmt.Sprintf("c%d", i))
	}
	for i := range 3 {
		retire("team", fmt.Sprintf("team%d", i))
	}
	return l
}

// published is ss's six bots, challenger first, as the store has them.
func (l *league) published(t *testing.T, a sessionAnswer) []accounts.Bot {
	t.Helper()
	var bots []accounts.Bot
	for _, fp := range append([]string{a.Challenger}, a.Defenders...) {
		b, err := l.s.accounts.Bot(context.Background(), fp)
		if err != nil {
			t.Fatal(err)
		}
		bots = append(bots, b)
	}
	return bots
}

// Every answer that shows a session names its six bots and their sizes, the
// same after two of them have been retired and are out of the pool.
func TestASessionNamesItsBots(t *testing.T) {
	t.Parallel()
	l := startSized(t)
	key := strings.Repeat("5", 64)
	status, a, _ := l.start(t, "ann", "mine", key)
	if status != http.StatusCreated {
		t.Fatalf("start: %d", status)
	}
	var want []botAnswer
	bots := l.published(t, a)
	for _, b := range bots {
		if b.WasmBytes == 0 || b.Name == "" {
			t.Fatalf("a bot with nothing to tell it by: %+v", b)
		}
		want = append(want, botAnswer{b.Fingerprint, b.Name, b.Version, b.WasmBytes, b.DataBytes})
	}
	if len(want) != 6 || !reflect.DeepEqual(a.Bots, want) {
		t.Fatalf("bots %+v, want %+v", a.Bots, want)
	}
	for _, b := range []accounts.Bot{bots[0], bots[3]} {
		if _, _, err := l.s.accounts.Retire(t.Context(), b.Account, b.Fingerprint); err != nil {
			t.Fatal(err)
		}
	}
	if _, raw := l.do(t, "ann", http.MethodGet, "/v1/pool", nil); strings.Contains(string(raw), bots[0].Fingerprint) || strings.Contains(string(raw), bots[3].Fingerprint) {
		t.Fatalf("still in the pool: %s", raw)
	}
	if status, again, _ := l.start(t, "ann", "mine", key); status != http.StatusOK || !reflect.DeepEqual(again.Bots, want) {
		t.Errorf("started again: %d %+v, want %+v", status, again.Bots, want)
	}
	status, raw := l.do(t, "ann", http.MethodGet, "/v1/sessions/current", nil)
	var open sessionAnswer
	if err := json.Unmarshal(raw, &open); status != http.StatusOK || err != nil || !reflect.DeepEqual(open.Bots, want) {
		t.Errorf("current: %d %s, want %+v", status, raw, want)
	}
}

// A returned table may say at which of its decisions a bot failed, and what
// each bot's memory was held to. What can't be is refused; the rest is kept as
// sent, and a memory limit that isn't the session's own is logged.
func TestATableSaysDecisionsAndMemoryLimits(t *testing.T) {
	t.Parallel()
	l := startSized(t)
	url, log := logged(t, l.s)
	l.url = url
	_, a, raw := l.issue(t, "ann", "mine")
	if len(a.Tables) == 0 {
		t.Fatalf("issue: %s", raw)
	}
	limit := map[string]uint64{}
	for _, b := range l.published(t, a) {
		limit[b.Fingerprint] = limits.MemoryLimit(b.MemoryPeak, b.DataBytes)
	}
	// A peak filed while the session is played changes nothing in it.
	if _, err := l.s.accounts.SetMemoryPeak(t.Context(), a.Challenger, 5<<20); err != nil {
		t.Fatal(err)
	}
	at := func(d int64) *int64 { return &d }
	bytes := func(m uint64) *uint64 { return &m }
	full := func(n int) tableBody {
		b := failedAt(failedAt(tableOf(a.Tables[n-1].Seats, limits.SessionHands, uint64(n)), 2, "trap", 40), 3, "not loaded", 0)
		b.Seats[2].FaultDecision, b.Seats[3].FaultDecision = at(97), at(0)
		for c := range b.Seats {
			b.Seats[c].MemoryLimit = bytes(limit[b.Seats[c].Fingerprint])
		}
		return b
	}
	for _, c := range []struct {
		name   string
		change func(b *tableBody)
		says   string
	}{
		{"a decision and no fault", func(b *tableBody) { b.Seats[1].FaultDecision = at(1) }, "chair 1 has no fault but fault_decision 1"},
		{"decision 0 in a hand", func(b *tableBody) { b.Seats[2].FaultDecision = at(0) }, "chair 2's fault is at hand 40 and decision 0"},
		{"a decision before hand 1", func(b *tableBody) { b.Seats[3].FaultDecision = at(1) }, "chair 3's fault is at hand 0 and decision 1"},
		{"below 0", func(b *tableBody) { b.Seats[2].FaultDecision = at(-1) }, "decision -1"},
		{"out of range", func(b *tableBody) { b.Seats[2].FaultDecision = at(maxDecision + 1) }, "decision 1073741825"},
		{"no memory", func(b *tableBody) { *b.Seats[4].MemoryLimit = 0 }, "chair 4's memory limit is 0 bytes"},
		{"more than a seat holds", func(b *tableBody) { *b.Seats[5].MemoryLimit = limits.MemoryBytes + 1 }, "chair 5's memory limit is 1073741825 bytes"},
	} {
		b := full(1)
		c.change(&b)
		if status, raw := l.upload(t, "ann", a.ID, 1, encode(t, b)); status != http.StatusBadRequest || !strings.Contains(errorOf(raw), c.says) {
			t.Errorf("%s: %d %s; want 400 saying %q", c.name, status, raw, c.says)
		}
	}

	const route = "POST /v1/sessions/{id}/tables/{n}"
	tableLine := func(n int) map[string]any {
		return event("table", route, "account", l.ann.ID, "session", a.ID, "table", float64(n))
	}
	log.take(t)
	sent := encode(t, full(1))
	for _, want := range []int{http.StatusCreated, http.StatusOK} {
		if status, raw := l.upload(t, "ann", a.ID, 1, sent); status != want {
			t.Fatalf("upload: %d %s, want %d", status, raw, want)
		}
	}
	log.one(t, "a table with the session's own limits, sent twice", tableLine(1))
	stored, err := l.s.accounts.Session(t.Context(), a.ID)
	if err != nil || stored.Tables[0].Return == nil {
		t.Fatalf("stored: %+v, %v", stored, err)
	}
	kept, err := os.ReadFile(filepath.Join(l.dir, filepath.FromSlash(stored.Tables[0].Return.Body)))
	if err != nil || string(kept) != string(sent) || strings.Count(string(kept), `"memory_limit":`) != 6 || !strings.Contains(string(kept), `"fault_decision":97`) {
		t.Fatalf("kept %.300s, %v", kept, err)
	}

	// A chair with no fault may say decision 0, and any chair may say nothing.
	b := full(2)
	b.Seats[0].FaultDecision, b.Seats[2].FaultDecision, b.Seats[5].MemoryLimit = at(0), nil, nil
	if status, raw := l.upload(t, "ann", a.ID, 2, encode(t, b)); status != http.StatusCreated {
		t.Errorf("some left out: %d %s", status, raw)
	}
	b = full(3)
	for c := range b.Seats {
		b.Seats[c].FaultDecision, b.Seats[c].MemoryLimit = nil, nil
	}
	old := encode(t, b)
	if strings.Contains(string(old), "memory_limit") || strings.Contains(string(old), "fault_decision") {
		t.Fatalf("not an older botpoker's body: %.300s", old)
	}
	if status, raw := l.upload(t, "ann", a.ID, 3, old); status != http.StatusCreated {
		t.Errorf("all left out: %d %s", status, raw)
	}
	log.take(t)

	// Limits that aren't the session's own: the table counts, once, and each
	// is logged, once.
	b = full(4)
	less, more := b.Seats[0], b.Seats[4]
	*b.Seats[0].MemoryLimit--
	*b.Seats[4].MemoryLimit++
	odd := encode(t, b)
	for _, want := range []int{http.StatusCreated, http.StatusOK} {
		if status, raw := l.upload(t, "ann", a.ID, 4, odd); status != want {
			t.Fatalf("other limits: %d %s, want %d", status, raw, want)
		}
	}
	warning := func(chair int, st seatBody, sent uint64) map[string]any {
		m := event("memory_limit", route, "account", l.ann.ID, "session", a.ID, "table", 4.0, "chair", float64(chair),
			"fingerprint", st.Fingerprint, "sent_bytes", float64(sent), "expected_bytes", float64(limit[st.Fingerprint]))
		m["severity"] = "WARNING"
		return m
	}
	want := []map[string]any{tableLine(4), warning(0, less, limit[less.Fingerprint]-1), warning(4, more, limit[more.Fingerprint]+1)}
	if got := log.take(t); !reflect.DeepEqual(got, want) {
		t.Errorf("log lines\n%v\nwant\n%v", got, want)
	}

	// Nor is a table lost when the bots can't be read to compare.
	l.s.accounts = &unreadBot{Store: l.s.accounts, fp: a.Defenders[2]}
	if status, raw := l.upload(t, "ann", a.ID, 5, encode(t, full(5))); status != http.StatusCreated {
		t.Errorf("a bot can't be read: %d %s", status, raw)
	}
}

// unreadBot is a store that can't read bot fp.
type unreadBot struct {
	accounts.Store
	fp string
}

func (u *unreadBot) Bot(ctx context.Context, fp string) (accounts.Bot, error) {
	if fp == u.fp {
		return accounts.Bot{}, errors.New("the store is away")
	}
	return u.Store.Bot(ctx, fp)
}

// A start whose answer fails because a bot can't be read makes no session,
// or, if it has made one, leaves it: the same key then gives one session.
func TestAStartAgainAfterABotCantBeRead(t *testing.T) {
	t.Parallel()
	l := startSized(t)
	whole, key := l.s.accounts, strings.Repeat("6", 64)
	for _, name := range []string{"sized1", "sized2", "sized3"} { // five are left to draw, so all five sit
		b, err := whole.Bot(t.Context(), l.fps[name])
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := whole.Retire(t.Context(), b.Account, b.Fingerprint); err != nil {
			t.Fatal(err)
		}
	}
	away := &unreadBot{Store: whole, fp: l.fps["sized4"]}
	l.s.accounts = away
	if status, _, _ := l.start(t, "ann", "mine", key); status != http.StatusInternalServerError {
		t.Fatalf("the first start: %d", status)
	}
	if _, err := whole.CurrentSession(t.Context(), l.ann.ID); !errors.Is(err, accounts.ErrNoSession) || l.issued(t, "mine") != 0 {
		t.Fatalf("a session was filed: %v, %d tables", err, l.issued(t, "mine"))
	}
	l.s.accounts = whole
	status, a, _ := l.start(t, "ann", "mine", key)
	if status != http.StatusCreated {
		t.Fatalf("again: %d", status)
	}
	l.s.accounts = away
	if status, _, _ := l.start(t, "ann", "mine", key); status != http.StatusInternalServerError {
		t.Fatalf("the session is there, a bot can't be read: %d", status)
	}
	l.s.accounts = whole
	status, again, _ := l.start(t, "ann", "mine", key)
	if status != http.StatusOK || again.ID != a.ID || !reflect.DeepEqual(again.Bots, a.Bots) || again.Tables[19].Seed != a.Tables[19].Seed || l.issued(t, "mine") != 20 {
		t.Fatalf("again: %d %+v, want the session %s", status, again, a.ID)
	}
}
