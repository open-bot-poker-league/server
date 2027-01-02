// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package site

import (
	"bytes"
	"html/template"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/open-bot-poker-league/botpoker/internal/ranking"
	"github.com/open-bot-poker-league/botpoker/server/treetest"
)

// serverRepo are pages for those who read the server's source. The site shows
// the league's.
var serverRepo = []string{"server/README.md", "server/THIRD-PARTY.md", "server/third-party/go-LICENSE.txt"}

// publicTree copies the docs and go.mod of the source into a new folder,
// as the image's copy of the tree would hold them, with what the server's own
// repository says to its readers, which the site must leave out.
func publicTree(t *testing.T) string {
	t.Helper()
	dst := t.TempDir()
	tree := treetest.Here(t)
	if err := tree.Walk(func(f string, _ fs.DirEntry) error {
		if !IsDoc(f) && !isLicence(f) && f != "go.mod" && !slices.Contains(serverRepo, f) {
			return nil
		}
		data, err := os.ReadFile(tree.Path(f))
		if err != nil {
			return err
		}
		out := filepath.Join(dst, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
			return err
		}
		return os.WriteFile(out, data, 0o644)
	}); err != nil {
		t.Fatal(err)
	}
	return dst
}

func serve(t *testing.T, dir string) *httptest.Server {
	t.Helper()
	s, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	// The command mounts the dynamic board with a live store. Exercise
	// the same frame and links here with its empty fixture.
	mux := http.NewServeMux()
	mux.HandleFunc("GET /boards/{$}", func(w http.ResponseWriter, r *http.Request) {
		v, err := ranking.ParseView(r.URL.Query())
		if err != nil {
			t.Error(err)
			http.Error(w, "bad fixture link", http.StatusBadRequest)
			return
		}
		s.ServeBoard(w, r, v, nil, nil, "", nil)
	})
	mux.HandleFunc("GET "+FeedbackPath, func(w http.ResponseWriter, r *http.Request) {
		s.ServeFeedback(w, r, http.StatusOK, Feedback{}, nil)
	})
	mux.Handle("GET /", s)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

var hrefAttr = regexp.MustCompile(`href="([^"]*)"`)

const (
	aboutPath   = "/docs/about.md"
	termsPath   = "/docs/terms.md"
	privacyPath = "/docs/privacy.md"
	licensePath = "/docs/license.md"
	footerStart = `<footer class="site-footer">`
	gitHubRepo  = "https://github.com/open-bot-poker-league/botpoker"
)

func TestFooterOnEachPageKind(t *testing.T) {
	st, err := New(publicTree(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path  string
		serve http.HandlerFunc
	}{
		{"/", st.ServeHTTP}, {"/how-to-play/", st.ServeHTTP},
		{"/docs/", st.ServeHTTP}, {"/overview", st.ServeHTTP},
		{"/docs/install.md", st.ServeHTTP}, {"/starterbots/perch/", st.ServeHTTP},
		{aboutPath, st.ServeHTTP}, {termsPath, st.ServeHTTP}, {privacyPath, st.ServeHTTP}, {licensePath, st.ServeHTTP}, {"/LICENSING.md", st.ServeHTTP},
		{"/boards/", func(w http.ResponseWriter, r *http.Request) { st.ServeBoard(w, r, ranking.View{}, nil, nil, "", nil) }},
		{"/coaches/ada", func(w http.ResponseWriter, r *http.Request) {
			st.ServeCoach(w, r, "Ada", ranking.View{}, nil, nil, false, "", nil)
		}},
		{FeedbackPath, func(w http.ResponseWriter, r *http.Request) { st.ServeFeedback(w, r, http.StatusOK, Feedback{}, nil) }},
		{"/feedback?sent=1", func(w http.ResponseWriter, r *http.Request) {
			st.ServeFeedback(w, r, http.StatusOK, Feedback{Sent: true}, nil)
		}},
	} {
		t.Run(tc.path, func(t *testing.T) {
			w := httptest.NewRecorder()
			tc.serve(w, httptest.NewRequest(http.MethodGet, tc.path, nil))
			text := w.Body.String()
			before, rest, found := strings.Cut(text, footerStart)
			footer, _, closed := strings.Cut(rest, "</footer>")
			if w.Code != http.StatusOK || !found || !closed || strings.Count(text, footerStart) != 1 || !strings.Contains(before, "</main>") {
				t.Fatalf("status %d or no unique footer after main", w.Code)
			}
			var links []string
			for _, m := range hrefAttr.FindAllStringSubmatch(footer, -1) {
				links = append(links, m[1])
			}
			if want := []string{aboutPath, termsPath, privacyPath, licensePath, gitHubRepo}; !slices.Equal(links, want) {
				t.Errorf("footer links %v, want %v", links, want)
			}
			nav, _, _ := strings.Cut(before, "</nav>")
			for _, p := range []string{aboutPath, termsPath, privacyPath, licensePath} {
				if strings.Contains(nav, `href="`+p+`"`) {
					t.Errorf("the sidebar links to %s", p)
				}
				if current := strings.Contains(footer, `href="`+p+`" aria-current="page"`); current != (tc.path == p) {
					t.Errorf("%s: current in the footer: %v", p, current)
				}
			}
			if strings.Contains(before, `href="`+aboutPath+`"`) {
				t.Error("About linked outside the footer")
			}
			if tc.path == aboutPath && !strings.Contains(before, `id="who-runs-this"`) {
				t.Error("About article not rendered")
			}
		})
	}
}

// The Terms and Privacy are finished: neither shows a square bracket, which
// marks a gap still to fill. A Markdown link's own don't show on the page.
func TestTermsAndPrivacyHaveNoGaps(t *testing.T) {
	st, err := New(publicTree(t))
	if err != nil {
		t.Fatal(err)
	}
	tag := regexp.MustCompile(`<[^>]*>`)
	for _, doc := range []string{termsDoc, privacyDoc} {
		pg, ok := st.pages[doc]
		if !ok {
			t.Errorf("no %s", doc)
			continue
		}
		for _, line := range strings.Split(tag.ReplaceAllString(string(pg.intro+"\n"+pg.body), ""), "\n") {
			if strings.ContainsAny(line, "[]") {
				t.Errorf("%s has a gap to fill: %s", doc, line)
			}
		}
	}
}

// The Terms, Privacy and licence pages don't offer the SDK. The other docs do.
func TestSDKButton(t *testing.T) {
	st, err := New(publicTree(t))
	if err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]int{termsPath: 0, privacyPath: 0, licensePath: 0, "/THIRD-PARTY.md": 0, aboutPath: 1, "/docs/faq.md": 1, "/docs/install.md": 1, "/overview": 1} {
		w := httptest.NewRecorder()
		st.ServeHTTP(w, httptest.NewRequest(http.MethodGet, p, nil))
		if n := strings.Count(w.Body.String(), `<a class="dl" href="https://github.com/open-bot-poker-league/botpoker">Get the SDK on GitHub</a>`); w.Code != http.StatusOK || n != want {
			t.Errorf("%s: status %d, %d buttons, want %d", p, w.Code, n, want)
		}
	}
}

// Home's card for the source promises the league's server too, which is in
// another repository than the SDK: it leads to the page that has both.
func TestSourceCard(t *testing.T) {
	st, err := New(publicTree(t))
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	st.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	want := `<a class="card" href="https://github.com/open-bot-poker-league"><span class="card-copy"><strong>Source on GitHub</strong>` +
		`<span>The SDK, the Starter Bots and the league's server, all open source.</span>`
	if n := strings.Count(w.Body.String(), want); w.Code != http.StatusOK || n != 1 {
		t.Errorf("status %d, %d cards", w.Code, n)
	}
}

// Every link on every page reachable from the landing page leads to a
// page, and every #fragment to a heading on it.
func TestEveryLinkResolves(t *testing.T) {
	srv := serve(t, publicTree(t))
	base, _ := url.Parse(srv.URL + "/")
	seen := map[string]bool{}
	crawled := map[string]bool{}
	queue := []string{base.String()}
	pages := 0
	for len(queue) > 0 {
		item := queue[0]
		queue = queue[1:]
		if seen[item] {
			continue
		}
		seen[item] = true
		u, err := url.Parse(item)
		if err != nil {
			t.Fatal(err)
		}
		frag := u.Fragment
		u.Fragment = ""
		resp, err := http.Get(u.String())
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s: %s", u, resp.Status)
			continue
		}
		if frag != "" && !strings.Contains(string(body), `id="`+frag+`"`) {
			t.Errorf("%s: no heading #%s", u, frag)
		}
		if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") || crawled[u.String()] {
			continue
		}
		crawled[u.String()] = true
		pages++
		here := resp.Request.URL // after any redirect
		follow := func(html string, footer bool) {
			for _, m := range hrefAttr.FindAllStringSubmatch(html, -1) {
				raw := strings.ReplaceAll(m[1], "&amp;", "&")
				// The GitHub repo, like any other external URL, is not fetched.
				if footer && raw == gitHubRepo {
					continue
				}
				ref, err := url.Parse(raw)
				if err != nil {
					t.Errorf("%s: bad link %q", here, raw)
					continue
				}
				next := here.ResolveReference(ref)
				if next.Host == here.Host {
					queue = append(queue, next.String())
				}
			}
		}
		text := string(body)
		before, rest, found := strings.Cut(text, footerStart)
		footer, after, closed := strings.Cut(rest, "</footer>")
		if found && closed {
			follow(before, false)
			follow(footer, true)
			follow(after, false)
		} else {
			follow(text, false)
		}
	}
	if pages < 20 {
		t.Errorf("reached %d pages; expected the three entry pages and all 17 documents", pages)
	}
}

