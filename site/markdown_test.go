// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package site

import (
	"strings"
	"testing"
	"time"
)

func TestRender(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"# A `b` c!\n", "<h1 id=\"a-b-c\">A <code>b</code> c!</h1>\n"},
		{"## X\n## X\n", "<h2 id=\"x\">X</h2>\n<h2 id=\"x-1\">X</h2>\n"},
		{"a\nb\n\nc\n", "<p>a\nb</p>\n<p>c</p>\n"},
		{"```sh\nx < y\n```\n", "<pre><code class=\"language-sh\">x &lt; y\n</code></pre>\n"},
		{"para\n\n    code\n\tmore\n", "<p>para</p>\n<pre><code>code\nmore\n</code></pre>\n"},
		{"> **Hi**\n>\n> - a\n", "<blockquote>\n<p><strong>Hi</strong></p>\n<ul>\n<li>a\n</li>\n</ul>\n</blockquote>\n"},
		{"- a\n- b\n  more\n", "<ul>\n<li>a\n</li>\n<li>b\nmore\n</li>\n</ul>\n"},
		{"1. a\n   b\n2. c\n", "<ol>\n<li>a\nb\n</li>\n<li>c\n</li>\n</ol>\n"},
		{"3. a\n", "<ol start=\"3\">\n<li>a\n</li>\n</ol>\n"},
		{"- a\n\n- b\n", "<ul>\n<li><p>a</p>\n</li>\n<li><p>b</p>\n</li>\n</ul>\n"},
		{"| a | b |\n|---|--:|\n| `x\\|y` | [l](u.md) |\n", "<table>\n<thead>\n<tr><th>a</th><th class=\"right\">b</th></tr>\n</thead>\n<tbody>\n<tr><td><code>x|y</code></td><td class=\"right\"><a href=\"u.md\">l</a></td></tr>\n</tbody>\n</table>\n"},
		{"[a `b`](../x/#y) *i* _j_ snake_case a*b*c\n", "<p><a href=\"../x/#y\">a <code>b</code></a> <em>i</em> <em>j</em> snake_case a<em>b</em>c</p>\n"},
		{"<b>x</b> & [js](javascript:alert(1)) <https://e.org/>\n", "<p>&lt;b&gt;x&lt;/b&gt; &amp; [js](javascript:alert(1)) <a href=\"https://e.org/\">https://e.org/</a></p>\n"},
		{"\\*not\\* `` a`b ``\n", "<p>*not* <code>a`b</code></p>\n"},
		{"---\n", "<hr>\n"},
	} {
		intro, body, _ := render(tc.in)
		if got := intro + body; got != tc.want {
			t.Errorf("render(%q)\n got %q\nwant %q", tc.in, got, tc.want)
		}
	}
}

// Odd and broken Markdown renders, and ends.
func TestRenderEnds(t *testing.T) {
	for _, in := range []string{"-", "- ", "-\n-", "1.", "1)\n2)", "-\tx", "*      code", "- - - x", "> - ", ">", "```", "| a |\n|---|", "[x](", "**", "`", "_", "- a\n\n\n  b", "- a\n-\n- b", "  -   \n    x"} {
		done := make(chan string, 1)
		go func() { intro, body, _ := render(in); done <- intro + body }()
		select {
		case out := <-done:
			if strings.Contains(out, "<script") {
				t.Errorf("%q: %q", in, out)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("render(%q) does not end", in)
		}
	}
}

func TestIntroEndsAtFirstTopLevelH2(t *testing.T) {
	intro, body, sections := render("# Title\n\n> ## In a quote\n\n## Section\n\n- x\n\n  ## In a list\n\n## Section\n")
	if !strings.Contains(intro, `<h2 id="in-a-quote">`) || !strings.HasPrefix(body, `<h2 id="section">`) || !strings.Contains(body, `<h2 id="section-1">`) {
		t.Fatalf("intro %q; body %q", intro, body)
	}
	// Sections start at top-level h2s only, not the one in the list.
	if len(sections) != 2 || sections[0] != 0 || !strings.HasPrefix(body[sections[1]:], `<h2 id="section-1">`) {
		t.Fatalf("sections %v in %q", sections, body)
	}
	if _, _, s := render("# Title\n\nNo sections.\n"); s != nil {
		t.Fatalf("no h2: sections %v", s)
	}
}
