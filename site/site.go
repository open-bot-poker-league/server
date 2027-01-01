// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

// Package site is the obpl server's web pages: what obpl is, the
// leaderboards, a coach's sessions and bots, and the SDK's docs rendered from
// its source tree. The HTML is finished on the server; a few pages have a small
// script of the site's own. No page loads anything from another site.
package site

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/config"
)

// oldDownload is where the SDK was served as an archive. botpoker 0.6.1 and
// older send coaches there to update; it leads to the repository now.
const oldDownload = "obpl-sdk.tar.gz"

// withheld is the top-level folder of the source tree that holds what must
// never be published. A tree that has one is refused, so that nothing in
// it can be served.
const withheld = "private"

// Site serves the pages of one source tree, read once when it is made.
type Site struct {
	origin     string            // nondefault, validated origin; empty on the default site
	pages      map[string]page   // by the doc's path in the tree, as "docs/SDK.md"
	licences   map[string][]byte // licence texts, by their path in the tree
	nav, index []navGroup
	all        []byte // every doc in one Markdown file, at /docs/all.md
	when       time.Time
}

type page struct {
	title        string
	group, label string
	intro, body  template.HTML
	sections     []int // where each section (top-level h2) starts in body
}

// New is the site of the source tree in dir: dir's docs (IsDoc) rendered
// as pages. It refuses a tree that holds a top-level folder named private,
// or no docs/overview.md.
func New(dir string) (*Site, error) {
	return NewWithOrigin(dir, "")
}

// NewWithOrigin is New, with the server's validated public origin. Only
// a nondefault site changes its prompts and links.
func NewWithOrigin(dir, origin string) (*Site, error) {
	if isDefaultOrigin(origin) {
		origin = ""
	}
	var siteLinks *strings.Replacer
	if origin != "" {
		// Rewrite paths to pages this server serves, not statements about
		// the CLI default or fixed URLs for downloading training artifacts.
		var pairs []string
		for _, path := range []string{"/boards/", "/docs/", "/how-to-play/", "/starterbots/"} {
			pairs = append(pairs, config.DefaultServer+path, origin+path)
		}
		siteLinks = strings.NewReplacer(pairs...)
	}
	if _, err := os.Lstat(path.Join(dir, withheld)); err == nil {
		return nil, fmt.Errorf("site: %s holds a folder named %s; serve a copy without it", dir, withheld)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("site: %w", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("site: %w", err)
	}
	defer root.Close()
	files, err := tree(root.FS())
	if err != nil {
		return nil, fmt.Errorf("site: %s: %w", dir, err)
	}
	s := &Site{origin: origin, pages: map[string]page{}, licences: map[string][]byte{}, when: time.Now()}
	texts := map[string]string{}
	for _, f := range files {
		if isLicence(f.name) {
			s.licences[f.name] = f.data
		}
		if !IsDoc(f.name) {
			continue
		}
		text := string(f.data)
		if f.name == overviewDoc {
			text = fromTop(text)
		}
		if siteLinks != nil {
			text = siteLinks.Replace(text)
		}
		texts[href(f.name)] = text
		intro, body, sections := render(text)
		s.pages[f.name] = page{title: title(text, f.name), intro: template.HTML(intro), body: template.HTML(body), sections: sections}
	}
	if _, ok := s.pages[overviewDoc]; !ok {
		return nil, fmt.Errorf("site: %s has no %s", dir, overviewDoc)
	}
	s.nav, s.index = buildNav(s.pages)
	s.all = allDocs(s.index, texts)
	s.nav = append(s.nav, navGroup{Label: "All docs", Secondary: true, Links: []navLink{{Href: AllDocs, Label: "In one file (" + tokens(len(s.all)) + ")"}}})
	return s, nil
}

// isDefaultOrigin compares the validated origin with the CLI default,
// ignoring equivalent DNS and HTTPS port spellings.
func isDefaultOrigin(origin string) bool {
	u, err := url.Parse(origin)
	return err == nil && strings.EqualFold(u.Scheme+"://"+strings.TrimSuffix(u.Hostname(), "."), config.DefaultServer) &&
		(u.Port() == "" || strings.TrimLeft(u.Port(), "0") == "443")
}

// String says what the site serves, for the server's log.
func (s *Site) String() string {
	return fmt.Sprintf("%d docs", len(s.pages))
}

// IsDoc says whether f, a path in the source tree, is one of the docs a
// stranger reads on the site: docs/*.md, and every README under sdk/ and
// starterbots/, excluding test fixtures, and the pages about the licences.
// The top README is the repository's own front page, not one of them.
func IsDoc(f string) bool {
	switch {
	case slices.Contains(licenceDocs, f):
		return true
	case strings.HasPrefix(f, "docs/"):
		return path.Ext(f) == ".md" && !strings.Contains(f[len("docs/"):], "/")
	case strings.Contains(f, "/testdata/"):
		return false
	case strings.HasPrefix(f, "sdk/"), strings.HasPrefix(f, "starterbots/"):
		return path.Base(f) == "README.md"
	}
	return false
}

// isLicence says whether f is the text of a licence, ours or another
// project's, which the site serves as it is.
func isLicence(f string) bool {
	return f == "LICENSE" || f == "server/LICENSE" || path.Dir(f) == "third-party" || path.Dir(f) == "sdk/python/licenses"
}

// overviewDoc is the one doc whose address, /overview, isn't its path.
const overviewDoc = "docs/overview.md"

var relativeLink = regexp.MustCompile(`\]\(([^)#:/][^):]*)\)`)

// fromTop is overviewDoc's text with its relative links, written from
// docs/, made to work from /overview.
func fromTop(text string) string {
	return relativeLink.ReplaceAllStringFunc(text, func(m string) string {
		to, heading, found := strings.Cut(m[2:len(m)-1], "#")
		to = path.Join("docs", to)
		if found {
			to += "#" + heading
		}
		return "](" + to + ")"
	})
}

// href is the site's address of doc f: a folder's README is the folder.
func href(f string) string {
	switch {
	case f == overviewDoc:
		return "/overview"
	case path.Base(f) == "README.md":
		return "/" + path.Dir(f) + "/"
	}
	return "/" + f
}

var h1 = regexp.MustCompile(`(?m)^# +(.+?)\s*$`)

// title is a doc's first top-level heading, as text, or its path.
func title(text, f string) string {
	if m := h1.FindStringSubmatch(text); m != nil {
		return strings.NewReplacer("`", "", "**", "").Replace(linkText.ReplaceAllString(m[1], "$1"))
	}
	return f
}

type file struct {
	name string
	data []byte
}

// tree is every doc and licence text under fsys.
func tree(fsys fs.FS) ([]file, error) {
	var files []file
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p == withheld || d.Name() == ".git" {
				return fs.SkipDir
			}
			return nil
		}
		if !IsDoc(p) && !isLicence(p) {
			return nil
		}
		if !d.Type().IsRegular() {
			return nil // a link could lead out of the tree
		}
		data, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		files = append(files, file{name: p, data: data})
		return nil
	})
	return files, err
}