// A tree holding a folder named private is refused; one made after the
// site starts is never served.
func TestNothingWithheldIsServed(t *testing.T) {
	dir := publicTree(t)
	secret := filepath.Join(dir, withheld)
	if err := os.MkdirAll(secret, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(secret, "README.md"), []byte("# secret\n"), 0o644)
	if _, err := New(dir); err == nil || !strings.Contains(err.Error(), "folder named "+withheld) {
		t.Fatalf("a tree with %s/: %v", withheld, err)
	}
	if err := os.RemoveAll(secret); err != nil {
		t.Fatal(err)
	}
	srv := serve(t, dir)
	os.MkdirAll(secret, 0o755)
	os.WriteFile(filepath.Join(secret, "README.md"), []byte("# secret\n"), 0o644)
	os.WriteFile(filepath.Join(secret, "notes.md"), []byte("# secret\n"), 0o644)
	for _, p := range []string{"/@", "/@/", "/@/README.md", "/@/notes.md", "/%70" + withheld[1:] + "/README.md",
		"/docs/../@/README.md", "/docs/%2e%2e/@/README.md", "/./@/README.md", "//@/README.md"} {
		p = strings.ReplaceAll(p, "@", withheld)
		resp, err := http.Get(srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK || strings.Contains(string(body), "secret") {
			t.Errorf("%s: %s, %q", p, resp.Status, body)
		}
	}
}

// Of the tree, only the docs and licence texts are read: no other file, no
// repository's own, and no link, which could lead out of the tree.
func TestWhatIsRead(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"docs/overview.md", "sdk/.git/README.md", "sdk/README.md", "sdk/bot.go", "LICENSE", "go.mod"} {
		p := filepath.Join(dir, filepath.FromSlash(f))
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte("# x\n"), 0o644)
	}
	outside := filepath.Join(t.TempDir(), "outside.md")
	os.WriteFile(outside, []byte("# outside\n"), 0o644)
	if err := os.Symlink(outside, filepath.Join(dir, "docs", "link.md")); err != nil {
		t.Skip(err)
	}
	s, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.String(); got != "2 docs" || len(s.licences) != 1 {
		t.Fatalf("%s, %d licence texts", got, len(s.licences))
	}
}

