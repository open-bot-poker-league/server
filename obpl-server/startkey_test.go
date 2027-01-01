// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-bot-poker-league/botpoker/server/accounts"
)

// start asks for a session for bot with keys as start keys.
func (l *league) start(t *testing.T, coach, bot string, keys ...string) (int, sessionAnswer, map[string]json.RawMessage) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, l.url+"/v1/sessions", strings.NewReader(`{"challenger":"`+l.fps[bot]+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("User-Agent", "botpoker/9.9.9")
	req.Header.Set("Authorization", "Bearer "+l.toks[coach])
	req.Header[startKey] = keys
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var all map[string]json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&all); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(all)
	var a sessionAnswer
	if resp.StatusCode < 300 {
		if err := json.Unmarshal(raw, &a); err != nil {
			t.Fatal(err)
		}
	}
	return resp.StatusCode, a, all
}

func (l *league) issued(t *testing.T, bot string) int {
	t.Helper()
	st, err := l.s.accounts.BotStats(context.Background(), l.fps[bot])
	if err != nil {
		t.Fatal(err)
	}
	return st.Issued
}

// A start asked for again is the same session, whatever has happened to its
// bot since. The key is one coach's and one bot's.
func TestAStartKeyStartsOneSession(t *testing.T) {
	t.Parallel()
	l := startLeague(t)
	key, other := fpFor("key"), fpFor("other key")
	status, first, _ := l.start(t, "ann", "ann0", key)
	if status != http.StatusCreated || len(first.ID) != 32 {
		t.Fatalf("the start: %d %q", status, first.ID)
	}
	again := func(when string) {
		t.Helper()
		status, a, all := l.start(t, "ann", "ann0", key)
		for i := range a.Tables {
			if a.Tables[i].Status != accounts.TableIssued {
				t.Errorf("%s: table %d is %q", when, i+1, a.Tables[i].Status)
			}
			a.Tables[i].Status = ""
		}
		if status != http.StatusOK || !reflect.DeepEqual(a, first) {
			t.Fatalf("%s: %d %s, not the session started", when, status, all)
		}
	}
	again("at once")
	if status, _, all := l.start(t, "ann", "ann1", key); status != http.StatusConflict || string(all["other_bot"]) != "true" {
		t.Errorf("for another bot: %d %s", status, all)
	}
	if status, _, all := l.start(t, "ann", "ann0", other); status != http.StatusConflict || all["open_session"] == nil {
		t.Errorf("another key: %d %s", status, all)
	}
	if status, _, all := l.start(t, "ann", "ann0"); status != http.StatusConflict || all["open_session"] == nil {
		t.Errorf("no key: %d %s", status, all)
	}
	if status, a, all := l.start(t, "coach1", "c1", key); status != http.StatusCreated || a.ID == first.ID {
		t.Errorf("the same key from another coach: %d %s", status, all)
	}
	if _, _, err := l.s.accounts.Retire(context.Background(), l.ann.ID, l.fps["ann0"]); err != nil {
		t.Fatal(err)
	}
	again("with the bot retired")
	if n := l.issued(t, "ann0"); n != len(first.Tables) {
		t.Errorf("%d tables issued", n)
	}
}

// A key whose session has closed says so, however it closed, and starts no
// other: not in the cooldown, and not after it.
func TestAStartKeyOfAClosedSession(t *testing.T) {
	t.Parallel()
	for _, how := range []string{accounts.SessionAbandoned, accounts.SessionExpired} {
		t.Run(how, func(t *testing.T) {
			l := startLeague(t)
			key := fpFor("key")
			_, first, _ := l.start(t, "ann", "ann0", key)
			if how == accounts.SessionAbandoned {
				abandon(t, l, first.ID, len(first.Tables))
			} else {
				l.clock.add(accounts.SessionLife) // and nobody has looked since
			}
			for _, wait := range []time.Duration{0, 48 * time.Hour} {
				l.clock.add(wait)
				status, _, all := l.start(t, "ann", "ann0", key)
				var c struct {
					ID, State       string
					ClosedAt        time.Time `json:"closed_at"`
					Missing, Tables int
				}
				json.Unmarshal(all["session_closed"], &c)
				if status != http.StatusConflict || c.ID != first.ID || c.State != how || c.Missing != len(first.Tables) || c.Tables != len(first.Tables) ||
					c.ClosedAt.IsZero() || how == accounts.SessionExpired && !c.ClosedAt.Equal(first.ExpiresAt) {
					t.Fatalf("after %v: %d %s", wait, status, all)
				}
			}
			if status, a, all := l.start(t, "ann", "ann0", fpFor("new key")); status != http.StatusCreated || a.ID == first.ID {
				t.Errorf("a new key: %d %s", status, all)
			}
		})
	}
}

