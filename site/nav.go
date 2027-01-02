// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package site

import (
	"html/template"
	"slices"
	"strings"
)

// navLink is a link in the nav; Narrow shows it only in the narrow
// layout, where the secondary groups are hidden.
type navLink struct {
	Href, Label string
	Narrow      bool
}
type navGroup struct {
	Label               string
	Links               []navLink
	Secondary, Examples bool
}

// The docs only the footer leads to: no menu lists them, nor the combined
// docs (AllDocs), which are for building and playing a bot.
const (
	aboutDoc   = "docs/about.md"
	termsDoc   = "docs/terms.md"
	privacyDoc = "docs/privacy.md"
	licenseDoc = "docs/license.md"
)

// licenceDocs are the pages about the licences that aren't in docs/. The
// footer's License page links to them.
var licenceDocs = []string{"LICENSING.md", "server/ADDITIONAL-TERMS.md", "TRADEMARKS.md", "THIRD-PARTY.md"}

func inFooter(doc string) bool { return doc == aboutDoc || isLegal(doc) }

// isLegal is whether doc is one of the pages about the league's terms or
// its software's licences.
func isLegal(doc string) bool {
	return doc == termsDoc || doc == privacyDoc || doc == licenseDoc || slices.Contains(licenceDocs, doc)
}

// The sidebar lists the main paths; the index lists every served document
// but the footer's. Both derive their labels from the same catalogue. A label may hold
// `code` in backticks (navLabel renders it).
func buildNav(pages map[string]page) (sidebar, index []navGroup) {
	const start, documentation, starters, indexOnly = 0, 1, 2, -1
	sidebar = []navGroup{
		start:         {Label: "Start", Links: []navLink{{Href: "/", Label: "Home"}}},
		documentation: {Label: "Documentation", Secondary: true, Links: []navLink{{Href: "/docs/", Label: "Index"}}},
		starters:      {Label: "Starter bots", Secondary: true},
	}
	const begin, build, run, results, examples = 0, 1, 2, 3, 4
	index = []navGroup{
		begin:    {Label: "Get started"},
		build:    {Label: "Build a bot"},
		run:      {Label: "How bots run"},
		results:  {Label: "League Sessions"},
		examples: {Label: "Starter bots", Examples: true},
	}
	// add lists doc in an index group and, unless side is indexOnly, in a
	// sidebar group. A page's eyebrow names the sidebar group it is under.
	add := func(group int, doc, label string, side int) {
		pg, ok := pages[doc]
		if !ok {
			return
		}
		if label == "" {
			label = pg.title
		}
		l := navLink{Href: href(doc), Label: label}
		index[group].Links = append(index[group].Links, l)
		under := side
		if side != indexOnly {
			sidebar[side].Links = append(sidebar[side].Links, l)
		} else if under = documentation; group == examples {
			under = starters
		}
		pg.group, pg.label = sidebar[under].Label, label
		pages[doc] = pg
	}
	add(begin, overviewDoc, "How the League Works", start)
	// The narrow layout hides the Documentation group, so Start carries
	// its way in there.
	sidebar[start].Links = append(sidebar[start].Links, navLink{Href: "/how-to-play/", Label: "How to Play"},
		navLink{Href: "/boards/", Label: "Leaderboards"}, navLink{Href: "/docs/", Label: "Documentation", Narrow: true})
	add(begin, "docs/faq.md", "FAQ", documentation)
	add(run, "docs/lifecycle.md", "A Bot's Life", documentation)
	add(begin, "docs/install.md", "Install Guide", documentation)
	add(begin, "docs/windows.md", "", documentation)
	add(begin, "docs/SDK.md", "`botpoker` commands", documentation)
	add(run, "docs/runtime.md", "Bot Limits Reference", documentation)
	add(build, "docs/go.md", "Go recipe", documentation)
	add(build, "docs/python.md", "Python recipe", documentation)
	add(build, "sdk/rules/README.md", "Rules Engine Guide", documentation)
	add(build, "docs/training.md", "", indexOnly)
	add(build, "sdk/README.md", "Bot API", indexOnly)
	add(build, "docs/abi.md", "Wasm ABI", indexOnly)
	add(results, "docs/sessions.md", "Session Rules", documentation)
	add(results, "docs/results.md", "Reading Session Results", documentation)
	add(examples, "starterbots/README.md", "Overview", starters)
	for _, bot := range []string{"perch", "bass", "sturgeon", "stickleback", "piranha", "archerfish"} {
		add(examples, "starterbots/"+bot+"/README.md", "", starters)
	}
	var rest []string
	for doc, pg := range pages {
		if pg.group == "" && !inFooter(doc) {
			rest = append(rest, doc)
		}
	}
	slices.Sort(rest)
	for _, doc := range rest {
		if strings.HasPrefix(doc, "starterbots/") {
			add(examples, doc, "", indexOnly)
		} else {
			add(build, doc, "", indexOnly)
		}
	}
	return sidebar, index
}

// navLabel is a nav label as HTML: escaped, with each `span` in backticks
// as code.
func navLabel(label string) template.HTML {
	parts := strings.Split(label, "`")
	var b strings.Builder
	for i, p := range parts {
		if i%2 == 1 && i < len(parts)-1 {
			b.WriteString("<code>" + template.HTMLEscapeString(p) + "</code>")
			continue
		}
		if i%2 == 1 {
			b.WriteString("`")
		}
		b.WriteString(template.HTMLEscapeString(p))
	}
	return template.HTML(b.String())
}
