// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package site

import (
	"cmp"
	"fmt"
	"html/template"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/scores"
	"github.com/open-bot-poker-league/botpoker/internal/scores/spots"
)

// BotPath is a bot's own page, which only its coach can open.
func BotPath(fingerprint string) string { return "/bots/" + url.PathEscape(fingerprint) }

// SessionPath is a session from the side of the bot in chair.
func SessionPath(id string, chair int) string {
	return "/sessions/" + url.PathEscape(id) + "?bot=" + strconv.Itoa(chair)
}

func tablePath(id string, chair, table int) string {
	if table == 0 {
		return SessionPath(id, chair)
	}
	return SessionPath(id, chair) + "&table=" + strconv.Itoa(table)
}

type sessionsData struct{ Rows []SessionRow }

type botsData struct {
	Rows []BotRow
	Old  string
}

// Missing is whether tables that never came in count against a bot here.
func (d botsData) Missing() bool {
	return slices.ContainsFunc(d.Rows, func(r BotRow) bool { return r.Result != nil && r.Result.Missing > 0 })
}

// Label is a bot's name, with its version if another here has the same name.
func (d botsData) Label(b BotRow) string {
	names := map[string]int{}
	for _, r := range d.Rows {
		names[r.Name]++
	}
	return apart(b.Name, b.Version, names)
}

// ServeSessions is My Sessions.
func (s *Site) ServeSessions(w http.ResponseWriter, r *http.Request, rows []SessionRow, header HeaderFunc) {
	s.servePage(w, r, pageData{Title: "My Sessions", Here: "/sessions", Layout: "sessions", Nav: s.nav, Sessions: &sessionsData{rows}}, header)
}

// ServeBots is My Bots. old is as ServeBoard's.
func (s *Site) ServeBots(w http.ResponseWriter, r *http.Request, rows []BotRow, old string, header HeaderFunc) {
	s.servePage(w, r, pageData{Title: "My Bots", Here: "/bots", Layout: "sessions", Nav: s.nav, Bots: &botsData{rows, old}}, header)
}

// ServeBot is a bot's own page.
func (s *Site) ServeBot(w http.ResponseWriter, r *http.Request, p BotPage, header HeaderFunc) {
	s.servePage(w, r, pageData{Title: named(p.Name), Here: "/bots", Layout: "sessions", Nav: s.nav, Bot: &botData{p}}, header)
}

// ServeSession is a session's page.
func (s *Site) ServeSession(w http.ResponseWriter, r *http.Request, p SessionPage, header HeaderFunc) {
	here := "/sessions"
	if p.Public {
		here = "/boards/"
	}
	s.servePage(w, r, pageData{Title: named(p.Bots[p.Chair].Name), Here: here, Layout: "sessions", Nav: s.nav, Session: &sessionData{p}}, header)
}

// ServeNotFound answers for a session or a bot that the visitor can't open,
// whether or not there is one.
func (s *Site) ServeNotFound(w http.ResponseWriter, r *http.Request, header HeaderFunc) {
	s.servePage(w, r, pageData{Title: "Not found", Layout: "board-page", Nav: s.nav, NotFound: true, status: http.StatusNotFound}, header)
}

func capital(s string) string { return strings.ToUpper(s[:1]) + s[1:] }

// named is a bot's name, or what stands for that of a deleted coach's.
func named(name string) string { return cmp.Or(name, "a deleted bot") }

// Numbers, as botpoker's report has them.

func digits(x float64, d int) string {
	s := strconv.FormatFloat(math.Abs(x), 'f', d, 64)
	whole, rest, _ := strings.Cut(s, ".")
	for i := len(whole) - 3; i > 0; i -= 3 {
		whole = whole[:i] + "," + whole[i:]
	}
	if rest != "" {
		return whole + "." + rest
	}
	return whole
}

func isZero(digits string) bool { return !strings.ContainsAny(digits, "123456789") }

func signed(x float64, d int) string {
	s := digits(x, d)
	switch {
	case isZero(s):
		return s
	case x < 0:
		return "−" + s
	}
	return "+" + s
}

// tone is the colour of a number that is shown with d decimals.
func tone(x float64, d int) string {
	switch {
	case isZero(digits(x, d)):
		return ""
	case x < 0:
		return "neg"
	}
	return "pos"
}

func plusMinus(se2 float64) string {
	if s := scores.PlusMinus(se2); s != "" {
		return "± " + s
	}
	return ""
}

