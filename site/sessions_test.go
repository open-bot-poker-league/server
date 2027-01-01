// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package site

import (
	"fmt"
	"html"
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/figures"
	"github.com/open-bot-poker-league/botpoker/internal/ranking"
	"github.com/open-bot-poker-league/botpoker/internal/scores/spots"
	"github.com/open-bot-poker-league/botpoker/server/boards"
)

const hostile = `<img src=x onerror=alert(1)>"'&{{.}}`

var sixNames = [6]string{"THE_Phil_8", "Stickleback", "Sturgeon", hostile, "THE_Hunter", "WWWWWWWWWWWWWWWWWWWWWWWW"}

// someFigures are made-up figures of the bot in chair, over n hands.
func someFigures(n, chair int, seed uint64) *figures.Bot {
	r := rand.New(rand.NewPCG(seed, 1))
	b := &figures.Bot{Hands: n, Against: make([]figures.Opponent, 6)}
	for range n {
		net := int64(r.NormFloat64()*900) + 60
		pot := int64(300 + r.IntN(20000))
		b.Dealt[r.IntN(7)].Hand(net, pot)
		b.Did[0][r.IntN(8)].Hand(net, pot)
		ending := r.IntN(6)
		for street := 1; street <= 3 && ending >= street; street++ {
			b.Held[street-1][r.IntN(7)].Hand(net, pot)
			b.Did[street][r.IntN(8)].Hand(net, pot)
		}
		b.Positions[r.IntN(6)].Hand(net, pot)
		b.Endings[ending].Hand(net, pot)
		b.Style.Chose += r.IntN(2)
		b.Style.CouldCBet++
		b.Style.CBet += r.IntN(2)
		for i := range b.Against {
			if i == chair {
				continue
			}
			o := &b.Against[i]
			from := net * figures.PerChip / 5
			o.From.Add(figures.Share{N: 1, Net: from, Sq: from * from})
			o.Net.Hand(-net/5, 0)
			o.Style.Chose += r.IntN(2)
			o.Folds.It += 2
			o.Folds.ItBest++
			o.Folds.You += 3
			o.Folds.YouBest++
		}
	}
	for i := range b.River {
		sign := int64(1)
		if i == 1 || i == 2 {
			sign = -1
		}
		b.River[i] = figures.Judged{N: 10 + i, Net: sign * 123456 * int64(i+1)}
	}
	return b
}

func se(x float64) *float64 { return &x }

// someSession is a session of 20 tables, seen from chair, all of it or a table.
func someSession(chair, table int) SessionPage {
	p := SessionPage{ID: "0123456789abcdef0123456789abcdef", Started: time.Date(2026, 12, 26, 10, 22, 0, 0, time.UTC), By: Coach{ID: "x", Name: "worksOnMyMachine"}, Chair: chair, Table: table, Issued: 20, Step: 5}
	for i, n := range sixNames {
		p.Bots[i] = SessionBot{Name: n, Version: "1.0", Yours: i == 4, Scored: Scored{BB100: float64(150-61*i) + .25, SE2: se(81.3), Points: se(5.8), Hands: 12000, Net: 14062.6 - 5000*float64(i), Firsts: 7, Tables: 20}}
	}
	r := rand.New(rand.NewPCG(uint64(chair), 2))
	hands := 12000
	for n := 1; n <= 20; n++ {
		l, sum := Line{Hands: 600}, 0.
		if n == 7 {
			l.Hands = 333
		}
		l.Points = []float64{0}
		for h := p.Step; ; h += p.Step {
			sum += r.NormFloat64()*60 + 3
			l.Points = append(l.Points, sum)
			if h >= l.Hands {
				break
			}
		}
		p.Tables = append(p.Tables, SessionTable{Number: n, Place: n%6 + 1, Scored: Scored{BB100: sum / 6, SE2: se(235), Points: se([]float64{10, 6, 4, 3, 2, 1}[n%6]), Hands: l.Hands, Net: sum}})
		if table == 0 || table == n {
			p.Lines = append(p.Lines, l)
		}
	}
	covers := 20
	if table != 0 {
		hands, covers = 600, 1
	}
	p.Panels = &Panels{Tables: covers, Sums: spots.SumsOf(someFigures(hands, chair, 7), 100)}
	for i, b := range p.Bots {
		o := Opponent{Name: b.Name, Version: b.Version, Result: &p.Bots[i].Scored}
		if table != 0 {
			o.Result = nil
		}
		p.Panels.Opponents = append(p.Panels.Opponents, o)
	}
	return p
}

