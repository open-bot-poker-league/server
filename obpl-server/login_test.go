// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/limits"
	"github.com/open-bot-poker-league/botpoker/internal/token"
	"github.com/open-bot-poker-league/botpoker/server/accounts"
)

// startLoginServer is startWith on a server that signs coaches in, at
// origin https://league.example; its clock moves only when the test
// moves it.
func startLoginServer(t *testing.T) (string, *server, *time.Time) {
	t.Helper()
	s, err := open(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	signUp(t, s, "ann", testToken)
	s.origin = "https://league.example"
	clock := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return clock }
	ts := httptest.NewServer(s.routes())
	t.Cleanup(ts.Close)
	return ts.URL, s, &clock
}

// startSignIn is botpoker's POST /v1/login: a new token, and the code's
// answer.
func startSignIn(t *testing.T, url string) (string, map[string]any) {
	t.Helper()
	tok := newToken(t)
	body, _ := json.Marshal(map[string]string{"token_hash": token.Hex(tok), "label": "botpoker on linux/amd64"})
	code, ans := call(t, http.MethodPost, url+"/v1/login", "", body)
	m, _ := ans.(map[string]any)
	if code != http.StatusCreated {
		t.Fatalf("POST /v1/login: %d %v", code, ans)
	}
	return tok, m
}

func poll(t *testing.T, url, code, tok string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url+"/v1/login/"+code, nil)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("poll answered with Cache-Control %q", cc)
	}
	status, ans := call(t, http.MethodGet, url+"/v1/login/"+code, tok, nil)
	m, _ := ans.(map[string]any)
	return status, m
}

// The whole sign-in as botpoker sees it, the web's part done by the
// accounts store as the login pages do (a stand-in for the provider).
func TestSignIn(t *testing.T) {
	t.Parallel()
	url, s, clock := startLoginServer(t)
	tok, ans := startSignIn(t, url)
	code := fmt.Sprint(ans["code"])
	if c, ok := accounts.ParseCode(code); !ok || code != accounts.Show(c) || ans["url"] != "https://league.example/login?code="+code ||
		ans["expires_at"] != clock.Add(accounts.CodeLife).Format(time.RFC3339) {
		t.Fatalf("POST /v1/login: %v", ans)
	}
	if st, m := poll(t, url, code, tok); st != http.StatusOK || m["status"] != "pending" || len(m) != 1 {
		t.Fatalf("poll before the web: %d %v", st, m)
	}
	if st, _ := call(t, http.MethodGet, url+"/v1/me", tok, nil); st != http.StatusUnauthorized {
		t.Fatalf("a pending code's token: %d", st)
	}
	if _, err := s.accounts.SignUp(t.Context(), strings.ToLower(code), accounts.KindCLI, accounts.Identity{Provider: "github", UID: "7"}, "Big Fish", accounts.OpenPass()); err != nil {
		t.Fatal(err)
	}
	if st, m := poll(t, url, code, tok); st != http.StatusOK || m["status"] != "done" || m["coach"] != "Big Fish" {
		t.Fatalf("poll after sign-up: %d %v", st, m)
	}
	if st, ans := call(t, http.MethodGet, url+"/v1/me", tok, nil); st != http.StatusOK || ans.(map[string]any)["coach"] != "Big Fish" {
		t.Fatalf("me: %d %v", st, ans)
	}
	// Signed in, the token publishes.
	if fp := publishAs(t, url, tok, "perch", wasmOf("perch"), nil); fp == "" {
		t.Fatal("no publish")
	}
}

