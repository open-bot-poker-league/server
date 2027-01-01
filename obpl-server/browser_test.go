// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/testtier"
	"github.com/open-bot-poker-league/botpoker/internal/token"
	"github.com/open-bot-poker-league/botpoker/server/accounts"
	"github.com/open-bot-poker-league/botpoker/server/site"
)

// chromeEnv names the Chrome (or Chrome for Testing) binary the release
// tier signs in with.
const chromeEnv = "OBPL_CHROME"

// The sign-in pages in a real browser, for what no HTTP client sees: the
// pages' Content-Security-Policy, which Chrome applies to the provider
// buttons' form POST and to every redirect that follows it, and the name
// page's script. obpl-server's routes run with GitHub and Google both
// configured; each provider's browser-facing authorize page is a stand-in
// on its own TLS origin (Chrome is told github.com and
// accounts.google.com resolve there, and nothing else outside this
// computer resolves), and the server's token exchange and identity
// lookup go to a stand-in through loginweb's transport, as in
// TestTheCoachLoop.
//
// For each provider: the code's link opens the choose page; its button
// reaches the provider and comes back; the name page says a taken name
// is taken and a free one available; the done page names the coach and
// botpoker's poll says done. Signing in again with the same account goes
// straight to the done page. Every page must load with nothing in the
// console, no page error, no failed request and no CSP violation.
func TestSignInInABrowser(t *testing.T) {
	testtier.Release(t)
	bin := os.Getenv(chromeEnv)
	if bin == "" {
		t.Fatalf("the release tier signs in with a real browser: set %s to a Chrome or Chrome for Testing binary", chromeEnv)
	}
	c, origin, idp := browserLeague(t, bin)
	for _, w := range []struct {
		provider, button, account, coach string
	}{
		{"github", "Continue with GitHub", "4242", "Ada Lovelace"},
		{"google", "Continue with Google", "g-grace-1", "Grace Hopper"},
	} {
		t.Run(w.provider, func(t *testing.T) {
			idp.next(w.account)
			signInWith(t, c, origin, w.button, w.coach, true)
			signInWith(t, c, origin, w.button, w.coach, false)
		})
	}
	// Chrome itself asks accounts.google.com for the profile's Google
	// accounts; that is the browser's, not the pages', and gets a 404 here.
	if got, want := idp.seen(), []string{
		"GET github.com/login/oauth/authorize", "GET github.com/login/oauth/authorize",
		"GET accounts.google.com/o/oauth2/v2/auth", "GET accounts.google.com/o/oauth2/v2/auth",
	}; strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("the authorize pages got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// The name field and submit button must stay put through one-line feedback,
// including when the submitted form is rendered again with an error.
func TestCoachNameControlsStayPut(t *testing.T) {
	testtier.Release(t)
	bin := os.Getenv(chromeEnv)
	if bin == "" {
		t.Fatalf("set %s to a Chrome or Chrome for Testing binary", chromeEnv)
	}
	c, origin, idp := browserLeague(t, bin)
	for _, width := range []int{1280, 390, 320} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			idp.next(fmt.Sprint(width))
			p := c.newTab(t)
			defer p.close()
			c.must(p.session, "Emulation.setDeviceMetricsOverride", map[string]any{
				"width": width, "height": 800, "deviceScaleFactor": 1, "mobile": false,
			}, nil)
			p.navigate(origin + "/signin")
			p.eval(`document.querySelector('form[action="/signin/github"] button').click()`)
			p.check("the new coach reaches the name page", p.waitFor(origin+"/signin/name") && p.eval("innerWidth") == float64(width))

			// Include both axes and both controls. Sample inside the input
			// event, after the page's listener but before its debounce fires.
			const positions = `JSON.stringify([...document.querySelectorAll('#coach-name, #coach-form button')].map(e => {
				const {x,y} = e.getBoundingClientRect(); return [x,y];
			}))`
			start := p.eval(positions)
			check := func(step string, got any) {
				t.Helper()
				if got != start {
					t.Errorf("%s moved the name field or button: got %v; initially %v", step, got, start)
				}
			}
			typeName := func(name string) {
				t.Helper()
				p.eval(`(() => {
					const field = document.querySelector('#coach-name');
					field.focus(); field.select();
					field.addEventListener('input', () => window.inputPositions = ` + positions + `, {once:true});
				})()`)
				c.must(p.session, "Input.insertText", map[string]any{"text": name}, nil)
				check("typing "+name, p.eval("window.inputPositions"))
			}
			typeName("New Coach")
			p.check("available", p.availability() == "Available")
			check("available", p.eval(positions))
			typeName("Pool Coach")
			p.check("taken", p.availability() == "That name is already taken.")
			check("taken", p.eval(positions))

			p.eval(`document.querySelector('#coach-form button').click()`)
			const refused = "That name is already taken. Try another."
			const message = "#name-error, #availability"
			for deadline := time.Now().Add(10 * time.Second); p.text(message) != refused && time.Now().Before(deadline); {
				time.Sleep(50 * time.Millisecond)
			}
			// The browser can log the expected HTTP 409. Check the refusal
			// itself rather than requiring a clean network log here.
			const invalid = `document.querySelector('#coach-name').getAttribute('aria-invalid')`
			if p.text(message) != refused || p.eval(invalid) != "true" {
				t.Fatalf("the server did not render the taken-name refusal: %q", p.text(message))
			}
			const role = `document.querySelector('#availability').getAttribute('role')`
			const live = `document.querySelector('#availability').getAttribute('aria-live')`
			if r, l := p.eval(role), p.eval(live); r != "alert" || l != nil {
				t.Errorf("server refusal: role=%v aria-live=%v, want alert and no aria-live", r, l)
			}
			check("refused submit", p.eval(positions))
			typeName("Another Coach")
			if r, l := p.eval(role), p.eval(live); r != "status" || l != "polite" {
				t.Errorf("after retyping: role=%v aria-live=%v, want status and polite", r, l)
			}
			if p.eval(invalid) != nil || p.availability() != "Available" {
				t.Fatal("editing after refusal did not clear the error and check the new name")
			}
			check("available after refusal", p.eval(positions))
		})
	}
}