// Pages answer GET and HEAD with their own address; a doc's README.md and
// a folder without its slash move to the folder; the Starter Bots' old
// addresses move to their new ones; anything else is not found.
func TestAddresses(t *testing.T) {
	srv := serve(t, publicTree(t))
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for p, want := range map[string]string{
		"/": "200", "/docs/SDK.md": "200", "/starterbots/": "200", "/style.css": "200", "/o13.svg": "200", "/getting-started.js": "200",
		"/README.md": "301 /overview", "/docs/overview.md": "301 /overview", "/docs": "301 /docs/", "/how-to-play": "301 /how-to-play/",
		"/overview/": "301 /overview", "/starterbots/sturgeon/cfr6/testdata/": "404", "/overview": "200", "/how-to-play/": "200", "/docs/": "200", "/favicon.svg": "200", "/favicon.ico": "302 /favicon.svg", "/starterbots": "301 /starterbots/", "/starterbots/README.md": "301 /starterbots/",
		"/beginnerbots": "301 /starterbots", "/beginnerbots/": "301 /starterbots/", "/beginnerbots/bass/": "301 /starterbots/bass/", "/beginnerbots/README.md": "301 /starterbots/README.md", "/beginnerbots/bass?x=1": "301 /starterbots/bass?x=1", "/beginnerbotsx": "404",
		"/about": "301 /docs/about.md", "/about/": "301 /docs/about.md", "/docs/about.md": "200",
		"/faq": "301 /docs/faq.md", "/faq/": "301 /docs/faq.md", "/docs/faq.md": "200",
		"/about?x=a%2Fb&x=+": "301 /docs/about.md?x=a%2Fb&x=+", "/about/?x=1": "301 /docs/about.md?x=1",
		"/faq?x=1": "301 /docs/faq.md?x=1", "/faq/?x=a%2Fb&x=+": "301 /docs/faq.md?x=a%2Fb&x=+",
		"/obpl-sdk.tar.gz": "302 https://github.com/open-bot-poker-league/botpoker", "/obpl-sdk.tar.gz?x=1": "302 https://github.com/open-bot-poker-league/botpoker",
		"/go.mod": "404", "/sdk/bot.go": "404", "/docs/SDK": "404", "/nothing": "404",
	} {
		resp, err := noFollow.Get(srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		got := resp.Status[:3]
		if loc := resp.Header.Get("Location"); loc != "" {
			got += " " + loc
		}
		if got != want {
			t.Errorf("GET %s: %s, want %s", p, got, want)
		}
	}
	resp, err := http.Post(srv.URL+"/", "text/plain", strings.NewReader("x"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /: %s", resp.Status)
	}
}

func TestEntryPages(t *testing.T) {
	srv := serve(t, publicTree(t))
	for _, tc := range []struct {
		path, marker string
		prompts      int
	}{
		{"/", `id="quickstart"`, 1},
		{"/how-to-play/", `<h1>How to Play</h1>`, 6},
		{"/docs/", `<h1>Documentation</h1>`, 0},
		{"/overview", `id="leaderboards"`, 1},
		{"/docs/install.md", `<h2 id="get-the-sdk">`, 0},
		{"/docs/SDK.md", `<article>`, 0},
		{"/docs/training.md", `Train in Python, play in Go`, 0},
		{"/docs/faq.md", `<h1 id="faq">FAQ</h1>`, 0},
	} {
		resp, err := http.Get(srv.URL + tc.path)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		text := string(body)
		csp := resp.Header.Get("Content-Security-Policy")
		const script = `<script src="/getting-started.js" defer></script>`
		wantsScript := tc.prompts > 0
		if resp.StatusCode != 200 || !strings.Contains(text, tc.marker) {
			t.Errorf("%s: missing page content", tc.path)
		}
		if !strings.Contains(csp, "default-src 'none'") || strings.Contains(csp, "script-src 'self'") != wantsScript || strings.Count(text, script) != map[bool]int{true: 1}[wantsScript] || strings.Count(text, `hidden class="prompt-copy"`) != tc.prompts {
			t.Errorf("%s: prompt/script mismatch (CSP %q)", tc.path, csp)
		}
		if regexp.MustCompile(`<script|<(img|iframe|link|object|embed)[^>]*(src|href)="(https?:)?//`).MatchString(strings.Replace(text, script, "", 1)) {
			t.Errorf("%s: extra script or external asset", tc.path)
		}
		if nav, main := strings.Index(text, "</nav>"), strings.Index(text, `<main id="content" tabindex="-1"`); nav < 0 || main <= nav {
			t.Errorf("%s: skip target should follow the sidebar", tc.path)
		}
		if !strings.Contains(text, `<link rel="icon" href="/favicon.svg"`) {
			t.Errorf("%s: missing favicon", tc.path)
		}
		if tc.path == "/" && (strings.Contains(text, `live table (later)`) || strings.Contains(text, `class="guide-phase"`) || !strings.Contains(text, `https://openbotpokerleague.org/docs/</a>, including the examples.`)) {
			t.Error("home must have Quickstart with the full docs URL, no walkthrough or empty table")
		}
	}
	resp, err := http.Get(srv.URL + "/favicon.svg")
	if err != nil {
		t.Fatal(err)
	}
	icon, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "image/svg+xml" || !bytes.Contains(icon, []byte("#f3ce88")) {
		t.Fatalf("gold favicon: %s %s %v", resp.Status, icon, err)
	}
}

// Every doc renders with nothing left of its Markdown in the text.
func TestDocsRender(t *testing.T) {
	dir := publicTree(t)
	s, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	code := regexp.MustCompile(`(?s)<pre>.*?</pre>|<code>.*?</code>`)
	tag := regexp.MustCompile(`<[^>]+>`)
	left := regexp.MustCompile("(?m)\\*\\*|```|\\]\\(|^\\s*\\||^\\s*#|(^|\\s)\\*\\S|(^|\\s)_\\w")
	for name, p := range s.pages {
		text := tag.ReplaceAllString(code.ReplaceAllString(string(p.intro)+string(p.body), ""), "")
		if m := left.FindString(text); m != "" {
			t.Errorf("%s: Markdown left in the text: %q", name, m)
		}
	}
	if len(s.pages) < 13 {
		t.Errorf("%d docs; the tree has 13", len(s.pages))
	}
}

// The index, not the sidebar, lists every current and newly added document.
func TestIndexCoversServedDocs(t *testing.T) {
	dir := publicTree(t)
	for doc, heading := range map[string]string{"starterbots/zz/README.md": "Zz example", "docs/zz.md": "Zz reference"} {
		p := filepath.Join(dir, doc)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("# "+heading+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	st, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	st.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/docs/", nil))
	nav, content, ok := strings.Cut(response.Body.String(), "</nav>")
	if strings.Contains(content, "/testdata/") {
		t.Fatal("test fixtures are not examples")
	}
	if !ok || !strings.Contains(nav, `href="/docs/" aria-current="page"`) || !strings.Contains(nav, `href="/starterbots/perch/"`) || strings.Contains(nav, `href="/starterbots/zz/"`) {
		t.Fatal("sidebar must highlight Documentation and list the six starter bots, not every example")
	}
	content, _, _ = strings.Cut(content, "</main>")
	hits, listed := map[string]int{}, 0
	for _, link := range hrefAttr.FindAllStringSubmatch(content, -1) {
		hits[link[1]]++
	}
	for doc := range st.pages {
		want := 1
		if inFooter(doc) {
			want = 0
		}
		listed += want
		if n := hits[href(doc)]; n != want {
			t.Errorf("index: %s appears %d times, want %d", doc, n, want)
		}
	}
	if hits[AllDocs] != 1 {
		t.Errorf("index: %s appears %d times", AllDocs, hits[AllDocs])
	}
	delete(hits, AllDocs)
	if len(hits) != listed {
		t.Errorf("index links %d paths, want %d", len(hits), listed)
	}
	_, examples, ok := strings.Cut(content, `id="examples"`)
	if !ok || !strings.Contains(examples, `href="/starterbots/zz/"`) || strings.Contains(examples, `href="/docs/zz.md"`) {
		t.Error("example group did not separate new example and reference docs")
	}
}

// Start lists the pages a new coach reads, in the order they read them.
func TestStartOrder(t *testing.T) {
	st, err := New(publicTree(t))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, l := range st.nav[0].Links {
		got = append(got, l.Label)
	}
	want := []string{"Home", "How the League Works", "How to Play", "Leaderboards", "Documentation"}
	if !slices.Equal(got, want) {
		t.Fatalf("Start: %q, want %q", got, want)
	}
	// Documentation, there, is only for the narrow layout (which hides
	// the Documentation group); wide, the group's Index is the way in.
	for i, l := range st.nav[0].Links {
		if l.Narrow != (i == len(want)-1) || (l.Narrow && l.Href != "/docs/") {
			t.Errorf("Start link %q: narrow %v", l.Label, l.Narrow)
		}
	}
	response := httptest.NewRecorder()
	st.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
	if !strings.Contains(response.Body.String(), `<li class="narrow-only"><a href="/docs/">Documentation</a></li>`) {
		t.Error("the narrow-only Documentation link is not marked so")
	}
}

// Documentation starts at the full index, then the guides a coach reads,
// by the names the sidebar, the index and each page's eyebrow all use;
// a label's `code` renders as code.
func TestDocumentationNav(t *testing.T) {
	st, err := New(publicTree(t))
	if err != nil {
		t.Fatal(err)
	}
	g := st.nav[1]
	var got []string
	for _, l := range g.Links {
		got = append(got, l.Label)
	}
	want := []string{"Index", "FAQ", "A Bot's Life", "Install Guide", "Windows", "`botpoker` commands", "Bot Limits Reference", "Go recipe", "Python recipe", "Rules Engine Guide", "Session Rules", "Reading Session Results"}
	if g.Label != "Documentation" || !slices.Equal(got, want) || g.Links[0].Href != "/docs/" {
		t.Fatalf("%s: %q, want Documentation: %q", g.Label, got, want)
	}
	var indexGroups []string
	for _, group := range st.index {
		indexGroups = append(indexGroups, group.Label)
	}
	wantGroups := []string{"Get started", "Build a bot", "How bots run", "League Sessions", "Starter bots"}
	if !slices.Equal(indexGroups, wantGroups) {
		t.Errorf("index groups %q, want %q", indexGroups, wantGroups)
	}
	for i, want := range [][]string{
		{"/overview", "/docs/faq.md", "/docs/install.md", "/docs/windows.md", "/docs/SDK.md"},
		{"/docs/go.md", "/docs/python.md", "/sdk/rules/", "/docs/training.md", "/sdk/", "/docs/abi.md"},
		{"/docs/lifecycle.md", "/docs/runtime.md"},
		{"/docs/sessions.md", "/docs/results.md"},
		{"/starterbots/", "/starterbots/perch/", "/starterbots/bass/", "/starterbots/sturgeon/", "/starterbots/stickleback/", "/starterbots/piranha/", "/starterbots/archerfish/"},
	} {
		var got []string
		for _, link := range st.index[i].Links {
			got = append(got, link.Href)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", st.index[i].Label, got, want)
		}
	}
	response := httptest.NewRecorder()
	st.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/docs/SDK.md", nil))
	body := response.Body.String()
	nav, _, _ := strings.Cut(body, "</nav>")
	if !strings.Contains(nav, `aria-current="page"><code>botpoker</code> commands</a>`) || strings.Contains(body, "`botpoker` commands") ||
		!strings.Contains(body, `Documentation <span aria-hidden="true">/</span> <code>botpoker</code> commands</div>`) {
		t.Errorf("the botpoker page's nav and eyebrow:\n%s", body)
	}
	for in, want := range map[string]template.HTML{
		"plain": "plain", "`a` b `c`": "<code>a</code> b <code>c</code>", "odd `one": "odd `one", "<b>`<i>`": "&lt;b&gt;<code>&lt;i&gt;</code>",
	} {
		if got := navLabel(in); got != want {
			t.Errorf("navLabel(%q) = %q, want %q", in, got, want)
		}
	}
}

// Every doc the site serves has a heading of its own, so no nav link or
// page title falls back to the doc's path.
func TestEveryDocHasATitle(t *testing.T) {
	st, err := New(publicTree(t))
	if err != nil {
		t.Fatal(err)
	}
	for doc, pg := range st.pages {
		if pg.title == doc {
			t.Errorf("%s has no top-level heading", doc)
		}
	}
}

// A long unbroken word in prose wraps instead of widening the page, in
// the intro (before a page's first h2, or a page with none) as in the
// rest: the rule covers the whole article, and every rendered paragraph
// and list item sits in it.
func TestProseWrapsLongWords(t *testing.T) {
	css, err := os.ReadFile("style.css")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(css), "\narticle p,article li { overflow-wrap: anywhere; }") {
		t.Error("prose and list items do not wrap long words")
	}
	dir := publicTree(t)
	long := strings.Repeat("x", 300)
	doc := "# Long\n\nIntro " + long + "\n\n- item " + long + "\n\n## Then\n\nBody " + long + "\n"
	if err := os.WriteFile(filepath.Join(dir, "docs", "long.md"), []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	st.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/docs/long.md", nil))
	body := response.Body.String()
	_, inside, _ := strings.Cut(body, "<article>")
	inside, after, _ := strings.Cut(inside, "</article>")
	for _, s := range []string{"Intro " + long, "item " + long, "Body " + long} {
		if !strings.Contains(inside, s) || strings.Contains(after, s) {
			t.Errorf("%.12s... is not in the article", s)
		}
	}
}

// /docs/all.md is every indexed doc, once each, under its address, and the
// sidebar names its size in tokens.
func TestAllDocs(t *testing.T) {
	dir := publicTree(t)
	st, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(st)
	defer srv.Close()
	resp, err := http.Get(srv.URL + AllDocs)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/markdown; charset=utf-8" {
		t.Fatalf("%s: %s, %q", AllDocs, resp.Status, resp.Header.Get("Content-Type"))
	}
	text := string(body)
	for doc := range st.pages {
		if inFooter(doc) {
			if strings.Contains(text, "\nPage: "+href(doc)+"\n") {
				t.Errorf("%s leaked into the combined docs", doc)
			}
			continue
		}
		if n := strings.Count(text, "\nPage: "+href(doc)+"\n"); n != 1 {
			t.Errorf("%s appears %d times", doc, n)
		}
		src, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(doc)))
		if err != nil {
			t.Fatal(err)
		}
		want := string(src)
		if doc == overviewDoc {
			want = fromTop(want)
		}
		if !strings.Contains(text, "\nPage: "+href(doc)+"\n\n"+want) {
			t.Errorf("%s: its text does not follow its address", doc)
		}
	}
	listed := 0
	for doc := range st.pages {
		if !inFooter(doc) {
			listed++
		}
	}
	if n, want := strings.Count(text, "\nPage: "), listed; n != want {
		t.Errorf("%d combined pages, want %d", n, want)
	}
	label := "In one file (" + tokens(len(body)) + ")"
	resp, err = http.Get(srv.URL + "/docs/")
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	nav, content, _ := strings.Cut(string(page), "</nav>")
	if !strings.Contains(nav, `<a href="`+AllDocs+`">`+label+`</a>`) {
		t.Errorf("sidebar has no %q link", label)
	}
	// The sidebar's secondary groups are hidden on a narrow screen.
	if !strings.Contains(content, `<a href="`+AllDocs+`">Every doc in one file</a> (`+tokens(len(body))+`)`) {
		t.Error("the Documentation index has no link to every doc in one file")
	}
}

func TestTokens(t *testing.T) {
	for n, want := range map[int]string{0: "~5k tokens", 141792: "~55k tokens", 154000: "~60k tokens", 160000: "~60k tokens"} {
		if got := tokens(n); got != want {
			t.Errorf("tokens(%d) = %q, want %q", n, got, want)
		}
	}
}

// A doc's intro, before its first h2, is for the coach: prose with no
// code markup and neither of the plainest marks of a command or a path (a
// flag, a file name), ending with one line to hand their agent (the
// overview's is its Quickstart). The reference for the agent comes after.
func TestIntrosArePlainProse(t *testing.T) {
	st, err := New(publicTree(t))
	if err != nil {
		t.Fatal(err)
	}
	tag := regexp.MustCompile(`<[^>]+>`)
	para := regexp.MustCompile(`(?s)<p>(.*?)</p>`)
	commandish := regexp.MustCompile(`(^|\s)--?[a-z]|\.(md|go|py|wasm|json|yaml|sqlite)\b`)
	for doc, pg := range st.pages {
		if slices.Contains(licenceDocs, doc) {
			continue // not a page for playing: it names files and folders
		}
		intro := string(pg.intro)
		if strings.Contains(intro, "<code") || strings.Contains(intro, "<pre") {
			t.Errorf("%s: its intro holds code", doc)
		}
		ps := para.FindAllStringSubmatch(intro, -1)
		for _, p := range ps {
			if m := commandish.FindString(tag.ReplaceAllString(p[1], "")); m != "" {
				t.Errorf("%s: its intro reads like a command or a path (%q)", doc, m)
			}
		}
		switch {
		case doc == overviewDoc, doc == "docs/lifecycle.md", doc == "docs/faq.md", inFooter(doc):
			// The overview has Quickstart. The others are to read, not to do.
			if strings.Contains(intro, "Tell your coding agent:") {
				t.Errorf("%s: its intro unexpectedly has an agent line", doc)
			}
			continue
		}
		if len(ps) == 0 || !strings.HasPrefix(ps[len(ps)-1][1], "Tell your coding agent: ") || strings.Count(intro, "Tell your coding agent:") != 1 {
			t.Errorf("%s: its intro does not end with one line to hand the agent", doc)
		}
	}
}

// The overview carries the Quickstart prompt once, inset between its
// first section and its second, with the script that copies it. A page
// with fewer sections has nowhere to put it, and goes without.
func TestOverviewQuickstart(t *testing.T) {
	srv := serve(t, publicTree(t))
	resp, err := http.Get(srv.URL + "/overview")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	text := string(body)
	h2 := regexp.MustCompile(`<h2 id="[^"]*">`).FindAllStringIndex(text, -1)
	quick := strings.Index(text, `<div class="inset"><section class="quick getting-started" aria-labelledby="overview.quickstart"><h2 id="overview.quickstart">`)
	if strings.Count(text, `id="overview.quickstart"`) != 1 || strings.Count(text, `<script src="/getting-started.js" defer></script>`) != 1 || len(h2) < 3 || quick < 0 {
		t.Fatalf("/overview: %d quickstarts, %d h2s", strings.Count(text, `id="overview.quickstart"`), len(h2))
	}
	// h2[0] is the first section's; the Quickstart's own comes next, then
	// the second section's.
	if !(h2[0][0] < quick && quick < h2[1][0] && h2[1][0] < h2[2][0]) || !strings.HasPrefix(text[h2[1][0]:], `<h2 id="overview.quickstart">`) {
		t.Fatalf("/overview: the Quickstart at %d is not between the first sections (%v)", quick, h2)
	}

	// A README with a section of its own named Quickstart keeps its
	// anchor, and the prompt's heading has another: no id twice.
	{
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "docs"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "docs", "overview.md"), []byte("# R\n\nIntro.\n\n## Quickstart\n\nA.\n\n## Overview.Quickstart\n\nB.\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		s, err := New(dir)
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/overview", nil))
		ids := regexp.MustCompile(`id="([^"]*)"`).FindAllStringSubmatch(w.Body.String(), -1)
		seen := map[string]bool{}
		for _, m := range ids {
			if seen[m[1]] {
				t.Errorf("id %q twice", m[1])
			}
			seen[m[1]] = true
		}
		if !seen["quickstart"] || !seen["overview.quickstart"] {
			t.Errorf("ids %v", seen)
		}
	}
	for _, readme := range []string{"# One\n\nIntro.\n\n## Only\n\nText.\n", "# None\n\nIntro.\n"} {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "docs"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "docs", "overview.md"), []byte(readme), 0o644); err != nil {
			t.Fatal(err)
		}
		s, err := New(dir)
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/overview", nil))
		if got := w.Body.String(); w.Code != 200 || strings.Contains(got, "quickstart") || strings.Contains(got, "<script") || !strings.Contains(got, "Intro.") {
			t.Errorf("%q: %d\n%s", readme, w.Code, got)
		}
	}
}