// Only the computer holding the code's token can poll it: another token,
// no token, or a guessed code is 404, the same answer as no such code.
func TestAStolenCodeTellsNothing(t *testing.T) {
	t.Parallel()
	url, s, _ := startLoginServer(t)
	tok, ans := startSignIn(t, url)
	code := fmt.Sprint(ans["code"])
	if _, err := s.accounts.SignUp(t.Context(), code, accounts.KindCLI, accounts.Identity{Provider: "github", UID: "7"}, "Big Fish", accounts.OpenPass()); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ code, tok string }{
		{code, newToken(t)}, {code, ""}, {code, "Bearer"}, {code, tok + "x"}, {"ABCD-EFGH", tok}, {"nope", tok},
	} {
		st, m := poll(t, url, c.code, c.tok)
		if st != http.StatusNotFound || m["status"] != nil || m["coach"] != nil || strings.Contains(fmt.Sprint(m), "Big Fish") {
			t.Errorf("poll %q with token %.12q: %d %v", c.code, c.tok, st, m)
		}
	}
	if st, m := poll(t, url, code, tok); st != http.StatusOK || m["coach"] != "Big Fish" {
		t.Fatalf("its own token: %d %v", st, m)
	}
}

func TestAnExpiredCode(t *testing.T) {
	t.Parallel()
	url, s, clock := startLoginServer(t)
	tok, ans := startSignIn(t, url)
	code := fmt.Sprint(ans["code"])
	*clock = clock.Add(accounts.CodeLife)
	if st, m := poll(t, url, code, tok); st != http.StatusOK || m["status"] != "expired" {
		t.Fatalf("poll at expiry: %d %v", st, m)
	}
	if _, err := s.accounts.SignUp(t.Context(), code, accounts.KindCLI, accounts.Identity{Provider: "github", UID: "7"}, "Big Fish", accounts.OpenPass()); err == nil {
		t.Fatal("an expired code signed up")
	}
}

func TestLoginsTheServerRefuses(t *testing.T) {
	t.Parallel() // its 413 waits out net/http's half-second close of an unread body
	url, _, _ := startLoginServer(t)
	tok := newToken(t)
	for _, body := range []string{
		``, `{}`, `[]`, `{"token_hash":"` + strings.ToUpper(token.Hex(tok)) + `"}`, `{"token_hash":"` + token.Hex(tok)[:62] + `"}`,
		`{"token_hash":"` + strings.Repeat("g", 64) + `"}`, `{"token_hash":"` + token.Hex(tok) + `","label":"a\u0007b"}`,
		`{"token_hash":"` + token.Hex(tok) + `","label":"a\u007fb"}`, `{"token_hash":"` + token.Hex(tok) + `","label":"caf\u00e9"}`,
		`{"token_hash":"` + token.Hex(tok) + `","label":"` + strings.Repeat("x", 101) + `"}`,
		`{"token_hash":"` + token.Hex(tok) + `","label":"x","extra":1}`, `{"token_hash":"` + token.Hex(tok) + `"} {}`,
	} {
		if st, ans := call(t, http.MethodPost, url+"/v1/login", "", []byte(body)); st != http.StatusBadRequest {
			t.Errorf("POST /v1/login %s: %d %v", body, st, ans)
		}
	}
	if st, _ := call(t, http.MethodPost, url+"/v1/login", "", []byte(`{"token_hash":"`+token.Hex(tok)+`","label":"`+strings.Repeat("x", 5000)+`"}`)); st != http.StatusRequestEntityTooLarge {
		t.Errorf("a body over its limit: %d", st)
	}
	body := `{"token_hash":"` + token.Hex(tok) + `","label":"` + strings.Repeat("x", 100) + `"}`
	if st, _ := call(t, http.MethodPost, url+"/v1/login", "", []byte(body)); st != http.StatusCreated {
		t.Errorf("a 100-byte label: %d", st)
	}
}

func TestCoachNames(t *testing.T) {
	t.Parallel()
	url, s, _ := startLoginServer(t)
	_, ans := startSignIn(t, url)
	if _, err := s.accounts.SignUp(t.Context(), fmt.Sprint(ans["code"]), accounts.KindCLI, accounts.Identity{Provider: "google", UID: "9"}, "Big Fish", accounts.OpenPass()); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"Small%20Fish": "", "big_fish": "taken", "BIG%20-%20FISH": "taken", "OBPL%20Team": "reserved",
		"ab": "3 to 24 characters", "fish_": "ends with a letter or digit",
	} {
		st, ans := call(t, http.MethodGet, url+"/v1/coach-names/"+name, "", nil)
		m, _ := ans.(map[string]any)
		if st != http.StatusOK || m["available"] != (want == "") || (want != "" && m["reason"] != want) {
			t.Errorf("%s: %d %v", name, st, m)
		}
	}
}

