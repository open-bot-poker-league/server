// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package accounts

import (
	"errors"
	"slices"
	"testing"

	tokens "github.com/open-bot-poker-league/botpoker/internal/token"
)

// issueWith is an operator-issued account of provider ("qa" or "team")
// and its first token.
func issueWith(t *testing.T, s Store, provider, coach string) (Account, [32]byte) {
	t.Helper()
	tok, err := tokens.New()
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.Issue(ctx, Identity{provider, provider + "-" + coach}, coach, tokens.Hash(tok), "first")
	if err != nil {
		t.Fatal(err)
	}
	return a, tokens.Hash(tok)
}

// newHash is a fresh token's hash.
func newHash(t *testing.T) [32]byte {
	t.Helper()
	tok, err := tokens.New()
	if err != nil {
		t.Fatal(err)
	}
	return tokens.Hash(tok)
}

// accountState is what IssueToken must leave alone: the account as read,
// and its bots.
func accountState(t *testing.T, s Store, id string) (Account, []Bot) {
	t.Helper()
	a, err := s.AccountByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	bots, err := s.Bots(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return a, bots
}

// A new token for an operator-issued account: the new token and every
// token it had name the account, and the account, its bots and its name
// are as they were. With the first token ended (as botpoker logout does),
// the new one still works.
func TestIssueToken(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		for _, provider := range []string{"qa", "team"} {
			coach := map[string]string{"qa": "QA Pike", "team": "OBPL Team"}[provider]
			a, first := issueWith(t, e, provider, coach)
			if _, _, err := e.Publish(ctx, a.ID, testBot("fp-"+provider)); err != nil {
				t.Fatal(err)
			}
			second := newHash(t)
			if _, err := e.IssueToken(ctx, a.ID, second, "second"); err != nil {
				t.Fatal(err)
			}
			beforeA, beforeBots := accountState(t, e, a.ID)
			third := newHash(t)
			got, err := e.IssueToken(ctx, a.ID, third, "third")
			if err != nil || got.ID != a.ID || got.Coach != coach || got.Provider != provider {
				t.Fatalf("%s: IssueToken: %+v, %v", provider, got, err)
			}
			for _, h := range [][32]byte{first, second, third} {
				if b, err := e.Account(ctx, h); err != nil || b.ID != a.ID {
					t.Fatalf("%s: a token after: %+v, %v", provider, b, err)
				}
			}
			afterA, afterBots := accountState(t, e, a.ID)
			if afterA != beforeA || !slices.Equal(afterBots, beforeBots) || len(afterBots) != 1 {
				t.Fatalf("%s: changed:\n%+v %+v\n%+v %+v", provider, beforeA, beforeBots, afterA, afterBots)
			}
			if err := e.NameAvailable(ctx, coach); err == nil {
				t.Fatalf("%s: the name is free", provider)
			}
			if err := e.Logout(ctx, first); err != nil {
				t.Fatal(err)
			}
			if b, err := e.Account(ctx, third); err != nil || b.ID != a.ID {
				t.Fatalf("%s: the new token after the first ended: %+v, %v", provider, b, err)
			}
		}
	})
}

// A GitHub or Google account, an unknown ID and a hash already a token's
// are refused, and write nothing.
func TestIssueTokenRefused(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		gha, _ := signUp(t, e, gh, "Big Fish")
		goa, _ := signUp(t, e, Identity{"google", "2002"}, "Eel Lady")
		qa, first := issueWith(t, e, "qa", "QA Pike")
		for _, c := range []struct {
			name, id string
			hash     [32]byte
			want     error
		}{
			{"github", gha.ID, newHash(t), ErrNotIssued},
			{"google", goa.ID, newHash(t), ErrNotIssued},
			{"unknown", "0123456789abcdef", newHash(t), ErrAccountNotFound},
			{"empty", "", newHash(t), ErrAccountNotFound},
			{"taken", qa.ID, first, ErrTokenTaken},
		} {
			before, beforeBots := accountState(t, e, qa.ID)
			if _, err := e.IssueToken(ctx, c.id, c.hash, "refused"); !errors.Is(err, c.want) {
				t.Fatalf("%s: %v, want %v", c.name, err, c.want)
			}
			if c.name != "taken" {
				if _, err := e.Account(ctx, c.hash); !errors.Is(err, ErrNoToken) {
					t.Fatalf("%s: the refused token works: %v", c.name, err)
				}
			}
			if a, err := e.Account(ctx, first); err != nil || a.ID != qa.ID {
				t.Fatalf("%s: the QA token after: %+v %v", c.name, a, err)
			}
			if after, afterBots := accountState(t, e, qa.ID); after != before || !slices.Equal(afterBots, beforeBots) {
				t.Fatalf("%s: the QA account changed", c.name)
			}
		}
	})
}

// A commit whose answer is lost: the next try finds its own token and is
// done.
func TestFirestoreIssueTokenWhoseAnswerIsLost(t *testing.T) {
	f := &fault{match: "lost-answer"}
	s, direct := faulty(t, f)
	a, first := issueWith(t, direct, "qa", "QA Pike")
	h := newHash(t)
	if got, err := s.IssueToken(ctx, a.ID, h, "lost-answer"); err != nil || got.ID != a.ID || !f.fired.Load() {
		t.Fatalf("IssueToken: %+v, %v (fault fired %v)", got, err, f.fired.Load())
	}
	for _, t2 := range [][32]byte{first, h} {
		if b, err := direct.Account(ctx, t2); err != nil || b.ID != a.ID {
			t.Fatalf("a token after: %+v, %v", b, err)
		}
	}
}