// browserLeague starts the real routes with only the local OAuth stand-ins.
func browserLeague(t *testing.T, bin string) (*chrome, string, *standIn) {
	t.Helper()
	s, err := open(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewUnstartedServer(nil)
	origin := "http://" + ts.Listener.Addr().String()
	t.Setenv("OBPL_GOOGLE_CLIENT_ID", "test-google-client")
	t.Setenv("OBPL_GOOGLE_CLIENT_SECRET", "test-google-secret")
	if err := s.signIns(origin); err != nil {
		t.Fatal(err)
	}
	idp := &standIn{origin: origin, grants: map[string]idGrant{}, tokens: map[string]string{}}
	s.web = s.web.WithTransport(idp)
	// The pages' stylesheet is the site's: a server that signs coaches in
	// serves one, so this one does, from a tree of the overview and the two
	// docs the sign-in pages link to.
	tree := t.TempDir()
	if err := os.Mkdir(filepath.Join(tree, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"docs/overview.md": "# obpl\n", "docs/terms.md": "# Terms\n", "docs/privacy.md": "# Privacy\n"} {
		if err := os.WriteFile(filepath.Join(tree, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	st, err := site.New(tree)
	if err != nil {
		t.Fatal(err)
	}
	s.site = st
	ts.Config.Handler = s.routes()
	ts.Start()
	t.Cleanup(ts.Close)
	pool, err := token.New()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.accounts.Issue(context.Background(), accounts.Identity{Provider: "team", UID: "pool"}, "Pool Coach", token.Hash(pool), "test"); err != nil {
		t.Fatal(err)
	}
	authorize := httptest.NewTLSServer(http.HandlerFunc(idp.authorize))
	t.Cleanup(authorize.Close)
	stand := authorize.Listener.Addr().String()

	c := startChrome(t, bin,
		"--host-resolver-rules=MAP github.com "+stand+", MAP accounts.google.com "+stand+", EXCLUDE 127.0.0.1, MAP * ~NOTFOUND",
		"--ignore-certificate-errors")
	return c, origin, idp
}

// signInWith signs a coach in through the browser, by the provider whose
// button says button; first says the account is new, so the name page
// comes, and coach is the name chosen there (and the one the done page
// shows the second time).
func signInWith(t *testing.T, c *chrome, origin, button, coach string, first bool) {
	t.Helper()
	tok, err := token.New()
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]string{"token_hash": token.Hex(tok), "label": "browser check"})
	st, ans := call(t, http.MethodPost, origin+"/v1/login", "", body)
	started, _ := ans.(map[string]any)
	link, _ := started["url"].(string)
	code, _ := started["code"].(string)
	if st != http.StatusCreated || link == "" || code == "" {
		t.Fatalf("POST /v1/login: %d %v", st, ans)
	}

	p := c.newTab(t)
	p.navigate(link)
	p.check("the choose page", p.eval("location.href") == link &&
		strings.Contains(p.text("main"), code) &&
		p.eval(fmt.Sprintf("[...document.querySelectorAll('button')].filter(b => b.textContent === %q).length", button)) == float64(1))

	p.eval(fmt.Sprintf("[...document.querySelectorAll('button')].find(b => b.textContent === %q).click()", button))
	want := origin + "/login/done"
	if first {
		want = origin + "/login/name"
	}
	p.check(button+", to the provider and back to "+strings.TrimPrefix(want, origin), p.waitFor(want))
	if first {
		p.typeName("Pool Coach")
		p.check("the name page says a taken name is taken", p.availability() == "That name is already taken.")
		p.typeName(coach)
		p.check("the name page says a free name is available", p.availability() == "Available")
		p.eval("[...document.querySelectorAll('button')].find(b => b.textContent === 'Finish signing in').click()")
		p.check("the name, to the done page", p.waitFor(origin+"/login/done"))
	}
	st, ans = call(t, http.MethodGet, origin+"/v1/login/"+code, tok, nil)
	poll, _ := ans.(map[string]any)
	p.check("the done page names the coach, and botpoker's poll says done", strings.Contains(p.text("main"), coach) &&
		st == http.StatusOK && poll["status"] == "done" && poll["coach"] == coach)
	p.close()
}

// tab is one page in a browser context of its own (its own cookies),
// with what it has logged since its last check.
type tab struct {
	t        *testing.T
	c        *chrome
	context  string
	target   string
	session  string
	hosts    map[string]bool // where it may send requests
	mu       sync.Mutex
	logged   []string
	requests map[string]string // request id -> URL
	stop     chan struct{}
}

func (c *chrome) newTab(t *testing.T) *tab {
	t.Helper()
	p := &tab{t: t, c: c, requests: map[string]string{}, stop: make(chan struct{})}
	var ctx struct {
		ID string `json:"browserContextId"`
	}
	c.must("", "Target.createBrowserContext", map[string]any{}, &ctx)
	p.context = ctx.ID
	var target struct {
		ID string `json:"targetId"`
	}
	c.must("", "Target.createTarget", map[string]any{"url": "about:blank", "browserContextId": p.context}, &target)
	p.target = target.ID
	var attached struct {
		ID string `json:"sessionId"`
	}
	c.must("", "Target.attachToTarget", map[string]any{"targetId": p.target, "flatten": true}, &attached)
	p.session = attached.ID
	go p.collect()
	for _, m := range []string{"Page.enable", "Runtime.enable", "Log.enable", "Network.enable"} {
		c.must(p.session, m, nil, nil)
	}
	// Reported by the page as well as by Chrome; this script is the
	// debugger's, outside the page's policy.
	c.must(p.session, "Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": "document.addEventListener('securitypolicyviolation', e => console.error('CSP violation: ' + e.violatedDirective + ' blocked ' + e.blockedURI + ' on ' + e.documentURI))"}, nil)
	return p
}

// collect keeps what the page logs. One tab at a time reads the events.
func (p *tab) collect() {
	for {
		select {
		case <-p.stop:
			return
		case ev, ok := <-p.c.events:
			if !ok {
				return
			}
			if ev.SessionID == p.session {
				p.note(ev)
			}
		}
	}
}

func (p *tab) note(ev cdpEvent) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch ev.Method {
	case "Runtime.consoleAPICalled":
		var e struct {
			Type string `json:"type"`
			Args []struct {
				Value       any    `json:"value"`
				Description string `json:"description"`
			} `json:"args"`
		}
		json.Unmarshal(ev.Params, &e)
		var parts []string
		for _, a := range e.Args {
			if a.Value != nil {
				parts = append(parts, fmt.Sprint(a.Value))
			} else {
				parts = append(parts, a.Description)
			}
		}
		p.logged = append(p.logged, "console."+e.Type+": "+strings.Join(parts, " "))
	case "Runtime.exceptionThrown":
		var e struct {
			Details struct {
				Text      string `json:"text"`
				Exception struct {
					Description string `json:"description"`
				} `json:"exception"`
			} `json:"exceptionDetails"`
		}
		json.Unmarshal(ev.Params, &e)
		p.logged = append(p.logged, "page error: "+e.Details.Text+" "+e.Details.Exception.Description)
	case "Log.entryAdded":
		var e struct {
			Entry struct {
				Source, Level, Text, URL string
			} `json:"entry"`
		}
		json.Unmarshal(ev.Params, &e)
		p.logged = append(p.logged, "log."+e.Entry.Level+" ("+e.Entry.Source+"): "+e.Entry.Text+" <"+e.Entry.URL+">")
	case "Network.requestWillBeSent":
		var e struct {
			ID      string `json:"requestId"`
			Request struct {
				Method, URL string
			} `json:"request"`
		}
		json.Unmarshal(ev.Params, &e)
		p.requests[e.ID] = e.Request.Method + " " + e.Request.URL
		if u, err := url.Parse(e.Request.URL); err == nil && u.Scheme != "about" && u.Scheme != "data" {
			host := u.Hostname()
			if host != "127.0.0.1" && host != "github.com" && host != "accounts.google.com" {
				p.logged = append(p.logged, "a request outside the test: "+e.Request.Method+" "+e.Request.URL)
			}
		}
	case "Network.loadingFailed":
		var e struct {
			ID        string `json:"requestId"`
			ErrorText string `json:"errorText"`
			Blocked   string `json:"blockedReason"`
		}
		json.Unmarshal(ev.Params, &e)
		p.logged = append(p.logged, "a failed request: "+p.requests[e.ID]+": "+e.ErrorText+" "+e.Blocked)
	}
}

// check fails t, with what the page logged, if ok is false or the page
// logged anything unexpected since the last check. Each entry in expected
// permits one matching entry, for example Chrome reporting a deliberate 400.
func (p *tab) check(step string, ok bool, expected ...string) {
	p.t.Helper()
	time.Sleep(100 * time.Millisecond) // the events of what just happened
	p.mu.Lock()
	logged := p.logged
	p.logged = nil
	p.mu.Unlock()
	for _, want := range expected {
		for i, line := range logged {
			if line == want {
				logged = append(logged[:i], logged[i+1:]...)
				break
			}
		}
	}
	if !ok || len(logged) > 0 {
		p.t.Fatalf("%s: ok=%v at %v\n%s", step, ok, p.eval("location.href"), strings.Join(logged, "\n"))
	}
}

// eval is the value of expression in the page; while the page is between
// documents, it asks again.
func (p *tab) eval(expression string) any {
	p.t.Helper()
	var last error
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		var r struct {
			Result struct {
				Value any `json:"value"`
			} `json:"result"`
			Exception *struct {
				Text string `json:"text"`
			} `json:"exceptionDetails"`
		}
		if last = p.c.call(p.session, "Runtime.evaluate", map[string]any{"expression": expression, "returnByValue": true}, &r); last != nil {
			continue
		}
		if r.Exception != nil {
			last = fmt.Errorf("%s: %s", expression, r.Exception.Text)
			continue
		}
		return r.Result.Value
	}
	p.t.Fatalf("evaluating %s: %v", expression, last)
	return nil
}