func (s Scored) PlusMinus() string {
	if s.SE2 == nil {
		return ""
	}
	return plusMinus(*s.SE2)
}

// clear is whether the result says that the bot wins or loses.
func (s Scored) clear() bool {
	return s.SE2 != nil && spots.Result{Hands: s.Hands, BB100: s.BB100, SE2: *s.SE2}.Clear()
}

func share(a, b int) string {
	if b == 0 {
		return "—"
	}
	return strconv.Itoa(int(math.Round(100*float64(a)/float64(b)))) + "%"
}

func plural(n int, one string) string {
	if n != 1 {
		one += "s"
	}
	return digits(float64(n), 0) + " " + one
}

func ordinal(n int) string {
	switch n {
	case 0:
		return "—"
	case 1:
		return "1st"
	case 2:
		return "2nd"
	case 3:
		return "3rd"
	}
	return strconv.Itoa(n) + "th"
}

// points are Finish Points at one table: whole, unless it was shared.
func points(p *float64) string {
	if p == nil {
		return "—"
	}
	return strconv.FormatFloat(math.Round(*p*100)/100, 'f', -1, 64)
}

// moment is a time that sessions.js puts into the visitor's own zone; without
// it the time is in UTC and says so. how is when, day or clock.
func moment(t time.Time, how string) template.HTML {
	layout := map[string]string{"when": "Jan 2, 2006, 3:04 PM UTC", "day": "Jan 2, 2006", "clock": "3:04 PM UTC"}[how]
	t = t.UTC()
	return template.HTML(`<time datetime="` + t.Format(time.RFC3339) + `" data-show="` + how + `">` + t.Format(layout) + `</time>`)
}

// part is a piece of a summary's lines.
type part struct{ Class, Text, SE, Place string }

func (s Scored) result() []part {
	out := []part{{Class: tone(s.BB100, 1), Text: signed(s.BB100, 1) + " bb/100", SE: s.PlusMinus()}}
	if s.Points != nil {
		out = append(out, part{Text: digits(*s.Points, 2) + " Finish Points"})
	}
	return out
}

func (s Scored) net() part { return part{Class: tone(s.Net, 0), Text: signed(s.Net, 0) + " bb"} }

type sessionData struct{ SessionPage }

func (d *sessionData) Me() SessionBot { return d.Bots[d.Chair] }

// yours is whether the page speaks to the bot's own coach.
func (d *sessionData) yours() bool { return d.Me().Yours && !d.Public }

func (d *sessionData) picked() *SessionTable {
	for i := range d.Tables {
		if d.Table != 0 && d.Tables[i].Number == d.Table {
			return &d.Tables[i]
		}
	}
	return nil
}

func (d *sessionData) Line1() []part {
	t := d.picked()
	if t == nil {
		return d.Me().result()
	}
	out := t.result()[:1]
	if t.Place != 0 {
		out = append(out, part{Place: ordinal(t.Place)})
	}
	if t.Points != nil {
		out = append(out, part{Text: points(t.Points) + " Finish Points"})
	}
	return out
}

func (d *sessionData) Line2() []part {
	if t := d.picked(); t != nil {
		return []part{{Text: fmt.Sprintf("Table %d of %d", t.Number, d.issued())}, {Text: plural(t.Hands, "hand")}, t.net()}
	}
	me := d.Me()
	return []part{{Text: plural(len(d.Tables), "table")}, {Text: plural(me.Hands, "hand")}, me.net(), {Text: fmt.Sprintf("first at %d of %d", me.Firsts, len(d.Tables))}}
}

func (d *sessionData) issued() int { return max(d.Issued, len(d.Tables)) }