func someRows(n int) []SessionRow {
	var out []SessionRow
	for i := range n {
		row := SessionRow{ID: fmt.Sprintf("%032x", i), Chair: i % 6, Started: time.Date(2026, 12, 26, 10, 22, 0, 0, time.UTC).AddDate(0, 0, -i*20), Bot: sixNames[i%6], By: Coach{Name: "Monte Carla the Coach 24", You: i%3 == 0}, Result: Scored{BB100: 264.6 - 100*float64(i), SE2: se(82), Points: se(8.1), Hands: 12000, Tables: 20}}
		for j, name := range sixNames {
			if j != i%6 {
				row.Opponents = append(row.Opponents, name)
			}
		}
		for k := range 40 {
			row.Spark = append(row.Spark, float64(k)*(2-float64(i))+20*math.Sin(float64(k)))
		}
		if i == 4 { // no table came in
			row.Result, row.Spark = Scored{}, nil
		}
		out = append(out, row)
	}
	return out
}

func someBot(sessions int) BotPage {
	p := BotPage{BotRow: BotRow{Fingerprint: strings.Repeat("ab", 32), Name: "THE_Phil_8", Version: "1.0.0", Rank: 1, Result: &Scored{BB100: 294.1, SE2: se(51.8), Points: se(7.29), Hands: 48000, Firsts: 36, Tables: 80, Sessions: sessions}}, Published: time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC), Sessions: someRows(sessions)}
	for i := range sessions {
		p.Band = append(p.Band, BandPoint{N: i + 1, BB100: 294 + 60*math.Sin(float64(i)), SE2: se(150 / math.Sqrt(float64(i+1)))})
	}
	p.Panels = &Panels{Tables: 80, Sums: spots.SumsOf(someFigures(48000, 0, 9), 100)}
	for _, n := range sixNames {
		p.Panels.Opponents = append(p.Panels.Opponents, Opponent{Name: n, Version: "1.0"})
	}
	return p
}

func someBots() []BotRow {
	r := &Scored{BB100: -81.3, SE2: se(56), Points: se(4.9), Tables: 40, Sessions: 2}
	return []BotRow{
		{Fingerprint: "aa", Name: "THE_Phil_8", Version: "1.0", Rank: 1, Result: r},
		{Fingerprint: "bb", Name: hostile, Version: "2", State: Resting, Until: time.Date(2026, 12, 27, 18, 25, 0, 0, time.UTC), Rank: 6, Result: r},
		{Fingerprint: "cc", Name: sixNames[5], Version: "1", State: Retired},
	}
}

func signedIn(http.ResponseWriter, *http.Request) Header {
	return Header{Coach: "Monte Carla the Coach 24", CoachHref: "/coaches/x", Latest: HeaderWidget{Session: "abc", Bot: sixNames[5], Fingerprint: "aa", Score: &boards.Score{BB100: 264.6, FinishPoints: 8.1}}}
}

func signedOut(http.ResponseWriter, *http.Request) Header { return Header{SignIn: "/signin"} }

func rendered(t *testing.T, serve func(s *Site, w http.ResponseWriter, r *http.Request)) (*httptest.ResponseRecorder, string) {
	t.Helper()
	s := &Site{}
	w := httptest.NewRecorder()
	serve(s, w, httptest.NewRequest("GET", "/", nil))
	return w, w.Body.String()
}