func (p *tab) text(selector string) string {
	p.t.Helper()
	s, _ := p.eval(fmt.Sprintf("document.querySelector(%q)?.innerText ?? ''", selector)).(string)
	return s
}

// waitFor says whether the page reaches href, loaded, within 10 s.
func (p *tab) waitFor(href string) bool {
	p.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if p.eval("location.href + ' ' + document.readyState") == href+" complete" {
			return true
		}
	}
	return false
}

func (p *tab) navigate(href string) {
	p.t.Helper()
	p.c.must(p.session, "Page.navigate", map[string]any{"url": href}, nil)
	if !p.waitFor(href) {
		p.check("loading "+href, false)
	}
}

// typeName types name into the coach-name field, over what is there, as
// one input: the page's script then checks it.
func (p *tab) typeName(name string) {
	p.t.Helper()
	p.eval("(() => { document.querySelector('#availability').textContent = ''; const f = document.querySelector('#coach-name'); f.focus(); f.select(); return true })()")
	p.c.must(p.session, "Input.insertText", map[string]any{"text": name}, nil)
}

// availability is what the name page says of the name typed, once it
// says anything (within 10 s).
func (p *tab) availability() string {
	p.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if s := p.text("#availability"); s != "" {
			return s
		}
	}
	return ""
}

