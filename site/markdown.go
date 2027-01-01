// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package site

import (
	"fmt"
	"html"
	"regexp"
	"strings"
	"unicode"
)

// render is a Markdown document as HTML. It knows the Markdown the docs
// are written in: ATX headings (each with GitHub's anchor id), paragraphs,
// fenced and indented code, block quotes, bullet and numbered lists,
// pipe tables, and inline code, links, bold and italics. Anything else is
// shown as the text it is, escaped; no raw HTML passes through.
// The first top-level h2 separates the introduction from the rest;
// sections are where each top-level h2 starts in the rest, so sections[0]
// is 0 when there is a rest.
func render(text string) (intro, body string, sections []int) {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	r := renderer{seen: map[string]int{}}
	r.blocks(lines, false, true)
	html := r.b.String()
	if len(r.h2s) == 0 {
		return html, "", nil
	}
	split := r.h2s[0]
	for _, at := range r.h2s {
		sections = append(sections, at-split)
	}
	return html[:split], html[split:], sections
}

type renderer struct {
	b    strings.Builder
	seen map[string]int // heading anchors so far, for -1, -2 on repeats
	h2s  []int          // where each top-level h2 starts in b
}

var (
	headingLine = regexp.MustCompile(`^ {0,3}(#{1,6})(?:[ \t]+(.*?))?[ \t]*#*[ \t]*$`)
	fenceLine   = regexp.MustCompile("^( {0,3})(`{3,}|~{3,})[ \t]*([^`\\s]*)")
	ruleLine    = regexp.MustCompile(`^ {0,3}([-*_])(?:[ \t]*([-*_]))(?:[ \t]*([-*_]))[ \t-*_]*$`)
	quoteLine   = regexp.MustCompile(`^ {0,3}> ?`)
	itemLine    = regexp.MustCompile(`^( {0,3})([-*+]|[0-9]{1,9}[.)])( +|\t|$)`)
	tableRule   = regexp.MustCompile(`^ {0,3}\|?[ \t]*:?-+:?[ \t]*(\|[ \t]*:?-+:?[ \t]*)*\|?[ \t]*$`)
)

func blank(s string) bool { return strings.TrimSpace(s) == "" }

// indent is how many columns of leading space s has (a tab is four).
func indent(s string) int {
	n := 0
	for _, c := range s {
		switch c {
		case ' ':
			n++
		case '\t':
			n += 4 - n%4
		default:
			return n
		}
	}
	return n
}

// dedent removes up to n columns of leading space from s.
func dedent(s string, n int) string {
	col := 0
	for i, c := range s {
		if col >= n {
			return s[i:]
		}
		switch c {
		case ' ':
			col++
		case '\t':
			col += 4 - col%4
			if col > n {
				return strings.Repeat(" ", col-n) + s[i+1:]
			}
		default:
			return s[i:]
		}
	}
	return ""
}

// starts says whether line begins a block that ends a paragraph.
func starts(line string) bool {
	return headingLine.MatchString(line) || fenceLine.MatchString(line) || quoteLine.MatchString(line) ||
		ruleLine.MatchString(line) || itemLine.MatchString(line)
}

// blocks renders lines as block content. In a tight list item (tight),
// paragraphs are written without <p>.
// Only top-level blocks (top) record their h2s.
func (r *renderer) blocks(lines []string, tight, top bool) {
	for i := 0; i < len(lines); {
		line := lines[i]
		switch {
		case blank(line):
			i++
		case fenceLine.MatchString(line):
			i = r.fence(lines, i)
		case headingLine.MatchString(line):
			m := headingLine.FindStringSubmatch(line)
			if top && len(m[1]) == 2 {
				r.h2s = append(r.h2s, r.b.Len())
			}
			r.heading(len(m[1]), m[2])
			i++
		case ruleLine.MatchString(line):
			r.b.WriteString("<hr>\n")
			i++
		case quoteLine.MatchString(line):
			var in []string
			for ; i < len(lines) && quoteLine.MatchString(lines[i]); i++ {
				in = append(in, quoteLine.ReplaceAllString(lines[i], ""))
			}
			r.b.WriteString("<blockquote>\n")
			r.blocks(in, false, false)
			r.b.WriteString("</blockquote>\n")
		case itemLine.MatchString(line):
			i = r.list(lines, i)
		case indent(line) >= 4:
			var code []string
			for ; i < len(lines) && (blank(lines[i]) || indent(lines[i]) >= 4); i++ {
				code = append(code, dedent(lines[i], 4))
			}
			for len(code) > 0 && blank(code[len(code)-1]) {
				code = code[:len(code)-1]
			}
			r.code("", code)
		case strings.Contains(line, "|") && i+1 < len(lines) && tableRule.MatchString(lines[i+1]) && strings.Contains(lines[i+1], "-"):
			i = r.table(lines, i)
		default:
			var para []string
			for ; i < len(lines) && !blank(lines[i]) && (len(para) == 0 || !starts(lines[i])); i++ {
				para = append(para, strings.TrimSpace(lines[i]))
			}
			if !tight {
				r.b.WriteString("<p>")
			}
			r.b.WriteString(inline(strings.Join(para, "\n")))
			if !tight {
				r.b.WriteString("</p>")
			}
			r.b.WriteString("\n")
		}
	}
}

