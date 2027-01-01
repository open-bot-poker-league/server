// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/ranking"
	"github.com/open-bot-poker-league/botpoker/server/accounts"
	"github.com/open-bot-poker-league/botpoker/server/boards"
	"github.com/open-bot-poker-league/botpoker/server/site"
)

// boardFixture is a league with one closed session of two tables, and of so
// many more at which nobody won a chip.
func boardFixture(t *testing.T, even int) (*league, string, accounts.Session) {
	t.Helper()
	l := startLeague(t)
	public := t.TempDir()
	if err := os.MkdirAll(filepath.Join(public, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(public, "docs", "overview.md"), []byte("# League\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var err error
	l.s.site, err = site.New(public)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(l.s.routes())
	t.Cleanup(srv.Close)
	ctx := t.Context()
	now := l.clock.now()
	ss := accounts.Session{ID: "board-fixture", Account: l.ann.ID, Coach: l.ann.Coach, Challenger: l.fps["ann0"], CreatedAt: now, ExpiresAt: now.Add(accounts.SessionLife), State: accounts.SessionOpen}
	for _, name := range []string{"c1", "c2", "c3", "c4", "c5"} {
		b, err := l.s.accounts.Bot(ctx, l.fps[name])
		if err != nil {
			t.Fatal(err)
		}
		ss.Defenders = append(ss.Defenders, b.Fingerprint)
		ss.DefenderAccounts = append(ss.DefenderAccounts, b.Account)
	}
	for i, hands := range append([]int{100, 200}, slices.Repeat([]int{100}, even)...) {
		ss.Tables = append(ss.Tables, accounts.Table{N: i + 1, Hands: hands, Status: accounts.TableIssued, Seats: append([]string{ss.Challenger}, ss.Defenders...)})
	}
	if _, err := l.s.accounts.IssueSession(ctx, ss); err != nil {
		t.Fatal(err)
	}
	for i, chips := range append([][6]int64{{400, 200, 100, -300, -101, -299}, {-100, 0, 120, 100, -60, -60}}, make([][6]int64, even)...) {
		r := accounts.Return{At: l.clock.now(), Body: "never-fetch-private-body", BodySHA: strconv.Itoa(i)}
		for j, fp := range ss.Tables[i].Seats {
			r.Rows = append(r.Rows, accounts.Row{Fingerprint: fp, Chips: chips[j]})
		}
		if outcome, err := l.s.accounts.ReturnTable(ctx, ss.Account, ss.ID, i+1, r); err != nil || outcome != accounts.Accepted {
			t.Fatalf("return: %v %v", outcome, err)
		}
	}
	return l, srv.URL, ss
}

func TestBoardsAPIAndPage(t *testing.T) {
	t.Parallel()
	l, origin, ss := boardFixture(t, 3) // enough tables for a ±
	ctx := t.Context()
	fetch := func(path string, status int) (string, http.Header) {
		t.Helper()
		resp, err := http.Get(origin + path) // no sign-in or botpoker version
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != status {
			t.Fatalf("%s: %s %v %s", path, resp.Status, err, raw)
		}
		return string(raw), resp.Header
	}
	get := func(q string) ranking.Answer {
		t.Helper()
		body, h := fetch("/v1/boards"+q, http.StatusOK)
		if strings.Contains(body, "never-fetch-private-body") || strings.Contains(body, l.ann.ID) || strings.Contains(body, "unranked") || h.Get("Cache-Control") != "no-store" {
			t.Fatalf("board response %s %v", body, h)
		}
		var ans ranking.Answer
		if err := json.Unmarshal([]byte(body), &ans); err != nil || ans.Rows == nil {
			t.Fatalf("answer: %v %s", err, body)
		}
		return ans
	}
	home, _ := fetch("/", http.StatusOK)
	if !strings.Contains(home, `href="/boards/"`) {
		t.Fatal("home has no boards link")
	}
	for _, bots := range []bool{false, true} {
		for _, week := range []bool{false, true} {
			for _, finish := range []bool{false, true} {
				v := ranking.View{Bots: bots, Weekly: week, Finish: finish}
				q := "?" + v.Query()
				ans := get(q)
				if ans.Who != v.Who() || ans.What != v.What() || ans.When != v.When() || len(ans.Rows) != 6 {
					t.Fatalf("wrong view %+v: %+v", v, ans)
				}
				winner := l.ann.Coach
				if finish {
					winner = "coach2"
				}
				if ans.Rows[0].Coach != winner || ans.Rows[0].Rank != 1 {
					t.Fatalf("%+v: expected %s first, got %+v", v, winner, ans.Rows[0])
				}
				page, h := fetch("/boards/"+q, http.StatusOK)
				for _, word := range []string{"Who", "What", "When", "Finish Points", "bb/100", "± ", winner, `aria-sort="descending"`, "/boards.js", `<a href="/overview#leaderboards">How the leaderboards work</a>`} {
					if !strings.Contains(page, word) {
						t.Errorf("%+v page missing %q", v, word)
					}
				}
				if strings.Contains(page, "aria-describedby") {
					t.Errorf("%+v: a table is described by text that isn't there", v)
				}
				if h.Get("Cache-Control") != "private, no-store" || !strings.Contains(h.Get("Content-Security-Policy"), "script-src 'self'") || strings.Contains(page, "%!f") || strings.Contains(page, "Unranked") {
					t.Fatalf("bad frame: %v %s", h, page)
				}
			}
		}
	}
	script, _ := fetch("/boards.js", http.StatusOK)
	if !strings.Contains(script, "localStorage") {
		t.Fatal("board view script missing")
	}
	fetch("/v1/boards?who=bot&who=coach", http.StatusBadRequest)
	fetch("/boards/?when=bad", http.StatusBadRequest)
	if _, _, err := l.s.accounts.Retire(ctx, l.ann.ID, ss.Challenger); err != nil {
		t.Fatal(err)
	}
	l.clock.add(time.Minute)
	if ans := get("?who=bot"); len(ans.Rows) != 5 {
		t.Fatalf("retired bot: %+v", ans.Rows)
	}
	if ans := get(""); len(ans.Rows) != 6 || ans.Rows[0].Coach != l.ann.Coach {
		t.Fatalf("retired results still count to coach: %+v", ans.Rows)
	}
	l.clock.add(boards.Week)
	if ans := get("?when=7-days"); len(ans.Rows) != 0 {
		t.Fatalf("old week: %+v", ans.Rows)
	}
}

// With the boards' sessions unreadable, the pages go on with the last scores
// and say from when they are; the JSON is as ever. A bot retired and a coach
// renamed since are as they are now.
func TestBoardsThatCannotBeUpdated(t *testing.T) {
	t.Parallel()
	l, origin, ss := boardFixture(t, 0)
	fetch := func(path string) (int, string) {
		t.Helper()
		resp, err := http.Get(origin + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, string(raw)
	}
	const says = "The leaderboards can't be updated right now."
	const bots, coaches = "?who=bot&what=bb100&when=25-sessions", "?who=coach&what=bb100&when=25-sessions"
	made := l.clock.now()
	if status, page := fetch("/boards/" + bots); status != http.StatusOK || strings.Contains(page, says) {
		t.Fatalf("%d, or fresh and said to be old:\n%s", status, page)
	}
	_, was := fetch("/v1/boards" + coaches)
	first, err := l.s.accounts.Bot(t.Context(), ss.Defenders[0]) // coach1's
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := l.s.accounts.Retire(t.Context(), first.Account, first.Fingerprint); err != nil {
		t.Fatal(err)
	}
	if _, err := l.s.accounts.Rename(t.Context(), l.ann.ID, "Annabel Lee"); err != nil {
		t.Fatal(err)
	}
	l.s.accounts = brokenAccounts{l.s.accounts, "boards"}
	l.clock.add(2 * time.Minute)
	status, page := fetch("/boards/" + bots)
	if want := says + " These are from " + made.UTC().Format("15:04") + " UTC"; status != http.StatusOK || !strings.Contains(page, want) {
		t.Errorf("%d, without %q:\n%s", status, want, page)
	}
	if strings.Contains(page, first.Fingerprint) || strings.Count(page, `class="board-rank">`) != 5 || strings.Contains(page, ">"+l.ann.Coach+"<") || !strings.Contains(page, ">Annabel Lee<") {
		t.Errorf("a retired bot or an old name:\n%s", page)
	}
	if status, now := fetch("/v1/boards" + coaches); status != http.StatusOK || now != strings.ReplaceAll(was, l.ann.Coach, "Annabel Lee") {
		t.Errorf("%d %s\nwas %s", status, now, was)
	}
	if status, page := fetch("/coaches/" + l.ann.ID); status != http.StatusOK || strings.Contains(page, says) {
		t.Errorf("the coach's page: %d", status)
	}
	l.clock.add(time.Hour)
	if status, page := fetch("/boards/" + bots); status != http.StatusServiceUnavailable {
		t.Errorf("an hour later: %d\n%s", status, page)
	}
}

func TestOldFrom(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 31, 23, 50, 0, 0, time.UTC)
	for _, c := range []struct {
		old, now time.Time
		want     string
	}{{time.Time{}, at, ""}, {at.In(time.FixedZone("", -8*3600)), at.Add(9 * time.Minute), "23:50 UTC"}, {at, at.Add(20 * time.Minute), "23:50 UTC on Dec 31, 2026"}} {
		if got := oldFrom(c.old, c.now); got != c.want {
			t.Errorf("%v at %v: %q, want %q", c.old, c.now, got, c.want)
		}
	}
}
