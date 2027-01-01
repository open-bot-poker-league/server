// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"fmt"
	"os"
	"testing"

	"github.com/open-bot-poker-league/botpoker/internal/ranking"
	"github.com/open-bot-poker-league/botpoker/internal/testtier"
)

func TestBoardsInABrowser(t *testing.T) {
	testtier.Release(t)
	bin := os.Getenv(chromeEnv)
	if bin == "" {
		t.Fatalf("set %s to run the boards browser check", chromeEnv)
	}
	_, origin, _ := boardFixture(t, 0)
	url := origin + "/boards/"
	c := startChrome(t, bin, "--host-resolver-rules=EXCLUDE 127.0.0.1, MAP * ~NOTFOUND")
	p := c.newTab(t)
	defer p.close()
	for _, width := range []int{1440, 390, 320} {
		c.must(p.session, "Emulation.setDeviceMetricsOverride", map[string]any{"width": width, "height": 800, "deviceScaleFactor": 1, "mobile": false}, nil)
		for i := 0; i < 8; i++ {
			v := ranking.View{Bots: i&1 != 0, Finish: i&2 != 0, Weekly: i&4 != 0}
			p.navigate(url + "?" + v.Query())
			metric := "bb/100"
			if v.Finish {
				metric = "Finish Points"
			}
			check := `(() => {
                const table = document.querySelector('table');
                // The widest Missing a row can show here: 999 of 9999 tables.
                for (const row of table.tBodies[0].rows) row.lastElementChild.textContent = '999 of 9999';
                const cols = [...table.querySelectorAll('thead th')].filter(th => th.getClientRects().length).map(th => th.innerText.trim().replace(/\s+/g,' '));
                return document.documentElement.scrollWidth === document.documentElement.clientWidth &&
                    table.getBoundingClientRect().right <= document.documentElement.clientWidth &&
                    cols.includes('bb/100') && cols.includes('Finish Points') && cols.includes('Missing') &&
                    document.querySelectorAll('.board-segment [aria-current]').length === 3 &&
                    table.tBodies[0].rows.length === 6;
            })()`
			good := p.eval(check) == true && p.text("[aria-sort]") == metric
			if !good {
				t.Log(p.eval(`JSON.stringify({width:innerWidth,scroll:document.documentElement.scrollWidth,right:document.querySelector('table').getBoundingClientRect().right,headers:[...document.querySelectorAll('thead th')].map(x=>[x.innerText,x.getClientRects().length]),sort:document.querySelector('[aria-sort]').innerText})`))
			}
			p.check(fmt.Sprintf("view %d at %d px", i, width), good)
		}
	}
	saved := ranking.View{Bots: true, Weekly: true, Finish: true}
	c.must(p.session, "Page.navigate", map[string]any{"url": url}, nil)
	p.check("bare boards link restores last view", p.waitFor(url+"?"+saved.Query()))
	p.navigate(url + "?who=coach")
	p.check("explicit view wins", p.text("#view-title") == "Coaches · bb/100 · last 25 sessions")
	p.eval(`document.querySelectorAll('.board-segment')[1].lastElementChild.focus()`)
	for _, kind := range []string{"rawKeyDown", "keyUp"} {
		c.must(p.session, "Input.dispatchKeyEvent", map[string]any{"type": kind, "key": "Enter", "code": "Enter", "windowsVirtualKeyCode": 13}, nil)
	}
	target := ranking.View{Finish: true}
	p.check("keyboard changes sort and leaves the other axes alone", p.waitFor(url+"?"+target.Query()) && p.text("[aria-sort]") == "Finish Points")
	c.must(p.session, "Emulation.setScriptExecutionDisabled", map[string]any{"value": true}, nil)
	p.navigate(url + "?" + saved.Query())
	p.check("explicit board renders without site script", p.text("#view-title") == "Bots · Finish Points · last 7 days")
}