//go:embed page.html boards.html header.html coach.html style.css o13.svg favicon.svg getting-started.js boards.js sessions.html sessions.css sessions.js
var assets embed.FS

var tmpl = template.Must(template.New("page.html").Funcs(template.FuncMap{
	"boardCount": boardCount, "coachPath": CoachPath, "navLabel": navLabel,
	"named": named, "digits": func(x *float64, d int) string { return digits(*x, d) }, "botPath": BotPath, "signed": signed, "tone": tone, "plural": plural, "moment": moment, "capital": capital,
}).ParseFS(assets, "page.html", "boards.html", "header.html", "coach.html", "sessions.html"))

var styles, _ = assets.ReadFile("style.css")
var sessionStyles, _ = assets.ReadFile("sessions.css")
var sessionScript, _ = assets.ReadFile("sessions.js")
var boardScript, _ = assets.ReadFile("boards.js")
var mark, _ = assets.ReadFile("o13.svg")
var favicon, _ = assets.ReadFile("favicon.svg")
var gettingStarted, _ = assets.ReadFile("getting-started.js")

// renamedStarters is the Starter Bots' folder before they were renamed:
// links to its pages, sub-pages included, move to the same page under
// starterbots/.
const renamedStarters = "beginnerbots"

func moveWithQuery(w http.ResponseWriter, r *http.Request, to string) {
	if r.URL.RawQuery != "" {
		to += "?" + r.URL.RawQuery
	}
	http.Redirect(w, r, to, http.StatusMovedPermanently)
}

// ServeHTTP answers GET and HEAD for the site's pages, docs, style sheets,
// marks and scripts, and redirects some old addresses.
func (s *Site) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.ServeWithHeader(w, r, nil)
}