// Notes are what to know before the figures: what they leave out. The results
// count every table that came in, the chart those whose hands can be read, the
// panels those with figures; the last two only the hands the bot played itself.
func (d *sessionData) Notes() (out []string) {
	if gone := d.issued() - len(d.Tables); gone > 0 {
		out = append(out, fmt.Sprintf("%d of this session’s %d tables never came in, so they aren’t here.", gone, d.issued()))
	}
	shown, what := len(d.Tables), "session"
	if d.Table != 0 {
		shown, what = 1, "table"
	}
	if shown == 0 {
		return out
	}
	drawn, known := 0, 0
	for _, l := range d.Lines {
		if len(l.Points) > 0 {
			drawn++
		}
	}
	if d.Panels != nil {
		known = d.Panels.Tables
	}
	if d.StandIn > 0 {
		note := fmt.Sprintf("A stand-in played %s of these hands for this bot.", digits(float64(d.StandIn), 0))
		if drawn+known > 0 {
			note += " Only the results count them."
		}
		out = append(out, note)
	}
	if drawn+known == 0 {
		return append(out, "This "+what+"’s hands can’t be read, so there are only results.")
	}
	if drawn < shown {
		out = append(out, fmt.Sprintf("The chart leaves out %d of the %d tables, whose hands can’t be read.", shown-drawn, shown))
	}
	if known == 0 {
		out = append(out, "This "+what+" has no figures of how the bots played.")
	} else if known < shown {
		out = append(out, fmt.Sprintf("How the bots played is known for %d of the %d tables.", known, shown))
	}
	if drawn < shown || known > 0 && known < shown {
		out = append(out, fmt.Sprintf("The results count all %d.", shown))
	}
	return out
}

func (d *sessionData) Computer() string {
	switch {
	case d.By.You && !d.Public:
		return "Worked out on your computer."
	case d.By.Name == "":
		return "Worked out on the computer of the coach who started the session."
	}
	return "Worked out on " + d.By.Name + "’s computer."
}

// Against are the other five's names.
func (d *sessionData) Against() string {
	var out []string
	for i := range d.Bots {
		if i != d.Chair {
			out = append(out, named(d.Bots[i].Name))
		}
	}
	return strings.Join(out, ", ")
}

type seat struct {
	Href, Name, BB100, Tone string
	Yours, Here             bool
}

// Seats is the switch between the six, the best first.
func (d *sessionData) Seats() []seat {
	out, order := []seat{}, []int{0, 1, 2, 3, 4, 5}
	slices.SortStableFunc(order, func(a, b int) int { return cmp.Compare(d.Bots[b].BB100, d.Bots[a].BB100) })
	names := map[string]int{}
	for _, b := range d.Bots {
		names[b.Name]++
	}
	for _, i := range order {
		b := d.Bots[i]
		out = append(out, seat{tablePath(d.ID, i, d.Table), apart(b.Name, b.Version, names), signed(b.BB100, 1), tone(b.BB100, 1), b.Yours, i == d.Chair})
	}
	return out
}

// apart is a bot's name, with its version if another here has the same name.
func apart(name, version string, names map[string]int) string {
	if name != "" && names[name] > 1 {
		return name + " " + version
	}
	return named(name)
}

type option struct {
	Value    int
	Text     string
	Selected bool
}

func (d *sessionData) Options() (out []option) {
	for _, t := range d.Tables {
		out = append(out, option{t.Number, fmt.Sprintf("Table %d: %s bb", t.Number, signed(t.Net, 0)), t.Number == d.Table})
	}
	return out
}

func (d *sessionData) All() string { return SessionPath(d.ID, d.Chair) }

func (d *sessionData) Chart() chart {
	return chipsChart(d.Lines, d.Step, d.Table != 0, d.yours())
}

func (d *sessionData) Views() *views {
	if d.Panels == nil || d.Panels.Sums == nil {
		return nil
	}
	me, name := d.Me(), ""
	if !d.yours() {
		name = named(me.Name)
	}
	own := me.Scored
	if t := d.picked(); t != nil {
		own = t.Scored
	}
	return newViews(d.Panels, &own, name)
}

func (d *sessionData) TablesPanel() panel {
	p := panelOf("t")
	for _, t := range d.Tables {
		class := "pickrow"
		if t.Number == d.Table {
			class += " on"
		}
		p.Rows = append(p.Rows, row{class, []cell{{Text: fmt.Sprintf("Table %d", t.Number), Href: tablePath(d.ID, d.Chair, t.Number)}, {Text: ordinal(t.Place)}, {Text: points(t.Points)}, number(t.Net, 1), number(t.BB100, 1)}})
	}
	return p
}

type botData struct{ BotPage }

func (d *botData) Line1() []part { return d.Result.result() }

func (d *botData) Line2() (out []part) {
	if d.Rank != 0 {
		out = append(out, part{Text: fmt.Sprintf("Rank %d", d.Rank)})
	}
	r := d.Result
	return append(out, part{Text: plural(r.Sessions, "session")}, part{Text: plural(r.Hands, "hand")}, part{Text: fmt.Sprintf("first at %d of %s", r.Firsts, plural(r.Tables, "table"))})
}

