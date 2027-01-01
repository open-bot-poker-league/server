// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package accounts

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	tokens "github.com/open-bot-poker-league/botpoker/internal/token"
)

// botCoaches is the coach name on each of the account's bots, active and
// retired.
func botCoaches(t *testing.T, e *env, account string) map[string]string {
	t.Helper()
	return botCoachesOf(t, e, account)
}

// A rename gives the account, its token, every bot of its (retired ones
// too) and the pool the new name; the old name is free for anyone, the
// new one for no one else.
func TestRename(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		a, token := signUp(t, e, gh, "Big Fish")
		other, _ := signUp(t, e, Identity{"github", "2002"}, "Small Fry")
		for _, fp := range []string{"fp01", "fp02", "fp03"} {
			if _, _, err := e.Publish(ctx, a.ID, testBot(fp)); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := e.Publish(ctx, other.ID, testBot("fp09")); err != nil {
			t.Fatal(err)
		}
		if _, _, err := e.Retire(ctx, a.ID, "fp02"); err != nil {
			t.Fatal(err)
		}
		got, err := e.Rename(ctx, a.ID, "Ann Smith")
		if err != nil || got.ID != a.ID || got.Coach != "Ann Smith" || got.Provider != a.Provider || !got.CreatedAt.Equal(a.CreatedAt) || got.ActiveBots != 2 {
			t.Fatalf("rename: %+v, %v", got, err)
		}
		if byID, err := e.AccountByID(ctx, a.ID); err != nil || byID != got {
			t.Fatalf("by id: %+v, %v; want %+v", byID, err, got)
		}
		if byToken, err := e.Account(ctx, tokens.Hash(token)); err != nil || byToken != got {
			t.Fatalf("by token: %+v, %v", byToken, err)
		}
		if c := botCoaches(t, e, a.ID); len(c) != 3 || c["fp01"] != "Ann Smith" || c["fp02"] != "Ann Smith" || c["fp03"] != "Ann Smith" {
			t.Fatalf("bots: %v", c)
		}
		pool, err := e.Pool(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range pool {
			if want := map[string]string{a.ID: "Ann Smith", other.ID: "Small Fry"}[b.Account]; b.Coach != want {
				t.Fatalf("pool bot %s by %q, want %q", b.Fingerprint, b.Coach, want)
			}
		}
		for name, want := range map[string]error{"Big Fish": nil, "big_fish": nil, "Ann Smith": &NameError{"taken"}, "ann-SMITH": &NameError{"taken"}} {
			if err := e.NameAvailable(ctx, name); fmt.Sprint(err) != fmt.Sprint(want) {
				t.Fatalf("name %q: %v, want %v", name, err, want)
			}
		}
		// The old name is anyone's now; the new one no one else's.
		if b, _ := signUp(t, e, Identity{"google", "3003"}, "Big Fish"); b.Coach != "Big Fish" {
			t.Fatalf("old name: %+v", b)
		}
		_, code := login(t, e)
		var ne *NameError
		if _, err := e.SignUp(ctx, code, KindCLI, Identity{"google", "4004"}, "ann smith", OpenPass()); !errors.As(err, &ne) || ne.Reason != "taken" {
			t.Fatalf("sign-up of the new name: %v", err)
		}
		// Another spelling of its own name: only the spelling changes.
		if got, err := e.Rename(ctx, a.ID, "ANN_smith"); err != nil || got.Coach != "ANN_smith" {
			t.Fatalf("respell: %+v, %v", got, err)
		}
		if c := botCoaches(t, e, a.ID); c["fp02"] != "ANN_smith" {
			t.Fatalf("bots after a respelling: %v", c)
		}
		if err := e.NameAvailable(ctx, "Ann Smith"); fmt.Sprint(err) != fmt.Sprint(&NameError{"taken"}) {
			t.Fatalf("the respelt name: %v", err)
		}
		if got, err := e.Rename(ctx, other.ID, "Small Fry"); err != nil || got.Coach != "Small Fry" {
			t.Fatalf("rename to its own name: %+v, %v", got, err)
		}
	})
}

