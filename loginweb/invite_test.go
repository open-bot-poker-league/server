// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package loginweb

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/token"
	"github.com/open-bot-poker-league/botpoker/server/accounts"
)

// invitedSite is a site where a new account needs an invite, and one's code
// and ID.
func invitedSite(t *testing.T) (s *site, code, id string) {
	t.Helper()
	s = newSite(t)
	s.w.inviteOnly = true
	s.subject.Store("new-coach")
	code, id, err := accounts.NewInvite()
	if err == nil {
		err = s.store.MakeInvites(context.Background(), []string{id}, "a test")
	}
	if err != nil {
		t.Fatal(err)
	}
	return s, code, id
}

func (s *site) invite(id string) accounts.Invite {
	s.t.Helper()
	list, err := s.store.Invites(context.Background())
	if err != nil {
		s.t.Fatal(err)
	}
	for _, i := range list {
		if i.ID == id {
			return i
		}
	}
	s.t.Fatalf("no invite %s", id)
	return accounts.Invite{}
}

// way is one of the two sign-ins, up to the provider's answer and with the
// coach name after it.
type way struct {
	name, namePath string
	arrive         func(t *testing.T, b *browser) answer
}

var ways = []way{
	{"website", "/signin/name", func(t *testing.T, b *browser) answer { return b.callback(b.start()) }},
	{"botpoker", "/login/name", func(t *testing.T, b *browser) answer {
		t.Helper()
		tok, _ := token.New()
		c, err := b.s.store.StartLogin(context.Background(), token.Hash(tok), "botpoker", accounts.KindCLI)
		if err != nil {
			t.Fatal(err)
		}
		a := b.do("POST", "/login/google", b.s.origin, url.Values{"code": {c.Code}})
		u, err := url.Parse(a.header.Get("Location"))
		if a.status != 303 || err != nil {
			t.Fatalf("start: %d %v", a.status, err)
		}
		return b.callback(u.Query().Get("state"))
	}},
}

const (
	uninvited  = "New accounts need an invite"
	inviteGone = "This invite link doesn&#39;t work any more"
)

func wantPage(t *testing.T, what string, got answer, status int, title string) {
	t.Helper()
	if got.status != status || !strings.Contains(got.body, "<h1>"+title+"</h1>") {
		t.Fatalf("%s: %d, want %d with %q:\n%s", what, got.status, status, title, got.body)
	}
}

// With an invite: opened, remembered, asked for on neither way until the
// account is made, and used up by that alone.
func TestSignUpByInvitation(t *testing.T) {
	for _, w := range ways {
		t.Run(w.name, func(t *testing.T) {
			s, code, id := invitedSite(t)
			s.cliAccount("other", "Taken Name")
			b := s.browser()
			for range 2 { // opening it uses nothing up
				got := b.do("GET", "/invite/"+code, "", nil)
				ck := got.set["obpl_invite"]
				if got.status != 303 || got.header.Get("Location") != s.origin+"/signin" || ck == nil || !ck.HttpOnly || ck.SameSite != http.SameSiteLaxMode || ck.Path != "/" || ck.MaxAge != 7*24*3600 {
					t.Fatalf("opening it: %d %v", got.status, got.header)
				}
				if raw, _ := decode.DecodeString(strings.Split(ck.Value, ".")[0]); strings.Contains(string(raw), code) || !strings.Contains(string(raw), id) {
					t.Fatalf("the cookie holds %s", raw)
				}
			}
			wantPage(t, "the sign-in page", b.do("GET", "/signin", "", nil), 200, "You&#39;re invited")
			*s.clock = s.clock.Add(inviteLife - time.Minute)
			got := w.arrive(t, b)
			if got.status != 303 || got.header.Get("Location") != w.namePath {
				t.Fatalf("after the provider: %d %v", got.status, got.header)
			}
			if taken := b.do("POST", w.namePath, s.origin, url.Values{"name": {"taken_name"}}); taken.status != 409 {
				t.Fatalf("a taken name: %d", taken.status)
			}
			if i := s.invite(id); !i.Good() {
				t.Fatalf("used up before the account: %+v", i)
			}
			got = b.do("POST", w.namePath, s.origin, url.Values{"name": {"Ada Bot"}})
			if got.status != 303 {
				t.Fatalf("sign-up: %d %s", got.status, got.body)
			}
			checkCleared(t, got.set["obpl_invite"])
			if i := s.invite(id); i.UsedBy == "" {
				t.Fatalf("the invite after: %+v", i)
			}
			wantPage(t, "its link after", s.browser().do("GET", "/invite/"+code, "", nil), 410, inviteGone)
			// The coach signs in again, on either way, without one.
			for _, again := range ways {
				if got := again.arrive(t, b); got.status != 303 || strings.HasSuffix(got.header.Get("Location"), "/name") {
					t.Errorf("signing in again on the %s's way: %d %v", again.name, got.status, got.header)
				}
			}
			if strings.Contains(s.logs.String(), code) || strings.Contains(s.logs.String(), id) {
				t.Errorf("the log names the invite:\n%s", s.logs)
			}
		})
	}
}

