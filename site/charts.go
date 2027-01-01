// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package site

import (
	"fmt"
	"html/template"
	"math"
	"slices"
	"strings"
)

// The charts are drawn here, finished, so that a page needs no script for
// them. Each comes twice, for a wide window and for a phone; the style sheet
// shows one.

const (
	winColour, lossColour = "#3fcf8e", "#ff6b6b"
	tableColour           = "#4fb3ff"
	gridColour, dimColour = "#2a333e", "#8b96a3"
	zeroColour            = "#d8dee6"
)

func lineColour(end float64) string {
	if end < 0 {
		return lossColour
	}
	return winColour
}

// canvas is a drawing: values from lo to hi, over n steps across.
type canvas struct {
	strings.Builder
	W, H, Font               float64
	left, right, top, bottom float64
	lo, hi, n                float64
}

func (c *canvas) x(i float64) float64 {
	if c.n == 0 {
		return c.left + (c.W-c.left-c.right)/2
	}
	return c.left + (c.W-c.left-c.right)*i/c.n
}

func (c *canvas) y(v float64) float64 {
	return c.top + (c.H-c.top-c.bottom)*(c.hi-v)/(c.hi-c.lo)
}

func (c *canvas) text(x, y float64, anchor, colour, weight, text string) {
	if weight != "" {
		weight = ` font-weight="` + weight + `"`
	}
	fmt.Fprintf(c, `<text x="%.1f" y="%.1f" fill="%s" font-size="%g" text-anchor="%s"%s>%s</text>`, x, y, colour, c.Font, anchor, weight, template.HTMLEscapeString(text))
}

// level is a line across at v, with its number; zero, one that stands out.
func (c *canvas) level(v float64, label string, zero bool) {
	style := `stroke="` + gridColour + `"`
	if zero {
		style = `stroke="` + zeroColour + `" stroke-dasharray="4 4" opacity=".6"`
	}
	fmt.Fprintf(c, `<line x1="%.1f" x2="%.1f" y1="%.1f" y2="%.1f" %s/>`, c.left, c.W-c.right, c.y(v), c.y(v), style)
	if label != "" {
		c.text(c.left-8, c.y(v)+c.Font*.35, "end", dimColour, "", label)
	}
}

type point struct{ x, y float64 }

func (c *canvas) line(colour string, width, opacity float64, ps []point) {
	fmt.Fprintf(c, `<polyline fill="none" stroke="%s" stroke-width="%g" opacity="%g" points="%s"/>`, colour, width, opacity, c.points(ps))
}

func (c *canvas) points(ps []point) string {
	var b strings.Builder
	for i, p := range ps {
		if i > 0 {
			b.WriteByte(' ')
		}
		fmt.Fprintf(&b, "%.1f,%.1f", c.x(p.x), c.y(p.y))
	}
	return b.String()
}

func (c *canvas) svg(class, label string) template.HTML {
	return template.HTML(fmt.Sprintf(`<svg class="%s" viewBox="0 0 %g %g" role="img" aria-label="%s">%s</svg>`, class, c.W, c.H, template.HTMLEscapeString(label), c.String()))
}

// chart is the chips over the hands.
type chart struct {
	Title, Note string
	SVG         template.HTML
}

// together is the lines' sum, at each table's hand 1, 2, 3... A table that
// ended early counts on with its last total.
func together(lines []Line, step int) Line {
	var sum Line
	for _, l := range lines {
		sum.Hands = max(sum.Hands, l.Hands)
	}
	if step < 1 || len(lines) == 0 {
		return sum
	}
	for i := 0; ; i++ {
		total := 0.
		for _, l := range lines {
			total += l.Points[min(i, len(l.Points)-1)]
		}
		sum.Points = append(sum.Points, total)
		if i*step >= sum.Hands {
			return sum
		}
	}
}

func (l Line) at(step, every int) []point {
	var ps []point
	for i, v := range l.Points {
		if i%every == 0 || i == len(l.Points)-1 {
			ps = append(ps, point{float64(min(i*step, l.Hands)), v})
		}
	}
	return ps
}

// chipsChart is the lines' chart. one is whether they are of one picked
// table; you, whether it speaks to the bot's coach.
func chipsChart(lines []Line, step int, one, you bool) chart {
	lines = slices.DeleteFunc(slices.Clone(lines), func(l Line) bool { return len(l.Points) == 0 }) // its hands can't be read
	sum := together(lines, step)
	c := chart{Title: "Your chips over hands", Note: "In the order they were played."}
	whose := "your"
	if one {
		c.Title = "Your chips over these hands"
	}
	if !you {
		c.Title, whose = strings.Replace(c.Title, "Your chips", "Chips", 1), "its"
	}
	if len(sum.Points) == 0 {
		return c
	}
	if !one {
		c.Note = "The bold line is " + whose + " total at each table’s hand 1, 2, 3…; the faint lines are the tables."
		for _, l := range lines {
			if l.Hands < sum.Hands {
				c.Note += " A table that ended early counts on with its last total."
				break
			}
		}
	}
	end := sum.Points[len(sum.Points)-1]
	draw := func(class string, w, h, font, left float64, most int) template.HTML {
		d := &canvas{W: w, H: h, Font: font, left: left, right: 14, top: 14, bottom: 30, n: float64(sum.Hands)}
		all := append([]Line{sum}, lines...)
		for _, l := range all {
			for _, v := range l.Points {
				d.lo, d.hi = min(d.lo, v), max(d.hi, v)
			}
		}
		pad := (d.hi - d.lo) * .04
		if pad == 0 {
			pad = 1
		}
		d.lo, d.hi = d.lo-pad, d.hi+pad
		for i := range 5 {
			v := d.lo + (d.hi-d.lo)*float64(i)/4
			d.level(v, signed(v, 0)+" bb", false)
		}
		d.level(0, "", true)
		every := max(1, (len(sum.Points)+most-1)/most)
		if !one {
			for _, l := range lines {
				d.line(tableColour, 1, .33, l.at(step, every))
			}
		}
		d.line(lineColour(end), 2.4, 1, sum.at(step, every))
		last := "hand " + digits(float64(sum.Hands), 0)
		if !one {
			last += " of each table"
		}
		d.text(left, h-8, "start", dimColour, "", "hand 0")
		d.text(w-14, h-8, "end", dimColour, "", last)
		return d.svg("chart "+class, c.Title+": "+signed(end, 0)+" bb at the end")
	}
	c.SVG = draw("wide", 900, 340, 12, 76, 300) + draw("narrow", 340, 260, 11, 66, 60)
	return c
}

