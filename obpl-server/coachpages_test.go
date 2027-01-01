// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/limits"
	"github.com/open-bot-poker-league/botpoker/internal/ranking"
	"github.com/open-bot-poker-league/botpoker/internal/token"
	"github.com/open-bot-poker-league/botpoker/server/accounts"
	"github.com/open-bot-poker-league/botpoker/server/boards"
	"github.com/open-bot-poker-league/botpoker/server/site"
	"github.com/open-bot-poker-league/botpoker/server/store"
)

// webLeague is a league with the website and its sign-in, where every coach is
// signed in in a browser.
type webLeague struct {
	*league
	cookies map[string]string
}

func startWebLeague(t *testing.T) *webLeague {
	t.Helper()
	dir := t.TempDir()
	s, err := open(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	signUp(t, s, "ann", testToken)
	ts := httptest.NewUnstartedServer(nil)
	t.Cleanup(ts.Close)
	url := "http://" + ts.Listener.Addr().String()
	if err := s.signIns(url); err != nil {
		t.Fatal(err)
	}
	tree := t.TempDir()
	if err := os.MkdirAll(filepath.Join(tree, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, "docs", "overview.md"), []byte("# Test league\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if s.site, err = site.New(tree); err != nil {
		t.Fatal(err)
	}
	l := &webLeague{newLeague(t, url, dir, s), map[string]string{}}
	if err := s.setSessions(3, 40); err != nil {
		t.Fatal(err)
	}
	ts.Config.Handler = s.routes()
	ts.Start()
	for coach := range l.toks {
		id := accounts.Identity{Provider: "qa", UID: coach}
		if coach == "team" {
			id = accounts.Identity{Provider: "team", UID: "obpl-team"}
		}
		cookie, err := token.NewWeb()
		if err != nil {
			t.Fatal(err)
		}
		code, err := s.accounts.StartLogin(t.Context(), token.Hash(cookie), "test browser", accounts.KindWeb)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.accounts.SignIn(t.Context(), code.Code, accounts.KindWeb, id); err != nil {
			t.Fatal(err)
		}
		l.cookies[coach] = cookie
	}
	return l
}

// get opens path in coach's browser ("" for a visitor), and doesn't follow a
// redirect.
func (l *webLeague) get(t *testing.T, coach, path string) *http.Response {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, l.url+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if coach != "" {
		r.AddCookie(&http.Cookie{Name: "obpl_session", Value: l.cookies[coach]})
	}
	resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(r)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	resp.Body = io.NopCloser(strings.NewReader(string(raw)))
	return resp
}

// play plays a session of coach's bot, giving up all but the first returned
// tables, and gives its record once it has closed. with changes a table's body
// before it is sent.
func (l *webLeague) play(t *testing.T, coach, bot string, returned int, with func(n int, b *tableBody)) accounts.Session {
	t.Helper()
	l.clock.add(limits.SessionCooldown + time.Minute)
	status, a, raw := l.issue(t, coach, bot)
	if status != http.StatusCreated {
		t.Fatalf("issue: %d %s", status, raw)
	}
	for n := 1; n <= returned; n++ {
		b := tableOf(a.Tables[n-1].Seats, a.Tables[n-1].Hands, uint64(l.clock.now().Unix())+uint64(n))
		b.Figures = figuresOf(t, b)
		if with != nil {
			with(n, &b)
		}
		if status, raw := l.upload(t, coach, a.ID, n, encode(t, b)); status != http.StatusCreated {
			t.Fatalf("table %d: %d %s", n, status, raw)
		}
	}
	if returned < len(a.Tables) {
		if status, raw := l.do(t, coach, http.MethodPost, "/v1/sessions/"+a.ID+"/abandon", nil); status != http.StatusOK {
			t.Fatalf("abandon: %d %s", status, raw)
		}
	}
	l.clock.add(2 * time.Minute) // past the boards' snapshot
	ss, err := l.s.accounts.Session(t.Context(), a.ID)
	if err != nil || ss.State == accounts.SessionOpen {
		t.Fatalf("%+v, %v", ss.State, err)
	}
	return ss
}

func (l *webLeague) coachName(t *testing.T, account string) string {
	t.Helper()
	a, err := l.s.accounts.AccountByID(t.Context(), account)
	if err != nil {
		t.Fatal(err)
	}
	if a.Coach == limits.TeamCoach {
		return "team"
	}
	return a.Coach
}

// Who may open a session's page, against the boards as anybody reads them.
func TestWhoMayOpenASession(t *testing.T) {
	t.Parallel()
	l := startWebLeague(t)
	var all []accounts.Session
	for i, c := range [][2]string{{"ann", "ann0"}, {"coach1", "c1"}, {"ann", "ann0"}, {"coach2", "c2"}, {"team", "team0"}, {"ann", "ann1"}} {
		all = append(all, l.play(t, c[0], c[1], 3-i%2, nil))
	}
	l.clock.add(limits.SessionCooldown + time.Minute)
	_, open, _ := l.issue(t, "coach3", "c3")
	l.clock.add(2 * time.Minute)

	top := map[string]bool{} // the bots in a top 10, by the public boards
	for _, view := range []string{"bb100&when=25-sessions", "bb100&when=7-days", "finish&when=25-sessions", "finish&when=7-days"} {
		status, raw := l.do(t, "", http.MethodGet, "/v1/boards?who=bot&what="+view, nil)
		var board struct {
			Rows []struct {
				Rank        int
				Fingerprint string
			}
		}
		if err := json.Unmarshal(raw, &board); err != nil || status != http.StatusOK || len(board.Rows) < 11 {
			t.Fatalf("board %s: %d, %v: %s", view, status, err, raw)
		}
		for _, r := range board.Rows {
			if r.Rank <= 10 {
				top[r.Fingerprint] = true
			}
		}
	}
	newest := map[string]string{}
	for _, ss := range all {
		for _, fp := range append([]string{ss.Challenger}, ss.Defenders...) {
			newest[fp] = ss.ID
		}
	}

	want := func(who, path string, status int) {
		t.Helper()
		resp := l.get(t, who, path)
		if resp.StatusCode != status || resp.Header.Get("Cache-Control") != "private, no-store" {
			t.Errorf("%q opening %s: %d, want %d; %s", who, path, resp.StatusCode, status, resp.Header.Get("Cache-Control"))
		}
	}
	opened, shut := 0, 0
	for _, ss := range all {
		owners := map[string]bool{}
		for _, a := range append([]string{ss.Account}, ss.DefenderAccounts...) {
			owners[l.coachName(t, a)] = true
		}
		for who := range l.cookies {
			for n, fp := range append([]string{ss.Challenger}, ss.Defenders...) {
				status := http.StatusNotFound
				if owners[who] || top[fp] && newest[fp] == ss.ID {
					status = http.StatusOK
					opened++
				} else {
					shut++
				}
				want(who, fmt.Sprintf("/sessions/%s?bot=%d", ss.ID, n), status)
				if !owners[who] {
					want("", fmt.Sprintf("/sessions/%s?bot=%d", ss.ID, n), status)
				}
			}
		}
	}
	if opened == 0 || shut == 0 {
		t.Fatalf("%d opened and %d shut: the test needs both", opened, shut)
	}
	mine := "/sessions/" + all[0].ID
	want("ann", mine, http.StatusOK)
	want("ann", mine+"?table=3", http.StatusOK)
	for _, q := range []string{"?bot=6", "?bot=-1", "?bot=x", "?bot=", "?bot=0&bot=1", "?table=0", "?table=4", "?table=21", "?table=-1", "?table=99999999999999999999"} {
		want("ann", mine+q, http.StatusNotFound)
	}
	want("coach1", "/sessions/"+all[1].ID+"?table=3", http.StatusNotFound) // it went missing
	for _, who := range []string{"", "ann", "coach3"} {
		for _, id := range []string{open.ID, strings.Repeat("0", 32), "x", "..%2f..%2fetc", strings.Repeat("A", 4000)} {
			want(who, "/sessions/"+id, http.StatusNotFound)
		}
	}
	// It is one page, whatever it hides.
	body := func(path string) string {
		raw, _ := io.ReadAll(l.get(t, "", path).Body)
		return string(raw)
	}
	if body("/sessions/"+open.ID) != body("/sessions/"+strings.Repeat("0", 32)) {
		t.Error("the page of a session under way isn't that of none")
	}

	// A bot out of the top 10 takes its link with it.
	for _, ss := range all {
		for n, fp := range append([]string{ss.Challenger}, ss.Defenders...) {
			if !top[fp] || newest[fp] != ss.ID {
				continue
			}
			owner := append([]string{ss.Account}, ss.DefenderAccounts...)[n]
			path := fmt.Sprintf("/sessions/%s?bot=%d", ss.ID, n)
			if _, _, err := l.s.accounts.Retire(t.Context(), owner, fp); err != nil {
				t.Fatal(err)
			}
			want("", path, http.StatusOK) // for as long as the boards show it
			l.clock.add(2 * time.Minute)
			want("", path, http.StatusNotFound)
			want(l.coachName(t, owner), path, http.StatusOK)
			return
		}
	}
	t.Fatal("no bot in a top 10 has a session")
}

// brokenAccounts are accounts in which the calls named in fails fail. Of the
// sessions and bots, only a record that is there does, as a damaged one.
type brokenAccounts struct {
	accounts.Store
	fails string
}

var errBroken = errors.New("fixture: the read failed")

func (b brokenAccounts) BoardSessions(ctx context.Context) ([]accounts.Session, error) {
	if b.fails == "boards" {
		return nil, errBroken
	}
	return b.Store.BoardSessions(ctx)
}

func (b brokenAccounts) Session(ctx context.Context, id string) (accounts.Session, error) {
	ss, err := b.Store.Session(ctx, id)
	if err == nil && b.fails == "record" {
		return accounts.Session{}, errBroken
	}
	return ss, err
}

func (b brokenAccounts) Bot(ctx context.Context, fp string) (accounts.Bot, error) {
	bot, err := b.Store.Bot(ctx, fp)
	if err == nil && b.fails == "record" {
		return accounts.Bot{}, errBroken
	}
	return bot, err
}

func (b brokenAccounts) CurrentSession(ctx context.Context, account string) (accounts.Session, error) {
	if b.fails == "settling" {
		return accounts.Session{}, errBroken
	}
	return b.Store.CurrentSession(ctx, account)
}

func (b brokenAccounts) AccountByID(ctx context.Context, id string) (accounts.Account, error) {
	if b.fails == "coach" {
		return accounts.Account{}, errBroken
	}
	return b.Store.AccountByID(ctx, id)
}

func (b brokenAccounts) Rests(ctx context.Context, after time.Time) ([]accounts.Rest, error) {
	if b.fails == "rests" {
		return nil, errBroken
	}
	return b.Store.Rests(ctx, after)
}

// Whatever fails, who may not see a session or a bot gets what they get for one
// that was never there. Its own coach is told of the failure.
func TestNoFailureTellsWhatIsThere(t *testing.T) {
	t.Parallel()
	l := startWebLeague(t)
	var snap boards.Snapshot
	// public is the first side of a session that anybody may see, private the
	// first that they may not, -1 for none.
	public := func(ss accounts.Session) (public, private int) {
		one, err := boards.SessionOf(ss)
		if err != nil {
			t.Fatal(err)
		}
		return slices.IndexFunc(one.Bots[:], func(fp string) bool { return snap.Public(ss.ID, fp) }), slices.IndexFunc(one.Bots[:], func(fp string) bool { return !snap.Public(ss.ID, fp) })
	}
	isClosed := func(ss accounts.Session) bool { open, _ := public(ss); return open < 0 }
	isHalf := func(ss accounts.Session) bool { open, shut := public(ss); return open >= 0 && shut >= 0 }
	var all []accounts.Session
	// The league draws the opponents, so it takes six sessions or a few more
	// until there is one of each kind.
	for n := 0; n < 6 || !slices.ContainsFunc(all, isClosed) || !slices.ContainsFunc(all, isHalf); n++ {
		if n == 60 {
			t.Fatal("no session with no public side, or none with one of each, in 60")
		}
		c := [][2]string{{"ann", "ann0"}, {"coach1", "c1"}, {"coach2", "c2"}}[n%3]
		all = append(all, l.play(t, c[0], c[1], 3, nil))
		var err error
		if snap, err = l.s.snapshot(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	l.clock.add(limits.SessionCooldown + time.Minute)
	_, answer, _ := l.issue(t, "coach3", "c3")
	expired, err := l.s.accounts.Session(t.Context(), answer.ID)
	if err != nil {
		t.Fatal(err)
	}
	l.clock.add(accounts.SessionLife - time.Second)
	snap, err = l.s.snapshot(t.Context()) // which would settle it
	if err != nil {
		t.Fatal(err)
	}
	l.clock.add(2 * time.Second)
	closed := all[slices.IndexFunc(all, isClosed)]
	half := all[slices.IndexFunc(all, isHalf)]
	open, shut := public(half)
	stranger := func(ss accounts.Session) string {
		for who := range l.cookies {
			a, err := l.s.accounts.Account(t.Context(), token.Hash(l.toks[who]))
			if err != nil {
				t.Fatal(err)
			}
			if a.ID != ss.Account && !slices.Contains(ss.DefenderAccounts, a.ID) {
				return who
			}
		}
		t.Fatal("no stranger to a session")
		return ""
	}
	noSession, noBot := "/sessions/"+strings.Repeat("0", 32), "/bots/"+strings.Repeat("0", 64)

	own := l.coachName(t, closed.Account)
	real, cache := l.s.accounts, l.s.boardCache
	for _, c := range []struct {
		fails             string
		closed, late, bot int // what its own coach gets
	}{
		{"boards", 503, 503, 503},
		{"record", 503, 404, 503}, // the boards don't have the late one yet
		{"settling", 200, 503, 200},
		{"coach", 503, 503, 503},
		{"rests", 200, 200, 503},
	} {
		l.s.accounts, l.s.boardCache = brokenAccounts{real, c.fails}, cache
		if c.fails == "boards" {
			l.s.boardCache = new(boards.Cache)
		}
		same := func(who, path, none string) {
			t.Helper()
			a, b := l.get(t, who, path), l.get(t, who, none)
			x, _ := io.ReadAll(a.Body)
			y, _ := io.ReadAll(b.Body)
			if a.StatusCode != b.StatusCode || string(x) != string(y) {
				t.Errorf("%s fails: %q gets %d for %s, and %d for none", c.fails, who, a.StatusCode, path, b.StatusCode)
			}
		}
		for _, who := range []string{"", stranger(closed)} {
			same(who, "/sessions/"+closed.ID, noSession)
			same(who, "/sessions/"+closed.ID+"?bot=1&table=2", noSession)
		}
		// A side that nobody else may see, of a session with one that anybody may.
		for _, who := range []string{"", stranger(half)} {
			for _, table := range []string{"", "&table=2", "&table=20"} {
				same(who, fmt.Sprintf("/sessions/%s?bot=%d%s", half.ID, shut, table), noSession)
			}
			same(who, fmt.Sprintf("/sessions/%s?bot=%d&table=20", half.ID, open), noSession)
			want := http.StatusOK
			if c.fails == "boards" || c.fails == "record" || c.fails == "coach" {
				want = http.StatusServiceUnavailable
			}
			for _, side := range []string{"", fmt.Sprintf("?bot=%d", open), fmt.Sprintf("?bot=%d&table=2", open)} {
				if got := l.get(t, who, "/sessions/"+half.ID+side).StatusCode; got != want {
					t.Errorf("%s fails: %q gets %d for the public side %q, want %d", c.fails, who, got, side, want)
				}
			}
		}
		same("", "/sessions/"+expired.ID, noSession)
		same(stranger(expired), "/sessions/"+expired.ID, noSession)
		same("coach1", "/bots/"+l.fps["ann0"], noBot)
		for path, x := range map[string]struct {
			who  string
			want int
		}{"/sessions/" + closed.ID: {own, c.closed}, "/sessions/" + expired.ID: {"coach3", c.late}, "/bots/" + l.fps["ann0"]: {"ann", c.bot}} {
			if got := l.get(t, x.who, path).StatusCode; got != x.want {
				t.Errorf("%s fails: its own coach gets %d for %s, want %d", c.fails, got, path, x.want)
			}
		}
	}
}

// A session whose time is up is closed, though nobody asked for it since.
func TestAnExpiredSessionHasAPage(t *testing.T) {
	t.Parallel()
	l := startWebLeague(t)
	_, a, _ := l.issue(t, "ann", "ann0")
	b := tableOf(a.Tables[0].Seats, 40, 1)
	if status, raw := l.upload(t, "ann", a.ID, 1, encode(t, b)); status != http.StatusCreated {
		t.Fatalf("%d %s", status, raw)
	}
	if got := l.get(t, "ann", "/sessions/"+a.ID).StatusCode; got != http.StatusNotFound {
		t.Fatalf("while open: %d", got)
	}
	l.clock.add(accounts.SessionLife + time.Second)
	if got := l.get(t, "ann", "/sessions/"+a.ID).StatusCode; got != http.StatusOK {
		t.Fatalf("expired: %d", got)
	}
}

func TestWhoMayOpenABot(t *testing.T) {
	t.Parallel()
	l := startWebLeague(t)
	l.play(t, "ann", "ann0", 3, nil)
	for _, c := range []struct {
		who, path string
		status    int
	}{
		{"ann", "/bots/" + l.fps["ann0"], http.StatusOK},
		{"ann", "/bots/" + l.fps["ann1"], http.StatusOK}, // no session yet
		{"coach1", "/bots/" + l.fps["ann0"], http.StatusNotFound},
		{"ann", "/bots/" + l.fps["c1"], http.StatusNotFound},
		{"ann", "/bots/" + strings.Repeat("0", 64), http.StatusNotFound},
		{"ann", "/bots/x", http.StatusNotFound},
		{"ann", "/bots", http.StatusOK},
		{"ann", "/sessions", http.StatusOK},
		{"coach8", "/bots", http.StatusOK},
		{"coach8", "/sessions", http.StatusOK},
	} {
		if got := l.get(t, c.who, c.path); got.StatusCode != c.status {
			t.Errorf("%s opening %s: %d, want %d", c.who, c.path, got.StatusCode, c.status)
		}
	}
	// A visitor signs in first, whatever is behind the address.
	for _, path := range []string{"/bots", "/sessions", "/bots/" + l.fps["ann0"], "/bots/" + strings.Repeat("0", 64)} {
		if got := l.get(t, "", path); got.StatusCode != http.StatusSeeOther || got.Header.Get("Location") != l.url+"/signin" {
			t.Errorf("a visitor opening %s: %d to %q", path, got.StatusCode, got.Header.Get("Location"))
		}
	}
	// From another address of the server's, to the one that has the cookie.
	other := strings.Replace(l.url, "127.0.0.1", "localhost", 1)
	r, _ := http.NewRequest(http.MethodGet, other+"/sessions/"+strings.Repeat("0", 32)+"?bot=2&table=3", nil)
	resp, err := http.DefaultTransport.RoundTrip(r)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if want := l.url + "/sessions/" + strings.Repeat("0", 32) + "?bot=2&table=3"; resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != want {
		t.Errorf("from another address: %d to %q", resp.StatusCode, resp.Header.Get("Location"))
	}
}

// data is ss as its page has it, seen from bot n, at table at (-1: all).
func (l *webLeague) data(t *testing.T, ss accounts.Session, n, at int) site.SessionPage {
	t.Helper()
	one, err := boards.SessionOf(ss)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := l.s.snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	p, err := l.s.sessionData(t.Context(), snap, one, ss.Account, n, at)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

// What a session's page has is what its tables were returned with, from every
// side, over all tables and at each.
func TestASessionsData(t *testing.T) {
	t.Parallel()
	l := startWebLeague(t)
	bodies := map[int]tableBody{}
	ss := l.play(t, "ann", "ann0", 3, func(n int, b *tableBody) {
		switch n {
		case 2: // chair 3's bot stopped at hand 10
			st := &b.Seats[3]
			st.BotHands, st.Fault, st.FaultHand, st.FaultKind = 10, "trap", 10, "trap"
			b.Figures = figuresOf(t, *b)
		case 3: // from an older botpoker
			b.Figures = nil
		}
		bodies[n] = *b
	})
	fps := append([]string{ss.Challenger}, ss.Defenders...)
	total := 0.
	for n, fp := range fps {
		p := l.data(t, ss, n, -1)
		net, own, covered, standIn := 0., 0., 0, 0
		for i := range 3 {
			b := bodies[i+1]
			chair := slices.IndexFunc(b.Seats, func(st seatBody) bool { return st.Fingerprint == fp })
			table, line, chips := 0., []float64{0}, int64(0)
			for h, row := range b.Nets {
				chips += row[chair]
				table = float64(chips) / limits.BigBlind
				if h < b.Seats[chair].BotHands {
					line = append(line, table)
				}
			}
			net += table
			own += line[len(line)-1]
			standIn += 40 - b.Seats[chair].BotHands
			if i < 2 {
				covered += b.Seats[chair].BotHands
			}
			if got := p.Lines[i]; got.Hands != b.Seats[chair].BotHands || !reflect.DeepEqual(got.Points, line) || p.Step != 1 {
				t.Errorf("bot %d, table %d: line %+v\nwant %v", n, i+1, got, line)
			}
			if got := p.Tables[i]; !near(got.Net, table) || got.Number != i+1 || got.Hands != 40 {
				t.Errorf("bot %d, table %d: %+v, want net %v", n, i+1, got, table)
			}
			one := l.data(t, ss, n, i)
			if one.Table != i+1 || len(one.Tables) != 3 || one.Tables[i].SE2 == nil || !near(one.Tables[i].Net, table) || !near(one.Bots[n].Net, p.Bots[n].Net) ||
				len(one.Lines) != 1 || !reflect.DeepEqual(one.Lines[0], p.Lines[i]) || one.StandIn != 40-b.Seats[chair].BotHands {
				t.Errorf("bot %d at table %d: %+v", n, i+1, one)
			}
			if (one.Panels == nil) != (i == 2) || i < 2 && (one.Panels.Tables != 1 || one.Panels.Sums.Hands != b.Seats[chair].BotHands) {
				t.Errorf("bot %d at table %d: panels %+v", n, i+1, one.Panels)
			}
		}
		me := p.Bots[n]
		total += me.Net
		if !near(me.Net, net) || me.Hands != 120 || me.Tables != 3 || p.Issued != 3 || p.Chair != n || me.SE2 == nil {
			t.Errorf("bot %d: %+v, want net %v", n, me, net)
		}
		if p.StandIn != standIn || p.Panels == nil || p.Panels.Tables != 2 || p.Panels.Sums.Hands != covered {
			t.Errorf("bot %d: a stand-in for %d hands, want %d; panels over %+v, want %d hands", n, p.StandIn, standIn, p.Panels, covered)
		}
		// Its opponents are the other five, each by its own name.
		if len(p.Panels.Opponents) != 5 || len(p.Panels.Sums.Opponents) != 5 {
			t.Fatalf("bot %d: opponents %v", n, p.Panels.Opponents)
		}
		k := 0
		for m := range fps {
			if m == n {
				continue
			}
			if p.Panels.Opponents[k].Name != p.Bots[m].Name || p.Panels.Sums.Opponents[k].Hands == 0 {
				t.Errorf("bot %d: opponent %d is %+v with %d hands, want %q", n, k, p.Panels.Opponents[k], p.Panels.Sums.Opponents[k].Hands, p.Bots[m].Name)
			}
			k++
		}
		if me.Yours != (n == 0) || !p.By.You || p.By.Name != "ann" || p.Public {
			t.Errorf("bot %d: %+v by %+v", n, me, p.By)
		}
	}
	if !near(total, 0) {
		t.Errorf("the six bots' results add up to %v", total)
	}
}

// Seen by anybody, a session has the results of one bot.
func TestAPublicSessionHasOneSide(t *testing.T) {
	t.Parallel()
	l := startWebLeague(t)
	ss := l.play(t, "ann", "ann0", 3, nil)
	one, _ := boards.SessionOf(ss)
	snap, err := l.s.snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	p, err := l.s.sessionData(t.Context(), snap, one, "", 2, -1)
	if err != nil || !p.Public || p.By.You {
		t.Fatalf("%+v, %v", p, err)
	}
	for i, b := range p.Bots {
		if (b.Scored != site.Scored{}) != (i == 2) || b.Yours || b.Name == "" {
			t.Errorf("bot %d: %+v", i, b)
		}
	}
}

// Over five tables or more, a result's ± is the leaderboards', from its tables.
func TestASessionsPlusMinus(t *testing.T) {
	t.Parallel()
	l := startWebLeague(t)
	if err := l.s.setSessions(6, 40); err != nil {
		t.Fatal(err)
	}
	ss := l.play(t, "ann", "ann0", 6, nil)
	p := l.data(t, ss, 0, -1)
	snap, err := l.s.snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range snap.Rows(ranking.View{Bots: true}) {
		if r.Fingerprint == ss.Challenger && (*r.SE2 != *p.Bots[0].SE2 || r.BB100 != p.Bots[0].BB100 || r.FinishPoints != *p.Bots[0].Points) {
			t.Errorf("the page has %+v ± %v, the board %+v ± %v", p.Bots[0], *p.Bots[0].SE2, r, *r.SE2)
		}
	}
	for k, o := range p.Panels.Opponents {
		if o.Result == nil || o.Result.SE2 == nil || o.Result.BB100 != p.Bots[k+1].BB100 {
			t.Errorf("opponent %d: %+v", k, o)
		}
	}
}

// tablesDown is a store whose tables can't be read just now.
type tablesDown struct{ store.Store }

func (tablesDown) Table(context.Context, string) ([]byte, error) {
	return nil, errors.New("fixture: the store doesn't answer")
}

// A session's sums are kept after the first page, and are the same as when
// worked out again.
func TestASessionsSumsAreKept(t *testing.T) {
	t.Parallel()
	l := startWebLeague(t)
	ss := l.play(t, "ann", "ann0", 3, nil)
	file := filepath.Join(l.dir, "tables", ss.ID, "sums-"+sumsForm+".json")
	if _, err := os.Stat(file); err == nil {
		t.Fatal("kept before any page was opened")
	}
	first := l.data(t, ss, 2, -1)
	kept, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	// With the tables gone, the kept file alone makes the page.
	aside := filepath.Join(t.TempDir(), "t")
	for _, tb := range ss.Tables {
		if err := os.Rename(filepath.Join(l.dir, filepath.FromSlash(tb.Return.Body)), aside+fmt.Sprint(tb.N)); err != nil {
			t.Fatal(err)
		}
	}
	if again := l.data(t, ss, 2, -1); !reflect.DeepEqual(again, first) {
		t.Errorf("from the kept file:\n%+v\nwant\n%+v", again, first)
	}
	// Without it, the page has the results of the record, and nothing is kept.
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	bare := l.data(t, ss, 2, -1)
	if bare.Panels != nil || len(bare.Lines) != 3 || len(bare.Lines[0].Points) != 0 || bare.Bots[2].Net != first.Bots[2].Net || bare.Bots[2].SE2 != nil {
		t.Errorf("with the tables gone: %+v", bare)
	}
	if _, err := os.Stat(file); err == nil {
		t.Error("the sums of tables that are gone were kept")
	}
	// Back again, with one that isn't the body that counted.
	for _, tb := range ss.Tables {
		if err := os.Rename(aside+fmt.Sprint(tb.N), filepath.Join(l.dir, filepath.FromSlash(tb.Return.Body))); err != nil {
			t.Fatal(err)
		}
	}
	body := filepath.Join(l.dir, filepath.FromSlash(ss.Tables[1].Return.Body))
	counted, err := os.ReadFile(body)
	if err != nil {
		t.Fatal(err)
	}
	// The last one reads as the table that counted: only its checksum differs.
	for _, bad := range []string{"{}", string(counted) + "\n"} {
		if err := os.WriteFile(body, []byte(bad), 0o644); err != nil {
			t.Fatal(err)
		}
		if p := l.data(t, ss, 2, -1); p.Panels == nil || p.Panels.Tables != 2 || len(p.Lines[1].Points) != 0 || len(p.Lines[2].Points) == 0 {
			t.Errorf("with one table's body another, of %d bytes: %+v", len(bad), p.Panels)
		}
		if p := l.data(t, ss, 2, 1); p.Panels != nil || len(p.Lines[0].Points) != 0 || p.Tables[1].Net != first.Tables[1].Net {
			t.Errorf("at that table, of %d bytes: %+v", len(bad), p)
		}
		if _, err := os.Stat(file); err == nil {
			t.Fatalf("sums without that table, of %d bytes, were kept", len(bad))
		}
	}
	// A kept file that can't be read is passed over.
	for _, bad := range []string{"", "{", `{"step":1}`, string(kept[:len(kept)/2])} {
		if err := os.WriteFile(file, []byte(bad), 0o644); err != nil {
			t.Fatal(err)
		}
		if p := l.data(t, ss, 2, -1); p.Panels == nil || p.Panels.Tables != 2 {
			t.Errorf("with a kept file of %q: %+v", bad, p.Panels)
		}
	}
}

// failsOnce is a store that fails the first read of each of some tables.
type failsOnce struct {
	store.Store
	mu     sync.Mutex
	tables map[string]bool
}

func (f *failsOnce) Table(ctx context.Context, name string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tables[name] {
		delete(f.tables, name)
		return nil, errors.New("fixture: the store doesn't answer")
	}
	return f.Store.Table(ctx, name)
}

// A table that can't be read just now is left out of the page, and is in the
// next: sums without it are never kept.
func TestATableThatCantBeReadOnce(t *testing.T) {
	t.Parallel()
	l := startWebLeague(t)
	ss := l.play(t, "ann", "ann0", 3, nil)
	body := ss.Tables[1].Return.Body
	l.s.store = &failsOnce{Store: l.s.store, tables: map[string]bool{body: true}}
	if p := l.data(t, ss, 0, -1); p.Panels == nil || p.Panels.Tables != 2 || len(p.Lines[1].Points) != 0 || p.Bots[0].Tables != 3 {
		t.Errorf("the first page: panels %+v, result %+v", p.Panels, p.Bots[0])
	}
	if p := l.data(t, ss, 0, -1); p.Panels == nil || p.Panels.Tables != 3 || len(p.Lines[1].Points) != 41 {
		t.Errorf("the second page: panels %+v", p.Panels)
	}
	l.s.store = &failsOnce{Store: l.s.store, tables: map[string]bool{body: true}}
	if p := l.data(t, ss, 0, 1); p.Panels != nil || p.Tables[1].Net == 0 {
		t.Errorf("the table alone: %+v", p)
	}
	if p := l.data(t, ss, 0, 1); p.Panels == nil {
		t.Error("the table alone, read again, has no panels")
	}
}

// Without the store the pages have what the records have.
func TestAStoreThatFails(t *testing.T) {
	t.Parallel()
	l := startWebLeague(t)
	ss := l.play(t, "ann", "ann0", 3, nil)
	l.s.store = tablesDown{l.s.store}
	for _, path := range []string{"/sessions/" + ss.ID, "/sessions/" + ss.ID + "?table=1", "/sessions", "/bots", "/bots/" + l.fps["ann0"]} {
		if got := l.get(t, "ann", path).StatusCode; got != http.StatusOK {
			t.Errorf("%s: %d", path, got)
		}
	}
}

// The lists, and a bot's page over its sessions.
func TestMySessionsAndABotsPage(t *testing.T) {
	t.Parallel()
	l := startWebLeague(t)
	var all []accounts.Session
	for i := range 4 {
		all = append(all, l.play(t, "ann", "ann0", 3-i%2, nil))
	}
	all = append(all, l.play(t, "coach1", "c1", 3, nil))
	ctx := t.Context()
	snap, err := l.s.snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	turns := snap.BotSessions(l.fps["ann0"])
	rows, sums, names, err := l.s.rowsOf(ctx, snap, turns, l.ann.ID)
	if err != nil {
		t.Fatal(err)
	}
	own := 0 // ann0 may have been drawn by coach1
	for _, fp := range all[4].Defenders {
		if fp == l.fps["ann0"] {
			own = 1
		}
	}
	if len(rows) != 4+own {
		t.Fatalf("%d rows", len(rows))
	}
	hands, tables := 0, 0
	for i, r := range rows {
		ss := all[3+own-i]
		page := l.data(t, ss, r.Chair, -1)
		if r.ID != ss.ID || r.Bot != "ann0" || !reflect.DeepEqual(r.Result, page.Bots[r.Chair].Scored) || len(r.Opponents) != 5 || r.By.You != (ss.Account == l.ann.ID) {
			t.Errorf("row %d: %+v; its page has %+v", i, r, page.Bots[r.Chair].Scored)
		}
		if got := r.Spark[len(r.Spark)-1]; r.Spark[0] != 0 || !near(got, r.Result.Net) || len(r.Spark) != 40 {
			t.Errorf("row %d: %d points from %v to %v, net %v", i, len(r.Spark), r.Spark[0], got, r.Result.Net)
		}
		hands += page.Panels.Sums.Hands
		tables += page.Panels.Tables
	}
	p := botPanels(turns, sums, names)
	if p.Tables != tables || p.Sums.Hands != hands || p.Sums.All.N != hands {
		t.Errorf("the bot's panels: %d tables and %d hands, want %d and %d", p.Tables, p.Sums.Hands, tables, hands)
	}
	// Each opponent once, with the hands of every session it was in.
	met := map[string]int{}
	for i, turn := range turns {
		pg := l.data(t, all[3+own-i], turn.N, -1)
		for k, o := range pg.Panels.Opponents {
			met[o.Name] += pg.Panels.Sums.Opponents[k].Hands
		}
	}
	got := map[string]int{}
	for k, o := range p.Opponents {
		got[o.Name] += p.Sums.Opponents[k].Hands
		if k > 0 && p.Sums.Opponents[k].Hands > p.Sums.Opponents[k-1].Hands {
			t.Errorf("opponents out of order: %v", p.Opponents)
		}
	}
	if !reflect.DeepEqual(got, met) || len(got) != len(p.Opponents) {
		t.Errorf("opponents %v, want %v", got, met)
	}

	bots, err := l.s.accounts.Bots(ctx, l.ann.ID)
	if err != nil {
		t.Fatal(err)
	}
	list, err := l.s.botRows(ctx, snap, l.ann.ID, bots)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range snap.Rows(ranking.View{Bots: true}) {
		for _, r := range list {
			if r.Fingerprint == v.Fingerprint && (r.Rank != v.Rank || r.Result.BB100 != v.BB100 || int64(r.Result.Hands) != v.Hands || r.Result.Missing != v.Missing || r.Result.Sessions != v.Sessions) {
				t.Errorf("My Bots has %+v %+v, the board %+v", r, r.Result, v)
			}
		}
	}
	if len(list) != 3 || list[0].Result == nil {
		t.Errorf("%+v", list)
	}
}

// All that shows the boards' scores says so while they can't be updated, from
// one time, and nothing does before or after.
func TestOldScoresAreSaidToBe(t *testing.T) {
	t.Parallel()
	l := startWebLeague(t)
	l.play(t, "ann", "ann0", 3, nil)
	pages := []string{"/boards/", "/coaches/" + l.ann.ID, "/bots", "/bots/" + l.fps["ann0"]}
	check := func(when, want string) {
		t.Helper()
		for _, path := range pages {
			resp := l.get(t, "ann", path)
			raw, _ := io.ReadAll(resp.Body)
			page := html.UnescapeString(string(raw))
			if n := strings.Count(page, "can't be updated"); resp.StatusCode != http.StatusOK || want == "" && n != 0 || want != "" && (n != 1 || !strings.Contains(page, ">"+want+"</p>")) {
				t.Errorf("%s, %s: %d, said %d times, want %q", when, path, resp.StatusCode, n, want)
			}
		}
	}
	answer := func() (a ranking.Answer) {
		t.Helper()
		if err := json.NewDecoder(l.get(t, "", "/v1/boards").Body).Decode(&a); err != nil || len(a.Rows) == 0 {
			t.Fatalf("%+v, %v", a, err)
		}
		return a
	}
	if a := answer(); !a.OldFrom.IsZero() {
		t.Errorf("current scores are from %v", a.OldFrom)
	}
	check("current", "")

	l.clock.add(2 * time.Minute)
	answer()
	made, works := l.clock.now(), l.s.accounts
	l.s.accounts = brokenAccounts{works, "boards"}
	l.clock.add(2 * time.Minute)
	from := answer().OldFrom
	if d := from.Sub(made); d.Abs() > time.Second { // the clock goes on a little with each look
		t.Errorf("old scores are from %v, not %v", from, made)
	}
	check("old", ranking.OldScores(from, l.clock.now()))

	l.s.accounts = works
	l.clock.add(2 * time.Minute)
	for end := time.Now().Add(10 * time.Second); !answer().OldFrom.IsZero(); time.Sleep(10 * time.Millisecond) { // the old ones are served once more as it is read
		if time.Now().After(end) {
			t.Fatal("the scores stay old")
		}
	}
	check("current again", "")
}

// goneBots are accounts from which some bots, and a coach, are gone.
type goneBots struct {
	accounts.Store
	bots  map[string]bool
	coach string
}

func (g goneBots) Bot(ctx context.Context, fp string) (accounts.Bot, error) {
	if g.bots[fp] {
		return accounts.Bot{}, accounts.ErrNotFound
	}
	return g.Store.Bot(ctx, fp)
}

func (g goneBots) Pool(ctx context.Context) ([]accounts.Bot, error) {
	all, err := g.Store.Pool(ctx)
	var out []accounts.Bot
	for _, b := range all {
		if !g.bots[b.Fingerprint] {
			out = append(out, b)
		}
	}
	return out, err
}

func (g goneBots) AccountByID(ctx context.Context, id string) (accounts.Account, error) {
	if id == g.coach {
		return accounts.Account{}, accounts.ErrAccountNotFound
	}
	return g.Store.AccountByID(ctx, id)
}

func TestADeletedCoachsBotHasNoName(t *testing.T) {
	t.Parallel()
	l := startWebLeague(t)
	ss := l.play(t, "ann", "ann0", 3, nil)
	real := l.s.accounts
	l.s.accounts = goneBots{real, map[string]bool{ss.Defenders[1]: true}, ss.DefenderAccounts[1]}
	l.s.boardCache = new(boards.Cache)
	snap, err := boards.Project(t.Context(), goneBots{real, map[string]bool{ss.Defenders[1]: true}, ""}, l.clock.now())
	if err != nil {
		t.Fatal(err)
	}
	one, _ := boards.SessionOf(ss)
	p, err := l.s.sessionData(t.Context(), snap, one, ss.Account, 0, -1)
	if err != nil || p.Bots[2].Name != "" || p.Bots[1].Name == "" || p.Panels.Opponents[1].Name != "" || p.Bots[2].BB100 == 0 {
		t.Fatalf("%v: %+v", err, p.Bots)
	}
	by, err := l.s.coachOf(t.Context(), ss.DefenderAccounts[1], ss.Account)
	if err != nil || by != (site.Coach{}) {
		t.Fatalf("%+v, %v", by, err)
	}
}
