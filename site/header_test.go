// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package site

import (
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/open-bot-poker-league/botpoker/internal/ranking"
	"github.com/open-bot-poker-league/botpoker/server/boards"
)

func TestPersonalHTML(t *testing.T) {
	s, err := New(publicTree(t))
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	header := func(w http.ResponseWriter, r *http.Request) Header {
		calls++
		h := Header{SignIn: "/signin"}
		if c, err := r.Cookie("visitor"); err == nil {
			h.Coach = c.Value
		}
		return h
	}
	const csp = "default-src 'none'; style-src 'self'; img-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
	for _, p := range []struct {
		path   string
		script string
	}{{"/", "/getting-started.js"}, {"/how-to-play/", "/getting-started.js"}, {"/docs/", ""}, {"/docs/training.md", ""}, {"/overview", "/getting-started.js"}, {"/boards/", "/boards.js"}} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			for _, who := range []string{"", "LampPike", "PurpleEel", ""} {
				r := httptest.NewRequest(method, p.path, nil)
				r.Header.Set("If-Modified-Since", "Fri, 01 Jan 2100 00:00:00 GMT")
				r.Header.Set("If-None-Match", "*")
				if who != "" {
					r.AddCookie(&http.Cookie{Name: "visitor", Value: who})
				}
				w := httptest.NewRecorder()
				if p.path == "/boards/" {
					s.ServeBoard(w, r, ranking.View{}, nil, nil, "", header)
				} else {
					s.ServeWithHeader(w, r, header)
				}
				h := w.Header()
				if w.Code != 200 || h.Get("Cache-Control") != "private, no-store" || h.Get("ETag") != "" || h.Get("Last-Modified") != "" {
					t.Fatalf("%s %s %q: %d %v", method, p.path, who, w.Code, h)
				}
				policy, referrer := csp, "no-referrer"
				if p.script != "" {
					policy += "; script-src 'self'"
				}
				if who != "" {
					policy = strings.Replace(policy, "form-action 'none'", "form-action 'self'", 1)
					referrer = "same-origin"
				}
				if h.Get("Content-Security-Policy") != policy || h.Get("Referrer-Policy") != referrer {
					t.Fatalf("%s %q: %v", p.path, who, h)
				}
				if method == http.MethodHead {
					if w.Body.Len() != 0 || h.Get("Content-Length") == "" {
						t.Fatalf("HEAD: %v %q", h, w.Body.String())
					}
					continue
				}
				body := w.Body.String()
				mast := strings.SplitN(body, "</header>", 2)[0]
				if !strings.Contains(mast, `>OBPL <span class="brand-beta">BETA</span></a>`) || strings.Contains(mast, `class="site-nav"`) {
					t.Fatalf("missing mast above nav: %s", mast)
				}
				for _, name := range []string{"LampPike", "PurpleEel"} {
					if strings.Contains(mast, name) != (who == name) {
						t.Fatalf("cross-visitor header: %q %s", who, mast)
					}
				}
				if strings.Contains(mast, `method="post" action="/signout"`) != (who != "") || strings.Contains(mast, `href="/signin"`) != (who == "") {
					t.Fatalf("wrong actions: %s", mast)
				}
			}
		}
	}
	before := calls
	for _, path := range []string{AllDocs, "/style.css", "/boards.js", "/getting-started.js", "/o13.svg", "/favicon.svg"} {
		plain := httptest.NewRecorder()
		s.ServeHTTP(plain, httptest.NewRequest("GET", path, nil))
		if plain.Code != 200 || plain.Header().Get("Last-Modified") == "" {
			t.Fatalf("%s lost validators: %v", path, plain.Header())
		}
		r := httptest.NewRequest("GET", path, nil)
		r.AddCookie(&http.Cookie{Name: "visitor", Value: "LampPike"})
		r.Header.Set("If-Modified-Since", plain.Header().Get("Last-Modified"))
		w := httptest.NewRecorder()
		s.ServeWithHeader(w, r, header)
		if w.Code != 304 || w.Header().Get("Cache-Control") == "private, no-store" || w.Header().Get("Set-Cookie") != "" {
			t.Fatalf("%s conditional asset: %d %v", path, w.Code, w.Header())
		}
	}
	if calls != before {
		t.Fatal("an asset resolved a visitor")
	}
}

func TestHeaderWidgetMarkup(t *testing.T) {
	for _, c := range []struct {
		h     Header
		want  []string
		empty int
	}{
		{Header{Unavailable: true}, []string{"Scores unavailable"}, 0},
		{Header{Coach: "Juno"}, []string{"Juno", `href="/sessions"`, `href="/bots"`}, 1},
		{Header{Coach: "Juno", Latest: HeaderWidget{Session: "abc", Chair: 2, Bot: "Copperfin", Fingerprint: "f00", Score: &boards.Score{BB100: 24.6, FinishPoints: 5.30}}}, []string{"+24.6", "5.30", "Copperfin", `href="/bots/f00"`, `href="/sessions/abc?bot=2"`}, 0},
		{Header{Coach: "Juno", Latest: HeaderWidget{Session: "abc", Bot: "Copperfin"}}, []string{"Copperfin", "No table came in"}, 0},
		{Header{Coach: "Juno", Latest: HeaderWidget{Unavailable: true}}, []string{"Scores unavailable"}, 0},
	} {
		t.Run(fmt.Sprint(c.want), func(t *testing.T) {
			w := httptest.NewRecorder()
			(&Site{}).servePage(w, httptest.NewRequest("GET", "/", nil), pageData{}, func(http.ResponseWriter, *http.Request) Header { return c.h })
			mast := html.UnescapeString(strings.SplitN(w.Body.String(), "</header>", 2)[0])
			for _, want := range c.want {
				if !strings.Contains(mast, want) {
					t.Errorf("missing %q: %s", want, mast)
				}
			}
			if strings.Count(mast, "Run a league session to get a score") != c.empty {
				t.Fatalf("wrong empty copy: %s", mast)
			}
		})
	}
}
