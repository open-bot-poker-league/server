// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package accounts

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	tokens "github.com/open-bot-poker-league/botpoker/internal/token"
)

// works says whether token signs a request in to a's account.
func works(s Store, token string, a Account) bool {
	got, err := s.Account(ctx, tokens.Hash(token))
	if tokens.ValidWeb(token) {
		got, _, err = s.AccountForWeb(ctx, tokens.Hash(token))
	}
	return err == nil && got.ID == a.ID
}

// ended fails the test unless each of the tokens is no account's.
func ended(t *testing.T, s Store, list ...string) {
	t.Helper()
	for i, token := range list {
		if _, err := s.Account(ctx, tokens.Hash(token)); !errors.Is(err, ErrNoToken) {
			t.Errorf("sign-in %d in botpoker: %v", i, err)
		}
		if _, _, err := s.AccountForWeb(ctx, tokens.Hash(token)); !errors.Is(err, ErrNoToken) {
			t.Errorf("sign-in %d on the website: %v", i, err)
		}
	}
}

// signIn is one more botpoker sign-in of id's account.
func signIn(t *testing.T, s Store, id Identity) string {
	t.Helper()
	token, code := login(t, s)
	if _, err := s.SignIn(ctx, code, KindCLI, id); err != nil {
		t.Fatal(err)
	}
	return token
}

// besidesTokens is a dump of the store without its tokens.
func besidesTokens(t *testing.T, dump string) string {
	t.Helper()
	var file map[string]json.RawMessage
	if json.Unmarshal([]byte(dump), &file) == nil && file["tokens"] != nil {
		delete(file, "tokens")
		b, err := json.Marshal(file)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	return strings.Join(slices.DeleteFunc(strings.Split(dump, "\n"), func(l string) bool { return strings.Contains(l, "/tokens/") }), "\n")
}

// Every sign-in of the one account ends, of both kinds and of an older
// server's records; the other account's work on, and nothing else changes.
func TestEndSignIns(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		if _, err := e.EndSignIns(ctx, "0123456789abcdef"); !errors.Is(err, ErrAccountNotFound) {
			t.Errorf("an unknown account: %v", err)
		}
		a, first := signUp(t, e, gh, "Big Fish")
		other, otherCLI := signUp(t, e, Identity{"google", "2002"}, "Small Fish")
		if _, _, err := e.Publish(ctx, a.ID, testBot("fp01")); err != nil {
			t.Fatal(err)
		}
		signInWeb := func(id Identity) string {
			token, code := webLogin(t, e)
			if _, err := e.SignIn(ctx, code, KindWeb, id); err != nil {
				t.Fatal(err)
			}
			return token
		}
		old, _ := tokens.New()
		e.plant(t, tokens.Hash(old), a.ID, "")
		mine := []string{first, signIn(t, e, gh), old, signInWeb(gh), signInWeb(gh)}
		theirs := []string{otherCLI, signInWeb(Identity{"google", "2002"})}
		for i, token := range mine {
			if !works(e, token, a) {
				t.Fatalf("sign-in %d doesn't work before", i)
			}
		}
		before := besidesTokens(t, e.dump(t))

		if got, err := e.EndSignIns(ctx, a.ID); err != nil || got != (SignIns{Botpoker: 3, Website: 2}) {
			t.Fatalf("ended %+v, %v", got, err)
		}
		ended(t, e, mine...)
		for i, token := range theirs {
			if !works(e, token, other) {
				t.Errorf("the other account's sign-in %d has ended", i)
			}
		}
		if after := besidesTokens(t, e.dump(t)); after != before {
			t.Errorf("something besides the tokens changed:\n%s\nwas\n%s", after, before)
		}
		if got, err := e.EndSignIns(ctx, a.ID); err != nil || got != (SignIns{}) {
			t.Errorf("again: %+v, %v", got, err)
		}
		if again := signIn(t, e, gh); !works(e, again, a) {
			t.Error("the coach can't sign in again")
		}
	})
}

// Sign-ins in use while they are ended, each use one that is noted, don't
// come back.
func TestEndSignInsWhileInUse(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		a, first := signUp(t, e, gh, "Big Fish")
		for range 5 {
			mine := []string{first, signIn(t, e, gh)}
			web, code := webLogin(t, e)
			if _, err := e.SignIn(ctx, code, KindWeb, gh); err != nil {
				t.Fatal(err)
			}
			mine = append(mine, web)
			e.clock.add(25 * time.Hour)
			var wg sync.WaitGroup
			for _, token := range mine {
				for range 4 {
					wg.Go(func() { works(e, token, a) })
				}
			}
			wg.Go(func() {
				if _, err := e.EndSignIns(ctx, a.ID); err != nil {
					t.Error(err)
				}
			})
			wg.Wait()
			ended(t, e, mine...)
			first = signIn(t, e, gh)
		}
	})
}

// A use read before the sign-ins ended, and noted after, brings neither
// kind back.
func TestFirestoreAUseIsNotNotedAfterEndSignIns(t *testing.T) {
	for _, kind := range []Kind{KindCLI, KindWeb} {
		t.Run(string(kind), func(t *testing.T) {
			f := &fault{match: `"updateMask"`} // only the note has a mask
			s, direct := faulty(t, f)
			c := &clock{t: time.Date(2027, 1, 4, 12, 0, 0, 0, time.UTC)}
			s.now, direct.now = c.now, c.now
			a, token := signUp(t, direct, gh, "Big Fish")
			if kind == KindWeb {
				var code string
				token, code = webLogin(t, direct)
				if _, err := direct.SignIn(ctx, code, KindWeb, gh); err != nil {
					t.Fatal(err)
				}
			}
			f.before = func() {
				if _, err := direct.EndSignIns(ctx, a.ID); err != nil {
					t.Error(err)
				}
			}
			c.add(25 * time.Hour)
			if !works(s, token, a) || !f.fired.Load() {
				t.Fatalf("the use under way (fault fired %v)", f.fired.Load())
			}
			ended(t, direct, token)
		})
	}
}

// A sign-in completed after the account's tokens were read is ended too,
// and a delete whose answer was lost counts its tokens once.
func TestFirestoreASignInWhileSignInsEnd(t *testing.T) {
	f := &fault{match: `"delete"`}
	s, direct := faulty(t, f)
	a, first := signUp(t, direct, gh, "Big Fish")
	var late string
	f.before = func() { late = signIn(t, direct, gh) }
	if got, err := s.EndSignIns(ctx, a.ID); err != nil || got != (SignIns{Botpoker: 2}) || !f.fired.Load() {
		t.Fatalf("ended %+v, %v (fault fired %v)", got, err, f.fired.Load())
	}
	ended(t, direct, first, late)
}