func (r *renderer) heading(level int, text string) {
	id := slug(text)
	n := r.seen[id]
	r.seen[id]++
	if n > 0 {
		id = fmt.Sprintf("%s-%d", id, n)
	}
	fmt.Fprintf(&r.b, "<h%d id=\"%s\">%s</h%d>\n", level, html.EscapeString(id), inline(text), level)
}

// fence renders the fenced code block starting at lines[i] and returns the
// index past its closing fence (or the end, if it has none).
func (r *renderer) fence(lines []string, i int) int {
	m := fenceLine.FindStringSubmatch(lines[i])
	ind, mark, lang := len(m[1]), m[2], m[3]
	var code []string
	for i++; i < len(lines); i++ {
		t := strings.TrimSpace(lines[i])
		if indent(lines[i]) < 4 && strings.HasPrefix(t, mark[:1]) && strings.Trim(t, mark[:1]) == "" && len(t) >= len(mark) {
			i++
			break
		}
		code = append(code, dedent(lines[i], ind))
	}
	r.code(lang, code)
	return i
}

func (r *renderer) code(lang string, code []string) {
	if lang != "" {
		fmt.Fprintf(&r.b, "<pre><code class=\"language-%s\">", html.EscapeString(lang))
	} else {
		r.b.WriteString("<pre><code>")
	}
	for _, l := range code {
		r.b.WriteString(html.EscapeString(l))
		r.b.WriteString("\n")
	}
	r.b.WriteString("</code></pre>\n")
}

// list renders the list starting at lines[i] and returns the index past it.
func (r *renderer) list(lines []string, i int) int {
	first := itemLine.FindStringSubmatch(lines[i])
	ordered := !strings.ContainsAny(first[2], "-*+")
	kind := first[2][len(first[2])-1:] // '-', '*', '+', '.' or ')'
	var items [][]string
	loose := false
	for i < len(lines) {
		m := itemLine.FindStringSubmatch(lines[i])
		if m == nil || m[2][len(m[2])-1:] != kind {
			break
		}
		col := len(m[1]) + len(m[2]) + len(m[3])
		if m[3] == "" || len(m[3]) > 4 { // an empty item, or code after the marker
			col = len(m[1]) + len(m[2]) + 1
		}
		item := []string{strings.TrimPrefix(lines[i][len(m[1])+len(m[2]):], " ")} // what follows the marker
		if len(m[3]) >= 1 && len(m[3]) <= 4 {
			item[0] = lines[i][len(m[0]):]
		}
		if ordered && len(items) == 0 {
			if n := strings.TrimLeft(m[2][:len(m[2])-1], "0"); n != "1" && n != "" {
				fmt.Fprintf(&r.b, "<ol start=\"%s\">\n", n)
			} else {
				r.b.WriteString("<ol>\n")
			}
		} else if len(items) == 0 {
			r.b.WriteString("<ul>\n")
		}
		i++
		for i < len(lines) {
			l := lines[i]
			switch {
			case blank(l):
				// The item goes on if the next non-blank line is indented into it.
				j := i
				for j < len(lines) && blank(lines[j]) {
					j++
				}
				if j < len(lines) && indent(lines[j]) >= col {
					for ; i < j; i++ {
						item = append(item, "")
					}
					loose = true
					continue
				}
				if j < len(lines) && itemLine.MatchString(lines[j]) {
					if m := itemLine.FindStringSubmatch(lines[j]); m[2][len(m[2])-1:] == kind {
						loose = true
					}
				}
				goto next
			case indent(l) >= col:
				item = append(item, dedent(l, col))
			case !starts(l) && !blank(item[len(item)-1]): // a lazy continuation of the paragraph
				item = append(item, l)
			default:
				goto next
			}
			i++
		}
	next:
		items = append(items, item)
		for i < len(lines) && blank(lines[i]) {
			if j := i + 1; j < len(lines) && !blank(lines[j]) {
				if mm := itemLine.FindStringSubmatch(lines[j]); mm != nil && mm[2][len(mm[2])-1:] == kind {
					i = j
					break
				}
			}
			goto done
		}
	}
done:
	for _, item := range items {
		r.b.WriteString("<li>")
		r.blocks(item, !loose, false)
		r.b.WriteString("</li>\n")
	}
	if ordered {
		r.b.WriteString("</ol>\n")
	} else {
		r.b.WriteString("</ul>\n")
	}
	return i
}

