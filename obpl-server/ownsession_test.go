// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/open-bot-poker-league/botpoker/internal/sessionid"
	"github.com/open-bot-poker-league/botpoker/internal/testtier"
	"github.com/open-bot-poker-league/botpoker/server/accounts"
	"github.com/open-bot-poker-league/botpoker/server/accounts/firestoretest"
)

// own asks for a session at path as coach, and gives back the answer's
// status, the session, and the answer.
func (l *league) own(t *testing.T, coach, path string) (int, sessionAnswer, map[string]json.RawMessage) {
	t.Helper()
	status, raw := l.do(t, coach, http.MethodGet, "/v1/sessions/"+path, nil)
	var a sessionAnswer
	var all map[string]json.RawMessage
	if json.Unmarshal(raw, &a) != nil || json.Unmarshal(raw, &all) != nil {
		t.Fatalf("%s: %d %s", path, status, raw)
	}
	return status, a, all
}

// A coach's own session, by the id its start key and account make, while it
// is open and however it closed: each table's status, and which upload counted.
func TestOwnSession(t *testing.T) { testOwnSession(t, startLeague) }

// The same with the accounts and sessions in Firestore (its emulator; push
// tier).
func TestOwnSessionOnFirestore(t *testing.T) {
	testtier.Push(t)
	fs, err := firestoretest.URL()
	if err != nil {
		t.Fatal(err)
	}
	if fs == "" {
		t.Skip(firestoretest.Env + " is not set")
	}
	t.Setenv("FIRESTORE_EMULATOR_HOST", strings.TrimPrefix(fs, "http://"))
	testOwnSession(t, func(t *testing.T) *league {
		dir := t.TempDir()
		s, err := open(dir, "")
		if err != nil {
			t.Fatal(err)
		}
		acc, err := accounts.NewFirestore(t.Context(), firestoretest.Project())
		if err != nil {
			t.Fatal(err)
		}
		acc.SetClock(s.clock)
		s.accounts = acc
		signUp(t, s, "ann", testToken)
		ts := httptest.NewServer(s.routes())
		t.Cleanup(ts.Close)
		return newLeague(t, ts.URL, dir, s)
	})
}

func testOwnSession(t *testing.T, start func(*testing.T) *league) {
	for _, how := range []string{accounts.SessionDone, accounts.SessionAbandoned, accounts.SessionExpired} {
		t.Run(how, func(t *testing.T) {
			l := start(t)
			if err := l.s.setSessions(2, 10); err != nil {
				t.Fatal(err)
			}
			key := fpFor("key")
			_, a, _ := l.start(t, "ann", "ann0", key)
			body := encode(t, tableOf(a.Tables[0].Seats, 10, 1))
			sum := sha256.Sum256(body)
			sent := hex.EncodeToString(sum[:])
			l.upload(t, "ann", a.ID, 1, body)
			// Another upload of the table is refused, and changes nothing.
			l.upload(t, "ann", a.ID, 1, encode(t, tableOf(a.Tables[0].Seats, 10, 2)))

			check := func(state, second string) {
				t.Helper()
				status, got, _ := l.own(t, "ann", sessionid.Of(key, l.ann.ID))
				if status != http.StatusOK || got.ID != a.ID || got.State != state || len(got.Bots) != 6 || len(got.Tables) != 2 {
					t.Fatalf("%d %+v, want it %s", status, got, state)
				}
				one, two := got.Tables[0], got.Tables[1]
				if one.Status != accounts.TableReturned || one.BodySHA256 != sent || two.Status != second || two.Seed != a.Tables[1].Seed ||
					(two.BodySHA256 != "") != (second == accounts.TableReturned) {
					t.Fatalf("tables %+v, want the first returned by %s, the second %s", got.Tables, sent, second)
				}
				if got.ClosedAt.IsZero() != (state == accounts.SessionOpen) || state == accounts.SessionExpired && !got.ClosedAt.Equal(a.ExpiresAt) {
					t.Fatalf("%s, closed at %v; it expires at %v", state, got.ClosedAt, a.ExpiresAt)
				}
			}
			check(accounts.SessionOpen, accounts.TableIssued)
			second := accounts.TableMissing
			switch how {
			case accounts.SessionDone:
				l.upload(t, "ann", a.ID, 2, encode(t, tableOf(a.Tables[1].Seats, 10, 3)))
				second = accounts.TableReturned
			case accounts.SessionAbandoned:
				abandon(t, l, a.ID, 1)
			case accounts.SessionExpired:
				l.clock.add(accounts.SessionLife) // and nobody has looked since
			}
			check(how, second)
		})
	}
}

// No answer about a session may come from a cache, a refusal no more than a
// session: how it stands changes.
func TestSessionAnswersArentKept(t *testing.T) {
	t.Parallel()
	l := startLeague(t)
	ask := func(coach, path string, want int) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, l.url+"/v1/sessions/"+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if coach != "" {
			req.Header.Set("Authorization", "Bearer "+l.toks[coach])
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if cc := resp.Header.Get("Cache-Control"); resp.StatusCode != want || cc != "no-store" {
			t.Errorf("%s as %q: %d, Cache-Control %q; want %d, no-store", path, coach, resp.StatusCode, cc, want)
		}
	}
	ask("ann", "current", http.StatusNotFound)
	_, a, _ := l.issue(t, "ann", "ann0")
	ask("ann", "current", http.StatusOK)
	ask("ann", a.ID, http.StatusOK)
	ask("ann", "00000000000000000000000000000000", http.StatusNotFound)
	ask("coach1", a.ID, http.StatusForbidden)
	ask("", "current", http.StatusUnauthorized)
	ask("", a.ID, http.StatusUnauthorized)
}

// What isn't there and what is another coach's are told apart, by marks.
func TestOwnSessionRefusals(t *testing.T) {
	t.Parallel()
	l := startLeague(t)
	_, a, _ := l.issue(t, "ann", "ann0")
	for _, c := range []struct {
		name, coach, path string
		status            int
		mark              string
	}{
		{"no such session", "ann", "00000000000000000000000000000000", http.StatusNotFound, "no_session"},
		{"another coach's", "coach1", a.ID, http.StatusForbidden, "not_yours"},
		{"signed out", "", a.ID, http.StatusUnauthorized, "login"},
	} {
		status, _, all := l.own(t, c.coach, c.path)
		if status != c.status || string(all[c.mark]) != "true" {
			t.Errorf("%s: %d %s, want %d marked %q", c.name, status, all, c.status, c.mark)
		}
		for _, m := range []string{"no_session", "not_yours"} {
			if m != c.mark && all[m] != nil {
				t.Errorf("%s: marked %s", c.name, m)
			}
		}
	}
}