// namesSeen counts the store's coach-name reads.
type namesSeen struct {
	accounts.Store
	n atomic.Int64
}

func (c *namesSeen) NameAvailable(ctx context.Context, name string) error {
	c.n.Add(1)
	return c.Store.NameAvailable(ctx, name)
}

// Coach-name checks are limited per sender, before the store is read:
// typing five whole names a key at a time stays inside the limit; the
// check after the limit is 429 with Retry-After and reads nothing; other
// senders, and sign-in, are not held; the window's end lets the sender in
// again.
func TestCoachNameChecksAreLimited(t *testing.T) {
	t.Parallel()
	url, s, clock := startLoginServer(t)
	seen := &namesSeen{Store: s.accounts}
	s.accounts = seen
	s.proxied = true // as on Cloud Run: the sender is X-Forwarded-For's last address
	check := func(xff, name string) (int, http.Header, map[string]any) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, url+"/v1/coach-names/"+name, nil)
		req.Header.Set("X-Forwarded-For", xff)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var m map[string]any
		json.NewDecoder(resp.Body).Decode(&m)
		return resp.StatusCode, resp.Header, m
	}
	// The page checks a name of 3 to 24 characters after each keystroke
	// (at most): 22 checks for a whole name. Five such names.
	full := "Abcdefghijklmnopqrstuvwx"
	checks := 0
	for range 5 {
		for n := 3; n <= len(full); n++ {
			if st, _, m := check("203.0.113.7", full[:n]); st != http.StatusOK {
				t.Fatalf("typing, check %d: %d %v", checks+1, st, m)
			}
			checks++
		}
	}
	for ; checks < limits.CoachNameChecks; checks++ {
		if st, _, m := check("192.0.2.1, 203.0.113.7", "Small_Fish"); st != http.StatusOK { // the hops before the last are the client's
			t.Fatalf("check %d: %d %v", checks+1, st, m)
		}
	}
	read := seen.n.Load()
	st, h, m := check("203.0.113.7", "Small_Fish")
	if st != http.StatusTooManyRequests || h.Get("Retry-After") == "" || !strings.Contains(fmt.Sprint(m["error"]), "signing up checks the name") {
		t.Fatalf("past the limit: %d %v %v", st, h, m)
	}
	if seen.n.Load() != read || read != int64(limits.CoachNameChecks) {
		t.Fatalf("store reads: %d before the refused check, %d after; want %d", read, seen.n.Load(), limits.CoachNameChecks)
	}
	if st, _, m := check("198.51.100.9", "Small_Fish"); st != http.StatusOK || m["available"] != true {
		t.Fatalf("another sender: %d %v", st, m)
	}
	if st, _ := call(t, http.MethodPost, url+"/v1/login", "", []byte(`{"token_hash":"`+token.Hex(newToken(t))+`","label":"x"}`)); st != http.StatusCreated {
		t.Fatalf("a sign-in while the names are held: %d", st)
	}
	*clock = clock.Add(limits.CoachNameMinutes*time.Minute - time.Second)
	if st, _, _ := check("203.0.113.7", "Small_Fish"); st != http.StatusTooManyRequests {
		t.Fatalf("a second before the window ends: %d", st)
	}
	*clock = clock.Add(time.Second)
	if st, _, m := check("203.0.113.7", "Small_Fish"); st != http.StatusOK || m["available"] != true {
		t.Fatalf("after the window: %d %v", st, m)
	}
}

// A server that doesn't sign coaches in (no origin) has no sign-in routes.
func TestNoSignInRoutesWithoutAnOrigin(t *testing.T) {
	t.Parallel()
	url, _, _ := startWith(t, "")
	for _, path := range []string{"/v1/login", "/v1/login/ABCD-EFGH", "/v1/coach-names/x"} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			req, _ := http.NewRequest(method, url+path, strings.NewReader("{}"))
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusMethodNotAllowed {
				t.Errorf("%s %s: %d", method, path, resp.StatusCode)
			}
		}
	}
}

