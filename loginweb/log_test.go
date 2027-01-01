// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package loginweb

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/open-bot-poker-league/botpoker/internal/token"
	"github.com/open-bot-poker-league/botpoker/server/accounts"
)

// Every sign-in, sign-up and sign-out is one line naming the account and
// provider, every refusal one line with a constant reason, and no line
// holds a token, a cookie, a sign-in code, the provider's code or state,
// the provider's subject or a name the coach typed.
func TestTheLogNamesEventsAndHoldsNoSecrets(t *testing.T) {
	s := newSite(t)
	var secrets []string
	keep := func(v ...string) { secrets = append(secrets, v...) }
	cookies := func(a answer) {
		for _, c := range a.set {
			if c.Value != "" {
				keep(c.Value)
			}
		}
	}
	taken, _ := s.cliAccount("someone-elses-subject", "Taken Fish")
	_ = taken

	// Web sign-up, a taken name first.
	s.subject.Store("web-subject-0001")
	keep("web-subject-0001", "fake-code", "Taken Fish", "Ada Bot Typed")
	b := s.browser()
	state := b.start()
	keep(state, b.ticket("oauth").Code, b.ticket("oauth").Token, b.cookies["obpl_signin"].Value)
	cookies(b.callback(state))
	if got := b.do("POST", "/signin/name", s.origin, url.Values{"name": {"Taken Fish"}}); got.status != 409 {
		t.Fatalf("taken name: %d", got.status)
	}
	got := b.do("POST", "/signin/name", s.origin, url.Values{"name": {"Ada Bot Typed"}})
	cookies(got)
	ada, err := s.signedIn(got.set["obpl_session"].Value)
	if err != nil {
		t.Fatal(err)
	}
	// Sign-out, then a returning sign-in over a planted old session.
	if got := b.do("POST", "/signout", s.origin, nil); got.status != 303 {
		t.Fatalf("sign-out: %d", got.status)
	}
	old, _ := token.NewWeb()
	keep(old)
	b.cookies["obpl_session"] = &http.Cookie{Name: "obpl_session", Value: old}
	state = b.start()
	keep(state)
	cookies(b.callback(state))
	// A refusal and a store failure.
	if got := b.do("POST", "/signout", "https://evil.example", nil); got.status != 403 {
		t.Fatalf("foreign sign-out: %d", got.status)
	}
	s.backend.mu.Lock()
	s.backend.logout = errors.New("store down")
	s.backend.mu.Unlock()
	if got := b.do("POST", "/signout", s.origin, nil); got.status != 503 {
		t.Fatalf("failing sign-out: %d", got.status)
	}
	// botpoker's sign-in, a new coach.
	cliTok, _ := token.New()
	c, err := s.store.StartLogin(context.Background(), token.Hash(cliTok), "botpoker", accounts.KindCLI)
	if err != nil {
		t.Fatal(err)
	}
	s.subject.Store("cli-subject-0002")
	keep(cliTok, c.Code, accounts.Show(c.Code), "cli-subject-0002", "Cli Coach Typed")
	cb := s.browser()
	a := cb.do("POST", "/login/google", s.origin, url.Values{"code": {accounts.Show(c.Code)}})
	u, _ := url.Parse(a.header.Get("Location"))
	keep(u.Query().Get("state"))
	cookies(a)
	cookies(cb.do("GET", "/login/google/callback?"+url.Values{"state": {u.Query().Get("state")}, "code": {"fake-code"}}.Encode(), "", nil))
	if got := cb.do("POST", "/login/name", s.origin, url.Values{"name": {"Cli Coach Typed"}}); got.status != 303 {
		t.Fatalf("cli claim: %d %s", got.status, got.body)
	}
	cli, err := s.store.Account(context.Background(), token.Hash(cliTok))
	if err != nil {
		t.Fatal(err)
	}
	// botpoker's sign-in again, the same coach returning.
	againTok, _ := token.New()
	c2, err := s.store.StartLogin(context.Background(), token.Hash(againTok), "botpoker", accounts.KindCLI)
	if err != nil {
		t.Fatal(err)
	}
	keep(againTok, c2.Code, accounts.Show(c2.Code))
	rb := s.browser()
	a = rb.do("POST", "/login/google", s.origin, url.Values{"code": {accounts.Show(c2.Code)}})
	u, _ = url.Parse(a.header.Get("Location"))
	keep(u.Query().Get("state"))
	cookies(a)
	back := rb.do("GET", "/login/google/callback?"+url.Values{"state": {u.Query().Get("state")}, "code": {"fake-code"}}.Encode(), "", nil)
	if back.status != 303 || back.header.Get("Location") != "/login/done" {
		t.Fatalf("returning cli sign-in: %d %s", back.status, back.body)
	}
	cookies(back)

	logs := s.logs.String()
	for _, v := range secrets {
		if len(v) >= 6 && strings.Contains(logs, v) {
			t.Errorf("the log holds %q", v)
		}
	}
	var events []string
	for _, l := range strings.Split(strings.TrimSpace(logs), "\n") {
		var line map[string]any
		if err := json.Unmarshal([]byte(l), &line); err != nil {
			t.Fatalf("not a JSON line: %q", l)
		}
		e, _ := line["event"].(string)
		switch e {
		case "refused":
			e += " " + line["reason"].(string)
		case "sign_up", "web_login", "login":
			e += " " + line["account"].(string) + " " + line["provider"].(string)
		}
		events = append(events, e)
	}
	want := []string{
		"refused coach name not available",
		"sign_up " + ada.ID + " google",
		"web_logout",
		"web_login " + ada.ID + " google", // over a planted old session: ended quietly
		"refused sign-in form from another origin",
		"failed",
		"sign_up " + cli.ID + " google",
		"login " + cli.ID + " google",
	}
	if strings.Join(events, "\n") != strings.Join(want, "\n") {
		t.Fatalf("events:\n%s\nwant:\n%s\nlog:\n%s", strings.Join(events, "\n"), strings.Join(want, "\n"), logs)
	}
}
