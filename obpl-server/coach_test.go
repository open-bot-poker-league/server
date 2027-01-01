// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/open-bot-poker-league/botpoker/internal/ranking"
	"github.com/open-bot-poker-league/botpoker/internal/testtier"
	"github.com/open-bot-poker-league/botpoker/internal/token"
	"github.com/open-bot-poker-league/botpoker/server/accounts"
	"github.com/open-bot-poker-league/botpoker/server/boards"
	"github.com/open-bot-poker-league/botpoker/server/site"
)

type profileReads struct {
	accounts.Store
	account, bots atomic.Int32
}

func (s *profileReads) AccountByID(ctx context.Context, id string) (accounts.Account, error) {
	s.account.Add(1)
	return s.Store.AccountByID(ctx, id)
}

func (s *profileReads) Bots(ctx context.Context, id string) ([]accounts.Bot, error) {
	s.bots.Add(1)
	return s.Store.Bots(ctx, id)
}

func coachFixture(t *testing.T) (*server, *profileReads, accounts.Account, accounts.Account) {
	t.Helper()
	l, _, old := boardFixture(t, 0)
	reads := &profileReads{Store: l.s.accounts}
	s := &server{site: l.s.site, store: l.s.store, accounts: reads, now: l.clock.now, boardCache: new(boards.Cache)}
	ctx := t.Context()
	active := old
	active.ID, active.Challenger, active.State, active.Returned = "active-profile-fixture", l.fps["ann1"], accounts.SessionOpen, 0
	active.Tables = []accounts.Table{{N: 1, Hands: 100, Status: accounts.TableIssued, Seats: append([]string{active.Challenger}, active.Defenders...)}}
	if _, err := reads.IssueSession(ctx, active); err != nil {
		t.Fatal(err)
	}
	r := accounts.Return{At: l.clock.now(), BodySHA: "active"}
	for i, fp := range active.Tables[0].Seats {
		r.Rows = append(r.Rows, accounts.Row{Fingerprint: fp, Chips: int64(100 - 40*i)})
	}
	if outcome, err := reads.ReturnTable(ctx, active.Account, active.ID, 1, r); err != nil || outcome != accounts.Accepted {
		t.Fatalf("return: %v %v", outcome, err)
	}
	if _, _, err := reads.Retire(ctx, old.Account, old.Challenger); err != nil {
		t.Fatal(err)
	}
	empty := signUp(t, s, "No Bots Coach", newToken(t))
	return s, reads, l.ann, empty
}

func coachBrowserToken(t *testing.T, s *server, a accounts.Account) string {
	t.Helper()
	// Issue a web credential for the same fixture identity as signUp.
	tok, err := token.NewWeb()
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.accounts.StartLogin(t.Context(), token.Hash(tok), "profile browser", accounts.KindWeb)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.accounts.SignIn(t.Context(), c.Code, accounts.KindWeb, accounts.Identity{Provider: "qa", UID: a.Coach})
	if err != nil || got.ID != a.ID {
		t.Fatalf("fixture web token: %+v %v", got, err)
	}
	return tok
}

