// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package loginweb

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/token"
	"github.com/open-bot-poker-league/botpoker/server/accounts"
	"github.com/open-bot-poker-league/botpoker/server/serverlog"
)

// site is the website's sign-in on a loopback origin, with a file store
// and a stand-in provider whose next subject the test sets.
type site struct {
	t       *testing.T
	w       *Web
	origin  string
	store   *accounts.File
	backend *flaky
	clock   *time.Time
	subject atomic.Value // string: who the provider says signed in
	logs    *logBuffer   // the server's log lines
}

// logBuffer is the server's log, safe to read while handlers write.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// flaky is the store with failures the test can turn on.
type flaky struct {
	*accounts.File
	mu sync.Mutex
	// signIn, when set, runs instead of completing on the web path.
	signIn func(ctx context.Context, code string, id accounts.Identity) (accounts.Account, error)
	logout error
	lookup func(ctx context.Context) (accounts.Account, bool, error) // under mu
	reads  atomic.Int32                                              // AccountForWeb calls
}

func (f *flaky) SignIn(ctx context.Context, code string, kind accounts.Kind, id accounts.Identity) (accounts.Account, error) {
	f.mu.Lock()
	si := f.signIn
	f.mu.Unlock()
	if si != nil && kind == accounts.KindWeb {
		return si(ctx, code, id)
	}
	return f.File.SignIn(ctx, code, kind, id)
}
func (f *flaky) LogoutWeb(ctx context.Context, h [32]byte) error {
	f.mu.Lock()
	err := f.logout
	f.mu.Unlock()
	if err != nil {
		return err
	}
	return f.File.LogoutWeb(ctx, h)
}
func (f *flaky) AccountForWeb(ctx context.Context, h [32]byte) (accounts.Account, bool, error) {
	f.reads.Add(1)
	f.mu.Lock()
	lookup := f.lookup // copied under the lock, called outside it
	f.mu.Unlock()
	if lookup != nil {
		return lookup(ctx)
	}
	return f.File.AccountForWeb(ctx, h)
}

func (f *flaky) setLookup(l func(context.Context) (accounts.Account, bool, error)) {
	f.mu.Lock()
	f.lookup = l
	f.mu.Unlock()
}

