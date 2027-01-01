// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/open-bot-poker-league/botpoker/internal/testtier"
)

// The Feedback page's form sends in a real browser, signed out and
// signed in: Chrome applies the page's form-action and referrer policy,
// which decide whether the POST is made and whether it carries the
// Origin the server checks.
func TestFeedbackInABrowser(t *testing.T) {
	testtier.Release(t)
	bin := os.Getenv(chromeEnv)
	if bin == "" {
		t.Fatalf("set %s to run the feedback browser check", chromeEnv)
	}
	c, origin, idp := browserLeague(t, bin)
	const name = "Pike Coach"
	idp.next("8731")
	signInWith(t, c, origin, "Continue with GitHub", name, true)
	p := c.newTab(t)
	defer p.close()
	c.must(p.session, "Emulation.setDeviceMetricsOverride", map[string]any{"width": 390, "height": 780, "deviceScaleFactor": 1, "mobile": false}, nil)
	send := func(what, text, reply, refused string) {
		p.navigate(origin + "/")
		p.eval(`[...document.querySelectorAll('.mast a')].find(a => a.textContent === 'Feedback').click()`)
		p.check(what+": the header button opens the page", p.waitFor(origin+"/feedback"))
		layout := p.eval(`(() => {
			const e = document.querySelector('#contact-reply');
			const box = e.getBoundingClientRect();
			const label = e.labels[0].textContent;
			const hint = document.querySelector('#contact-reply-hint').textContent;
			const width = document.documentElement.scrollWidth;
			return innerWidth === 390 && width <= innerWidth && box.width > 0 &&
				box.left >= 0 && box.right <= innerWidth && !e.required &&
				label === 'How can we reach you? (optional)' && hint === 'Email, Discord, or whatever you like'
				? true : {viewport: innerWidth, width, left: box.left, right: box.right, required: e.required, label, hint};
		})()`)
		if layout != true {
			t.Fatalf("%s: form does not fit or match the phone layout: %+v", what, layout)
		}
		set := func(id, value string) {
			p.eval(`document.getElementById(` + strconv.Quote(id) + `).value = ` + strconv.Quote(value))
		}
		set("feedback-text", text)
		if refused != "" {
			set("contact-reply", refused)
			// Distinguish the completed refusal navigation from the page before submit.
			p.eval(`history.replaceState(null, '', '/feedback?before=1')`)
			p.eval(`document.querySelector('.feedback-send').click()`)
			p.check("refusal keeps both fields", p.waitFor(origin+"/feedback") &&
				strings.Contains(p.text(".feedback-error"), "over the limit") &&
				p.eval(`document.querySelector('#feedback-text').value === `+strconv.Quote(text)) == true &&
				p.eval(`document.querySelector('#contact-reply').value === `+strconv.Quote(refused)) == true,
				"log.error (network): Failed to load resource: the server responded with a status of 400 (Bad Request) <"+origin+"/feedback>")
		}
		set("contact-reply", reply)
		p.eval(`document.querySelector('.feedback-send').click()`)
		p.check(what+": the form sends and comes back thanked", p.waitFor(origin+"/feedback?sent=1") && p.text(".feedback-sent") == "Thanks: your message reached the league's operators.")
	}
	send("signed out", "from a visitor", "", "")
	idp.next("8731")
	p.navigate(origin + "/signin")
	p.eval(`[...document.querySelectorAll('button')].find(b => b.textContent === 'Continue with GitHub').click()`)
	p.check("signs in on the web", p.waitFor(origin+"/") && p.text(".header-account summary") == name)
	send("signed in", "\nfrom a coach", `Pike "Discord" <reply>`, strings.Repeat("é", 101))
	p.check("signed in: the page says the coach", p.text(".feedback-who") != "" && p.eval(`document.querySelector('.feedback-who').textContent.includes('It goes with your coach name, `+name+`')`) == true)
}