// Without a good invite nobody gets as far as the coach name, on either way,
// and nothing is kept; with an account they do get in.
func TestNoSignUpWithoutAnInvite(t *testing.T) {
	for _, w := range ways {
		t.Run(w.name, func(t *testing.T) {
			s, code, id := invitedSite(t)
			late := s.browser() // opened a good one, which goes before they sign in
			late.do("GET", "/invite/"+code, "", nil)
			old := s.browser() // opened a good one too long ago
			old.do("GET", "/invite/"+code, "", nil)
			forged := s.browser()
			forged.do("GET", "/invite/"+code, "", nil)
			v := forged.cookies["obpl_invite"].Value
			signed, signature, _ := strings.Cut(v, ".")
			other := "A" // what the signature begins with then, another than it has
			if strings.HasPrefix(signature, other) {
				other = "B"
			}
			forged.cookies["obpl_invite"].Value = signed + "." + other + signature[1:]
			if forged.cookies["obpl_invite"].Value == v {
				t.Fatalf("the cookie is as it was: %s", v)
			}

			for _, x := range []struct {
				what string
				b    *browser
			}{{"no link opened", s.browser()}, {"a cookie changed", forged}} {
				got := w.arrive(t, x.b)
				wantPage(t, x.what, got, 403, uninvited)
				if x.b.cookies["obpl_signin"] != nil || x.b.cookies["obpl_login"] != nil || got.set["obpl_session"] != nil {
					t.Errorf("%s: cookies left: %v", x.what, x.b.cookies)
				}
				if got := x.b.do("POST", w.namePath, s.origin, url.Values{"name": {"Ada Bot"}}); got.status != 400 {
					t.Errorf("%s: the name form after: %d", x.what, got.status)
				}
			}
			if _, err := s.store.CancelInvite(context.Background(), id); err != nil {
				t.Fatal(err)
			}
			wantPage(t, "a cancelled one", w.arrive(t, late), 410, inviteGone)
			wantPage(t, "a cancelled one's link", s.browser().do("GET", "/invite/"+code, "", nil), 410, inviteGone)
			*s.clock = s.clock.Add(inviteLife)
			wantPage(t, "one opened a week ago", w.arrive(t, old), 403, uninvited)
			if err := s.store.NameAvailable(context.Background(), "Ada Bot"); err != nil {
				t.Errorf("somebody took the name: %v", err)
			}

			s.cliAccount("new-coach", "Big Fish")
			if got := w.arrive(t, s.browser()); got.status != 303 || strings.HasSuffix(got.header.Get("Location"), "/name") {
				t.Errorf("a coach with an account: %d %v", got.status, got.header)
			}
		})
	}
}