// A name a sign-up couldn't take is refused, and a refused rename, of a
// missing account or the team's too, writes nothing.
func TestRenameRefused(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		a, _ := signUp(t, e, gh, "Big Fish")
		signUp(t, e, Identity{"github", "2002"}, "Small Fry")
		if _, _, err := e.Publish(ctx, a.ID, testBot("fp01")); err != nil {
			t.Fatal(err)
		}
		tok, _ := tokens.New()
		team, err := e.Issue(ctx, Identity{"team", "obpl-team"}, "OBPL Team", tokens.Hash(tok), "test")
		if err != nil {
			t.Fatal(err)
		}
		before := e.dump(t)
		for _, c := range []struct {
			id, name, want string
		}{
			{a.ID, "small_fry", "taken"},
			{a.ID, "Admin", "reserved"},
			{a.ID, "OBPL Team", "reserved"},
			{a.ID, "Ab", "3 to 24 characters"},
			{a.ID, "9 Lives", "starts with a letter"},
			{a.ID, "Big Fish!", "letters, digits, spaces, - and _ only"},
			{team.ID, "Team Two", "the team account keeps its name"},
			{"0000000000000000", "Nobody Here", "no such account"},
		} {
			_, err := e.Rename(ctx, c.id, c.name)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("rename %s to %q: %v, want %q", c.id, c.name, err, c.want)
			}
			var ne *NameError
			if isName := errors.As(err, &ne); isName != (c.id == a.ID) {
				t.Fatalf("rename %s to %q: %T", c.id, c.name, err)
			}
		}
		if !errors.Is(func() error { _, err := e.Rename(ctx, team.ID, "Team Two"); return err }(), ErrTeamName) {
			t.Fatal("team: not ErrTeamName")
		}
		if !errors.Is(func() error { _, err := e.Rename(ctx, "0000000000000000", "Nobody Here"); return err }(), ErrAccountNotFound) {
			t.Fatal("missing: not ErrAccountNotFound")
		}
		if after := e.dump(t); after != before {
			t.Fatalf("a refused rename wrote:\n%s\nwant\n%s", after, before)
		}
	})
}