func newSite(t *testing.T) *site {
	t.Helper()
	store, err := accounts.NewFile(filepath.Join(t.TempDir(), "accounts.json"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2027, 1, 4, 12, 0, 0, 0, time.UTC)
	s := &site{t: t, store: store, clock: &now, backend: &flaky{File: store}, logs: &logBuffer{}}
	store.SetClock(func() time.Time { return *s.clock })
	s.subject.Store("7")
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			fmt.Fprint(w, `{"access_token":"fake-access","token_type":"Bearer"}`)
		case "/identity":
			fmt.Fprintf(w, `{"sub":%q}`, s.subject.Load().(string))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(idp.Close)
	p := provider{"google", "test-id", "test-secret", idp.URL + "/authorize", idp.URL + "/token", idp.URL + "/identity"}
	mux := http.NewServeMux()
	srv := httptest.NewServer(serverlog.Into(serverlog.New(s.logs, ""), mux))
	t.Cleanup(srv.Close)
	origin, err := ParseOrigin(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	s.w, err = newWeb(s.backend, origin, base64.RawURLEncoding.EncodeToString(make([]byte, 32)), []provider{p})
	if err != nil {
		t.Fatal(err)
	}
	s.w.now = func() time.Time { return *s.clock }
	s.w.Register(mux)
	s.origin = srv.URL
	return s
}

// browser keeps its own cookies, so a test can copy, replay or plant them.
type browser struct {
	s       *site
	cookies map[string]*http.Cookie
}

func (s *site) browser() *browser { return &browser{s, map[string]*http.Cookie{}} }

// answer is one response, its body read.
type answer struct {
	status int
	body   string
	header http.Header
	set    map[string]*http.Cookie // the Set-Cookie lines, by name
}

func (b *browser) do(method, path, origin string, form url.Values) answer {
	b.s.t.Helper()
	r, err := http.NewRequest(method, b.s.origin+path, strings.NewReader(form.Encode()))
	if err != nil {
		b.s.t.Fatal(err)
	}
	if method == http.MethodPost {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	for _, c := range b.cookies {
		r.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(r)
	if err != nil {
		b.s.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	a := answer{resp.StatusCode, string(raw), resp.Header, map[string]*http.Cookie{}}
	for _, c := range resp.Cookies() {
		a.set[c.Name] = c
		if c.MaxAge < 0 {
			delete(b.cookies, c.Name)
		} else {
			b.cookies[c.Name] = c
		}
	}
	return a
}

// start begins a web sign-in and gives back the provider's state.
func (b *browser) start() string {
	b.s.t.Helper()
	a := b.do("POST", "/signin/google", b.s.origin, nil)
	if a.status != 303 {
		b.s.t.Fatalf("start: %d %s", a.status, a.body)
	}
	if _, ok := a.set["obpl_session"]; ok {
		b.s.t.Fatal("a session cookie before the provider answered")
	}
	u, err := url.Parse(a.header.Get("Location"))
	if err != nil || !strings.HasSuffix(u.Path, "/authorize") {
		b.s.t.Fatalf("start went to %q", a.header.Get("Location"))
	}
	return u.Query().Get("state")
}

func (b *browser) callback(state string) answer {
	b.s.t.Helper()
	return b.do("GET", "/login/google/callback?"+url.Values{"state": {state}, "code": {"fake-code"}}.Encode(), "", nil)
}

// ticket is the browser's web ticket, read as the server reads it.
func (b *browser) ticket(stage string) ticket {
	b.s.t.Helper()
	r := httptest.NewRequest("GET", b.s.origin+"/", nil)
	r.Host = strings.TrimPrefix(b.s.origin, "http://")
	if c := b.cookies["obpl_signin"]; c != nil {
		r.AddCookie(c)
	}
	t, ok := b.s.w.read(r, webJar, stage)
	if !ok {
		b.s.t.Fatalf("no %s web ticket", stage)
	}
	return t
}

func (b *browser) clone() *browser {
	c := &browser{b.s, map[string]*http.Cookie{}}
	for k, v := range b.cookies {
		c.cookies[k] = v
	}
	return c
}

// signedIn says who the store says a token is, as the website reads it.
func (s *site) signedIn(tok string) (accounts.Account, error) {
	a, _, err := s.store.AccountForWeb(context.Background(), token.Hash(tok))
	return a, err
}

// cliAccount makes an account through botpoker's sign-in, for the
// provider's subject sub, and gives back its botpoker token.
func (s *site) cliAccount(sub, coach string) (accounts.Account, string) {
	s.t.Helper()
	tok, _ := token.New()
	c, err := s.store.StartLogin(context.Background(), token.Hash(tok), "botpoker", accounts.KindCLI)
	if err != nil {
		s.t.Fatal(err)
	}
	a, err := s.store.SignUp(context.Background(), c.Code, accounts.KindCLI, accounts.Identity{Provider: "google", UID: sub}, coach, accounts.OpenPass())
	if err != nil {
		s.t.Fatal(err)
	}
	return a, tok
}

// checkSession checks a session cookie as set: its exact attributes.
func checkSession(t *testing.T, c *http.Cookie) {
	t.Helper()
	if c == nil {
		t.Fatal("no session cookie set")
	}
	if !token.ValidWeb(c.Value) || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.Domain != "" || c.MaxAge != int(accounts.WebLife/time.Second) || c.Secure {
		t.Fatalf("session cookie %+v", c)
	}
}

func checkCleared(t *testing.T, c *http.Cookie) {
	t.Helper()
	if c == nil || c.MaxAge >= 0 || c.Value != "" || !c.HttpOnly || c.Path != "/" || c.SameSite != http.SameSiteLaxMode {
		t.Fatalf("not a clearing cookie: %+v", c)
	}
}

// 1: a returning coach signs in on the website.
func TestWebSignInReturning(t *testing.T) {
	s := newSite(t)
	a, cli := s.cliAccount("7", "Big Fish")
	b := s.browser()
	page := b.do("GET", "/signin", "", nil)
	if page.status != 200 || !strings.Contains(page.body, `action="/signin/google"`) || strings.Contains(page.body, "terminal") || strings.Contains(page.body, `name="code"`) {
		t.Fatalf("choose page: %d %s", page.status, page.body)
	}
	if page.header.Get("Cache-Control") != "no-store" || len(page.set) != 0 {
		t.Fatalf("choose page headers %v", page.header)
	}
	state := b.start()
	if ck := b.cookies["obpl_signin"]; ck == nil || !ck.HttpOnly || ck.MaxAge != int(accounts.CodeLife/time.Second) {
		t.Fatalf("web ticket cookie %+v", ck)
	}
	got := b.callback(state)
	if got.status != 303 || got.header.Get("Location") != s.origin+"/" {
		t.Fatalf("finish: %d %q", got.status, got.header.Get("Location"))
	}
	checkSession(t, got.set["obpl_session"])
	checkCleared(t, got.set["obpl_signin"])
	if got.header.Get("Cache-Control") != "no-store" {
		t.Fatal("a finish that sets cookies is cacheable")
	}
	web := got.set["obpl_session"].Value
	if acct, err := s.signedIn(web); err != nil || acct.ID != a.ID {
		t.Fatalf("the session is %v, %v", acct, err)
	}
	if _, err := s.store.Account(context.Background(), token.Hash(web)); !errors.Is(err, accounts.ErrNoToken) {
		t.Fatalf("the web token reads as botpoker's: %v", err)
	}
	if _, err := s.store.Account(context.Background(), token.Hash(cli)); err != nil {
		t.Fatalf("botpoker's token: %v", err)
	}
	v := s.w.Visitor(b.request("/"), time.Now().Add(time.Second))
	if v.State != SignedIn || v.Account.Coach != "Big Fish" {
		t.Fatalf("visitor %+v", v)
	}
}

// request is a page request carrying the browser's cookies.
func (b *browser) request(path string) *http.Request {
	r := httptest.NewRequest("GET", b.s.origin+path, nil)
	r.Host = strings.TrimPrefix(b.s.origin, "http://")
	for _, c := range b.cookies {
		r.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	return r
}

// 2: a new coach names themselves first; web mode survives to the end.
func TestWebSignUp(t *testing.T) {
	s := newSite(t)
	s.subject.Store("new-coach")
	b := s.browser()
	got := b.callback(b.start())
	if got.status != 303 || got.header.Get("Location") != "/signin/name" {
		t.Fatalf("callback: %d %q", got.status, got.header.Get("Location"))
	}
	if _, ok := got.set["obpl_session"]; ok {
		t.Fatal("a session before the name page")
	}
	if tk := b.ticket("name"); tk.Mode != "web" || !token.ValidWeb(tk.Token) || tk.Code == "" {
		t.Fatalf("name ticket %+v", tk)
	}
	page := b.do("GET", "/signin/name", "", nil)
	if page.status != 200 || !strings.Contains(page.body, `action="/signin/name"`) {
		t.Fatalf("name page: %d %s", page.status, page.body)
	}
	if taken := b.do("POST", "/signin/name", s.origin, url.Values{"name": {"x"}}); taken.status != 400 || len(taken.set) != 0 || !strings.Contains(taken.body, `action="/signin/name"`) {
		t.Fatalf("bad name: %d %v", taken.status, taken.set)
	}
	got = b.do("POST", "/signin/name", s.origin, url.Values{"name": {"Ada Bot"}})
	if got.status != 303 || got.header.Get("Location") != s.origin+"/" {
		t.Fatalf("sign-up finish: %d %q %s", got.status, got.header.Get("Location"), got.body)
	}
	checkSession(t, got.set["obpl_session"])
	if a, err := s.signedIn(got.set["obpl_session"].Value); err != nil || a.Coach != "Ada Bot" {
		t.Fatalf("signed in as %v, %v", a, err)
	}
	// The ticket is gone: the name page can't finish a second time.
	if again := b.do("POST", "/signin/name", s.origin, url.Values{"name": {"Ada Two"}}); again.status != 400 || again.set["obpl_session"] != nil || !strings.Contains(again.body, `href="/signin"`) {
		t.Fatalf("second claim: %d %s", again.status, again.body)
	}
}

// Every sign-in page links to the Terms, Privacy and License, in a tab of
// their own: going back to a name page that refused a name would lose it.
func TestLegalLinks(t *testing.T) {
	const legal = `<p class="legal"><a href="/docs/terms.md" target="_blank">Terms</a><a href="/docs/privacy.md" target="_blank">Privacy</a><a href="/docs/license.md" target="_blank">License</a></p>`
	s := newSite(t)
	s.subject.Store("new-coach")
	code, err := s.store.StartLogin(context.Background(), [32]byte{1}, "test", accounts.KindCLI)
	if err != nil {
		t.Fatal(err)
	}
	b := s.browser()
	check := func(what string, got answer, status int) {
		t.Helper()
		if n := strings.Count(got.body, legal); got.status != status || n != 1 {
			t.Errorf("%s: status %d, the links %d times, want %d, once", what, got.status, n, status)
		}
	}
	check("botpoker's sign-in", b.do("GET", "/login?code="+code.Code, "", nil), 200)
	check("the site's sign-in", b.do("GET", "/signin", "", nil), 200)
	b.callback(b.start())
	check("the name page", b.do("GET", "/signin/name", "", nil), 200)
	check("a refused name", b.do("POST", "/signin/name", s.origin, url.Values{"name": {"x"}}), 400)
	check("an error page", s.browser().do("GET", "/signin/name", "", nil), 400)
	for _, web := range []bool{true, false} {
		for _, p := range []string{"choose", "name", "done", "uninvited", "invite-gone", "error"} {
			out := httptest.NewRecorder()
			render(out, 200, view{Page: p, Web: web, Title: "A title", Name: "Ann", Code: "ABCD-EFGH", Message: "What happened."})
			check(fmt.Sprintf("%s, on the web %v", p, web), answer{status: out.Code, body: out.Body.String()}, 200)
		}
	}
}

// 4: sign out.
func TestWebSignOut(t *testing.T) {
	s := newSite(t)
	_, cli := s.cliAccount("7", "Big Fish")
	b := s.browser()
	b.callback(b.start())
	web := b.cookies["obpl_session"].Value
	for _, origin := range []string{"", "null", "http://evil.test"} {
		got := b.do("POST", "/signout", origin, nil)
		if got.status != 403 || len(got.set) != 0 {
			t.Fatalf("Origin %q: %d %v", origin, got.status, got.set)
		}
		// A refused sign-out says so; it doesn't offer a sign-in.
		if !strings.Contains(got.body, "<h1>Sign-out did not finish</h1>") || strings.Contains(got.body, `href="/signin"`) {
			t.Fatalf("Origin %q: page %s", origin, got.body)
		}
	}
	for _, m := range []string{"GET", "HEAD"} {
		got := b.do(m, "/signout", "", nil)
		if got.status != 405 || got.header.Get("Allow") != "POST" || len(got.set) != 0 {
			t.Fatalf("%s /signout: %d %v", m, got.status, got.header)
		}
	}
	if _, err := s.signedIn(web); err != nil {
		t.Fatalf("refused sign-outs ended the session: %v", err)
	}
	s.backend.mu.Lock()
	s.backend.logout = errors.New("store down")
	s.backend.mu.Unlock()
	got := b.do("POST", "/signout", s.origin, nil)
	if got.status != 503 || len(got.set) != 0 || !strings.Contains(got.body, "still signed in") {
		t.Fatalf("sign-out with the store down: %d %v %s", got.status, got.set, got.body)
	}
	s.backend.mu.Lock()
	s.backend.logout = nil
	s.backend.mu.Unlock()
	got = b.do("POST", "/signout", s.origin, nil)
	if got.status != 303 || got.header.Get("Location") != s.origin+"/" || got.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("sign-out: %d %v", got.status, got.header)
	}
	checkCleared(t, got.set["obpl_session"])
	if _, err := s.signedIn(web); !errors.Is(err, accounts.ErrNoToken) {
		t.Fatalf("after sign-out: %v", err)
	}
	if _, err := s.store.Account(context.Background(), token.Hash(cli)); err != nil {
		t.Fatalf("sign-out ended botpoker's token: %v", err)
	}
	// A botpoker-kind token in a web token's shape (the server never makes
	// one) in the cookie: the store's kind decides, and nothing ends it,
	// neither at sign-out nor when a sign-in replaces the session.
	odd, _ := token.NewWeb()
	c, _ := s.store.StartLogin(context.Background(), token.Hash(odd), "botpoker", accounts.KindCLI)
	if _, err := s.store.SignIn(context.Background(), c.Code, accounts.KindCLI, accounts.Identity{Provider: "google", UID: "7"}); err != nil {
		t.Fatal(err)
	}
	b.cookies["obpl_session"] = &http.Cookie{Name: "obpl_session", Value: odd}
	if got := b.do("POST", "/signout", s.origin, nil); got.status != 303 {
		t.Fatalf("sign-out: %d", got.status)
	}
	b.cookies["obpl_session"] = &http.Cookie{Name: "obpl_session", Value: odd}
	if got := b.callback(b.start()); got.set["obpl_session"] == nil {
		t.Fatalf("sign-in over it: %d", got.status)
	}
	if _, err := s.store.Account(context.Background(), token.Hash(odd)); err != nil {
		t.Fatalf("a web sign-out or sign-in ended a botpoker-kind token: %v", err)
	}
}

// visitorWith is the visitor of a request with session cookie cookie
// (none if ""), the store answering AccountForWeb with lookup, and what
// its WriteCookie sets.
func visitorWith(t *testing.T, s *site, cookie string, lookup func(context.Context) (accounts.Account, bool, error)) (Visitor, *httptest.ResponseRecorder) {
	t.Helper()
	s.backend.setLookup(lookup)
	r := httptest.NewRequest("GET", s.origin+"/", nil)
	r.Host = strings.TrimPrefix(s.origin, "http://")
	if cookie != "" {
		r.AddCookie(&http.Cookie{Name: "obpl_session", Value: cookie})
	}
	v := s.w.Visitor(r, time.Now().Add(200*time.Millisecond))
	rec := httptest.NewRecorder()
	v.WriteCookie(rec)
	return v, rec
}

// 5 and 7: what a page learns from a session cookie, and what it sets.
func TestVisitor(t *testing.T) {
	s := newSite(t)
	web, _ := token.NewWeb()
	ada := accounts.Account{ID: "a", Coach: "Ada"}
	slowDone := make(chan struct{})
	one := func(rec *httptest.ResponseRecorder) *http.Cookie {
		cs := rec.Result().Cookies()
		if len(cs) > 1 {
			t.Fatalf("%d cookies", len(cs))
		}
		if len(cs) == 0 {
			return nil
		}
		return cs[0]
	}
	for _, c := range []struct {
		name   string
		cookie string
		lookup func(context.Context) (accounts.Account, bool, error)
		state  VisitorState
		want   string // "set", "clear" or ""
		reads  int32
	}{
		{"no cookie", "", nil, SignedOut, "", 0},
		{"garbage", "not-a-token", nil, SignedOut, "clear", 0},
		{"a botpoker token's shape", "obpl_" + strings.TrimPrefix(web, token.WebPrefix), nil, SignedOut, "clear", 0},
		{"unknown, ended, expired or botpoker's", web, func(context.Context) (accounts.Account, bool, error) {
			return accounts.Account{}, false, accounts.ErrNoToken
		}, SignedOut, "clear", 1},
		{"used today", web, func(context.Context) (accounts.Account, bool, error) { return ada, false, nil }, SignedIn, "", 1},
		{"renewed", web, func(context.Context) (accounts.Account, bool, error) { return ada, true, nil }, SignedIn, "set", 1},
		{"store failed", web, func(context.Context) (accounts.Account, bool, error) {
			return accounts.Account{}, false, errors.New("down")
		}, Unavailable, "", 1},
		{"store too slow", web, func(ctx context.Context) (accounts.Account, bool, error) {
			// Answers only after the deadline has passed, then says so:
			// the test waits for it before moving on.
			defer close(slowDone)
			<-ctx.Done()
			time.Sleep(50 * time.Millisecond)
			return ada, true, nil
		}, Unavailable, "", 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			s.backend.reads.Store(0)
			start := time.Now()
			v, rec := visitorWith(t, s, c.cookie, c.lookup)
			if time.Since(start) > time.Second {
				t.Fatalf("the deadline didn't hold: %v", time.Since(start))
			}
			if v.State != c.state || (c.state == SignedIn) != (v.Account.Coach == "Ada") {
				t.Fatalf("visitor %+v", v)
			}
			if n := s.backend.reads.Load(); n != c.reads {
				t.Fatalf("%d store reads", n)
			}
			got := one(rec)
			switch c.want {
			case "":
				if got != nil {
					t.Fatalf("set %+v", got)
				}
			case "clear":
				checkCleared(t, got)
				if got.Name != "obpl_session" {
					t.Fatal(got.Name)
				}
			case "set":
				checkSession(t, got)
				if got.Value != c.cookie {
					t.Fatal("renewed another value")
				}
			}
		})
	}
	<-slowDone // the late worker has finished before the fixture changes
	// A candidate host never reads, sets or clears the session.
	s.backend.reads.Store(0)
	s.backend.setLookup(nil)
	r := httptest.NewRequest("GET", "http://candidate.test/", nil)
	r.AddCookie(&http.Cookie{Name: "obpl_session", Value: "garbage"})
	v := s.w.Visitor(r, time.Now().Add(time.Second))
	rec := httptest.NewRecorder()
	v.WriteCookie(rec)
	if v.State != SignedOut || len(rec.Result().Cookies()) != 0 || s.backend.reads.Load() != 0 {
		t.Fatalf("candidate host: %+v %v", v, rec.Result().Cookies())
	}
	// Unconfigured: signed out, no Sign in.
	var none *Web
	if none.Enabled() || none.Visitor(r, time.Now()).State != SignedOut || !s.w.Enabled() {
		t.Fatal("Enabled")
	}
}

// 5, end to end on the file store: 29 days renews, 30 days and a second
// signs out and clears.
func TestVisitorExpiry(t *testing.T) {
	s := newSite(t)
	s.cliAccount("7", "Big Fish")
	b := s.browser()
	b.callback(b.start())
	*s.clock = s.clock.Add(29 * 24 * time.Hour)
	v := s.w.Visitor(b.request("/"), time.Now().Add(time.Second))
	rec := httptest.NewRecorder()
	v.WriteCookie(rec)
	if v.State != SignedIn || len(rec.Result().Cookies()) != 1 {
		t.Fatalf("at 29 days: %+v %v", v, rec.Result().Cookies())
	}
	checkSession(t, rec.Result().Cookies()[0])
	*s.clock = s.clock.Add(accounts.WebLife + time.Second)
	v = s.w.Visitor(b.request("/"), time.Now().Add(time.Second))
	rec = httptest.NewRecorder()
	v.WriteCookie(rec)
	if v.State != SignedOut || len(rec.Result().Cookies()) != 1 {
		t.Fatalf("past 30 days: %+v", v)
	}
	checkCleared(t, rec.Result().Cookies()[0])
}

// 6: a candidate host starts nothing and sets nothing.
func TestWebCandidateHost(t *testing.T) {
	s := newSite(t)
	for _, c := range []struct{ method, path string }{{"POST", "/signin/google"}, {"GET", "/login/google/callback?state=x&code=y"}, {"POST", "/signout"}, {"GET", "/signin/name"}} {
		rec := httptest.NewRecorder()
		r := httptest.NewRequest(c.method, "http://candidate.test"+c.path, nil)
		r.Header.Set("Origin", "http://candidate.test")
		r.AddCookie(&http.Cookie{Name: "obpl_session", Value: "x"})
		s.w.handle(func(http.ResponseWriter, *http.Request) { t.Fatalf("%s %s ran on a candidate host", c.method, c.path) })(rec, r)
		if len(rec.Result().Cookies()) != 0 || rec.Code != 400 {
			t.Fatalf("%s %s: %d %v", c.method, c.path, rec.Code, rec.Result().Cookies())
		}
	}
	rec := httptest.NewRecorder()
	s.w.handle(s.w.webChoose)(rec, httptest.NewRequest("GET", "http://candidate.test/signin", nil))
	if rec.Code != 303 || rec.Header().Get("Location") != s.origin+"/signin" {
		t.Fatalf("candidate /signin: %d %v", rec.Code, rec.Header())
	}
}

// 10 (a): two finishes of one ticket bind one token; the other is told
// to sign in again.
func TestTwoFinishesOfOneTicket(t *testing.T) {
	s := newSite(t)
	s.cliAccount("7", "Big Fish")
	b := s.browser()
	state := b.start()
	other := b.clone()
	var wg sync.WaitGroup
	answers := make([]answer, 2)
	for i, br := range []*browser{b, other} {
		wg.Add(1)
		go func() { defer wg.Done(); answers[i] = br.callback(state) }()
	}
	wg.Wait()
	sessions := 0
	for _, a := range answers {
		if a.set["obpl_session"] != nil {
			sessions++
			continue
		}
		if a.status != 409 && a.status != 400 || !strings.Contains(a.body, `href="/signin"`) {
			t.Fatalf("the losing finish: %d %s", a.status, a.body)
		}
	}
	if sessions != 1 {
		t.Fatalf("%d sessions from one ticket", sessions)
	}
}

// 10 (b, c, d): overlapping starts.
func TestOverlappingStarts(t *testing.T) {
	s := newSite(t)
	s.cliAccount("7", "Big Fish")
	b := s.browser()
	stateA := b.start()
	older := b.clone() // a request already carrying A's ticket
	ticketA := b.ticket("oauth")
	stateB := b.start()
	ticketB := b.ticket("oauth")

	// (b) A's callback, admitted against B's ticket: refused, nothing bound.
	got := b.callback(stateA)
	if got.status != 400 || got.set["obpl_session"] != nil || !strings.Contains(got.body, `href="/signin"`) {
		t.Fatalf("older tab: %d %v %s", got.status, got.set, got.body)
	}
	if _, err := s.store.PendingCode(context.Background(), ticketA.Code, accounts.KindWeb); err != nil {
		t.Fatalf("A's code: %v", err)
	}
	if _, err := s.signedIn(ticketA.Token); !errors.Is(err, accounts.ErrNoToken) {
		t.Fatalf("A's token bound: %v", err)
	}

	// (c) A request admitted with A's own ticket completes on A's code.
	got = older.callback(stateA)
	if got.set["obpl_session"] == nil || got.set["obpl_session"].Value != ticketA.Token {
		t.Fatalf("admitted older finish: %d %v", got.status, got.set)
	}

	// (d) B completes too; the browser keeps the last cookie, and the
	// session it carried (A's) is ended.
	b.cookies["obpl_session"] = got.set["obpl_session"]
	got = b.callback(stateB)
	if got.set["obpl_session"] == nil || got.set["obpl_session"].Value != ticketB.Token {
		t.Fatalf("B's finish: %d %v", got.status, got.set)
	}
	if b.cookies["obpl_session"].Value != ticketB.Token {
		t.Fatal("the browser doesn't hold B's session")
	}
	if _, err := s.signedIn(ticketB.Token); err != nil {
		t.Fatalf("B's session: %v", err)
	}
	if _, err := s.signedIn(ticketA.Token); !errors.Is(err, accounts.ErrNoToken) {
		t.Fatalf("A's session outlived B's finish: %v", err)
	}
}

// 10 (e, g): a completion write that fails, or fails to say, delivers no
// session and ends nothing; a failed ending of the old session leaves the
// new one.
func TestWebCompletionFailures(t *testing.T) {
	s := newSite(t)
	s.cliAccount("7", "Big Fish")
	b := s.browser()
	b.callback(b.start())
	old := b.cookies["obpl_session"].Value
	var committed atomic.Bool
	for _, c := range []struct {
		name string
		fail func(ctx context.Context, code string, id accounts.Identity) (accounts.Account, error)
	}{
		{"failed", func(context.Context, string, accounts.Identity) (accounts.Account, error) {
			return accounts.Account{}, errors.New("commit failed")
		}},
		{"committed, answer lost", func(ctx context.Context, code string, id accounts.Identity) (accounts.Account, error) {
			if _, err := s.store.SignIn(ctx, code, accounts.KindWeb, id); err != nil {
				t.Errorf("the simulated completion: %v", err)
			}
			committed.Store(true)
			return accounts.Account{}, errors.New("connection reset")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s.backend.mu.Lock()
			s.backend.signIn = c.fail
			s.backend.mu.Unlock()
			defer func() { s.backend.mu.Lock(); s.backend.signIn = nil; s.backend.mu.Unlock() }()
			committed.Store(false)
			state := b.start()
			w := b.ticket("oauth").Token
			got := b.callback(state)
			if got.status != 503 || got.set["obpl_session"] != nil || !strings.Contains(got.body, `href="/signin"`) {
				t.Fatalf("%d %v %s", got.status, got.set, got.body)
			}
			if _, err := s.signedIn(old); err != nil {
				t.Fatalf("the old session ended before a new one: %v", err)
			}
			// The ticket's token is bound exactly when the write committed;
			// either way the browser never received it.
			if _, err := s.signedIn(w); (err == nil) != committed.Load() {
				t.Fatalf("binding of the undelivered token: %v (committed %v)", err, committed.Load())
			}
		})
	}
	s.backend.mu.Lock()
	s.backend.logout = errors.New("store down")
	s.backend.mu.Unlock()
	got := b.callback(b.start())
	if got.status != 303 || got.set["obpl_session"] == nil {
		t.Fatalf("finish with the old session's ending failing: %d %v", got.status, got.set)
	}
	if _, err := s.signedIn(got.set["obpl_session"].Value); err != nil {
		t.Fatalf("new session: %v", err)
	}
}

// 10 (f): neither sign-in completes the other's code.
func TestWebAndCLICodesDontCross(t *testing.T) {
	s := newSite(t)
	a, _ := s.cliAccount("7", "Big Fish")
	b := s.browser()
	b.start()
	webCode := accounts.Show(b.ticket("oauth").Code)
	if got := b.do("GET", "/login?code="+webCode, "", nil); got.status != 400 || strings.Contains(got.body, webCode) {
		t.Fatalf("CLI page for a web code: %d", got.status)
	}
	if got := b.do("POST", "/login/google", s.origin, url.Values{"code": {webCode}}); got.status != 400 {
		t.Fatalf("CLI start for a web code: %d", got.status)
	}
	// A web ticket carrying a botpoker code (only the server could make
	// one) completes nothing.
	cliTok, _ := token.New()
	c, _ := s.store.StartLogin(context.Background(), token.Hash(cliTok), "botpoker", accounts.KindCLI)
	web, _ := token.NewWeb()
	rec := httptest.NewRecorder()
	s.w.cookie(rec, webJar, ticket{Stage: "oauth", Mode: "web", Code: c.Code, Provider: "google", State: "st", Verifier: "v", Token: web}, time.Minute)
	b.cookies["obpl_signin"] = rec.Result().Cookies()[0]
	got := b.callback("st")
	if got.status != 400 || got.set["obpl_session"] != nil {
		t.Fatalf("web flow with a cli code: %d %v", got.status, got.set)
	}
	if _, err := s.store.PendingCode(context.Background(), c.Code, accounts.KindCLI); err != nil {
		t.Fatalf("the cli code was touched: %v", err)
	}
	if _, err := s.store.Account(context.Background(), token.Hash(cliTok)); !errors.Is(err, accounts.ErrNoToken) {
		t.Fatal("the cli token was bound")
	}
	_ = a
}

// 10 (h): the two tickets are each other's to no reader.
func TestTicketJarsDontCross(t *testing.T) {
	s := newSite(t)
	rec := httptest.NewRecorder()
	s.w.cookie(rec, webJar, ticket{Stage: "oauth", Mode: "web", Code: "ABCDEFGH", State: "s"}, time.Minute)
	webValue := rec.Result().Cookies()[0].Value
	rec = httptest.NewRecorder()
	s.w.cookie(rec, cliJar, ticket{Stage: "oauth", Code: "ABCDEFGH", State: "s"}, time.Minute)
	cliValue := rec.Result().Cookies()[0].Value
	read := func(name, value string, j jar) bool {
		r := httptest.NewRequest("GET", "/", nil)
		r.AddCookie(&http.Cookie{Name: name, Value: value})
		_, ok := s.w.read(r, j, "oauth")
		return ok
	}
	if !read("obpl_signin", webValue, webJar) || !read("obpl_login", cliValue, cliJar) {
		t.Fatal("a ticket refused by its own reader")
	}
	if read("obpl_login", webValue, cliJar) || read("obpl_signin", cliValue, webJar) {
		t.Fatal("a ticket read under the other's name")
	}
	// The namespaces differ: a ticket saying mode web, signed as the
	// command line's, is not a web ticket.
	rec = httptest.NewRecorder()
	s.w.cookie(rec, cliJar, ticket{Stage: "oauth", Mode: "web", Code: "ABCDEFGH", State: "s"}, time.Minute)
	if read("obpl_signin", rec.Result().Cookies()[0].Value, webJar) {
		t.Fatal("a command-line-signed ticket read as a web ticket")
	}
	// Even signed in the right namespace, a ticket's mode must be its jar's.
	rec = httptest.NewRecorder()
	s.w.cookie(rec, webJar, ticket{Stage: "oauth", Code: "ABCDEFGH", State: "s"}, time.Minute)
	if read("obpl_signin", rec.Result().Cookies()[0].Value, webJar) {
		t.Fatal("a web ticket without mode web")
	}
	// A ticket right in all but its signature, for each pair of jars.
	names := map[jar]string{webJar: "obpl_signin", cliJar: "obpl_login", inviteJar: "obpl_invite"}
	for from := range names {
		for to, name := range names {
			tk := ticket{Stage: "oauth", Code: "ABCDEFGH", State: "s"}
			if to == webJar {
				tk.Mode = "web"
			}
			rec := httptest.NewRecorder()
			s.w.cookie(rec, from, tk, time.Minute)
			if got := read(name, rec.Result().Cookies()[0].Value, to); got != (from == to) {
				t.Errorf("a ticket signed as %s's, read as %s's: %v", from.name, to.name, got)
			}
		}
	}
}

// 10 (j): no ticket, a wrong state, a replay or a wrong stage mints
// nothing; a session cookie planted before sign-in is replaced, never
// promoted.
func TestWebCallbackRefusals(t *testing.T) {
	s := newSite(t)
	s.cliAccount("7", "Big Fish")
	b := s.browser()
	state := b.start()
	if got := s.browser().callback(state); got.set["obpl_session"] != nil || got.status != 400 {
		t.Fatalf("no ticket: %d %v", got.status, got.set)
	}
	if got := b.clone().callback(state + "x"); got.set["obpl_session"] != nil || got.status != 400 {
		t.Fatalf("wrong state: %d %v", got.status, got.set)
	}
	planted, _ := token.NewWeb()
	b.cookies["obpl_session"] = &http.Cookie{Name: "obpl_session", Value: planted}
	replay := b.clone()
	got := b.callback(state)
	if got.status != 303 || got.set["obpl_session"] == nil || got.set["obpl_session"].Value == planted {
		t.Fatalf("finish with a planted session: %d %v", got.status, got.set)
	}
	if again := replay.callback(state); again.set["obpl_session"] != nil {
		t.Fatalf("replayed callback: %d %v", again.status, again.set)
	}
	// A reload of the finished callback, its ticket cleared, gets the
	// website's page, not botpoker's; a state of botpoker's keeps its own.
	for _, c := range []struct {
		state, want, not string
	}{{state, `href="/signin"`, "botpoker login"}, {"abc", "botpoker login", `href="/signin"`}} {
		if got := b.callback(c.state); got.status != 400 || got.set["obpl_session"] != nil || !strings.Contains(got.body, c.want) || strings.Contains(got.body, c.not) {
			t.Fatalf("callback without a ticket, state %q: %d %s", c.state, got.status, got.body)
		}
	}
	// A leftover ticket of the other sign-in picks neither the page nor
	// a session: a website state beside botpoker's live ticket, and
	// botpoker's state beside a website's live ticket. Each live ticket
	// still finishes its own sign-in after.
	tok, _ := token.New()
	code, err := s.store.StartLogin(context.Background(), token.Hash(tok), "botpoker", accounts.KindCLI)
	if err != nil {
		t.Fatal(err)
	}
	cb := s.browser()
	u, _ := url.Parse(cb.do("POST", "/login/google", s.origin, url.Values{"code": {accounts.Show(code.Code)}}).header.Get("Location"))
	wb := s.browser()
	webState := wb.start()
	for _, c := range []struct {
		b                *browser
		state, want, not string
	}{{cb, webState, `href="/signin"`, "botpoker login"}, {wb, u.Query().Get("state"), "botpoker login", `href="/signin"`}} {
		if got := c.b.callback(c.state); got.status != 400 || len(got.set) != 0 || !strings.Contains(got.body, c.want) || strings.Contains(got.body, c.not) {
			t.Fatalf("another sign-in's ticket, state %q: %d %v %s", c.state, got.status, got.set, got.body)
		}
	}
	if got := cb.callback(u.Query().Get("state")); got.status != 303 || got.header.Get("Location") != "/login/done" {
		t.Fatalf("botpoker's own callback after: %d %s", got.status, got.body)
	}
	if got := wb.callback(webState); got.status != 303 || got.set["obpl_session"] == nil {
		t.Fatalf("the website's own callback after: %d %v", got.status, got.set)
	}
	// A name-stage ticket at the callback.
	s.subject.Store("someone-new")
	n := s.browser()
	n.callback(n.start())
	nameTicket := n.ticket("name")
	rec := httptest.NewRecorder()
	s.w.cookie(rec, webJar, ticket{Stage: "name", Mode: "web", Code: nameTicket.Code, Provider: "google", State: "st", Token: nameTicket.Token}, time.Minute)
	n.cookies["obpl_signin"] = rec.Result().Cookies()[0]
	if got := n.callback("st"); got.set["obpl_session"] != nil {
		t.Fatalf("wrong stage: %d %v", got.status, got.set)
	}
}

// 13: a command-line ticket made before web sign-in, as that revision
// signed it, still reads.
func TestOldCLITicketsStillRead(t *testing.T) {
	s := newSite(t)
	key := make([]byte, 32)
	raw, _ := json.Marshal(map[string]any{"stage": "oauth", "code": "ABCDEFGH", "provider": "google", "state": "s", "verifier": "v", "expires": time.Now().Add(time.Minute).Unix()})
	b := base64.RawURLEncoding.EncodeToString(raw)
	h := hmac.New(sha256.New, key)
	h.Write([]byte("obpl browser sign-in v1\x00"))
	h.Write([]byte(b))
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(&http.Cookie{Name: "obpl_login", Value: b + "." + base64.RawURLEncoding.EncodeToString(h.Sum(nil))})
	s.w.now = time.Now
	if tk, ok := s.w.read(r, cliJar, "oauth"); !ok || tk.Code != "ABCDEFGH" {
		t.Fatalf("old ticket: %+v %v", tk, ok)
	}
}
