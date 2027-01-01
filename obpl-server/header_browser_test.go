// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"os"
	"strings"
	"testing"

	"github.com/open-bot-poker-league/botpoker/internal/testtier"
)

func TestWebHeaderInABrowser(t *testing.T) {
	testtier.Release(t)
	bin := os.Getenv(chromeEnv)
	if bin == "" {
		t.Fatalf("set %s to run the web header browser check", chromeEnv)
	}
	c, origin, idp := browserLeague(t, bin)
	// Pre-create a coach through the unchanged CLI flow to keep this test
	// about the header and the web cookie, not a second name-page test.
	const name = "River Coach"
	idp.next("8725")
	signInWith(t, c, origin, "Continue with GitHub", name, true)
	idp.next("8725")
	p := c.newTab(t)
	defer p.close()
	c.must(p.session, "Emulation.setDeviceMetricsOverride", map[string]any{"width": 390, "height": 780, "deviceScaleFactor": 1, "mobile": false}, nil)
	p.navigate(origin + "/")
	p.check("signed-out header fits a phone", p.text(".mast .header-signin") == "Sign in" && p.eval(`document.documentElement.scrollWidth === document.documentElement.clientWidth && document.querySelector('.mast').getBoundingClientRect().bottom <= document.querySelector('.site-nav').getBoundingClientRect().top`) == true)
	p.eval(`document.querySelector('.header-signin').click()`)
	p.check("header link reaches web sign-in", p.waitFor(origin+"/signin"))
	p.eval(`[...document.querySelectorAll('button')].find(b => b.textContent === 'Continue with GitHub').click()`)
	p.check("returns to the signed-in home", p.waitFor(origin+"/") && p.text(".header-account summary") == name && strings.Count(p.text(".mast"), "Run a league session to get a score") == 1)
	for _, width := range []int{320, 390, 1440} {
		c.must(p.session, "Emulation.setDeviceMetricsOverride", map[string]any{"width": width, "height": 780, "deviceScaleFactor": 1, "mobile": false}, nil)
		p.check("signed-in header fits", p.eval(`document.documentElement.scrollWidth === document.documentElement.clientWidth && document.querySelector('.mast').getBoundingClientRect().bottom <= document.querySelector('.site-nav').getBoundingClientRect().top`) == true)
	}
	c.must(p.session, "Emulation.setDeviceMetricsOverride", map[string]any{"width": 390, "height": 780, "deviceScaleFactor": 1, "mobile": false}, nil)
	p.navigate(origin + "/docs/")
	p.check("header persists on another page without a page script", p.text(".header-account summary") == name && p.eval(`document.scripts.length === 0`) == true)
	p.eval(`document.querySelector('.header-account summary').focus()`)
	for _, kind := range []string{"keyDown", "keyUp"} {
		c.must(p.session, "Input.dispatchKeyEvent", map[string]any{"type": kind, "key": " ", "code": "Space", "windowsVirtualKeyCode": 32}, nil)
	}
	p.check("keyboard opens the menu with one item", p.eval(`document.querySelector('.header-account').open && document.querySelectorAll('.header-account form button').length === 1`) == true)
	p.eval(`document.querySelector('.header-account form button').click()`)
	p.check("browser POST signs out and lands home", p.waitFor(origin+"/") && p.text(".mast .header-signin") == "Sign in" && p.eval(`!document.querySelector('.header-account')`) == true)
	p.navigate(origin + "/docs/")
	p.check("another page stays signed out", p.text(".mast .header-signin") == "Sign in")
}
