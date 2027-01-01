// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/limits"
	"github.com/open-bot-poker-league/botpoker/internal/pooldraw"
	"github.com/open-bot-poker-league/botpoker/internal/token"
	"github.com/open-bot-poker-league/botpoker/server/accounts"
)

// league is a server with a pool: coach ann (testToken) with bots
// ann0..ann2, eight other coaches with one bot each (coach1..coach8, their
// bots c1..c8), and the OBPL Team with three (team0..team2).
type league struct {
	url   string
	dir   string
	s     *server
	ann   accounts.Account
	toks  map[string]string // coach -> token
	fps   map[string]string // bot -> fingerprint
	clock *testClock
}

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(time.Millisecond)
	return c.t
}

func (c *testClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// fpFor is a fingerprint made from name.
func fpFor(name string) string { return fmt.Sprintf("%064x", []byte(name))[:64] }

func startLeague(t *testing.T) *league {
	t.Helper()
	url, dir, s := startWith(t, "")
	return newLeague(t, url, dir, s)
}

// newLeague gives s, at url, with coach ann signed up, a league's pool.
func newLeague(t *testing.T, url, dir string, s *server) *league {
	t.Helper()
	l := &league{url: url, dir: dir, s: s, toks: map[string]string{"ann": testToken}, fps: map[string]string{}, clock: &testClock{t: time.Date(2027, 1, 4, 12, 0, 0, 0, time.UTC)}}
	s.now = l.clock.now
	ctx := context.Background()
	var err error
	if l.ann, err = s.accounts.Account(ctx, token.Hash(testToken)); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		l.publish(t, l.ann.ID, fmt.Sprintf("ann%d", i), "")
	}
	for i := 1; i <= 8; i++ {
		coach := fmt.Sprintf("coach%d", i)
		l.toks[coach] = newToken(t)
		a := signUp(t, s, coach, l.toks[coach])
		l.publish(t, a.ID, fmt.Sprintf("c%d", i), "")
	}
	l.toks["team"] = newToken(t)
	team, err := s.accounts.Issue(ctx, accounts.Identity{Provider: "team", UID: "obpl-team"}, limits.TeamCoach, token.Hash(l.toks["team"]), "test")
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		l.publish(t, team.ID, fmt.Sprintf("team%d", i), "")
	}
	return l
}

// publish files bot name for account, published by botpoker sdk ("" for
// one that didn't say).
func (l *league) publish(t *testing.T, account, name, sdk string) {
	t.Helper()
	fp := fpFor(name)
	l.fps[name] = fp
	l.clock.add(time.Second)
	if _, _, err := l.s.accounts.Publish(context.Background(), account, accounts.Bot{Fingerprint: fp, Name: name, Version: "1", Upload: "up-" + name, SDK: sdk}); err != nil {
		t.Fatal(err)
	}
}