// Renames and publishes at once: every bot ends with the name its account
// ends with, and of the names tried only that one is held.
func TestRenamesAndPublishesAtOnce(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		a, _ := signUp(t, e, gh, "Big Fish")
		names := []string{"Name Zero", "Name One", "Name Two", "Name Three"}
		var wg sync.WaitGroup
		for i, name := range names {
			wg.Add(2)
			go func() {
				defer wg.Done()
				if _, err := e.Rename(ctx, a.ID, name); err != nil {
					t.Error(err)
				}
			}()
			go func() {
				defer wg.Done()
				if _, _, err := e.Publish(ctx, a.ID, testBot(fmt.Sprintf("fp%02d", i))); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		now, err := e.AccountByID(ctx, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		c := botCoaches(t, e, a.ID)
		if len(c) != len(names) {
			t.Fatalf("bots: %v", c)
		}
		for fp, coach := range c {
			if coach != now.Coach {
				t.Fatalf("bot %s by %q, the account is %q", fp, coach, now.Coach)
			}
		}
		for _, name := range append(names, "Big Fish") {
			err := e.NameAvailable(ctx, name)
			if held := err != nil; held != (name == now.Coach) {
				t.Fatalf("name %q: %v (account named %q)", name, err, now.Coach)
			}
		}
	})
}

// nameOwner is the account coach_names holds key for ("" for none).
func nameOwner(t *testing.T, f *Firestore, key string) string {
	t.Helper()
	d, err := f.get(ctx, "coach_names/"+key)
	if err != nil {
		t.Fatal(err)
	}
	if d == nil {
		return ""
	}
	return d.str("account_id")
}

// renamed checks that a's account, name keys and bots all say coach, and
// that old's key is free.
func renamed(t *testing.T, f *Firestore, a Account, coach, oldKey string, fps ...string) {
	t.Helper()
	got, err := f.AccountByID(ctx, a.ID)
	key, _ := Normalize(coach)
	if err != nil || got.Coach != coach || nameOwner(t, f, key) != a.ID || nameOwner(t, f, oldKey) != "" {
		t.Fatalf("account %+v, %v; %s held by %q, %s by %q", got, err, key, nameOwner(t, f, key), oldKey, nameOwner(t, f, oldKey))
	}
	bots, err := f.Bots(ctx, a.ID)
	if err != nil || len(bots) != len(fps) {
		t.Fatalf("bots %+v, %v; want %v", bots, err, fps)
	}
	for _, b := range bots {
		if b.Coach != coach {
			t.Fatalf("bot %s by %q, want %q", b.Fingerprint, b.Coach, coach)
		}
	}
}

func TestFirestoreRenameWhoseAnswerIsLost(t *testing.T) {
	f := &fault{match: "Ann Smith"}
	s, direct := faulty(t, f)
	a, _ := signUp(t, direct, gh, "Big Fish")
	if _, _, err := direct.Publish(ctx, a.ID, testBot("fp01")); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Rename(ctx, a.ID, "Ann Smith"); err != nil || got.Coach != "Ann Smith" || !f.fired.Load() {
		t.Fatalf("rename: %+v, %v (fault fired %v)", got, err, f.fired.Load())
	}
	renamed(t, direct, a, "Ann Smith", "big-fish", "fp01")
}

// A bot published between the rename's reads and its commit: the commit
// fails on the account's version, and the next try names that bot too.
func TestFirestorePublishInsideARename(t *testing.T) {
	var a Account
	f := &fault{match: "Ann Smith"}
	s, direct := faulty(t, f)
	f.before = func() {
		if _, _, err := direct.Publish(ctx, a.ID, testBot("fp02")); err != nil {
			t.Error(err)
		}
	}
	a, _ = signUp(t, direct, gh, "Big Fish")
	if _, _, err := direct.Publish(ctx, a.ID, testBot("fp01")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Rename(ctx, a.ID, "Ann Smith"); err != nil || !f.fired.Load() {
		t.Fatalf("rename: %v (fault fired %v)", err, f.fired.Load())
	}
	renamed(t, direct, a, "Ann Smith", "big-fish", "fp01", "fp02")
}

// A rename between a publish's reads and its commit: the publish fails on
// the account's version, and the next try files the bot under the new name.
func TestFirestoreRenameInsideAPublish(t *testing.T) {
	var a Account
	f := &fault{match: "share-fp02"}
	s, direct := faulty(t, f)
	f.before = func() {
		if _, err := direct.Rename(ctx, a.ID, "Ann Smith"); err != nil {
			t.Error(err)
		}
	}
	a, _ = signUp(t, direct, gh, "Big Fish")
	if _, _, err := direct.Publish(ctx, a.ID, testBot("fp01")); err != nil {
		t.Fatal(err)
	}
	if b, _, err := s.Publish(ctx, a.ID, testBot("fp02")); err != nil || b.Coach != "Ann Smith" || !f.fired.Load() {
		t.Fatalf("publish: %+v, %v (fault fired %v)", b, err, f.fired.Load())
	}
	renamed(t, direct, a, "Ann Smith", "big-fish", "fp01", "fp02")
}

// A sign-up that takes the new name between the rename's reads and its
// commit: the rename is refused and changes nothing.
func TestFirestoreSignUpTakesTheNameInsideARename(t *testing.T) {
	f := &fault{match: "Ann Smith"}
	s, direct := faulty(t, f)
	var won Account
	f.before = func() {
		_, code := login(t, direct)
		var err error
		if won, err = direct.SignUp(ctx, code, KindCLI, Identity{"google", "3003"}, "ann smith", OpenPass()); err != nil {
			t.Error(err)
		}
	}
	a, _ := signUp(t, direct, gh, "Big Fish")
	if _, _, err := direct.Publish(ctx, a.ID, testBot("fp01")); err != nil {
		t.Fatal(err)
	}
	var ne *NameError
	if _, err := s.Rename(ctx, a.ID, "Ann Smith"); !errors.As(err, &ne) || ne.Reason != "taken" || !f.fired.Load() {
		t.Fatalf("rename: %v (fault fired %v)", err, f.fired.Load())
	}
	if nameOwner(t, direct, "ann-smith") != won.ID {
		t.Fatal("the sign-up lost its name")
	}
	got, err := direct.AccountByID(ctx, a.ID)
	if err != nil || got.Coach != "Big Fish" || nameOwner(t, direct, "big-fish") != a.ID {
		t.Fatalf("account after: %+v, %v", got, err)
	}
	if c := botCoachesOf(t, direct, a.ID); c["fp01"] != "Big Fish" {
		t.Fatalf("bots after: %v", c)
	}
}

// botCoachesOf is botCoaches for any store.
func botCoachesOf(t *testing.T, s Store, account string) map[string]string {
	t.Helper()
	bots, err := s.Bots(ctx, account)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, b := range bots {
		out[b.Fingerprint] = b.Coach
	}
	return out
}