// OAuth in the environment: none signs no one in; all of it mounts the
// browser pages and the sign-in routes on the one origin; part of it, or
// a bad origin, is an error at start.
func TestSignInsFromTheEnvironment(t *testing.T) {
	for _, k := range []string{"OBPL_OAUTH_COOKIE_KEY", "OBPL_GITHUB_CLIENT_ID", "OBPL_GITHUB_CLIENT_SECRET", "OBPL_GOOGLE_CLIENT_ID", "OBPL_GOOGLE_CLIENT_SECRET"} {
		t.Setenv(k, "")
	}
	fresh := func() *server {
		s, err := open(t.TempDir(), "")
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if s := fresh(); s.signIns("") != nil || s.web != nil || s.origin != "" {
		t.Fatalf("no OAuth: %v %q", s.web, s.origin)
	}
	// An origin set wrong is an error even with nothing else set.
	if err := fresh().signIns("league.example"); err == nil {
		t.Fatal("a bad origin and no OAuth started")
	}
	t.Setenv("OBPL_GITHUB_CLIENT_ID", "id")
	t.Setenv("OBPL_GITHUB_CLIENT_SECRET", "secret")
	if err := fresh().signIns(""); err == nil {
		t.Fatal("a provider and no origin started")
	}
	for _, bad := range []string{"http://league.example", "https://league.example/", "https://league.example/x", "league.example"} {
		if err := fresh().signIns(bad); err == nil {
			t.Errorf("origin %q started", bad)
		}
	}
	if err := fresh().signIns("https://league.example"); err == nil {
		t.Fatal("no cookie key started")
	}
	t.Setenv("OBPL_OAUTH_COOKIE_KEY", strings.Repeat("A", 43))
	s := fresh()
	if err := s.signIns("https://league.example"); err != nil || s.web == nil || s.origin != "https://league.example" {
		t.Fatalf("all of OAuth: %v %q", err, s.origin)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	_, ans := startSignIn(t, ts.URL)
	if !strings.HasPrefix(fmt.Sprint(ans["url"]), "https://league.example/login?code=") {
		t.Fatalf("POST /v1/login: %v", ans)
	}
	// The page is mounted (it sends a visitor on another host to the
	// origin's).
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := noFollow.Get(ts.URL + "/login?code=" + fmt.Sprint(ans["code"]))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if loc := resp.Header.Get("Location"); resp.StatusCode == http.StatusNotFound || (resp.StatusCode != http.StatusOK && !strings.HasPrefix(loc, "https://league.example/login")) {
		t.Fatalf("the login page: %d %q", resp.StatusCode, loc)
	}
}

// spied is an accounts store that counts the calls made to it.
type spied struct {
	accounts.Store
	calls atomic.Int64
}

func (s *spied) Poll(ctx context.Context, code string, tokenHash [32]byte) (bool, string, error) {
	s.calls.Add(1)
	return s.Store.Poll(ctx, code, tokenHash)
}

// A poll with no credential, or one that isn't a token, is refused
// before the store is asked: it buys no read.
func TestAPollWithoutATokenReadsNothing(t *testing.T) {
	t.Parallel()
	url, s, _ := startLoginServer(t)
	tok, ans := startSignIn(t, url)
	code := fmt.Sprint(ans["code"])
	spy := &spied{Store: s.accounts}
	s.accounts = spy
	for _, bad := range []string{"", "Bearer", "obpl_short", tok + "x", strings.ToUpper(tok)} {
		if st, m := poll(t, url, code, bad); st != http.StatusNotFound || m["status"] != nil {
			t.Errorf("poll with %.14q: %d %v", bad, st, m)
		}
	}
	if n := spy.calls.Load(); n != 0 {
		t.Fatalf("polls without a token made %d store calls", n)
	}
	if st, m := poll(t, url, code, tok); st != http.StatusOK || m["status"] != "pending" || spy.calls.Load() == 0 {
		t.Fatalf("its own token: %d %v, %d calls", st, m, spy.calls.Load())
	}
}