func (d *botData) Heading() string {
	if len(d.Sessions) == 1 {
		return "Its last session"
	}
	return fmt.Sprintf("Its last %d sessions", len(d.Sessions))
}

func (d *botData) Views() *views {
	if d.Panels == nil {
		return nil
	}
	return newViews(d.Panels, d.Result, "")
}

// Covers says what of the result above the panels leave out, if anything.
func (d *botData) Covers() string {
	if d.Panels.Tables < d.Result.Tables {
		return fmt.Sprintf("The hands it played itself at %d of the %d tables above.", d.Panels.Tables, d.Result.Tables)
	}
	if others := d.Result.Hands - d.Panels.Sums.Hands; others > 0 {
		return fmt.Sprintf("A stand-in played %s of the hands above. They don’t count here.", digits(float64(others), 0))
	}
	return ""
}

func (r SessionRow) Href() string   { return SessionPath(r.ID, r.Chair) }
func (r SessionRow) Others() string { return joinNames(r.Opponents) }

func joinNames(names []string) string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = named(n)
	}
	return strings.Join(out, ", ")
}

func (c Coach) Label() string {
	if c.You {
		return "You"
	}
	return cmp.Or(c.Name, "a deleted coach")
}

func (b BotRow) IsResting() bool { return b.State == Resting }
func (b BotRow) IsRetired() bool { return b.State == Retired }

// The panels: tables of figures with the same words, columns and grey as
// botpoker's report.

type cell struct{ Text, Note, Class, Href string }

type row struct {
	Class string
	Cells []cell
}

type panel struct {
	spots.Panel
	Rows []row
}

type streetPanels struct {
	Name   string
	Shown  bool
	Panels [2]panel
}

type views struct {
	Streets            []streetPanels
	Bluffs, Opponents  panel
	Positions, Endings panel
	River              panel
}

func panelOf(key string) panel {
	for _, p := range spots.Words().Panels {
		if p.Key == key {
			return panel{Panel: p}
		}
	}
	panic("site: no panel " + key)
}

func number(x float64, d int) cell { return cell{Text: signed(x, d), Class: tone(x, d)} }

func count(n int) cell { return cell{Text: digits(float64(n), 0)} }

func rate(s spots.Sum) cell {
	c := number(100*s.Mean(), 1)
	if !s.Clear() {
		c.Class = "unclear"
	}
	return c
}

// overall is a bot's bb/100 over all of its hands here: grey by the ± its
// result is shown with, if it is the result of just these hands.
func overall(s spots.Sum, result *Scored) cell {
	c := rate(s)
	if result != nil && result.SE2 != nil && result.Hands == s.N {
		c.Class = "unclear"
		if result.clear() {
			c.Class = tone(100*s.Mean(), 1)
		}
	}
	return c
}