func sessionHTML(t *testing.T, p SessionPage, h HeaderFunc) string {
	t.Helper()
	w, body := rendered(t, func(s *Site, w http.ResponseWriter, r *http.Request) { s.ServeSession(w, r, p, h) })
	if w.Code != 200 || !strings.HasSuffix(strings.TrimSpace(body), "</html>") {
		t.Fatalf("%d, %d bytes, ends %q", w.Code, len(body), body[max(0, len(body)-80):])
	}
	return body
}

var tags = regexp.MustCompile(`(?s)<svg.*?</svg>|<[^>]*>`)

// words are a page's text, from its main part.
func words(body string) string {
	_, body, _ = strings.Cut(body, `<main`)
	_, body, _ = strings.Cut(body, `>`)
	body, _, _ = strings.Cut(body, `</main>`)
	return strings.Join(strings.Fields(html.UnescapeString(tags.ReplaceAllString(body, " "))), " ")
}

func wants(t *testing.T, text string, all ...string) {
	t.Helper()
	for _, w := range all {
		if !strings.Contains(text, w) {
			t.Errorf("no %q in: %.6000s", w, text)
		}
	}
}

func lacks(t *testing.T, text string, all ...string) {
	t.Helper()
	for _, w := range all {
		if i := strings.Index(text, w); i >= 0 {
			t.Errorf("%q in: ...%s", w, text[max(0, i-100):min(len(text), i+100)])
		}
	}
}

func TestASessionsPage(t *testing.T) {
	body := sessionHTML(t, someSession(4, 0), signedIn)
	text := words(body)
	wants(t, text, "← My Sessions THE_Hunter", "started by worksOnMyMachine", "Seen from", "−93.8 bb/100 ± 81.3 · 5.80 Finish Points", "20 tables · 12,000 hands · −5,937 bb · first at 7 of 20",
		"Your chips over hands", "A table that ended early counts on with its last total.", "What you were dealt", "You raised", "Who bluffed whom", "Your net against it", "Table 20", "given up", "Worked out on worksOnMyMachine’s computer.")
	lacks(t, text, "folding would have been better", "Table 3 ×", "stand-in", "came without")
	// The switch: the best first, and the right one marked.
	i, j := strings.Index(body, "THE_Phil_8<small>"), strings.Index(body, "THE_Hunter<small>")
	if i < 0 || j < i || !strings.Contains(body, `?bot=4" aria-current="page">THE_Hunter`) || strings.Count(body, ">yours<") != 1 {
		t.Error("the switch is wrong")
	}
}

// Another coach's bot in the session is spoken of as a visitor sees it.
func TestAnothersBot(t *testing.T) {
	text := words(sessionHTML(t, someSession(1, 0), signedIn))
	wants(t, text, "Seen from", "Chips over hands", "What it flopped", "Stickleback’s net against it")
	lacks(t, strings.ToLower(text), " you ", " your ")
}

func TestOneTable(t *testing.T) {
	text := words(sessionHTML(t, someSession(4, 3), signedIn))
	wants(t, text, "Table 3 ×", "4th · 3 Finish Points Table 3 of 20 · 600 hands", "Your chips over these hands", "In the order they were played.")
	body := sessionHTML(t, someSession(4, 3), signedIn)
	wants(t, body, `?bot=0&amp;table=3">THE_Phil_8`, `<option value="3" selected>`)
}

// To a visitor the page speaks of the bot, names no way to the other five and
// has no link that is only a coach's.
func TestThePublicPage(t *testing.T) {
	p := someSession(3, 0)
	p.Public, p.By.You, p.Bots[3].Yours = true, true, true // his own, by the board's link
	body := sessionHTML(t, p, signedOut)
	text := words(body)
	wants(t, text, "← Leaderboards "+hostile, "Newest session · ", "against THE_Phil_8, Stickleback, Sturgeon, THE_Hunter, "+sixNames[5], "Chips over hands", "What it was dealt", " Raised ", hostile+"’s net against it", "Folded a better hand to "+hostile, "Where its hands ended")
	lacks(t, text, "Seen from", "yours", "My Sessions")
	lacks(t, strings.ToLower(text), " you ", " your ", "you’")
	lacks(t, body, "?bot=0", "?bot=4", `href="/sessions"`)
}