// A refusal files nothing under the key: the same key starts the session
// once the refusal's reason is gone.
func TestARefusedStartKeyIsStillGood(t *testing.T) {
	t.Parallel()
	l := startLeague(t)
	_, a, _ := l.start(t, "ann", "ann0", fpFor("first"))
	key := fpFor("key")
	if status, _, _ := l.start(t, "ann", "ann1", key); status != http.StatusConflict {
		t.Fatalf("with a session open: %d", status)
	}
	until := abandon(t, l, a.ID, len(a.Tables))
	if status, _, _ := l.start(t, "ann", "ann1", key); status != http.StatusTooManyRequests {
		t.Fatalf("in the cooldown: %d", status)
	}
	l.clock.add(until.Sub(l.clock.now()))
	if status, _, all := l.start(t, "ann", "ann1", key); status != http.StatusCreated {
		t.Fatalf("after it: %d %s", status, all)
	}
}

// Many of the same start at once: one makes the session, and all get it.
func TestAStartKeySentAtOnce(t *testing.T) {
	t.Parallel()
	l := startLeague(t)
	var wg sync.WaitGroup
	statuses, ids := make([]int, 12), make([]string, 12)
	for i := range ids {
		wg.Go(func() {
			status, a, _ := l.start(t, "ann", "ann0", fpFor("key"))
			statuses[i], ids[i] = status, a.ID
		})
	}
	wg.Wait()
	made := 0
	for i := range ids {
		if statuses[i] == http.StatusCreated {
			made++
		} else if statuses[i] != http.StatusOK {
			t.Errorf("%d", statuses[i])
		}
		if ids[i] == "" || ids[i] != ids[0] {
			t.Errorf("sessions %q and %q", ids[0], ids[i])
		}
	}
	if made != 1 || l.issued(t, "ann0") != 20 {
		t.Errorf("%d made it, %d tables issued", made, l.issued(t, "ann0"))
	}
}

// meanwhileStore is a store that runs do once, before it first reads a bot
// or, if atIssue, before it first issues a session.
type meanwhileStore struct {
	accounts.Store
	atIssue bool
	ran     atomic.Bool
	do      func()
}

func (m *meanwhileStore) Bot(ctx context.Context, fp string) (accounts.Bot, error) {
	if !m.atIssue && !m.ran.Swap(true) {
		m.do()
	}
	return m.Store.Bot(ctx, fp)
}

func (m *meanwhileStore) IssueSession(ctx context.Context, s accounts.Session) (accounts.Session, error) {
	if m.atIssue && !m.ran.Swap(true) {
		m.do()
	}
	return m.Store.IssueSession(ctx, s)
}

// A start that finds no session of its own, while the same start makes one:
// it gets that one, as one made before, whether it would now have made another
// or been refused because the bot was retired too.
func TestAStartKeyWhoseSessionIsMadeMeanwhile(t *testing.T) {
	t.Parallel()
	for _, retired := range []bool{false, true} {
		l := startLeague(t)
		var first sessionAnswer
		store := &meanwhileStore{Store: l.s.accounts, atIssue: !retired}
		store.do = func() {
			var status int
			if status, first, _ = l.start(t, "ann", "ann0", fpFor("key")); status != http.StatusCreated {
				t.Errorf("the first: %d", status)
			}
			if retired {
				if _, _, err := store.Store.Retire(context.Background(), l.ann.ID, l.fps["ann0"]); err != nil {
					t.Error(err)
				}
			}
		}
		l.s.accounts = store
		status, a, all := l.start(t, "ann", "ann0", fpFor("key"))
		if status != http.StatusOK || first.ID == "" || a.ID != first.ID || a.Tables[0].Status != accounts.TableIssued {
			t.Errorf("bot retired %v: the second: %d %s; want session %q", retired, status, all, first.ID)
		}
	}
}

func TestAStartKeyIs64HexDigits(t *testing.T) {
	t.Parallel()
	l := startLeague(t)
	good := strings.Repeat("ab", 32)
	for _, keys := range [][]string{{""}, {good[1:]}, {good + "a"}, {strings.ToUpper(good)}, {good[1:] + "g"}, {good, good}} {
		if status, _, all := l.start(t, "ann", "ann0", keys...); status != http.StatusBadRequest || !strings.Contains(string(all["error"]), startKey) {
			t.Errorf("%q: %d %s", keys, status, all)
		}
	}
	if n := l.issued(t, "ann0"); n != 0 {
		t.Errorf("%d tables issued", n)
	}
}