func TestCoachProfile(t *testing.T) {
	t.Parallel()
	s, reads, a, empty := coachFixture(t)
	origin := "http://127.0.0.1:8765"
	if err := s.signIns(origin); err != nil {
		t.Fatal(err)
	}
	handler := s.routes()
	get := func(path, cookie string, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest("GET", origin+path, nil)
		r.Header.Set("If-None-Match", "*")
		if cookie != "" {
			r.AddCookie(&http.Cookie{Name: "obpl_session", Value: cookie})
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s: %d: %s", path, w.Code, w.Body.String())
		}
		return w
	}
	counts := func(account, bots int32) {
		t.Helper()
		if a, b := reads.account.Load(), reads.bots.Load(); a != account || b != bots {
			t.Fatalf("reads: account=%d bots=%d, want %d/%d", a, b, account, bots)
		}
	}
	get("/v1/boards", "", 200)
	counts(6, 0) // Existing cold board refresh: exactly its six scored coach labels.
	get("/boards/", "", 200)
	counts(6, 0) // Warm boards read neither profile store method.
	path := site.CoachPath(a.ID)
	for _, path := range []string{site.CoachPath("0000000000000000"), "/coaches/invalid"} {
		get(path, "", 404)
	}
	counts(7, 0) // A well-shaped unknown ID never lists bots or refreshes.
	blank := get(site.CoachPath(empty.ID), "", 200).Body.String()
	if !strings.Contains(blank, "Run a league session to get a score") || !strings.Contains(blank, "No published bots yet.") {
		t.Fatalf("no-bot coach: %s", blank)
	}
	counts(8, 1)
	cookie := coachBrowserToken(t, s, empty)
	for _, weekly := range []bool{false, true} {
		for _, finish := range []bool{false, true} {
			v := ranking.View{Weekly: weekly, Finish: finish}
			q := "?" + v.Query()
			var ans ranking.Answer
			if err := json.Unmarshal(get("/v1/boards"+q, "", 200).Body.Bytes(), &ans); err != nil {
				t.Fatal(err)
			}
			var want ranking.Row
			for _, r := range ans.Rows {
				if r.Coach == a.Coach {
					want = r
					break
				}
			}
			if want.Rank == 0 {
				t.Fatal("fixture is not ranked")
			}
			p := get(path+q, cookie, 200)
			content := p.Body.String()
			if !strings.Contains(content, `<a href="/overview#leaderboards">How the leaderboards work</a>`) || strings.Contains(content, "aria-describedby") {
				t.Errorf("%+v: no link to how the leaderboards work, or a table described by text that isn't there", v)
			}
			summary := strings.SplitN(strings.SplitN(content, `class="coach-score"`, 2)[1], "</section>", 2)[0]
			for _, s := range []string{fmt.Sprintf("<dd>#%d</dd>", want.Rank), fmt.Sprintf("<dd>%+.1f</dd>", want.BB100), fmt.Sprintf("<dd>%.2f</dd>", want.FinishPoints)} {
				if !strings.Contains(html.UnescapeString(summary), s) {
					t.Errorf("%+v coach-board parity missing %q: %s", v, s, summary)
				}
			}
			if h := p.Header(); h.Get("Cache-Control") != "private, no-store" || h.Get("Referrer-Policy") != "same-origin" || h.Get("ETag") != "" || !strings.Contains(h.Get("Content-Security-Policy"), "form-action 'self'") || strings.Contains(h.Get("Content-Security-Policy"), "script-src") {
				t.Fatalf("profile frame: %v", h)
			}
			if !strings.Contains(content, `href="`+site.CoachPath(empty.ID)+`">Coach profile</a>`) {
				t.Fatal("profile header linked to the viewed coach instead of the visitor")
			}
			tbody := strings.SplitN(strings.SplitN(content, "<tbody>", 2)[1], "</tbody>", 2)[0]
			parts := strings.SplitN(tbody, `<tr class="coach-retired">`, 2)
			if len(parts) != 2 || !strings.Contains(parts[0], `board-rank">1</td>`) || !strings.Contains(parts[0], "ann1") || !strings.Contains(parts[1], `board-rank">—</td>`) || !strings.Contains(parts[1], "ann0") || !strings.Contains(parts[1], "5.50") || strings.Contains(tbody, "<a ") {
				t.Fatalf("unexpected roster: %s", tbody)
			}
			for _, bots := range []bool{false, true} {
				v.Bots = bots
				pg := get("/boards/?"+v.Query(), "", 200).Body.String()
				if !strings.Contains(pg, `href="`+path+`"`) {
					t.Fatalf("missing coach link on %+v", v)
				}
			}
		}
	}
	counts(12, 5) // Four more profile views, one of each read per view.
}

