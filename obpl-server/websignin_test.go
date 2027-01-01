// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/open-bot-poker-league/botpoker/internal/token"
	"github.com/open-bot-poker-league/botpoker/server/accounts"
)

// countingStore counts the account store's reads of sign-in codes.
type countingStore struct {
	accounts.Store
	polls atomic.Int32
}

func (c *countingStore) Poll(ctx context.Context, code string, h [32]byte) (bool, string, error) {
	c.polls.Add(1)
	return c.Store.Poll(ctx, code, h)
}

// One coach through botpoker and the website: one account, two tokens of
// two kinds, and the API takes only botpoker's, from its header only.
func TestTheAPITakesOnlyBotpokerTokens(t *testing.T) {
	t.Parallel()
	url, s, _ := startLoginServer(t)
	ctx := context.Background()
	id := accounts.Identity{Provider: "github", UID: "7"}
	cliTok := newToken(t)
	cc, err := s.accounts.StartLogin(ctx, token.Hash(cliTok), "botpoker on linux/amd64", accounts.KindCLI)
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.accounts.SignUp(ctx, cc.Code, accounts.KindCLI, id, "Big Fish", accounts.OpenPass())
	if err != nil {
		t.Fatal(err)
	}
	// A botpoker token labelled as a browser would be: the label decides
	// nothing.
	labelled := newToken(t)
	lc, _ := s.accounts.StartLogin(ctx, token.Hash(labelled), "web browser", accounts.KindCLI)
	if _, err := s.accounts.SignIn(ctx, lc.Code, accounts.KindCLI, id); err != nil {
		t.Fatal(err)
	}
	web, _ := token.NewWeb()
	wc, _ := s.accounts.StartLogin(ctx, token.Hash(web), "web browser", accounts.KindWeb)
	if got, err := s.accounts.SignIn(ctx, wc.Code, accounts.KindWeb, id); err != nil || got.ID != a.ID {
		t.Fatalf("web sign-in: %v, %v", got, err)
	}
	if got, _, err := s.accounts.AccountForWeb(ctx, token.Hash(web)); err != nil || got.ID != a.ID {
		t.Fatalf("the web token: %v, %v", got, err)
	}

	// A web-kind token in a botpoker token's shape (the server never makes
	// one): the stored kind refuses it too, not only the prefix.
	shaped := newToken(t)
	sc, _ := s.accounts.StartLogin(ctx, token.Hash(shaped), "", accounts.KindWeb)
	if _, err := s.accounts.SignIn(ctx, sc.Code, accounts.KindWeb, id); err != nil {
		t.Fatal(err)
	}

	me := func(bearer, cookie string) int {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, url+"/v1/me", nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		if cookie != "" {
			req.AddCookie(&http.Cookie{Name: "__Host-obpl_session", Value: cookie})
			req.AddCookie(&http.Cookie{Name: "obpl_session", Value: cookie})
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	for name, got := range map[string]int{
		"botpoker token":                me(cliTok, ""),
		"botpoker token, browser label": me(labelled, ""),
		"web token as Bearer":           me(web, ""),
		"web cookie alone":              me("", web),
		"botpoker token as the cookie":  me("", cliTok),
		"web kind in a botpoker shape":  me(shaped, ""),
	} {
		want := http.StatusUnauthorized
		if name == "botpoker token" || name == "botpoker token, browser label" {
			want = http.StatusOK
		}
		if got != want {
			t.Errorf("%s: GET /v1/me %d, want %d", name, got, want)
		}
	}
	// Ending the web session leaves botpoker signed in.
	if err := s.accounts.Logout(ctx, token.Hash(web)); err != nil {
		t.Fatal(err)
	}
	if got := me(cliTok, ""); got != http.StatusOK {
		t.Fatalf("botpoker after the web sign-out: %d", got)
	}
}

// A web code is never polled as a botpoker login: its token can't be a
// Bearer, so the poll is refused before the store is asked.
func TestAWebCodeIsNeverPolled(t *testing.T) {
	t.Parallel()
	url, s, _ := startLoginServer(t)
	counting := &countingStore{Store: s.accounts}
	s.accounts = counting // read per request
	web, _ := token.NewWeb()
	wc, err := s.accounts.StartLogin(context.Background(), token.Hash(web), "web browser", accounts.KindWeb)
	if err != nil {
		t.Fatal(err)
	}
	status, _ := poll(t, url, accounts.Show(wc.Code), web)
	if n := counting.polls.Load(); n != 0 {
		t.Fatalf("a poll with a web token read the store %d times", n)
	}
	// The control: the same store read does happen for a botpoker token.
	poll(t, url, accounts.Show(wc.Code), newToken(t))
	if counting.polls.Load() == 0 {
		t.Fatal("the counter counts nothing")
	}
	if status != http.StatusNotFound {
		t.Fatalf("poll of a web code with its web token: %d, %d store reads", status, counting.polls.Load())
	}
}

// Without sign-in configured there is no website sign-in.
func TestNoSignInWithoutOAuth(t *testing.T) {
	t.Parallel()
	url, _, _ := startLoginServer(t)
	for _, path := range []string{"/signin", "/signin/name"} {
		resp, err := http.Get(url + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s: %d", path, resp.StatusCode)
		}
	}
	resp, err := http.Post(url+"/signin/github", "application/x-www-form-urlencoded", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusSeeOther {
		t.Errorf("POST /signin/github: %d", resp.StatusCode)
	}
}