// The results, the chart and the panels each say what they cover, and the page
// says nothing where they cover everything.
func TestWhatThePageLeavesOut(t *testing.T) {
	note := regexp.MustCompile(`<p class="covers">(.*?)</p>`)
	const (
		chart, known = "The chart leaves out 2 of the 20 tables, whose hands can’t be read.", "How the bots played is known for 17 of the 20 tables."
		all          = "The results count all 20."
		standIn      = "A stand-in played 1,214 of these hands for this bot."
	)
	for name, c := range map[string]struct {
		table, unread, known, standIn int // unread and known are tables
		want                          []string
	}{
		"everything":               {0, 0, 20, 0, nil},
		"chart":                    {0, 2, 20, 0, []string{chart, all}},
		"panels":                   {0, 0, 17, 0, []string{known, all}},
		"both":                     {0, 2, 17, 0, []string{chart, known, all}},
		"no figures":               {0, 0, 0, 0, []string{"This session has no figures of how the bots played."}},
		"chart, no figures":        {0, 2, 0, 0, []string{chart, "This session has no figures of how the bots played.", all}},
		"only results":             {0, 20, 0, 0, []string{"This session’s hands can’t be read, so there are only results."}},
		"stand-in":                 {0, 0, 20, 1214, []string{standIn + " Only the results count them."}},
		"stand-in, no figures":     {0, 0, 0, 1214, []string{standIn + " Only the results count them.", "This session has no figures of how the bots played."}},
		"stand-in, only results":   {0, 20, 0, 1214, []string{standIn, "This session’s hands can’t be read, so there are only results."}},
		"one table":                {3, 0, 1, 0, nil},
		"one table, no figures":    {3, 0, 0, 0, []string{"This table has no figures of how the bots played."}},
		"one table, only a result": {3, 1, 0, 0, []string{"This table’s hands can’t be read, so there are only results."}},
	} {
		p := someSession(1, c.table)
		p.StandIn, p.Panels.Tables = c.standIn, c.known
		for i := range c.unread {
			p.Lines[i] = Line{Hands: 600}
		}
		if c.known == 0 {
			p.Panels = nil
		}
		body := sessionHTML(t, p, signedIn)
		var got []string
		for _, m := range note.FindAllStringSubmatch(body, -1) {
			got = append(got, m[1])
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
		if drawn, all := strings.Contains(body, `class="chart`), c.unread < 20 && (c.table == 0 || c.unread == 0); drawn != all {
			t.Errorf("%s: a chart: %v", name, drawn)
		}
		if strings.Contains(body, "data-street") != (c.known > 0) {
			t.Errorf("%s: the panels are wrong", name)
		}
	}
	p := someSession(1, 0)
	p.Issued = 22
	wants(t, words(sessionHTML(t, p, signedIn)), "2 of this session’s 22 tables never came in, so they aren’t here.")
	p = SessionPage{ID: "x", Issued: 20}
	p.Bots[0].Name = "Alone"
	text := words(sessionHTML(t, p, signedIn))
	wants(t, text, "20 of this session’s 20 tables never came in", "a deleted bot")
	lacks(t, text, "can’t be read", "no figures")
}

func TestWhatABotsPageLeavesOut(t *testing.T) {
	const both, against = "Another bot’s row counts only the hands both played.", "As on the leaderboard, each one counts against the bot here."
	page := func(change func(p *BotPage)) string {
		p := someBot(4)
		change(&p)
		_, body := rendered(t, func(s *Site, w http.ResponseWriter, r *http.Request) { s.ServeBot(w, r, p, signedIn) })
		return words(body)
	}
	for i, o := range someBot(4).Panels.Sums.Opponents {
		if o.Hands != 48000 && i != 0 { // the bot itself
			t.Fatalf("opponent %d: %d hands", i, o.Hands)
		}
	}
	whole := page(func(*BotPage) {})
	wants(t, whole, "How it plays Street", "Each point is the bot’s result over up to 25 sessions, up to that one. The true number is usually inside the band.")
	lacks(t, whole, both, against, "stand-in", "tables above", "every hand")
	text := page(func(p *BotPage) { p.Result.Hands += 1214; p.Panels.Sums.Opponents[2].Hands -= 5 })
	wants(t, text, "How it plays A stand-in played 1,214 of the hands above. They don’t count here.", both)
	text = page(func(p *BotPage) { p.Result.Hands += 1214; p.Panels.Tables, p.Result.Missing = 60, 1 })
	wants(t, text, "How it plays The hands it played itself at 60 of the 80 tables above.", "1 table never came in. "+against)

	for missing, says := range map[int]bool{0: false, 3: true} {
		rows := someBots()
		lost := *rows[1].Result
		lost.Missing = missing
		rows[1].Result = &lost
		_, body := rendered(t, func(s *Site, w http.ResponseWriter, r *http.Request) { s.ServeBots(w, r, rows, "", signedIn) })
		if n := strings.Count(words(body), "Some tables never came in. "+against); n != map[bool]int{true: 1}[says] {
			t.Errorf("%d missing: said %d times", missing, n)
		}
	}
}

func TestNamesAreOnlyText(t *testing.T) {
	for name, serve := range somePages() {
		for who, header := range map[string]HeaderFunc{"in": signedIn, "out": signedOut} {
			w, body := rendered(t, func(s *Site, w http.ResponseWriter, r *http.Request) { serve(s, w, r, header) })
			if strings.Contains(body, "<img") || strings.Contains(body, "ZgotmplZ") || !strings.Contains(body, "</html>") {
				t.Errorf("%s, signed %s: a name is markup, or the page is cut", name, who)
			}
			lacks(t, body, " style=", " onclick=", "<style", "NaN", "Inf")
			if got := w.Header().Get("Content-Security-Policy"); !strings.Contains(got, "script-src 'self'; connect-src 'self'") {
				t.Errorf("%s: %s", name, got)
			}
			if w.Header().Get("Cache-Control") != "private, no-store" {
				t.Errorf("%s may be kept", name)
			}
		}
	}
}

func somePages() map[string]func(*Site, http.ResponseWriter, *http.Request, HeaderFunc) {
	public := someSession(3, 0)
	public.Public = true
	bare := someSession(1, 0)
	bare.Issued, bare.Panels, bare.StandIn = 22, nil, 44
	session := func(p SessionPage) func(*Site, http.ResponseWriter, *http.Request, HeaderFunc) {
		return func(s *Site, w http.ResponseWriter, r *http.Request, h HeaderFunc) {
			if n := r.URL.Query().Get("table"); n != "" && p.Panels != nil {
				var table int
				fmt.Sscan(n, &table)
				q := someSession(p.Chair, table)
				q.Public = p.Public
				s.ServeSession(w, r, q, h)
				return
			}
			s.ServeSession(w, r, p, h)
		}
	}
	return map[string]func(*Site, http.ResponseWriter, *http.Request, HeaderFunc){
		"session": session(someSession(4, 0)), "table": session(someSession(4, 3)), "public": session(public), "bare": session(bare),
		"sessions": func(s *Site, w http.ResponseWriter, r *http.Request, h HeaderFunc) {
			s.ServeSessions(w, r, someRows(9), h)
		},
		"none": func(s *Site, w http.ResponseWriter, r *http.Request, h HeaderFunc) { s.ServeSessions(w, r, nil, h) },
		"bots": func(s *Site, w http.ResponseWriter, r *http.Request, h HeaderFunc) {
			s.ServeBots(w, r, someBots(), "", h)
		},
		"bot":   func(s *Site, w http.ResponseWriter, r *http.Request, h HeaderFunc) { s.ServeBot(w, r, someBot(4), h) },
		"bot25": func(s *Site, w http.ResponseWriter, r *http.Request, h HeaderFunc) { s.ServeBot(w, r, someBot(25), h) },
		"bot1":  func(s *Site, w http.ResponseWriter, r *http.Request, h HeaderFunc) { s.ServeBot(w, r, someBot(1), h) },
	}
}

// line is a panel's row as text: each cell's words, its note and its colour.
func line(r row) string {
	out := []string{r.Class}
	for _, c := range r.Cells {
		s := c.Text
		if c.Note != "" {
			s += " (" + c.Note + ")"
		}
		if c.Class != "" {
			s += " " + c.Class
		}
		out = append(out, s)
	}
	return strings.Join(out, "|")
}

// Every kind of panel, from figures that can be worked out by hand.
func TestThePanelsFigures(t *testing.T) {
	b := &figures.Bot{Hands: 1000, Style: figures.Style{Chose: 500, Raised: 250, CouldCBet: 40, CBet: 30, FacedCBet: 10, FoldedCBet: 1}}
	// 400 hands, half of them +4 bb and half 0: +2 bb a hand, ± 0.2.
	clear := figures.Sum{N: 400, Net: 80000, Pot: 400 * 1250, Sq: 200 * 400 * 400}
	few := figures.Sum{N: 100, Net: -20000, Pot: 100 * 700, Sq: 100 * 200 * 200}
	b.Held[0][2], b.Did[1][7] = clear, few
	b.Positions[0], b.Positions[4] = clear, few
	b.Endings[0], b.Endings[5] = few, clear
	b.River = [4]figures.Judged{{N: 2, Net: 1000 * figures.PerChip}, {N: 3, Net: -2050 * figures.PerChip}, {N: 4, Net: -1000 * figures.PerChip}, {N: 5, Net: 2000 * figures.PerChip}}
	low := figures.Opponent{From: figures.Share{N: 400, Net: -80000 * figures.PerChip, Sq: 200 * 400 * 400 * figures.PerChip * figures.PerChip}, Net: figures.Sum{N: 400, Net: 80000, Sq: 200 * 400 * 400}, Style: figures.Style{Chose: 100, Raised: 4}, Folds: figures.Folds{It: 10, ItBest: 3, You: 20, YouBest: 5}}
	high := figures.Opponent{From: figures.Share{N: 1000, Net: 500 * figures.PerChip, Sq: 1 << 40}, Net: figures.Sum{N: 1000, Net: -500, Sq: 1 << 40}}
	b.Against = []figures.Opponent{{}, low, high}
	wide := 1e6
	v := newViews(&Panels{Tables: 1, Sums: spots.SumsOf(b, 100), Opponents: []Opponent{{Name: "Me"}, {Name: "Low", Result: &Scored{Hands: 400, BB100: 200, SE2: &wide}}, {Name: "High"}}}, nil, "")
	flop := v.Streets[1].Panels
	for what, c := range map[string]struct {
		p    panel
		want string
	}{
		"held":      {flop[0], "|Top pair|400|12|+2.00 (± 0.2) pos|+800 pos"},
		"did":       {flop[1], "unclear|All-in already|100|7|−2.00|−200"},
		"bluffs":    {v.Bluffs, "|Low|3 (30% of 10)|5 (25% of 20)"},
		"opponents": {v.Opponents, "you|You|50%|25%|75% (/40)|10% (/10)|||+120.0 pos\n|High|0%|0%|—|—|+5.0 pos|+0.5 unclear|−0.5 unclear\n|Low|25%|1%|—|—|−800.0 neg|−200.0 neg|+200.0 unclear"},
		"positions": {v.Positions, "|BTN|400|+800.0 pos|+200.0 pos\n|HJ|100|−200.0 neg|−200.0 unclear"},
		"endings":   {v.Endings, "|Folded before the flop|100|10%|−200.0 neg\n|Showdown|400|40%|+800.0 pos"},
		"river":     {v.River, "|Called with the best hand|2|+10.0 pos\n|Called and was beaten|3|−20.5 neg\n|Folded the best hand|4|10.0 (given up)\n|Folded and was beaten|5|20.0 (saved)"},
	} {
		var got []string
		for _, r := range c.p.Rows {
			got = append(got, line(r))
		}
		if s := strings.Join(got, "\n"); s != c.want {
			t.Errorf("%s:\n%s\nwant:\n%s", what, s, c.want)
		}
	}
	d := &sessionData{SessionPage{ID: "s", Chair: 2, Tables: []SessionTable{{Number: 9, Place: 2, Scored: Scored{BB100: -12.34, Net: -74.04, Points: se(5)}}}}}
	if r := d.TablesPanel().Rows[0]; line(r) != "pickrow|Table 9|2nd|5|−74.0 neg|−12.3 neg" || r.Cells[0].Href != "/sessions/s?bot=2&table=9" {
		t.Error(line(r), r.Cells[0].Href)
	}
}

func TestTheBand(t *testing.T) {
	svg := string(bandChart([]BandPoint{{N: 30, BB100: 10}, {N: 31, BB100: -40, SE2: se(100)}}))
	wants(t, svg, "<title>After 30 sessions: +10.0 bb/100</title>", "<title>After 31 sessions: −40.0 bb/100, between −140 and +60</title>", `stroke="`+lossColour)
	lacks(t, svg, winColour)
	if got := string(spark([]float64{0, 5})); !strings.Contains(got, winColour) {
		t.Error(got)
	}
}

func TestABoardLinksToASession(t *testing.T) {
	_, body := rendered(t, func(s *Site, w http.ResponseWriter, r *http.Request) {
		s.ServeBoard(w, r, ranking.View{Bots: true}, []ranking.Row{{Rank: 1, Bot: hostile, Version: "1", Fingerprint: "a"}, {Rank: 2, Bot: "Plain", Fingerprint: "b"}}, map[string]string{"a": "/sessions/s?bot=2"}, "", signedOut)
	})
	wants(t, body, `<a href="/sessions/s?bot=2">&lt;img`, `<th scope="row">Plain`)
}

func TestTheLists(t *testing.T) {
	_, body := rendered(t, func(s *Site, w http.ResponseWriter, r *http.Request) { s.ServeSessions(w, r, someRows(5), signedIn) })
	text := words(body)
	wants(t, text, "THE_Phil_8 You +264.6 ± 82.0 8.10", "THE_Hunter Monte Carla the Coach 24 —")
	_, body = rendered(t, func(s *Site, w http.ResponseWriter, r *http.Request) { s.ServeBots(w, r, someBots(), "", signedIn) })
	_, none := rendered(t, func(s *Site, w http.ResponseWriter, r *http.Request) { // every table went missing: the board has a number all the same
		s.ServeBots(w, r, []BotRow{{Name: "Lost", Rank: 9, Result: &Scored{BB100: -230, Points: se(0), Sessions: 1, Missing: 20}}}, "", signedIn)
	})
	wants(t, words(none), "Lost Playing 9 −230.0 0.00 1")
	wants(t, words(body), "THE_Phil_8 Playing 1 −81.3 ± 56.0 4.90 2", "Resting until 6:25 PM UTC 6", "Retired —")
	_, body = rendered(t, func(s *Site, w http.ResponseWriter, r *http.Request) {
		p := someBot(4)
		p.Result.Missing, p.Panels.Tables = 3, 60
		s.ServeBot(w, r, p, signedIn)
	})
	wants(t, words(body), "Rank 1 · 4 sessions · 48,000 hands · first at 36 of 80 tables", "3 tables never came in.", "Its last 4 sessions", "The hands it played itself at 60 of the 80 tables above.")
	_, body = rendered(t, func(s *Site, w http.ResponseWriter, r *http.Request) {
		s.ServeBot(w, r, BotPage{BotRow: BotRow{Name: "New", Version: "1"}}, signedIn)
	})
	wants(t, words(body), "No closed session yet.")
}

func TestNotFound(t *testing.T) {
	w, body := rendered(t, func(s *Site, w http.ResponseWriter, r *http.Request) { s.ServeNotFound(w, r, signedOut) })
	if w.Code != 404 || !strings.Contains(body, `<a href="/signin">sign in</a>`) {
		t.Fatal(w.Code, body)
	}
	_, body = rendered(t, func(s *Site, w http.ResponseWriter, r *http.Request) { s.ServeNotFound(w, r, signedIn) })
	lacks(t, words(body), "sign in")
}

// No panel's words to a visitor still speak to the bot's coach.
func TestTheWordsForAVisitor(t *testing.T) {
	s := spots.SumsOf(someFigures(3000, 0, 3), 100)
	v := newViews(&Panels{Tables: 1, Sums: s, Opponents: make([]Opponent, 6)}, nil, "Perch")
	all := []panel{v.Bluffs, v.Opponents, v.Positions, v.Endings, v.River}
	for _, st := range v.Streets {
		all = append(all, st.Panels[:]...)
	}
	yours := regexp.MustCompile(`(?i)\byou(r|rs)?\b`)
	for _, p := range all {
		text := p.Title + " | " + p.Note + " | " + strings.Join(p.Columns, " | ")
		for _, r := range p.Rows {
			text += " | " + r.Cells[0].Text
		}
		if yours.MatchString(text) {
			t.Error(text)
		}
	}
}

func TestNumbers(t *testing.T) {
	for got, want := range map[string]string{
		signed(1234567.25, 1): "+1,234,567.2", signed(-999.96, 1): "−1,000.0", signed(.04, 1): "0.0", signed(-.04, 1): "0.0", signed(-1000, 0): "−1,000", digits(999, 0): "999",
		tone(-.04, 1) + "|": "|", ordinal(3): "3rd", ordinal(6): "6th", points(se(3.5)): "3.5", points(se(10)): "10", share(1, 0): "—", share(2, 3): "67%",
	} {
		if got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}

func TestTogether(t *testing.T) {
	sum := together([]Line{{Hands: 12, Points: []float64{0, 1, 2, 3}}, {Hands: 5, Points: []float64{0, 10}}}, 5)
	if fmt.Sprint(sum) != "{12 [0 11 12 13]}" {
		t.Fatal(sum)
	}
	if got := fmt.Sprint(sum.at(5, 2)); got != "[{0 0} {10 12} {12 13}]" {
		t.Fatal(got)
	}
}

// With OBPL_PAGES set to a file, its address is written there and the pages
// above are served until the file is gone, for a look in a browser.
func TestServeThePages(t *testing.T) {
	out := os.Getenv("OBPL_PAGES")
	if out == "" {
		t.Skip("OBPL_PAGES isn't set")
	}
	s, err := New(publicTree(t))
	if err != nil {
		t.Fatal(err)
	}
	pages := somePages()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := HeaderFunc(signedIn)
		if r.URL.Query().Has("out") || r.URL.Path == "/public" {
			header = signedOut
		}
		if r.URL.Path == "/board" {
			s.ServeBoard(w, r, ranking.View{Bots: true}, []ranking.Row{{Rank: 1, Bot: sixNames[5], Version: "1", Fingerprint: "a", Coach: "A coach", CoachID: "c"}}, map[string]string{"a": "/public"}, "", header)
		} else if p := pages[strings.TrimPrefix(r.URL.Path, "/")]; p != nil {
			p(s, w, r, header)
		} else if strings.HasPrefix(r.URL.Path, "/sessions/") {
			pages["session"](s, w, r, header)
		} else {
			s.ServeWithHeader(w, r, header)
		}
	}))
	defer srv.Close()
	if err := os.WriteFile(out, []byte(srv.URL), 0o600); err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(out); err != nil {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
}
