// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/testtier"
	"github.com/open-bot-poker-league/botpoker/internal/token"
)

// The sign-in pages link to the Terms, Privacy and License: they fit, wide and on a
// phone, and a click opens each in a new tab, while the page it was on
// keeps what was typed.
func TestLegalLinksInABrowser(t *testing.T) {
	testtier.Release(t)
	bin := os.Getenv(chromeEnv)
	if bin == "" {
		t.Fatalf("set %s to run the legal links' browser check", chromeEnv)
	}
	c, origin, idp := browserLeague(t, bin)
	idp.next("5150")
	tok, err := token.New()
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]string{"token_hash": token.Hex(tok), "label": "browser check"})
	st, ans := call(t, http.MethodPost, origin+"/v1/login", "", body)
	started, _ := ans.(map[string]any)
	link, _ := started["url"].(string)
	if st != http.StatusCreated || link == "" {
		t.Fatalf("POST /v1/login: %d %v", st, ans)
	}
	p := c.newTab(t)
	defer p.close()
	look := func(page string) {
		t.Helper()
		for _, width := range []int{1300, 390, 320} {
			c.must(p.session, "Emulation.setDeviceMetricsOverride", map[string]any{"width": width, "height": 780, "deviceScaleFactor": 1, "mobile": false}, nil)
			p.check(fmt.Sprintf("%s at %d px", page, width), p.eval(`(() => {
				const main = document.querySelector('main').getBoundingClientRect();
				const links = [...document.querySelectorAll('.legal a')].map(a => a.getBoundingClientRect());
				return document.documentElement.scrollWidth === document.documentElement.clientWidth && links.length === 3 &&
					links.every(r => r.height >= 44 && r.left >= main.left && r.right <= main.right && r.bottom <= main.bottom) &&
					links.slice(1).every((r, i) => r.top === links[i].top && links[i].right <= r.left);
			})()`) == true)
		}
	}
	p.navigate(link)
	look("botpoker's sign-in")
	p.navigate(origin + "/signin")
	look("the site's sign-in")
	p.eval(`[...document.querySelectorAll('button')].find(b => b.textContent === 'Continue with GitHub').click()`)
	p.check("to the name page", p.waitFor(origin+"/signin/name"))
	p.typeName("River Coach")
	p.check("a free name", p.availability() == "Available")
	look("the name page")
	for i, doc := range []string{"/docs/terms.md", "/docs/privacy.md", "/docs/license.md"} {
		at, _ := p.eval(fmt.Sprintf(`(() => { const r = document.querySelectorAll('.legal a')[%d].getBoundingClientRect(); return [r.x + r.width / 2, r.y + r.height / 2] })()`, i)).([]any)
		if len(at) != 2 {
			t.Fatalf("%s: no link", doc)
		}
		for _, kind := range []string{"mousePressed", "mouseReleased"} {
			c.must(p.session, "Input.dispatchMouseEvent", map[string]any{"type": kind, "x": at[0], "y": at[1], "button": "left", "clickCount": 1}, nil)
		}
		p.check(doc+" in a new tab", p.opened(origin+doc) && p.eval("location.pathname") == "/signin/name" &&
			p.eval("document.querySelector('#coach-name').value") == "River Coach")
	}
	p.eval(`[...document.querySelectorAll('button')].find(b => b.textContent === 'Finish signing in').click()`)
	p.check("the sign-in still finishes", p.waitFor(origin+"/"))
}

// opened says whether another tab of p's browser context is at href within
// 10 s, and closes it.
func (p *tab) opened(href string) bool {
	p.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		var all struct {
			Targets []struct {
				ID      string `json:"targetId"`
				URL     string `json:"url"`
				Context string `json:"browserContextId"`
			} `json:"targetInfos"`
		}
		p.c.must("", "Target.getTargets", nil, &all)
		for _, x := range all.Targets {
			if x.Context == p.context && x.ID != p.target && x.URL == href {
				p.c.must("", "Target.closeTarget", map[string]any{"targetId": x.ID}, nil)
				return true
			}
		}
	}
	return false
}