// table renders the pipe table whose header is lines[i] and returns the
// index past its last row.
func (r *renderer) table(lines []string, i int) int {
	align := cells(lines[i+1])
	for k, a := range align {
		a = strings.TrimSpace(a)
		switch {
		case strings.HasPrefix(a, ":") && strings.HasSuffix(a, ":"):
			align[k] = " class=\"center\""
		case strings.HasSuffix(a, ":"):
			align[k] = " class=\"right\""
		default:
			align[k] = ""
		}
	}
	row := func(tag, line string) {
		r.b.WriteString("<tr>")
		for k, c := range cells(line) {
			a := ""
			if k < len(align) {
				a = align[k]
			}
			fmt.Fprintf(&r.b, "<%s%s>%s</%s>", tag, a, inline(strings.TrimSpace(c)), tag)
		}
		r.b.WriteString("</tr>\n")
	}
	r.b.WriteString("<table>\n<thead>\n")
	row("th", lines[i])
	r.b.WriteString("</thead>\n<tbody>\n")
	for i += 2; i < len(lines) && !blank(lines[i]) && strings.Contains(lines[i], "|"); i++ {
		row("td", lines[i])
	}
	r.b.WriteString("</tbody>\n</table>\n")
	return i
}

// cells splits a table row on the pipes that are not escaped (\|).
func cells(line string) []string {
	line = strings.TrimSpace(line)
	line = strings.TrimPrefix(line, "|")
	if strings.HasSuffix(line, "|") && !strings.HasSuffix(line, `\|`) {
		line = line[:len(line)-1]
	}
	var out []string
	var c strings.Builder
	for k := 0; k < len(line); k++ {
		switch {
		case line[k] == '\\' && k+1 < len(line) && line[k+1] == '|':
			c.WriteByte('|')
			k++
		case line[k] == '|':
			out = append(out, c.String())
			c.Reset()
		default:
			c.WriteByte(line[k])
		}
	}
	return append(out, c.String())
}

// slug is GitHub's anchor for a heading's text: lower case, links and
// code marks dropped, spaces as hyphens, other punctuation gone.
func slug(h string) string {
	h = strings.ToLower(linkText.ReplaceAllString(h, "$1"))
	var b strings.Builder
	for _, r := range h {
		switch {
		case r == ' ':
			b.WriteRune('-')
		case r == '-' || r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
		}
	}
	return b.String()
}

var linkText = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)