// do sends a request as coach ("" for no one), and gives back the status
// and the body.
func (l *league) do(t *testing.T, coach, method, path string, body []byte) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, l.url+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("User-Agent", "botpoker/9.9.9")
	if coach != "" {
		req.Header.Set("Authorization", "Bearer "+l.toks[coach])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func (l *league) issue(t *testing.T, coach, bot string) (int, sessionAnswer, []byte) {
	t.Helper()
	status, raw := l.do(t, coach, http.MethodPost, "/v1/sessions", []byte(`{"challenger":"`+l.fps[bot]+`"}`))
	var a sessionAnswer
	if status == http.StatusCreated {
		if err := json.Unmarshal(raw, &a); err != nil {
			t.Fatal(err)
		}
	}
	return status, a, raw
}

func errorOf(raw []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	json.Unmarshal(raw, &e)
	return e.Error
}

// A session: the challenger and the same five defenders at every table,
// the challenger in chair 0, the five in the seating order, each table
// with a deal seed of its own; never another of ann's bots; one bot per
// coach but the Team's; the draw seed kept and never sent.
func TestIssueSession(t *testing.T) {
	t.Parallel()
	l := startLeague(t)
	ctx := context.Background()
	coach1, err := l.s.accounts.Account(ctx, token.Hash(l.toks["coach1"]))
	if err != nil {
		t.Fatal(err)
	}
	team, err := l.s.accounts.Account(ctx, token.Hash(l.toks["team"]))
	if err != nil {
		t.Fatal(err)
	}
	l.publish(t, coach1.ID, "c1b", "") // a second bot of one coach: at most one of the two sits
	teamTwice, coach1Drawn := false, 0
	for round := range 40 {
		status, a, raw := l.issue(t, "ann", "ann0")
		if status != http.StatusCreated {
			t.Fatalf("issue: %d %s", status, raw)
		}
		if strings.Contains(string(raw), "draw") {
			t.Fatalf("the answer names the draw: %s", raw)
		}
		if a.Challenger != l.fps["ann0"] || len(a.Defenders) != 5 || len(a.Tables) != limits.SessionTables {
			t.Fatalf("session: %s", raw)
		}
		owners := map[string]int{} // by account: names are only labels
		for _, d := range a.Defenders {
			b, err := l.s.accounts.Bot(ctx, d)
			if err != nil {
				t.Fatal(err)
			}
			if b.Account == l.ann.ID {
				t.Fatalf("round %d drew ann's own bot %s", round, b.Name)
			}
			owners[b.Account]++
		}
		for account, k := range owners {
			if k > 1 && account != team.ID {
				t.Fatalf("round %d seats %d bots of account %s", round, k, account)
			}
			if k > 1 {
				teamTwice = true
			}
		}
		coach1Drawn += owners[coach1.ID]
		seeds := map[string]bool{}
		for i, tb := range a.Tables {
			if tb.N != i+1 || tb.Hands != limits.SessionHands || tb.Seats[0] != a.Challenger || len(tb.Seats) != 6 {
				t.Fatalf("table %d: %+v", i+1, tb)
			}
			for j, k := range seating(i) {
				if tb.Seats[j+1] != a.Defenders[k] {
					t.Fatalf("table %d chair %d: %s, not defender %d", i+1, j+1, tb.Seats[j+1], k)
				}
			}
			if v, err := strconv.ParseUint(tb.Seed, 10, 64); err != nil || v == 0 || seeds[tb.Seed] {
				t.Fatalf("table %d's seed %q", i+1, tb.Seed)
			}
			seeds[tb.Seed] = true
		}
		stored, err := l.s.accounts.Session(context.Background(), a.ID)
		if err != nil || stored.DrawSeed == 0 || stored.Coach != "ann" || stored.Botpoker != "botpoker/9.9.9" || len(stored.DefenderAccounts) != 5 || !stored.ScoresMissing {
			t.Fatalf("stored: %+v, %v", stored, err)
		}
		abandon(t, l, a.ID, 20)
		l.clock.add(limits.SessionCooldown)
	}
	if !teamTwice {
		t.Error("no session in 40 seated two of the Team's bots")
	}
	if coach1Drawn == 0 {
		t.Error("no session in 40 drew a bot of the coach with two")
	}
}

// Over a session's 20 tables every bot sits every number of seats to the
// left of every other bot four times.
func TestSeatingBalanced(t *testing.T) {
	type key struct{ a, b, off int }
	count := map[key]int{}
	for tb := range limits.SessionTables {
		chairs := []int{-1} // the challenger
		for _, k := range seating(tb) {
			chairs = append(chairs, k)
		}
		seen := map[int]bool{}
		for _, c := range chairs {
			if seen[c] {
				t.Fatalf("table %d seats %d twice: %v", tb, c, chairs)
			}
			seen[c] = true
		}
		for i := range chairs {
			for j := range chairs {
				if i != j {
					count[key{chairs[i], chairs[j], (j - i + 6) % 6}]++
				}
			}
		}
	}
	for a := -1; a < 5; a++ {
		for b := -1; b < 5; b++ {
			for off := 1; off < 6; off++ {
				if a != b && count[key{a, b, off}] != 4 {
					t.Errorf("bot %d sits %d seats left of %d %d times", b, off, a, count[key{a, b, off}])
				}
			}
		}
	}
}

// The seating, as the spec writes it.
func TestSeatingFormula(t *testing.T) {
	want := []string{
		"[0 1 2 3 4]", "[1 2 3 4 0]", "[2 3 4 0 1]", "[3 4 0 1 2]", "[4 0 1 2 3]",
		"[0 2 4 1 3]", "[1 3 0 2 4]", "[2 4 1 3 0]", "[3 0 2 4 1]", "[4 1 3 0 2]",
		"[0 3 1 4 2]", "[1 4 2 0 3]", "[2 0 3 1 4]", "[3 1 4 2 0]", "[4 2 0 3 1]",
		"[0 4 3 2 1]", "[1 0 4 3 2]", "[2 1 0 4 3]", "[3 2 1 0 4]", "[4 3 2 1 0]",
	}
	for tb, w := range want {
		if got := fmt.Sprint(seating(tb)); got != w {
			t.Errorf("table %d: %s, want %s", tb, got, w)
		}
	}
}

// The draw depends on the pool and the draw seed only: the same seed, the
// same five, in the same order; deal seeds don't enter it.
func TestOneDrawPerSession(t *testing.T) {
	var pool []pooldraw.Bot
	for i := range 30 {
		pool = append(pool, pooldraw.Bot{Fingerprint: fpFor(fmt.Sprint("b", i)), Owner: fmt.Sprint("o", i%12)})
	}
	ch := pool[0]
	differ := false
	for seed := uint64(1); seed < 50; seed++ {
		a, err := draw(context.Background(), pool, ch, seed)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := draw(context.Background(), pool, ch, seed)
		if fmt.Sprint(a) != fmt.Sprint(b) {
			t.Fatalf("seed %d drew %v, then %v", seed, a, b)
		}
		c, _ := draw(context.Background(), pool, ch, seed+1000)
		differ = differ || fmt.Sprint(a) != fmt.Sprint(c)
	}
	if !differ {
		t.Error("every draw seed drew the same five")
	}
}

// A bot published by a botpoker older than the oldest whose bots load
// is never drawn; one whose botpoker isn't known is.
func TestDrawOnlyLoadableBots(t *testing.T) {
	t.Parallel()
	l := startLeague(t)
	coach := "old"
	l.toks[coach] = newToken(t)
	a := signUp(t, l.s, coach, l.toks[coach])
	l.publish(t, a.ID, "ancient", "botpoker/0.0.9")
	bots, err := l.s.drawable(context.Background(), mustPool(t, l))
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, b := range bots {
		names[b.Name] = true
		if b.Team != strings.HasPrefix(b.Name, "team") {
			t.Errorf("%s: Team %v", b.Name, b.Team)
		}
	}
	if names["ancient"] || !names["c1"] {
		t.Fatalf("drawable: %v", names)
	}
}

func mustPool(t *testing.T, l *league) []accounts.Bot {
	pool, err := l.s.accounts.Pool(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return pool
}

func TestIssueRefusals(t *testing.T) {
	t.Parallel()
	l := startLeague(t)
	if _, _, err := l.s.accounts.Retire(context.Background(), l.ann.ID, l.fps["ann2"]); err != nil {
		t.Fatal(err)
	}
	l.fps["nobody"] = fpFor("nobody")
	for _, c := range []struct {
		coach, body string
		status      int
		says        string
	}{
		{"", `{"challenger":"` + l.fps["ann0"] + `"}`, http.StatusUnauthorized, ""},
		{"ann", `{"challenger":"ABC"}`, http.StatusBadRequest, "is not a fingerprint"},
		{"ann", `{"challenger":"` + l.fps["ann0"] + `","seed":1}`, http.StatusBadRequest, "not one JSON object"},
		{"ann", `{"challenger":"` + l.fps["nobody"] + `"}`, http.StatusNotFound, "no bot"},
		{"ann", `{"challenger":"` + l.fps["c1"] + `"}`, http.StatusForbidden, "not one of your bots"},
		{"ann", `{"challenger":"` + l.fps["ann2"] + `"}`, http.StatusConflict, "is retired"},
	} {
		status, raw := l.do(t, c.coach, http.MethodPost, "/v1/sessions", []byte(c.body))
		if status == http.StatusConflict && !strings.Contains(string(raw), `"retired":true`) {
			t.Errorf("the retired 409 has no marker: %s", raw)
		}
		if status != c.status || !strings.Contains(errorOf(raw), c.says) {
			t.Errorf("%s as %q: %d %s; want %d saying %q", c.body, c.coach, status, raw, c.status, c.says)
		}
	}
	status, a, raw := l.issue(t, "ann", "ann0")
	if status != http.StatusCreated {
		t.Fatalf("issue: %d %s", status, raw)
	}
	status, _, raw = l.issue(t, "ann", "ann1")
	var open struct {
		Error string `json:"error"`
		Open  struct {
			ID, Challenger, Name, Version string
			TablesOpen                    int       `json:"tables_open"`
			ExpiresAt                     time.Time `json:"expires_at"`
		} `json:"open_session"`
	}
	json.Unmarshal(raw, &open)
	if status != http.StatusConflict || open.Open.ID != a.ID || open.Open.Name != "ann0" || open.Open.TablesOpen != 20 || !open.Open.ExpiresAt.Equal(a.ExpiresAt) ||
		!strings.Contains(open.Error, "`botpoker abandon`, or `botpoker league --abandon` in botpoker 0.3.10 and older") {
		t.Fatalf("a second session: %d %s", status, raw)
	}
}

// A pool that can't seat five under the coach rule: 409, in the draw's
// words.
// A test or the gate may play shorter sessions, never longer ones: a
// table of more than limits.SessionHands hands could not be returned
// within limits.TableUploadBytes.
func TestSessionSizes(t *testing.T) {
	s := &server{}
	for _, c := range []struct{ tables, hands int }{{0, 600}, {21, 600}, {20, 0}, {20, 601}, {1, 100_000}} {
		if err := s.setSessions(c.tables, c.hands); err == nil {
			t.Errorf("%d tables of %d hands taken", c.tables, c.hands)
		}
	}
	for _, c := range []struct{ tables, hands int }{{1, 1}, {20, 600}, {3, 30}} {
		if err := s.setSessions(c.tables, c.hands); err != nil || s.sessionTables != c.tables || s.sessionHands != c.hands {
			t.Errorf("%d tables of %d hands: %v", c.tables, c.hands, err)
		}
	}
}

func TestPoolTooSmall(t *testing.T) {
	t.Parallel()
	url, _, s := startWith(t, "")
	ann, _ := s.accounts.Account(context.Background(), token.Hash(testToken))
	l := &league{url: url, s: s, ann: ann, toks: map[string]string{"ann": testToken}, fps: map[string]string{}, clock: &testClock{t: time.Now()}}
	s.now = l.clock.now
	l.publish(t, ann.ID, "a", "")
	for i := range 3 {
		tok := newToken(t)
		acc := signUp(t, s, fmt.Sprint("coach", i), tok)
		l.publish(t, acc.ID, fmt.Sprint("x", i), "")
		l.publish(t, acc.ID, fmt.Sprint("y", i), "")
	}
	status, _, raw := l.issue(t, "ann", "a")
	if status != http.StatusConflict || !strings.Contains(errorOf(raw), "a league table needs 5 defenders; the pool can supply only 3") || !strings.Contains(string(raw), `"pool":true`) {
		t.Fatalf("%d %s", status, raw)
	}
}

// tableOf is a table's body for seats, each hand's nets random and summing
// to 0, every chair's bot playing every hand.
func tableOf(seats []string, hands int, seed uint64) tableBody {
	r := rand.New(rand.NewPCG(seed, 1))
	b := tableBody{Hands: hands, Digest: strings.Repeat("ab", 32), SDKVersion: "0.2.0", BotpokerVersion: "botpoker/9.9.9"}
	cols := make([]int64, len(seats))
	for range hands {
		row := make([]int64, len(seats))
		var sum int64
		for c := 1; c < len(seats); c++ {
			row[c] = int64(r.IntN(2001) - 1000)
			sum += row[c]
		}
		row[0] = -sum
		for c := range row {
			cols[c] += row[c]
		}
		b.Nets = append(b.Nets, row)
	}
	for c, fp := range seats {
		b.Seats = append(b.Seats, seatBody{Fingerprint: fp, Chips: cols[c], BotHands: hands})
	}
	return b
}

func encode(t *testing.T, v any) []byte {
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func (l *league) upload(t *testing.T, coach, id string, n int, raw []byte) (int, []byte) {
	t.Helper()
	return l.do(t, coach, http.MethodPost, fmt.Sprintf("/v1/sessions/%s/tables/%d", id, n), raw)
}

func TestReturnTable(t *testing.T) {
	t.Parallel()
	l := startLeague(t)
	_, a, _ := l.issue(t, "ann", "ann0")
	seats := a.Tables[0].Seats
	good := tableOf(seats, limits.SessionHands, 1)
	raw := encode(t, good)
	status, got := l.upload(t, "ann", a.ID, 1, raw)
	if status != http.StatusCreated || string(got) != fmt.Sprintf("{\"counted\":true,\"table\":\"%s/1\"}\n", a.ID) {
		t.Fatalf("upload: %d %s", status, got)
	}
	// The same body again (a retry): 200, the same answer, counted once.
	if status, again := l.upload(t, "ann", a.ID, 1, raw); status != http.StatusOK || string(again) != string(got) {
		t.Fatalf("again: %d %s", status, again)
	}
	other := encode(t, tableOf(seats, limits.SessionHands, 2))
	if status, raw := l.upload(t, "ann", a.ID, 1, other); status != http.StatusConflict || !strings.Contains(string(raw), `"returned":true`) {
		t.Fatalf("another body: %d %s", status, raw)
	}
	for i, fp := range seats {
		st, err := l.s.accounts.BotStats(context.Background(), fp)
		bb := float64(good.Seats[i].Chips) * 100 / float64(limits.SessionHands*limits.BigBlind)
		if err != nil || st.Rows != 1 || st.Sum != bb || (i == 0) != (st.ChallengerRows == 1) {
			t.Fatalf("stats of chair %d: %+v, %v; want a row of %v", i, st, err, bb)
		}
	}
	stored, _ := l.s.accounts.Session(context.Background(), a.ID)
	ret := stored.Tables[0].Return
	if ret == nil || ret.Uploader != l.ann.ID || ret.Digest != good.Digest || ret.SDK != "0.2.0" || ret.Botpoker != "botpoker/9.9.9" || len(ret.Rows) != 6 {
		t.Fatalf("stored return: %+v", ret)
	}
	kept, err := os.ReadFile(filepath.Join(l.dir, filepath.FromSlash(ret.Body)))
	if err != nil || !bytes.Equal(kept, raw) || !strings.HasPrefix(ret.Body, "tables/"+a.ID+"/1-") {
		t.Fatalf("kept body %s: %v", ret.Body, err)
	}
	// Another coach's session, a table it hasn't, no such session.
	l.toks["coach1"] = l.toks["coach1"]
	for _, c := range []struct {
		coach, id string
		n         int
		status    int
	}{
		{"coach1", a.ID, 2, http.StatusForbidden},
		{"ann", a.ID, 21, http.StatusNotFound},
		{"ann", a.ID, 0, http.StatusNotFound},
		{"ann", "nosuch", 2, http.StatusNotFound},
		{"", a.ID, 2, http.StatusUnauthorized},
	} {
		if status, raw := l.upload(t, c.coach, c.id, c.n, encode(t, tableOf(a.Tables[1].Seats, limits.SessionHands, 3))); status != c.status {
			t.Errorf("%s/%d as %q: %d %s; want %d", c.id, c.n, c.coach, status, raw, c.status)
		}
	}
	// Over the cap: 413.
	big := append(encode(t, tableOf(a.Tables[1].Seats, limits.SessionHands, 3)), bytes.Repeat([]byte(" "), limits.TableUploadBytes)...)
	if status, raw := l.upload(t, "ann", a.ID, 2, big); status != http.StatusRequestEntityTooLarge {
		t.Errorf("over the cap: %d %s", status, raw)
	}
}

// Each check refuses a body right in every other way, saying which.
func TestReturnTableChecks(t *testing.T) {
	t.Parallel()
	l := startLeague(t)
	_, a, _ := l.issue(t, "ann", "ann0")
	seats := a.Tables[1].Seats
	for _, c := range []struct {
		name   string
		change func(b *tableBody)
		says   string
	}{
		{"hands", func(b *tableBody) { b.Hands = 599 }, "the table has 599 hands; it was issued for 600"},
		{"nets", func(b *tableBody) { b.Nets = b.Nets[:599] }, "nets for 599 hands"},
		{"row of 5", func(b *tableBody) { b.Nets[7] = b.Nets[7][:5] }, "hand 8 has nets for 5 chairs"},
		{"reordered", func(b *tableBody) { b.Seats[1], b.Seats[2] = b.Seats[2], b.Seats[1] }, "chair 1 is"},
		{"swapped", func(b *tableBody) { b.Seats[3].Fingerprint = fpFor("c9") }, "chair 3 is"},
		{"five seats", func(b *tableBody) { b.Seats = b.Seats[:5] }, "the table has 5 seats"},
		{"sum", func(b *tableBody) { b.Nets[9][0]++; b.Seats[0].Chips++ }, "hand 10's nets sum to 1"},
		{"chips", func(b *tableBody) { b.Seats[4].Chips += 100 }, "chair 4's chips"},
		{"chair 0's chips", func(b *tableBody) { b.Seats[0].Chips-- }, "chair 0's chips"},
		{"the last chair swapped", func(b *tableBody) { b.Seats[5].Fingerprint = fpFor("c9") }, "chair 5 is"},
		{"huge", func(b *tableBody) { b.Nets[0][0], b.Nets[0][1] = 1<<62, -(1 << 62) }, "out of range"},
		{"a win over the most", func(b *tableBody) { setHand(b, 599, 200_001, -40_001, -40_000, -40_000, -40_000, -40_000) }, "hand 600: chair 0's net 200001 is out of range"},
		{"a loss over the most", func(b *tableBody) { setHand(b, 0, 40_001, 0, 0, 0, 0, -40_001) }, "hand 1: chair 5's net -40001 is out of range"},
		{"a stopped bot's chips", func(b *tableBody) {
			b.Seats[2].Fault, b.Seats[2].FaultHand, b.Seats[2].BotHands, b.Seats[2].FaultKind = "x", 40, 40, "trap"
			b.Seats[2].Chips -= 100
		}, "chair 2's chips"},
		{"bot hands", func(b *tableBody) { b.Seats[2].BotHands = 601 }, "chair 2's bot played 601"},
		{"fault with no kind", func(b *tableBody) { b.Seats[2].Fault, b.Seats[2].FaultHand, b.Seats[2].BotHands = "x", 40, 40 }, "chair 2's fault"},
		{"fault past its hands", func(b *tableBody) {
			b.Seats[2].Fault, b.Seats[2].FaultHand, b.Seats[2].BotHands, b.Seats[2].FaultKind = "x", 40, 41, "deadline"
		}, "chair 2's fault"},
		{"no fault, short", func(b *tableBody) { b.Seats[5].BotHands = 599 }, "chair 5 has no fault"},
		{"no fault, a hand", func(b *tableBody) { b.Seats[5].FaultHand = 3 }, "chair 5 has no fault"},
		{"no fault, a kind", func(b *tableBody) { b.Seats[5].FaultKind = "trap" }, "chair 5 has no fault"},
		{"kind not a word", func(b *tableBody) {
			b.Seats[2].Fault, b.Seats[2].FaultHand, b.Seats[2].BotHands, b.Seats[2].FaultKind = "x", 4, 4, "Trap!"
		}, "chair 2's fault"},
		{"fault text too long", func(b *tableBody) {
			b.Seats[2].Fault, b.Seats[2].FaultHand, b.Seats[2].BotHands, b.Seats[2].FaultKind = strings.Repeat("x", limits.FaultBytes-1), 4, 4, "trap"
		}, "over 2048 bytes as a JSON string"},
		{"fault text too long escaped", func(b *tableBody) { // each < is \u003c: 342 of them are 2,054 bytes
			b.Seats[2].Fault, b.Seats[2].FaultHand, b.Seats[2].BotHands, b.Seats[2].FaultKind = strings.Repeat("<", 342), 4, 4, "trap"
		}, "over 2048 bytes as a JSON string"},
		{"digest", func(b *tableBody) { b.Digest = strings.Repeat("AB", 32) }, "the digest"},
		{"version", func(b *tableBody) { b.BotpokerVersion = "" }, "botpoker_version"},
	} {
		b := tableOf(seats, limits.SessionHands, 5)
		c.change(&b)
		status, raw := l.upload(t, "ann", a.ID, 2, encode(t, b))
		if status != http.StatusBadRequest || !strings.Contains(errorOf(raw), c.says) || !strings.Contains(string(raw), `"bad_table":true`) {
			t.Errorf("%s: %d %s; want 400 saying %q, marked bad_table", c.name, status, raw, c.says)
		}
	}
	for body, want := range map[string]int{`{"hands":`: http.StatusBadRequest, `{"later":1}`: http.StatusBadRequest,
		strings.Repeat(" ", limits.TableUploadBytes+1): http.StatusRequestEntityTooLarge} {
		if status, raw := l.upload(t, "ann", a.ID, 2, []byte(body)); status != want || !strings.Contains(string(raw), `"bad_table":true`) {
			t.Errorf("%.20q: %d %s; want %d, marked bad_table", body, status, raw, want)
		}
	}
	// No answer about the session, rather than the table's body, has the mark.
	for id, want := range map[string]int{a.ID: http.StatusForbidden, strings.Repeat("0", 32): http.StatusNotFound} {
		if status, raw := l.upload(t, "coach1", id, 2, []byte(`{}`)); status != want || strings.Contains(string(raw), "bad_table") {
			t.Errorf("another coach's table: %d %s", status, raw)
		}
	}
	// Faults it takes: one at a hand, one before hand 1 (a bot that would
	// not load, sat out), and the longest of each kind of character.
	b := tableOf(seats, limits.SessionHands, 5)
	b.Seats[2].Fault, b.Seats[2].FaultHand, b.Seats[2].BotHands, b.Seats[2].FaultKind = "bot ran out of time at decision 7", 40, 40, "deadline"
	b.Seats[3].Fault, b.Seats[3].FaultHand, b.Seats[3].BotHands, b.Seats[3].FaultKind = "could not download: 503", 0, 0, "not loaded"
	b.Seats[4].Fault, b.Seats[4].FaultHand, b.Seats[4].BotHands, b.Seats[4].FaultKind = strings.Repeat("x", limits.FaultBytes-2), 9, 9, "trap"
	b.Seats[5].Fault, b.Seats[5].FaultHand, b.Seats[5].BotHands, b.Seats[5].FaultKind = strings.Repeat("<", (limits.FaultBytes-2)/6), 9, 9, "trap"
	if status, raw := l.upload(t, "ann", a.ID, 2, encode(t, b)); status != http.StatusCreated {
		t.Fatalf("faults: %d %s", status, raw)
	}
	if st, _ := l.s.accounts.BotStats(context.Background(), seats[0]); st.Rows != 1 {
		t.Fatalf("refused bodies counted: %+v", st)
	}
	// The most a chair can win and lose in a hand: six full stacks in one
	// pot, won by one.
	b = tableOf(a.Tables[2].Seats, limits.SessionHands, 5)
	setHand(&b, 0, 200_000, -40_000, -40_000, -40_000, -40_000, -40_000)
	setHand(&b, 599, -40_000, -40_000, -40_000, -40_000, -40_000, 200_000)
	if status, raw := l.upload(t, "ann", a.ID, 3, encode(t, b)); status != http.StatusCreated {
		t.Fatalf("the most a chair can win and lose: %d %s", status, raw)
	}
}

// setHand gives hand i of b, from 0, these nets, and the chairs' chips to match.
func setHand(b *tableBody, i int, nets ...int64) {
	for c, x := range nets {
		b.Seats[c].Chips += x - b.Nets[i][c]
	}
	b.Nets[i] = nets
}

// Every table returned: the session is done and the coach can start
// another; 20 rows on every one of its six bots. Then abandon and expiry.
func TestSessionEnds(t *testing.T) {
	t.Parallel()
	l := startLeague(t)
	_, a, _ := l.issue(t, "ann", "ann0")
	var wg sync.WaitGroup
	for i, tb := range a.Tables {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if status, raw := l.upload(t, "ann", a.ID, i+1, encode(t, tableOf(tb.Seats, tb.Hands, uint64(i)))); status != http.StatusCreated {
				t.Errorf("table %d: %d %s", i+1, status, raw)
			}
		}()
	}
	wg.Wait()
	for _, fp := range append([]string{a.Challenger}, a.Defenders...) {
		if st, _ := l.s.accounts.BotStats(context.Background(), fp); st.Rows != 20 {
			t.Fatalf("%s: %+v", fp, st)
		}
	}
	if status, raw := l.do(t, "ann", http.MethodGet, "/v1/sessions/current", nil); status != http.StatusNotFound || !strings.Contains(string(raw), `"none_open":true`) {
		t.Fatalf("current after done: %d %s", status, raw)
	}

	// Abandoned after three tables: those three count, 17 don't, and a
	// table returned after is too late.
	status, b, raw := l.issue(t, "ann", "ann1")
	if status != http.StatusCreated {
		t.Fatalf("second session: %d %s", status, raw)
	}
	for n := 1; n <= 3; n++ {
		l.upload(t, "ann", b.ID, n, encode(t, tableOf(b.Tables[n-1].Seats, 600, uint64(n))))
	}
	status, raw = l.do(t, "ann", http.MethodGet, "/v1/sessions/current", nil)
	var cur sessionAnswer
	json.Unmarshal(raw, &cur)
	if status != http.StatusOK || cur.ID != b.ID || cur.Tables[2].Status != "returned" || cur.Tables[3].Status != "issued" || cur.Tables[3].Seed != b.Tables[3].Seed {
		t.Fatalf("current: %d %s", status, raw)
	}
	if status, raw := l.do(t, "coach1", http.MethodPost, "/v1/sessions/"+b.ID+"/abandon", nil); status != http.StatusForbidden {
		t.Fatalf("abandon as another coach: %d %s", status, raw)
	}
	until := abandon(t, l, b.ID, 17)
	want := fmt.Sprintf("{\"missing\":17,\"cooldown_until\":%q}\n", until.Format(time.RFC3339Nano))
	if status, raw := l.do(t, "ann", http.MethodPost, "/v1/sessions/"+b.ID+"/abandon", nil); status != http.StatusOK || string(raw) != want {
		t.Fatalf("abandon again: %d %s, want %s", status, raw, want)
	}
	if status, raw := l.upload(t, "ann", b.ID, 4, encode(t, tableOf(b.Tables[3].Seats, 600, 4))); status != http.StatusGone || !strings.Contains(string(raw), `"too_late":true`) {
		t.Fatalf("after abandon: %d %s", status, raw)
	}
	if st, _ := l.s.accounts.BotStats(context.Background(), b.Challenger); st.Rows != 3 || st.Missing != 17 {
		t.Fatalf("ann1's stats: %+v", st)
	}

	// Expired: a table after SessionLife is too late, and the session no
	// longer blocks the next; its missing tables start a cooldown from the
	// expiry.
	l.clock.add(limits.SessionCooldown)
	_, c, _ := l.issue(t, "ann", "ann1")
	l.clock.add(accounts.SessionLife)
	// Too late comes before the body's checks: a wrong body is still 410.
	if status, raw := l.upload(t, "ann", c.ID, 2, []byte(`{"hands":1}`)); status != http.StatusGone {
		t.Fatalf("a wrong body after expiry: %d %s", status, raw)
	}
	if status, raw := l.upload(t, "ann", c.ID, 1, encode(t, tableOf(c.Tables[0].Seats, 600, 1))); status != http.StatusGone {
		t.Fatalf("after expiry: %d %s", status, raw)
	}
	if status, _, raw := l.issue(t, "ann", "ann0"); status != http.StatusTooManyRequests {
		t.Fatalf("issue at expiry: %d %s", status, raw)
	}
	l.clock.add(limits.SessionCooldown)
	if status, _, raw := l.issue(t, "ann", "ann0"); status != http.StatusCreated {
		t.Fatalf("issue a cooldown after expiry: %d %s", status, raw)
	}
}

// abandon gives up session id as ann, which has want tables missing, and
// says until when ann's cooldown runs: Cooldown from the abandon.
func abandon(t *testing.T, l *league, id string, want int) time.Time {
	t.Helper()
	before := l.clock.now() // the test clock moves on a millisecond a read
	status, raw := l.do(t, "ann", http.MethodPost, "/v1/sessions/"+id+"/abandon", []byte("{}"))
	after := l.clock.now()
	var got struct {
		Missing       int       `json:"missing"`
		CooldownUntil time.Time `json:"cooldown_until"`
	}
	if status != http.StatusOK || json.Unmarshal(raw, &got) != nil || got.Missing != want || got.CooldownUntil.IsZero() {
		t.Fatalf("abandon: %d %s; want %d missing and a cooldown", status, raw, want)
	}
	if at := got.CooldownUntil.Add(-limits.SessionCooldown); !at.After(before) || !at.Before(after) {
		t.Fatalf("abandon: cooldown until %s, abandoned between %s and %s", got.CooldownUntil, before, after)
	}
	return got.CooldownUntil
}

// An issue in the coach's cooldown is refused 429, saying until when, in
// the answer and its Retry-After; it is issued when the cooldown ends.
func TestIssueInTheCooldown(t *testing.T) {
	t.Parallel()
	l := startLeague(t)
	_, a, _ := l.issue(t, "ann", "ann0")
	until := abandon(t, l, a.ID, len(a.Tables))
	l.clock.add(limits.SessionCooldown - 90*time.Second)
	req, _ := http.NewRequest(http.MethodPost, l.url+"/v1/sessions", strings.NewReader(`{"challenger":"`+l.fps["ann0"]+`"}`))
	req.Header.Set("User-Agent", "botpoker/9.9.9")
	req.Header.Set("Authorization", "Bearer "+l.toks["ann"])
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var said struct {
		Error         string    `json:"error"`
		Cooldown      bool      `json:"cooldown"`
		CooldownUntil time.Time `json:"cooldown_until"`
	}
	json.Unmarshal(raw, &said)
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") != "90" || !said.Cooldown || !said.CooldownUntil.Equal(until) ||
		!strings.Contains(said.Error, until.UTC().Format("2006-01-02 15:04 MST")) {
		t.Fatalf("issue in the cooldown: %d, Retry-After %q, %s", resp.StatusCode, resp.Header.Get("Retry-After"), raw)
	}
	l.clock.add(90 * time.Second)
	if status, _, raw := l.issue(t, "ann", "ann0"); status != http.StatusCreated {
		t.Fatalf("issue when the cooldown ends: %d %s", status, raw)
	}
}

// A session names the memory peak of each of its bots that has one, the
// challenger's too, and none of any other bot's.
func TestASessionSaysItsBotsMemoryPeaks(t *testing.T) {
	t.Parallel()
	l := startLeague(t)
	ctx := context.Background()
	_, a, raw := l.issue(t, "ann", "ann0")
	if len(a.Tables) == 0 || strings.Contains(string(raw), "memory_peak") {
		t.Fatalf("with no bot measured: %s", raw)
	}
	abandon(t, l, a.ID, 20)
	l.clock.add(limits.SessionCooldown)

	peaks := map[string]int64{}
	add := func(account, name string, peak int64) {
		l.fps[name] = fpFor(name)
		peaks[l.fps[name]] = peak
		l.clock.add(time.Second)
		if _, _, err := l.s.accounts.Publish(ctx, account, accounts.Bot{Fingerprint: l.fps[name], Name: name, Version: "1", Upload: "up-" + name, MemoryPeak: peak}); err != nil {
			t.Fatal(err)
		}
	}
	add(l.ann.ID, "mine", 7<<20)
	for i := 1; i <= 8; i++ { // each replaces the coach's bot without a peak
		coach := fmt.Sprintf("coach%d", i)
		acc, err := l.s.accounts.Account(ctx, token.Hash(l.toks[coach]))
		if err != nil {
			t.Fatal(err)
		}
		add(acc.ID, fmt.Sprintf("measured%d", i), int64(i)<<20)
	}
	some, none := 0, 0
	for range 10 {
		status, a, raw := l.issue(t, "ann", "mine")
		if status != http.StatusCreated {
			t.Fatalf("issue: %d %s", status, raw)
		}
		want := map[string]int64{l.fps["mine"]: 7 << 20}
		for _, d := range a.Defenders {
			if p := peaks[d]; p != 0 {
				want[d] = p
				some++
			} else {
				none++
			}
		}
		if !maps.Equal(a.MemoryPeaks, want) {
			t.Fatalf("peaks %v, want %v", a.MemoryPeaks, want)
		}
		_, body := l.do(t, "ann", http.MethodGet, "/v1/sessions/current", nil)
		var open sessionAnswer
		if err := json.Unmarshal(body, &open); err != nil || open.ID != a.ID || !maps.Equal(open.MemoryPeaks, want) {
			t.Fatalf("the open session: %v %s", err, body)
		}
		abandon(t, l, a.ID, 20)
		l.clock.add(limits.SessionCooldown)
	}
	if some == 0 || none == 0 {
		t.Fatalf("%d defenders with a peak, %d without: the draws show one case only", some, none)
	}
}