// Two people open one link and both reach the name page: the second to finish
// reads that the invite is gone.
func TestTwoPeopleWithOneLink(t *testing.T) {
	for _, w := range ways {
		t.Run(w.name, func(t *testing.T) {
			s, code, id := invitedSite(t)
			var both []*browser
			for _, who := range []string{"first", "second"} {
				s.subject.Store(who)
				b := s.browser()
				b.do("GET", "/invite/"+code, "", nil)
				if got := w.arrive(t, b); got.header.Get("Location") != w.namePath {
					t.Fatalf("%s: %d %s", who, got.status, got.body)
				}
				both = append(both, b)
			}
			if got := both[1].do("POST", w.namePath, s.origin, url.Values{"name": {"Fast Fish"}}); got.status != 303 {
				t.Fatalf("the first to finish: %d", got.status)
			}
			by := s.invite(id).UsedBy
			wantPage(t, "the other", both[0].do("POST", w.namePath, s.origin, url.Values{"name": {"Slow Fish"}}), 410, inviteGone)
			if again := s.invite(id).UsedBy; by == "" || again != by {
				t.Errorf("used by %q, then %q", by, again)
			}
		})
	}
}

func TestInviteLinksThatAreNone(t *testing.T) {
	s, code, _ := invitedSite(t)
	unknown, _, _ := accounts.NewInvite()
	for _, c := range []string{unknown, strings.ToUpper(code), code + "0", "%3Cscript%3E", "%3Cscript%3E%2F.."} {
		got := s.browser().do("GET", "/invite/"+c, "", nil)
		wantPage(t, c, got, 410, inviteGone)
		if len(got.set) != 0 || strings.Contains(got.body, c) {
			t.Errorf("%s: cookies %v", c, got.set)
		}
	}
	// Another name of the site sends its visitor to the right one first, where
	// the cookie is of use.
	r, _ := http.NewRequest("GET", s.origin+"/invite/"+code, nil)
	r.Host = "www.example.com"
	resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(r)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 303 || resp.Header.Get("Location") != s.origin+"/invite/"+code || len(resp.Cookies()) != 0 {
		t.Errorf("on another host: %d %v", resp.StatusCode, resp.Header)
	}
}

// With sign-up open an invite's link is just a way to the sign-in page, and
// no page speaks of invites.
func TestInvitesWithSignUpOpen(t *testing.T) {
	for _, w := range ways {
		t.Run(w.name, func(t *testing.T) {
			s, code, id := invitedSite(t)
			s.w.inviteOnly = false
			b := s.browser()
			if got := b.do("GET", "/invite/"+code, "", nil); got.status != 303 || got.header.Get("Location") != s.origin+"/signin" || len(got.set) != 0 {
				t.Fatalf("the link: %d %v", got.status, got.header)
			}
			if got := b.do("GET", "/signin", "", nil); strings.Contains(got.body, "invite") {
				t.Errorf("the sign-in page speaks of invites:\n%s", got.body)
			}
			w.arrive(t, b)
			if got := b.do("POST", w.namePath, s.origin, url.Values{"name": {"Ada Bot"}}); got.status != 303 {
				t.Fatalf("sign-up: %d %s", got.status, got.body)
			}
			if i := s.invite(id); !i.Good() {
				t.Errorf("the invite was used: %+v", i)
			}
		})
	}
}

// failing is a store that can't be read for passes.
type failing struct{ *flaky }

func (failing) CheckPass(context.Context, accounts.Pass) error { return errors.New("no store") }

// A store that can't say whether an invite is good is not an answer about the
// invite: try again.
func TestInvitesWhenTheStoreFails(t *testing.T) {
	for _, w := range ways {
		t.Run(w.name, func(t *testing.T) {
			s, code, _ := invitedSite(t)
			b := s.browser()
			b.do("GET", "/invite/"+code, "", nil)
			s.w.backend = failing{s.backend}
			wantPage(t, "the link", b.do("GET", "/invite/"+code, "", nil), 503, "Sign-in unavailable")
			wantPage(t, "the sign-in page", b.do("GET", "/signin", "", nil), 503, "Sign-in unavailable")
			wantPage(t, "after the provider", w.arrive(t, b), 503, "Sign-in unavailable")
			s.w.backend = s.backend
			if got := w.arrive(t, b); got.header.Get("Location") != w.namePath {
				t.Errorf("once it answers: %d %s", got.status, got.body)
			}
		})
	}
}