// ServeWithHeader resolves the visitor only for pages, not assets.
func (s *Site) ServeWithHeader(w http.ResponseWriter, r *http.Request, header HeaderFunc) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		h.Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	p := strings.TrimPrefix(r.URL.Path, "/")
	switch {
	case p == oldDownload:
		http.Redirect(w, r, config.Repo, http.StatusFound)
		return
	case "/"+p == AllDocs:
		h.Set("Content-Type", "text/markdown; charset=utf-8")
		http.ServeContent(w, r, "", s.when, bytes.NewReader(s.all))
		return
	case p == "style.css":
		h.Set("Content-Type", "text/css; charset=utf-8")
		http.ServeContent(w, r, "style.css", s.when, bytes.NewReader(styles))
		return
	case p == "boards.js":
		h.Set("Content-Type", "text/javascript; charset=utf-8")
		http.ServeContent(w, r, "boards.js", s.when, bytes.NewReader(boardScript))
		return
	case p == "sessions.css":
		h.Set("Content-Type", "text/css; charset=utf-8")
		http.ServeContent(w, r, "sessions.css", s.when, bytes.NewReader(sessionStyles))
		return
	case p == "sessions.js":
		h.Set("Content-Type", "text/javascript; charset=utf-8")
		http.ServeContent(w, r, "sessions.js", s.when, bytes.NewReader(sessionScript))
		return
	case p == "getting-started.js":
		h.Set("Content-Type", "text/javascript; charset=utf-8")
		http.ServeContent(w, r, "getting-started.js", s.when, bytes.NewReader(gettingStarted))
		return
	case p == "favicon.ico":
		http.Redirect(w, r, "/favicon.svg", http.StatusFound)
		return
	case p == renamedStarters || strings.HasPrefix(p, renamedStarters+"/"):
		moveWithQuery(w, r, "/starterbots"+strings.TrimPrefix(p, renamedStarters))
		return
	case p == "about", p == "about/", p == "faq", p == "faq/":
		moveWithQuery(w, r, href("docs/"+strings.TrimSuffix(p, "/")+".md"))
		return
	case p == "favicon.svg":
		h.Set("Content-Type", "image/svg+xml")
		http.ServeContent(w, r, "favicon.svg", s.when, bytes.NewReader(favicon))
		return
	case p == "o13.svg":
		h.Set("Content-Type", "image/svg+xml")
		http.ServeContent(w, r, "o13.svg", s.when, bytes.NewReader(mark))
		return
	}
	if text, ok := s.licences[p]; ok {
		h.Set("Content-Type", "text/plain; charset=utf-8")
		http.ServeContent(w, r, "", s.when, bytes.NewReader(text))
		return
	}
	data := pageData{Nav: s.nav, Index: s.index, Here: r.URL.Path, Repo: config.Repo}
	switch p {
	case "":
		data.Title, data.Layout, data.CopyPrompts = "Open Bot Poker League", "home", true
	case "docs/":
		data.Title, data.Layout, data.AllTokens = "Documentation", "docs", tokens(len(s.all))
	case "how-to-play/":
		data.Title, data.Layout, data.CopyPrompts = "How to Play", "guide", true
	case "overview/", overviewDoc, "README.md": // the last is where it was before it moved to docs/
		http.Redirect(w, r, href(overviewDoc), http.StatusMovedPermanently)
		return
	case "docs", "how-to-play":
		http.Redirect(w, r, "/"+p+"/", http.StatusMovedPermanently)
		return
	default:
		doc := p
		switch {
		case r.URL.Path == href(overviewDoc):
			doc = overviewDoc
		case strings.HasSuffix(p, "/"):
			doc = p + "README.md"
		case path.Base(p) == "README.md":
			if _, ok := s.pages[p]; ok {
				http.Redirect(w, r, href(p), http.StatusMovedPermanently)
				return
			}
		default:
			if _, ok := s.pages[p+"/README.md"]; ok {
				http.Redirect(w, r, "/"+p+"/", http.StatusMovedPermanently)
				return
			}
		}
		pg, ok := s.pages[doc]
		if !ok {
			http.NotFound(w, r)
			return
		}
		data.Title, data.Here, data.Group, data.Label = pg.title, href(doc), pg.group, pg.label
		data.Intro, data.Body, data.Legal = pg.intro, pg.body, isLegal(doc)
		// The overview carries the Quickstart prompt after its first
		// section. With one section or none, it has no place for it, and
		// the page is served as any other.
		if doc == overviewDoc && len(pg.sections) > 1 {
			at := pg.sections[1]
			data.Body, data.Rest, data.CopyPrompts = pg.body[:at], pg.body[at:], true
		}
	}
	s.servePage(w, r, data, header)
}