// The overview's links are written from docs/, where it lives, and work
// from /overview, where it's served.
func TestOverviewLinks(t *testing.T) {
	for in, want := range map[string]string{
		"[a](go.md) and [b](../starterbots/README.md)":        "[a](docs/go.md) and [b](starterbots/README.md)",
		"[a](lifecycle.md#lightweight-limits)":                "[a](docs/lifecycle.md#lightweight-limits)",
		"[a](#here) [b](https://example.com/x) [c](/boards/)": "[a](#here) [b](https://example.com/x) [c](/boards/)",
	} {
		if got := fromTop(in); got != want {
			t.Errorf("fromTop(%q) = %q, want %q", in, got, want)
		}
	}
}

// Every licence text in the tree is served as it is, each is linked from the
// page that says what it covers, and other files of the tree aren't served.
func TestLicences(t *testing.T) {
	dir := publicTree(t)
	st, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	get := func(p string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		st.ServeHTTP(w, httptest.NewRequest(http.MethodGet, p, nil))
		return w
	}
	if len(st.licences) < 10 {
		t.Fatalf("%d licence texts", len(st.licences))
	}
	thirdParty := get("/THIRD-PARTY.md").Body.String()
	for f, text := range st.licences {
		w := get("/" + f)
		if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "text/plain; charset=utf-8" || !bytes.Equal(w.Body.Bytes(), text) {
			t.Errorf("/%s: status %d, %s", f, w.Code, w.Header().Get("Content-Type"))
		}
		if strings.Contains(f, "/") && f != "server/LICENSE" && !strings.Contains(thirdParty, `href="`+f+`"`) {
			t.Errorf("THIRD-PARTY.md doesn't link to %s", f)
		}
	}
	page := get(licensePath).Body.String()
	for _, want := range []string{"Copyright (c) 2026-2027 ", "Based on Open Bot Poker League, openbotpokerleague.org.", "no warranty",
		`href="https://openbotpokerleague.org/server/LICENSE"`, `href="https://openbotpokerleague.org/server/ADDITIONAL-TERMS.md"`, `href="../LICENSE"`, `href="https://github.com/open-bot-poker-league/server"`} {
		if !strings.Contains(page, want) {
			t.Errorf("the License page lacks %q", want)
		}
	}
	for _, f := range serverRepo {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(f))); err != nil {
			t.Error(err)
		}
		for _, p := range []string{"/" + f, "/" + path.Dir(f), "/" + path.Dir(f) + "/"} {
			if w := get(p); w.Code != http.StatusNotFound {
				t.Errorf("%s: status %d", p, w.Code)
			}
		}
	}
	for _, p := range []string{"/go.mod", "/third-party", "/third-party/", "/sdk/python/licenses/", "/README"} {
		if w := get(p); w.Code != http.StatusNotFound {
			t.Errorf("%s: status %d", p, w.Code)
		}
	}
}