// spark is a list's small chart.
func spark(values []float64) template.HTML {
	if len(values) < 2 {
		return ""
	}
	c := &canvas{W: 150, H: 30, left: 2, right: 2, top: 2, bottom: 2, n: float64(len(values) - 1), lo: values[0], hi: values[0]}
	ps := make([]point, len(values))
	for i, v := range values {
		ps[i], c.lo, c.hi = point{float64(i), v}, min(c.lo, v), max(c.hi, v)
	}
	if c.hi == c.lo {
		c.hi++
	}
	c.line(lineColour(values[len(values)-1]), 1.5, 1, ps)
	return template.HTML(`<svg class="spark" width="150" height="30" viewBox="0 0 150 30" aria-hidden="true">` + c.String() + `</svg>`)
}

// bandChart is a bot's result over up to 25 sessions, up to each one, with its ±.
func bandChart(band []BandPoint) template.HTML {
	if len(band) == 0 {
		return ""
	}
	last := band[len(band)-1]
	ends := func(p BandPoint) (lo, hi float64) {
		if p.SE2 == nil {
			return p.BB100, p.BB100
		}
		return p.BB100 - *p.SE2, p.BB100 + *p.SE2
	}
	draw := func(class string, w, h, font float64) template.HTML {
		c := &canvas{W: w, H: h, Font: font, left: font * 4.6, right: font * 4.6, top: font, bottom: font * 2.4, n: float64(len(band) - 1)}
		for _, p := range band {
			lo, hi := ends(p)
			c.lo, c.hi = min(c.lo, lo), max(c.hi, hi)
		}
		pad := max((c.hi-c.lo)*.06, 1)
		c.hi += pad
		if c.lo < 0 {
			c.lo -= pad
		}
		step := 25.
		for i := 0; (c.hi-c.lo)/step > 6; i++ {
			step *= []float64{2, 2, 2, 2.5}[i%4]
		}
		for v := math.Ceil(c.lo/step) * step; v <= c.hi; v += step {
			c.level(v, signed(v, 0), v == 0)
		}
		colour := lineColour(last.BB100)
		var low, mid, high, around []point
		for i, p := range band {
			lo, hi := ends(p)
			x := float64(i)
			low, mid, high = append(low, point{x, lo}), append(mid, point{x, p.BB100}), append(high, point{x, hi})
		}
		around = append(around, high...)
		for i := len(low) - 1; i >= 0; i-- {
			around = append(around, low[i])
		}
		if len(band) == 1 && last.SE2 != nil { // no line to draw a band along
			fmt.Fprintf(c, `<line x1="%.1f" x2="%.1f" y1="%.1f" y2="%.1f" stroke="%s" stroke-width="12" opacity=".17"/>`, c.x(0), c.x(0), c.y(high[0].y), c.y(low[0].y), colour)
		}
		fmt.Fprintf(c, `<polygon fill="%s" opacity=".17" points="%s"/>`, colour, c.points(around))
		c.line(colour, 1.3, .65, high)
		c.line(colour, 1.3, .65, low)
		c.line(colour, 2.8, 1, mid)
		apart := (w - c.left - c.right) / max(1, float64(len(band)-1))
		every := int(math.Ceil(font * 1.9 / apart))
		for i, p := range band {
			x, lo, hi := c.x(float64(i)), low[i].y, high[i].y
			fmt.Fprintf(c, `<g><title>After %s: %s bb/100`, plural(p.N, "session"), signed(p.BB100, 1))
			if p.SE2 != nil {
				fmt.Fprintf(c, `, between %s and %s`, signed(lo, 0), signed(hi, 0))
			}
			hit := min(28, apart)
			fmt.Fprintf(c, `</title><rect x="%.1f" width="%.1f" y="%.1f" height="%.1f" fill="transparent"/><circle cx="%.1f" cy="%.1f" r="%g" fill="%s"/></g>`, x-hit/2, hit, c.top, h-c.top-c.bottom, x, c.y(p.BB100), min(4, apart/3), colour)
			if (len(band)-1-i)%every == 0 {
				c.text(x, h-font*.6, "middle", dimColour, "", digits(float64(p.N), 0))
			}
		}
		lo, hi := ends(last)
		y, gap := c.y(last.BB100), font*1.15
		beside := func(y float64, weight string, v float64) {
			c.text(w-c.right+10, y+font*.35, "start", colour, weight, signed(v, 0))
		}
		beside(y, "700", last.BB100)
		if last.SE2 != nil {
			beside(min(c.y(hi), y-gap), "400", hi)
			beside(max(c.y(lo), y+gap), "400", lo)
		}
		return c.svg("bars "+class, "Estimated bb/100 after each session, with its range")
	}
	return draw("wide", 900, 300, 14) + draw("narrow", 360, 260, 13)
}

func (d *botData) BandChart() template.HTML { return bandChart(d.Band) }

func (r SessionRow) SparkChart() template.HTML { return spark(r.Spark) }