// newViews are p's tables. They speak to the bot's coach, or, given its name,
// of it.
func newViews(p *Panels, result *Scored, name string) *views {
	s, w := p.Sums, spots.Words()
	v := &views{Bluffs: panelOf("bl"), Opponents: panelOf("opp"), Positions: panelOf("pos"), Endings: panelOf("end"), River: panelOf("riv")}
	for i, street := range w.Streets {
		had := w.Held
		if i == 0 {
			had = w.Dealt
		}
		v.Streets = append(v.Streets, streetPanels{street, street == "flop", [2]panel{spotPanel("had-"+street, had, s.Had[i]), spotPanel("did-"+street, w.Did[i], s.Did[i])}})
	}

	names := map[string]int{}
	for _, o := range p.Opponents {
		names[o.Name]++
	}
	style := func(who string, x spots.Styles, hands int) []cell {
		of := func(a, b int) cell {
			c := cell{Text: share(a, b)}
			if b != 0 {
				c.Note = "/" + digits(float64(b), 0)
			}
			return c
		}
		return []cell{{Text: who}, {Text: share(x.Chose, hands)}, {Text: share(x.Raised, hands)}, of(x.CBet, x.CouldCBet), of(x.FoldedCBet, x.FacedCBet)}
	}
	you := cmp.Or(name, "You")
	v.Opponents.Rows = append(v.Opponents.Rows, row{"you", append(style(you, s.You, s.Hands), cell{}, cell{}, overall(s.All, result))})
	var order []int
	for i := range min(len(s.Opponents), len(p.Opponents)) {
		if s.Opponents[i].Hands > 0 {
			order = append(order, i)
		}
	}
	for _, i := range order {
		o := s.Opponents[i]
		if o.ItFolded+o.YouFolded == 0 {
			continue
		}
		folds := func(best, all int) cell {
			c := count(best)
			if all != 0 {
				c.Note = share(best, all) + " of " + digits(float64(all), 0)
			}
			return c
		}
		v.Bluffs.Rows = append(v.Bluffs.Rows, row{"", []cell{{Text: apart(p.Opponents[i].Name, p.Opponents[i].Version, names)}, folds(o.ItFoldedBest, o.ItFolded), folds(o.YouFoldedBest, o.YouFolded)}})
	}
	slices.SortStableFunc(order, func(a, b int) int { return cmp.Compare(s.Opponents[b].From.Net, s.Opponents[a].From.Net) })
	for _, i := range order {
		o, who := s.Opponents[i], p.Opponents[i]
		v.Opponents.Rows = append(v.Opponents.Rows, row{"", append(style(apart(who.Name, who.Version, names), o.Style, o.Hands), number(o.From.Net, 1), rate(o.From), overall(o.Net, who.Result))})
	}
	if slices.ContainsFunc(order, func(i int) bool { return s.Opponents[i].Hands != s.Hands }) {
		v.Opponents.Note += " Another bot’s row counts only the hands both played."
	}

	for i, x := range s.Positions {
		if x.N > 0 {
			v.Positions.Rows = append(v.Positions.Rows, row{"", []cell{{Text: w.Positions[i]}, count(x.N), number(x.Net, 1), rate(x)}})
		}
	}
	for i, x := range s.Endings {
		if x.N > 0 {
			v.Endings.Rows = append(v.Endings.Rows, row{"", []cell{{Text: w.Endings[i]}, count(x.N), {Text: share(x.N, s.Hands)}, number(x.Net, 1)}})
		}
	}
	for i, x := range s.River {
		if x.N == 0 {
			continue
		}
		c := number(x.BB, 1)
		if says := w.RiverSays[i]; says != "" { // a fold wins or loses nothing: no sign, no colour
			c = cell{Text: digits(x.BB, 1), Note: says}
		}
		v.River.Rows = append(v.River.Rows, row{"", []cell{{Text: w.River[i]}, count(x.N), c}})
	}
	if name != "" {
		v.of(name)
	}
	return v
}

// spotPanel is what the bot had, or did, on a street.
func spotPanel(key string, names []string, sums []spots.Sum) panel {
	p := panelOf(key)
	for i, s := range sums {
		if s.N == 0 {
			continue
		}
		mean, net := number(s.Mean(), 2), number(s.Net, 0)
		mean.Note = plusMinus(s.SE2())
		class := ""
		if !s.Clear() {
			class, mean.Class, net.Class = "unclear", "", ""
		}
		p.Rows = append(p.Rows, row{class, []cell{{Text: names[i]}, count(s.N), {Text: digits(s.Pot/float64(s.N), 0)}, mean, net}})
	}
	return p
}

// of turns what the panels say to a bot's coach into what they say of the bot.
func (v *views) of(name string) {
	its := strings.NewReplacer(
		"Folded a better hand to you", "Folded a better hand to "+name, "You folded a better hand to it", name+" folded a better hand to it",
		"Your net against it", name+"’s net against it", "Your positions", "Positions", "Where your hands", "Where its hands",
		"What you were", "What it was", "What you ", "What it ", "yours or not", "its own or not", "your two cards", "its two cards",
		"when one of you bet", "when one of the two bet", "You raised", "Raised", "You called", "Called", " you ", " it ")
	each := func(p *panel, rows bool) {
		p.Title, p.Note, p.Columns = its.Replace(p.Title), its.Replace(p.Note), slices.Clone(p.Columns)
		for i, c := range p.Columns {
			p.Columns[i] = its.Replace(c)
		}
		for _, r := range p.Rows {
			if rows { // the first cell is one of our own words, not a bot's name
				r.Cells[0].Text = its.Replace(r.Cells[0].Text)
			}
		}
	}
	for i := range v.Streets {
		each(&v.Streets[i].Panels[0], true)
		each(&v.Streets[i].Panels[1], true)
	}
	for _, p := range []*panel{&v.Positions, &v.Endings, &v.River} {
		each(p, true)
	}
	each(&v.Bluffs, false)
	each(&v.Opponents, false)
}