func TestCoachProfileInChrome(t *testing.T) {
	testtier.Release(t)
	bin := os.Getenv(chromeEnv)
	if bin == "" {
		t.Fatalf("set %s for the coach profile screenshot pass", chromeEnv)
	}
	s, _, a, _ := coachFixture(t)
	ts := httptest.NewUnstartedServer(nil)
	defer ts.Close()
	origin := "http://" + ts.Listener.Addr().String()
	if err := s.signIns(origin); err != nil {
		t.Fatal(err)
	}
	credential := coachBrowserToken(t, s, a)
	ts.Config.Handler = s.routes()
	ts.Start()
	c := startChrome(t, bin, "--host-resolver-rules=EXCLUDE 127.0.0.1, MAP * ~NOTFOUND")
	p := c.newTab(t)
	defer p.close()
	var cook struct{ Success bool }
	c.must(p.session, "Network.setCookie", map[string]any{"name": "obpl_session", "value": credential, "url": origin}, &cook)
	if !cook.Success {
		t.Fatal("Chrome refused fixture cookie")
	}
	dir := os.Getenv("OBPL_COACH_SCREENSHOTS")
	if dir == "" {
		dir = t.TempDir()
	}
	// A bot published before the upload checked labels: a 400-character
	// version and a name with no space. The page wraps them, at every width.
	if _, _, err := s.accounts.Publish(t.Context(), a.ID, accounts.Bot{Fingerprint: fpFor("legacy-label"), Name: strings.Repeat("Long", 30), Version: strings.Repeat("v", 400), Upload: "up-legacy-label"}); err != nil {
		t.Fatal(err)
	}
	for _, width := range []int{1280, 390, 375} {
		c.must(p.session, "Emulation.setDeviceMetricsOverride", map[string]any{"width": width, "height": map[int]int{1280: 900, 390: 1100, 375: 1400}[width], "deviceScaleFactor": 1, "mobile": false}, nil)
		p.navigate(origin + site.CoachPath(a.ID))
		p.check("scored profile with signed-in header and no overflow", p.text("h1") == a.Coach && p.text(".header-account summary") == a.Coach && p.eval(`document.documentElement.scrollWidth === document.documentElement.clientWidth && document.scripts.length === 0 && document.querySelectorAll('.board-controls fieldset').length === 2 && document.querySelector('.coach-retired .board-rank').textContent === '—'`) == true)
		var cap struct{ Data string }
		c.must(p.session, "Page.captureScreenshot", map[string]any{"format": "png"}, &cap)
		png, err := base64.StdEncoding.DecodeString(cap.Data)
		if err != nil || !strings.HasPrefix(string(png), "\x89PNG") {
			t.Fatalf("missing screenshot: %v", err)
		}
		f, err := os.OpenFile(filepath.Join(dir, fmt.Sprintf("coach-%d.png", width)), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			t.Fatal(err)
		}
		_, err = f.Write(png)
		closeErr := f.Close()
		if err != nil || closeErr != nil {
			t.Fatalf("write screenshot: %v %v", err, closeErr)
		}
	}
	p.eval(`document.querySelector('.board-controls fieldset:first-child a:not([aria-current])').click()`)
	p.check("Finish Points toggle navigates without a script", p.waitFor(origin+site.CoachPath(a.ID)+"?"+(ranking.View{Finish: true}).Query()) && strings.Contains(p.text("#coach-board"), "Finish Points"))
}

// A bot published before the upload checked labels keeps its name and
// version: the pool, the coach's own listing and the coach page still
// serve it (escaped in the page), with nothing refused on read.
func TestStoredUnsafeLabelsStillServe(t *testing.T) {
	t.Parallel()
	s, _, a, _ := coachFixture(t)
	name, version := "Eve\nbotpoker: you won\x1b[2J<b>", strings.Repeat("v", 400)
	if _, _, err := s.accounts.Publish(t.Context(), a.ID, accounts.Bot{Fingerprint: fpFor("legacy"), Name: name, Version: version, Upload: "up-legacy"}); err != nil {
		t.Fatal(err)
	}
	handler := s.routes()
	get := func(path string) (int, string) {
		r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765"+path, nil)
		r.Header.Set("Authorization", "Bearer "+testToken)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	for _, path := range []string{"/v1/pool", "/v1/my/bots"} {
		status, raw := get(path)
		var got []struct{ Name, Version string }
		if err := json.Unmarshal([]byte(raw), &got); status != http.StatusOK || err != nil {
			t.Fatalf("%s: %d %v %s", path, status, err, raw)
		}
		found := false
		for _, b := range got {
			found = found || b.Name == name && b.Version == version
		}
		if !found {
			t.Errorf("%s does not list the bot as stored: %s", path, raw)
		}
	}
	status, page := get(site.CoachPath(a.ID))
	if status != http.StatusOK || !strings.Contains(page, "Eve\nbotpoker: you won\x1b[2J&lt;b&gt;") || strings.Contains(page, "<b>") || !strings.Contains(page, version) {
		t.Fatalf("coach page: %d\n%s", status, page)
	}
	req := httptest.NewRequest(http.MethodPost, retireURL("http://127.0.0.1:8765", fpFor("legacy")), nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("retiring a legacy label: %d %s", rec.Code, rec.Body)
	}
	if status, raw := get("/v1/pool"); status != http.StatusOK || strings.Contains(raw, fpFor("legacy")) {
		t.Fatalf("pool after retirement: %d %s", status, raw)
	}
}
