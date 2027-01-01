// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/limits"
	"github.com/open-bot-poker-league/botpoker/internal/token"
	"github.com/open-bot-poker-league/botpoker/server/accounts"
	"github.com/open-bot-poker-league/botpoker/server/boards"
	"github.com/open-bot-poker-league/botpoker/server/site"
)

func TestHeaderWidgetData(t *testing.T) {
	t.Parallel()
	l, _, original := boardFixture(t, 0)
	ctx := t.Context()
	score := func(want boards.Score) {
		t.Helper()
		last := l.s.latestSession(ctx, l.ann.ID)
		if last.Score == nil || *last.Score != want || last.Unavailable {
			t.Fatalf("%+v, want %+v", last, want)
		}
	}
	// 400 and -100 chips over 300 hands; first and sixth place.
	score(boards.Score{BB100: 1, FinishPoints: 5.5})
	if _, _, err := l.s.accounts.Retire(ctx, l.ann.ID, original.Challenger); err != nil {
		t.Fatal(err)
	}
	l.clock.add(2 * time.Minute) // past the boards' snapshot
	if last := l.s.latestSession(ctx, l.ann.ID); last.Bot != "ann0" || last.Unavailable {
		t.Fatalf("retired label lost: %+v", last)
	}
	// A defending coach has the session from their own bot's side.
	other, err := l.s.accounts.Account(ctx, token.Hash(l.toks["coach1"]))
	if err != nil {
		t.Fatal(err)
	}
	if last := l.s.latestSession(ctx, other.ID); last.Score == nil || *last.Score != (boards.Score{BB100: 200. * 100 / (300 * limits.BigBlind), FinishPoints: 5}) || last.Bot != "c1" || last.Chair != 1 || last.Session != original.ID || last.Fingerprint != l.fps["c1"] {
		t.Fatalf("defender: %+v", last)
	}
	empty, err := l.s.accounts.Account(ctx, token.Hash(l.toks["coach8"]))
	if err != nil {
		t.Fatal(err)
	}
	if last := l.s.latestSession(ctx, empty.ID); last != (site.HeaderWidget{}) {
		t.Fatalf("empty: %+v", last)
	}

	issue := func(id, fp string, n int) accounts.Session {
		t.Helper()
		now := l.clock.now()
		s := accounts.Session{ID: id, Account: l.ann.ID, Challenger: fp, Defenders: original.Defenders, DefenderAccounts: original.DefenderAccounts, CreatedAt: now, ExpiresAt: now.Add(accounts.SessionLife), State: accounts.SessionOpen, ScoresMissing: true}
		for i := range n {
			s.Tables = append(s.Tables, accounts.Table{N: i + 1, Hands: 100, Status: accounts.TableIssued, Seats: append([]string{fp}, s.Defenders...)})
		}
		if _, err := l.s.accounts.IssueSession(ctx, s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	l.clock.add(time.Second)
	running := issue("running-fixture", l.fps["ann1"], 20)
	for i := range 12 {
		r := accounts.Return{At: l.clock.now(), BodySHA: "test"}
		for j, fp := range running.Tables[i].Seats {
			r.Rows = append(r.Rows, accounts.Row{Fingerprint: fp, Chips: int64(50 - 20*j)})
		}
		if got, err := l.s.accounts.ReturnTable(ctx, running.Account, running.ID, i+1, r); err != nil || got != accounts.Accepted {
			t.Fatalf("return %d: %v %v", i, got, err)
		}
	}
	if last := l.s.latestSession(ctx, l.ann.ID); last.Bot != "ann0" || last.Session != original.ID {
		t.Fatalf("a session under way is shown: %+v", last)
	}
	l.clock.add(accounts.SessionLife + time.Second)
	score(boards.Score{BB100: 0.5, FinishPoints: 10}) // as its page: over the tables returned
	l.clock.add(limits.SessionCooldown + time.Minute)
	newer := issue("zero-fixture", l.fps["ann2"], 1)
	if _, err := l.s.accounts.AbandonSession(ctx, newer.Account, newer.ID); err != nil {
		t.Fatal(err)
	}
	l.clock.add(time.Minute)
	if last := l.s.latestSession(ctx, l.ann.ID); last.Score != nil || last.Unavailable || last.Bot != "ann2" {
		t.Fatalf("newest zero close: %+v", last)
	}
}

// The error and deadline are not empty data. A cold refresh belongs to the
// cache, so the fixture releases it separately from the timed-out page.
type headerRefreshStore struct {
	accounts.Store
	release <-chan struct{}
}

func (s headerRefreshStore) BoardSessions(ctx context.Context) ([]accounts.Session, error) {
	if s.release != nil {
		select {
		case <-s.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return nil, errors.New("fixture store read failed")
}

func TestHeaderScoresUnavailable(t *testing.T) {
	t.Parallel()
	l, _, _ := boardFixture(t, 0)
	store := l.s.accounts
	// Don't edit the server that owns the listener. Use a separate header fixture.
	for _, slow := range []bool{false, true} {
		var release chan struct{}
		ctx := t.Context()
		if slow {
			release = make(chan struct{})
			defer close(release)
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, 50*time.Millisecond)
			defer cancel()
		}
		s := server{accounts: headerRefreshStore{Store: store, release: release}, boardCache: &boards.Cache{}, now: l.clock.now}
		last := s.latestSession(ctx, l.ann.ID)
		if !last.Unavailable || last.Score != nil || slow && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Fatalf("slow %v: %+v ctx %v", slow, last, ctx.Err())
		}
	}
}

// Exercise the actual route and web-cookie reader with one reused client.
func TestHeaderDoesNotReuseAVisitor(t *testing.T) {
	t.Parallel()
	s, err := open(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewUnstartedServer(nil)
	defer ts.Close()
	origin := "http://" + ts.Listener.Addr().String()
	if err := s.signIns(origin); err != nil {
		t.Fatal(err)
	}
	tree := t.TempDir()
	if err := os.MkdirAll(filepath.Join(tree, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, "docs", "overview.md"), []byte("# Test league\n"), 0600); err != nil {
		t.Fatal(err)
	}
	s.site, err = site.New(tree)
	if err != nil {
		t.Fatal(err)
	}
	ts.Config.Handler = s.routes()
	ts.Start()
	names := []string{"Bass Coach", "Perch Coach"}
	credentials := make([]string, len(names))
	for i, name := range names {
		credentials[i], err = token.NewWeb()
		if err != nil {
			t.Fatal(err)
		}
		code, err := s.accounts.StartLogin(t.Context(), token.Hash(credentials[i]), "browser fixture", accounts.KindWeb)
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.accounts.SignUp(t.Context(), code.Code, accounts.KindWeb, accounts.Identity{Provider: "github", UID: name}, name, accounts.OpenPass())
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, pair := range []struct{ name, credential string }{{}, {names[0], credentials[0]}, {names[1], credentials[1]}, {}} {
		for _, path := range []string{"/", "/docs/", "/boards/"} {
			r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			r.Header.Set("If-Modified-Since", "Fri, 01 Jan 2100 00:00:00 GMT")
			r.Header.Set("If-None-Match", "*")
			if pair.credential != "" {
				r.AddCookie(&http.Cookie{Name: "obpl_session", Value: pair.credential})
			}
			resp, err := ts.Client().Do(r)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil || resp.StatusCode != 200 || resp.Header.Get("Cache-Control") != "private, no-store" {
				t.Fatalf("%s %s: %v %v", pair.name, path, resp.Status, err)
			}
			mast := strings.SplitN(string(body), "</header>", 2)[0]
			for _, name := range names {
				if strings.Contains(mast, name) != (name == pair.name) {
					t.Fatalf("%s %q: unexpected header for %q", path, pair.name, name)
				}
			}
		}
	}
}
