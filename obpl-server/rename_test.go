// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"encoding/json"
	"html"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/ranking"
	"github.com/open-bot-poker-league/botpoker/server/site"
)

// After a rename the coach's new name is everywhere a name is shown: the
// coach's own account, the pool's bots, both boards (from the
// next refresh) and the coach's page; the old name nowhere.
func TestARenamedCoachShowsUnderTheNewName(t *testing.T) {
	t.Parallel()
	l, origin, _ := boardFixture(t, 0)
	old, renamed := l.ann.Coach, "Annabel Lee"
	get := func(path string) string {
		t.Helper()
		resp, err := http.Get(origin + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %s %v", path, resp.Status, err)
		}
		return string(raw)
	}
	// coaches is each board's rows' coach names, coach board and bot board.
	coaches := func() map[bool][]string {
		t.Helper()
		out := map[bool][]string{}
		for _, bots := range []bool{false, true} {
			var ans ranking.Answer
			if err := json.Unmarshal([]byte(get("/v1/boards?"+ranking.View{Bots: bots}.Query())), &ans); err != nil {
				t.Fatal(err)
			}
			for _, r := range ans.Rows {
				out[bots] = append(out[bots], r.Coach)
			}
		}
		return out
	}
	count := func(names []string, name string) int {
		n := 0
		for _, c := range names {
			if c == name {
				n++
			}
		}
		return n
	}
	was := coaches()
	if count(was[false], old) != 1 || count(was[true], old) == 0 {
		t.Fatalf("fixture boards: %v", was)
	}

	if _, err := l.s.accounts.Rename(t.Context(), l.ann.ID, renamed); err != nil {
		t.Fatal(err)
	}
	var me struct{ Account, Coach string }
	if status, raw := l.do(t, "ann", http.MethodGet, "/v1/me", nil); status != http.StatusOK || json.Unmarshal(raw, &me) != nil || me.Coach != renamed || me.Account != l.ann.ID {
		t.Fatalf("/v1/me: %d %s", status, raw)
	}
	status, raw := l.do(t, "ann", http.MethodGet, "/v1/pool", nil)
	var pool []struct{ Fingerprint, Coach string }
	if status != http.StatusOK || json.Unmarshal(raw, &pool) != nil {
		t.Fatalf("/v1/pool: %d %s", status, raw)
	}
	mine := 0
	for _, b := range pool {
		if b.Coach == old {
			t.Fatalf("pool: %s still by %q", b.Fingerprint, old)
		}
		if b.Coach == renamed {
			mine++
		}
	}
	if mine != 3 {
		t.Fatalf("pool: %d bots by %q, want ann's 3: %s", mine, renamed, raw)
	}
	// The boards keep the snapshot they read until it ages out.
	l.clock.add(2 * time.Minute)
	now := coaches()
	for bots, names := range now {
		if count(names, old) != 0 || count(names, renamed) != count(was[bots], old) || len(names) != len(was[bots]) {
			t.Fatalf("board (bots %v) after the rename: %v, before %v", bots, names, was[bots])
		}
	}
	page := html.UnescapeString(get(site.CoachPath(l.ann.ID)))
	// The old name is also the start of the bots' names (ann0): look for
	// it as a whole element's text.
	if !strings.Contains(page, ">"+renamed+"<") || strings.Contains(page, ">"+old+"<") {
		t.Fatalf("coach page: has %q %v, has %q %v", renamed, strings.Contains(page, ">"+renamed+"<"), old, strings.Contains(page, ">"+old+"<"))
	}
}