func (p *tab) close() {
	p.t.Helper()
	p.c.must("", "Target.closeTarget", map[string]any{"targetId": p.target}, nil)
	p.c.must("", "Target.disposeBrowserContext", map[string]any{"browserContextId": p.context}, nil)
	close(p.stop)
}

// standIn is GitHub and Google: the browser's authorize page (authorize,
// on its own TLS origin) and the server's token exchange and identity
// lookup (RoundTrip, through loginweb's transport). A grant is good once,
// with the PKCE verifier of its challenge and the client's secret.
type standIn struct {
	origin  string
	mu      sync.Mutex
	account string             // who signs in next
	grants  map[string]idGrant // code -> grant
	tokens  map[string]string  // access token -> account
	hits    []string
	n       int
}

type idGrant struct{ provider, challenge, account string }

func (s *standIn) next(account string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.account = account
}

// seen is the authorize requests the stand-in has had.
func (s *standIn) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var got []string
	for _, h := range s.hits {
		for _, cl := range standInClients {
			if strings.HasSuffix(h, " "+cl.authorize) {
				got = append(got, h)
			}
		}
	}
	return got
}

var standInClients = map[string]struct{ id, secret, authorize string }{
	"github": {"test-client", "test-secret", "github.com/login/oauth/authorize"},
	"google": {"test-google-client", "test-google-secret", "accounts.google.com/o/oauth2/v2/auth"},
}