// inline renders a paragraph's text: code spans, links, bold, italics and
// backslash escapes; everything else escaped.
func inline(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == '\\' && i+1 < len(s) && strings.IndexByte("\\`*_{}[]()#+-.!|<>~", s[i+1]) >= 0:
			b.WriteString(html.EscapeString(s[i+1 : i+2]))
			i += 2
			continue
		case c == '`':
			n := run(s[i:], '`')
			if end := closeTicks(s[i+n:], n); end >= 0 {
				code := strings.ReplaceAll(s[i+n:i+n+end], "\n", " ")
				if len(code) > 2 && code[0] == ' ' && code[len(code)-1] == ' ' && strings.Trim(code, " ") != "" {
					code = code[1 : len(code)-1]
				}
				b.WriteString("<code>" + html.EscapeString(code) + "</code>")
				i += n + end + n
				continue
			}
			b.WriteString(s[i : i+n])
			i += n
			continue
		case c == '[':
			if text, url, n := link(s[i:]); n > 0 {
				fmt.Fprintf(&b, "<a href=\"%s\">%s</a>", html.EscapeString(url), inline(text))
				i += n
				continue
			}
		case c == '<':
			if j := strings.IndexByte(s[i:], '>'); j > 0 {
				if u := s[i+1 : i+j]; (strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "http://")) && !strings.ContainsAny(u, " <") {
					fmt.Fprintf(&b, "<a href=\"%s\">%s</a>", html.EscapeString(u), html.EscapeString(u))
					i += j + 1
					continue
				}
			}
		case c == '*' || c == '_':
			if n, inner, ok := emphasis(s, i); ok {
				tag := "em"
				if n == 2 {
					tag = "strong"
				}
				b.WriteString("<" + tag + ">" + inline(inner) + "</" + tag + ">")
				i += n + len(inner) + n
				continue
			}
		}
		b.WriteString(html.EscapeString(s[i : i+1]))
		i++
	}
	return b.String()
}

// run is how many c s starts with.
func run(s string, c byte) int {
	n := 0
	for n < len(s) && s[n] == c {
		n++
	}
	return n
}

// closeTicks is where in s a run of exactly n backticks starts, or -1.
func closeTicks(s string, n int) int {
	for i := 0; i < len(s); {
		if s[i] != '`' {
			i++
			continue
		}
		m := run(s[i:], '`')
		if m == n {
			return i
		}
		i += m
	}
	return -1
}

// link reads [text](url) at the start of s: its text, its url and its
// length, or n 0 if s does not start with one. Only http(s), mailto and
// relative URLs are links.
func link(s string) (text, url string, n int) {
	depth := 0
	end := -1
	for i := 0; i < len(s) && end < 0; i++ {
		switch s[i] {
		case '\\':
			i++
		case '`':
			m := run(s[i:], '`')
			if c := closeTicks(s[i+m:], m); c >= 0 {
				i += m + c + m - 1
			} else {
				i += m - 1
			}
		case '[':
			depth++
		case ']':
			if depth--; depth == 0 {
				end = i
			}
		}
	}
	if end < 0 || end+1 >= len(s) || s[end+1] != '(' {
		return "", "", 0
	}
	close := strings.IndexByte(s[end+2:], ')')
	if close < 0 {
		return "", "", 0
	}
	dest := strings.TrimSpace(s[end+2 : end+2+close])
	if sp := strings.IndexAny(dest, " \t\n"); sp >= 0 { // a title after the url
		dest = dest[:sp]
	}
	dest = strings.TrimSuffix(strings.TrimPrefix(dest, "<"), ">")
	if lower := strings.ToLower(dest); strings.Contains(lower, ":") && !strings.HasPrefix(lower, "https:") && !strings.HasPrefix(lower, "http:") && !strings.HasPrefix(lower, "mailto:") {
		return "", "", 0
	}
	return s[1:end], dest, end + 2 + close + 1
}

// emphasis reads **bold** or *italic* (or with _) at s[i]: the marker's
// length, the text inside, and whether there is one. An underscore inside
// a word (snake_case) is not a marker.
func emphasis(s string, i int) (n int, inner string, ok bool) {
	c := s[i]
	n = run(s[i:], c)
	if n > 2 {
		return 0, "", false
	}
	open := s[i+n:]
	if open == "" || open[0] == ' ' || open[0] == '\n' {
		return 0, "", false
	}
	if c == '_' && i > 0 && isWord(s[i-1]) {
		return 0, "", false
	}
	mark := strings.Repeat(string(c), n)
	for j := 1; j < len(open); j++ {
		if open[j] == '`' { // markers inside code spans do not count
			m := run(open[j:], '`')
			if e := closeTicks(open[j+m:], m); e >= 0 {
				j += m + e + m - 1
				continue
			}
		}
		if strings.HasPrefix(open[j:], mark) && open[j-1] != ' ' && open[j-1] != '\n' &&
			(n == 2 || j+1 >= len(open) || open[j+1] != c) {
			if c == '_' && j+n < len(open) && isWord(open[j+n]) {
				continue
			}
			return n, open[:j], true
		}
	}
	return 0, "", false
}

func isWord(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}