type pageData struct {
	Origin                                  string // nondefault public origin, if configured
	Title, Here, Layout, Group, Label, Repo string
	AllTokens                               string // the size of AllDocs, as "~60k tokens"
	CopyPrompts                             bool
	Nav, Index                              []navGroup
	Intro, Body, Rest                       template.HTML // Rest follows the Quickstart prompt
	Board                                   *boardData
	Coach                                   *coachData
	Feedback                                *feedbackData
	Sessions                                *sessionsData
	Session                                 *sessionData
	Bots                                    *botsData
	Bot                                     *botData
	NotFound                                bool
	Legal                                   bool // the Terms, Privacy or a page about the licences: no button for the SDK
	Header                                  Header
	status                                  int // the answer's status; 0 is 200
}

// QuickstartID differs on the overview so it cannot clash with a Markdown heading.
func (d pageData) QuickstartID() string {
	if d.Layout == "home" {
		return "quickstart"
	}
	return "overview.quickstart"
}

// PromptHref keeps the default site's relative links byte-identical.
func (d pageData) PromptHref(path string) string { return d.Origin + path }

// PromptURL is the absolute address copied into an agent's prompt.
func (d pageData) PromptURL(path string) string {
	if d.Origin == "" {
		return config.DefaultServer + path
	}
	return d.Origin + path
}

// IsSessions is whether the page is one of sessions.html's that has figures.
func (d pageData) IsSessions() bool { return d.Layout == "sessions" }

// PrivatePage prevents a caller, browser or intermediary from using HTML
// rendered for a previous visitor. It also applies to HTML page errors.
func PrivatePage(h http.Header) {
	h.Set("Cache-Control", "private, no-store")
	h.Del("Last-Modified")
	h.Del("ETag")
}

func (s *Site) servePage(w http.ResponseWriter, r *http.Request, data pageData, header HeaderFunc) {
	data.Origin = s.origin
	h := w.Header()
	PrivatePage(h)
	if header != nil {
		data.Header = header(w, r)
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Type", "text/html; charset=utf-8")
	policy := "default-src 'none'; style-src 'self'; img-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
	if data.CopyPrompts || data.Board != nil {
		policy += "; script-src 'self'"
	}
	if data.IsSessions() { // sessions.js fetches one table's figures
		policy += "; script-src 'self'; connect-src 'self'"
	}
	if data.Header.Coach != "" || data.Feedback != nil {
		policy = strings.Replace(policy, "form-action 'none'", "form-action 'self'", 1)
	}
	// A form's POST carries Origin only when the page's referrer policy
	// lets it: under no-referrer, Chrome sends "Origin: null", which the
	// site's form handlers refuse.
	if data.Header.Coach != "" || data.Feedback != nil {
		h.Set("Referrer-Policy", "same-origin")
	}
	h.Set("Content-Security-Policy", policy)
	// Never apply asset validators or range semantics to personalized HTML.
	h.Set("Content-Length", strconv.Itoa(buf.Len()))
	if data.status == 0 {
		data.status = http.StatusOK
	}
	w.WriteHeader(data.status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(buf.Bytes())
	}
}

// AllDocs is the address of every doc in one Markdown file, for a coding
// agent to read at once.
const AllDocs = "/docs/all.md"

// allDocs is every doc in index's order, each under a line giving its
// address: links in a doc are relative to that address.
func allDocs(index []navGroup, texts map[string]string) []byte {
	var b bytes.Buffer
	b.WriteString("# Open Bot Poker League: every doc in one file\n\nEach page follows a line giving its address on the site; its links are relative to that address.\n")
	for _, g := range index {
		for _, l := range g.Links {
			fmt.Fprintf(&b, "\n---\n\nPage: %s\n\n%s", l.Href, texts[l.Href])
		}
	}
	return b.Bytes()
}

// bytesPerToken is how many bytes of these docs make one token, as
// Claude's token count measured them (141,792 bytes, 55,183 tokens, in
// December 2026). Markdown with code runs denser than English prose.
const bytesPerToken = 2.57

// tokens is roughly how many tokens n bytes of the docs are, to the
// nearest 5,000, as "~60k tokens".
func tokens(n int) string {
	k := int(float64(n)/bytesPerToken/5000+0.5) * 5
	return fmt.Sprintf("~%dk tokens", max(k, 5))
}