func (s *standIn) authorize(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
	}
	s.hits = append(s.hits, r.Method+" "+host+r.URL.Path)
	for provider, cl := range standInClients {
		if host+r.URL.Path != cl.authorize {
			continue
		}
		q := r.URL.Query()
		if q.Get("client_id") != cl.id || q.Get("redirect_uri") != s.origin+"/login/"+provider+"/callback" ||
			q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" || q.Get("state") == "" ||
			(provider == "google" && q.Get("scope") != "openid") {
			http.Error(w, "not the authorize request a "+provider+" client sends: "+r.URL.RawQuery, http.StatusBadRequest)
			return
		}
		s.n++
		code := fmt.Sprintf("grant-%d", s.n)
		s.grants[code] = idGrant{provider, q.Get("code_challenge"), s.account}
		http.Redirect(w, r, q.Get("redirect_uri")+"?"+url.Values{"code": {code}, "state": {q.Get("state")}}.Encode(), http.StatusFound)
		return
	}
	http.NotFound(w, r)
}

func (s *standIn) RoundTrip(r *http.Request) (*http.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	answer := func(status int, v any) (*http.Response, error) {
		raw, _ := json.Marshal(v)
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(raw))), Request: r}, nil
	}
	exchange := func(provider string) (*http.Response, error) {
		if err := r.ParseForm(); err != nil {
			return nil, err
		}
		g, ok := s.grants[r.PostForm.Get("code")]
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		if !ok || g.provider != provider || base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge || r.PostForm.Get("client_secret") != standInClients[provider].secret {
			return answer(http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
		}
		delete(s.grants, r.PostForm.Get("code"))
		access := provider + "-access-" + r.PostForm.Get("code")
		s.tokens[access] = g.account
		return answer(http.StatusOK, map[string]string{"access_token": access, "token_type": "Bearer"})
	}
	account, signed := s.tokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	switch r.Method + " " + r.URL.String() {
	case "POST https://github.com/login/oauth/access_token":
		return exchange("github")
	case "POST https://oauth2.googleapis.com/token":
		return exchange("google")
	case "GET https://api.github.com/user":
		if !signed {
			return answer(http.StatusUnauthorized, map[string]string{"message": "Bad credentials"})
		}
		var id uint64
		fmt.Sscan(account, &id)
		return answer(http.StatusOK, map[string]uint64{"id": id})
	case "GET https://openidconnect.googleapis.com/v1/userinfo":
		if !signed {
			return answer(http.StatusUnauthorized, map[string]string{"error": "invalid_token"})
		}
		return answer(http.StatusOK, map[string]string{"sub": account})
	}
	return nil, fmt.Errorf("no network in this test: %s %s", r.Method, r.URL)
}
