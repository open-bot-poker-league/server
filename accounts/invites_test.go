// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package accounts

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	tokens "github.com/open-bot-poker-league/botpoker/internal/token"
)

// makeInvites makes n invites and gives back their codes and IDs.
func makeInvites(t *testing.T, s Store, n int, note string) (codes, ids []string) {
	t.Helper()
	for range n {
		code, id, err := NewInvite()
		if err != nil {
			t.Fatal(err)
		}
		codes, ids = append(codes, code), append(ids, id)
	}
	if err := s.MakeInvites(ctx, ids, note); err != nil {
		t.Fatal(err)
	}
	return codes, ids
}

// inviteIn is the invite with ID id as s lists it.
func inviteIn(t *testing.T, s Store, id string) Invite {
	t.Helper()
	list, err := s.Invites(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range list {
		if i.ID == id {
			return i
		}
	}
	t.Fatalf("invite %s is not listed", id)
	return Invite{}
}

func TestInviteCodes(t *testing.T) {
	code, id, err := NewInvite()
	if err != nil || len(code) != 32 || len(id) != 64 {
		t.Fatalf("NewInvite() = %q, %q, %v", code, id, err)
	}
	if got, ok := ParseInvite(code); !ok || got != id {
		t.Errorf("ParseInvite(%q) = %q, %v; want %q", code, got, ok, id)
	}
	if again, _, _ := NewInvite(); again == code {
		t.Error("two invites have one code")
	}
	for _, bad := range []string{"", code[:31], code + "0", strings.Repeat("g", 32), strings.Repeat("A", 32), strings.Repeat("/", 32), " " + code[1:], id} {
		if _, ok := ParseInvite(bad); ok {
			t.Errorf("ParseInvite(%q) takes it", bad)
		}
	}
}

// Every pass that makes no account, on both kinds of sign-in: nobody gets
// in, nothing is written, and the code can still be completed.
func TestSignUpNeedsAGoodPass(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		_, ids := makeInvites(t, e, 2, "a test")
		if _, err := e.CancelInvite(ctx, ids[0]); err != nil {
			t.Fatal(err)
		}
		_, unknown, _ := NewInvite()
		for _, kind := range []Kind{KindCLI, KindWeb} {
			tok, _ := tokens.New()
			c, err := e.StartLogin(ctx, tokens.Hash(tok), "", kind)
			if err != nil {
				t.Fatal(err)
			}
			before := e.dump(t)
			for _, x := range []struct {
				what string
				pass Pass
				want error
			}{
				{"no pass", Pass{}, ErrNeedsInvite},
				{"an empty invite", InvitePass(""), ErrNeedsInvite},
				{"a cancelled invite", InvitePass(ids[0]), ErrInviteGone},
				{"an unknown invite", InvitePass(unknown), ErrInviteGone},
				{"a malformed invite", InvitePass("a/b"), ErrInviteGone},
			} {
				if err := e.CheckPass(ctx, x.pass); !errors.Is(err, x.want) {
					t.Errorf("%s: CheckPass = %v, want %v", x.what, err, x.want)
				}
				if _, err := e.SignUp(ctx, c.Code, kind, gh, "Big Fish", x.pass); !errors.Is(err, x.want) {
					t.Errorf("%s, %s: SignUp = %v, want %v", kind, x.what, err, x.want)
				}
			}
			if after := e.dump(t); after != before {
				t.Errorf("%s: a refused sign-up wrote something:\n%s\nwas\n%s", kind, after, before)
			}
			if _, err := e.PendingCode(ctx, c.Code, kind); err != nil {
				t.Errorf("%s: the code after: %v", kind, err)
			}
		}
		if err := e.CheckPass(ctx, OpenPass()); err != nil {
			t.Errorf("CheckPass(open) = %v", err)
		}
		if err := e.CheckPass(ctx, InvitePass(ids[1])); err != nil {
			t.Errorf("CheckPass(a good invite) = %v", err)
		}
	})
}

// An invite makes one account, in the write that makes it; until then
// nothing that fails uses it up.
func TestAnInviteMakesOneAccount(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		_, ids := makeInvites(t, e, 1, "a test")
		pass := InvitePass(ids[0])
		signUp(t, e, Identity{"google", "first"}, "Taken Name")
		for range 3 {
			if err := e.CheckPass(ctx, pass); err != nil {
				t.Fatal(err)
			}
		}
		_, code := login(t, e)
		var ne *NameError
		for _, name := range []string{"taken_name", "x", "admin"} {
			if _, err := e.SignUp(ctx, code, KindCLI, gh, name, pass); !errors.As(err, &ne) {
				t.Fatalf("SignUp(%q) = %v", name, err)
			}
		}
		_, late := login(t, e)
		e.clock.add(CodeLife + time.Second)
		if _, err := e.SignUp(ctx, late, KindCLI, gh, "Big Fish", pass); !errors.Is(err, ErrCodeExpired) {
			t.Fatalf("a late sign-up: %v", err)
		}
		// A sign-in whose token is an account's already.
		tok, c1 := login(t, e)
		c2, _ := e.StartLogin(ctx, tokens.Hash(tok), "", KindCLI)
		if _, err := e.SignUp(ctx, c1, KindCLI, Identity{"google", "second"}, "Second Fish", OpenPass()); err != nil {
			t.Fatal(err)
		}
		if _, err := e.SignUp(ctx, c2.Code, KindCLI, gh, "Big Fish", pass); !errors.Is(err, ErrTokenTaken) {
			t.Fatalf("a token taken: %v", err)
		}
		if i := inviteIn(t, e, ids[0]); !i.Good() || !i.Used.IsZero() {
			t.Fatalf("failed sign-ups used the invite: %+v", i)
		}

		// An account that exists needs no invite, and uses none up.
		_, code = login(t, e)
		if a, err := e.SignUp(ctx, code, KindCLI, Identity{"google", "first"}, "Another", pass); err != nil || a.Coach != "Taken Name" {
			t.Fatalf("an account's own sign-up: %+v, %v", a, err)
		}
		_, code = login(t, e)
		if _, err := e.SignUp(ctx, code, KindCLI, Identity{"google", "first"}, "Another", Pass{}); err != nil {
			t.Fatalf("an account's own sign-up without a pass: %v", err)
		}
		if i := inviteIn(t, e, ids[0]); !i.Good() {
			t.Fatalf("an account that exists used the invite: %+v", i)
		}

		_, code = login(t, e)
		a, err := e.SignUp(ctx, code, KindCLI, gh, "Big Fish", pass)
		if err != nil {
			t.Fatal(err)
		}
		if i := inviteIn(t, e, ids[0]); i.UsedBy != a.ID || !i.Used.Equal(a.CreatedAt) || i.Note != "a test" || i.Good() {
			t.Fatalf("after its sign-up: %+v", i)
		}
		if err := e.CheckPass(ctx, pass); !errors.Is(err, ErrInviteGone) {
			t.Fatalf("CheckPass after its sign-up: %v", err)
		}
		_, code = login(t, e)
		if _, err := e.SignUp(ctx, code, KindCLI, Identity{"github", "2002"}, "Late Fish", pass); !errors.Is(err, ErrInviteGone) {
			t.Fatalf("a second account of one invite: %v", err)
		}
		if err := e.NameAvailable(ctx, "Late Fish"); err != nil {
			t.Errorf("the refused sign-up took its name: %v", err)
		}
		if _, err := e.CancelInvite(ctx, ids[0]); !errors.Is(err, ErrInviteUsed) {
			t.Errorf("cancelling a used invite: %v", err)
		}
	})
}

// Two people with one link sign up at once, in many rounds: one gets in,
// and the other is told the invite is gone.
func TestTwoSignUpsWithOneInvite(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		for round := range 8 {
			_, ids := makeInvites(t, e, 1, "a test")
			codes := make([]string, 2)
			for i := range codes {
				_, codes[i] = login(t, e)
			}
			accounts, errs := make([]Account, 2), make([]error, 2)
			var wg sync.WaitGroup
			for i := range codes {
				wg.Go(func() {
					accounts[i], errs[i] = e.SignUp(ctx, codes[i], KindCLI, Identity{"github", fmt.Sprintf("r%d-%d", round, i)}, fmt.Sprintf("Racer %d of %d", i, round), InvitePass(ids[0]))
				})
			}
			wg.Wait()
			won := 0
			if errs[0] != nil {
				won = 1
			}
			if errs[won] != nil || !errors.Is(errs[1-won], ErrInviteGone) {
				t.Fatalf("round %d: %v", round, errs)
			}
			if i := inviteIn(t, e, ids[0]); i.UsedBy != accounts[won].ID {
				t.Fatalf("round %d: %+v, won by %s", round, i, accounts[won].ID)
			}
			if err := e.NameAvailable(ctx, fmt.Sprintf("Racer %d of %d", 1-won, round)); err != nil {
				t.Errorf("round %d: the loser's name: %v", round, err)
			}
		}
	})
}

func TestMakeListAndCancelInvites(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		if list, err := e.Invites(ctx); err != nil || len(list) != 0 {
			t.Fatalf("no invites yet: %v, %v", list, err)
		}
		codes, ids := makeInvites(t, e, MaxInvites, "batch one")
		e.clock.add(time.Hour)
		more, moreIDs := makeInvites(t, e, 1, "batch two")
		list, err := e.Invites(ctx)
		if err != nil || len(list) != MaxInvites+1 {
			t.Fatalf("%d invites listed, %v", len(list), err)
		}
		if last := list[MaxInvites]; last.ID != moreIDs[0] || last.Note != "batch two" || !last.Made.Equal(e.clock.now()) || !last.Good() {
			t.Errorf("the newest: %+v", last)
		}
		stored := e.dump(t)
		for _, c := range append(codes, more...) {
			if strings.Contains(stored, c) {
				t.Fatal("the store holds an invite's code")
			}
		}
		for _, bad := range []struct {
			ids  []string
			note string
		}{{nil, "x"}, {make([]string, MaxInvites+1), "x"}, {[]string{"abc"}, "x"}, {[]string{strings.Repeat("0", 64), strings.Repeat("0", 64)}, "x"},
			{[]string{strings.Repeat("0", 64)}, ""}, {[]string{strings.Repeat("0", 64)}, "a\nb"}, {[]string{strings.Repeat("0", 64)}, strings.Repeat("a", 101)}} {
			if err := e.MakeInvites(ctx, bad.ids, bad.note); err == nil {
				t.Errorf("MakeInvites(%d ids, %q) made them", len(bad.ids), bad.note)
			}
		}
		// All or none: one ID that is there already.
		e.clock.add(time.Hour)
		_, fresh, _ := NewInvite()
		for _, ids := range [][]string{{ids[0], fresh}, {fresh, ids[0]}} {
			if err := e.MakeInvites(ctx, ids, "batch one"); err == nil {
				t.Error("an invite was made twice")
			}
		}
		if list, _ := e.Invites(ctx); len(list) != MaxInvites+1 {
			t.Errorf("%d invites after refused ones", len(list))
		}

		at := e.clock.now()
		i, err := e.CancelInvite(ctx, ids[3])
		if err != nil || i.ID != ids[3] || !i.Cancelled.Equal(at) {
			t.Fatalf("cancel: %+v, %v", i, err)
		}
		e.clock.add(time.Hour)
		if i, err := e.CancelInvite(ctx, ids[3]); err != nil || !i.Cancelled.Equal(at) {
			t.Errorf("cancel again: %+v, %v", i, err)
		}
		if got := inviteIn(t, e, ids[3]); got.Good() || !got.Cancelled.Equal(at) || got.Note != "batch one" {
			t.Errorf("cancelled: %+v", got)
		}
		for _, id := range []string{fresh, "", "a/b"} {
			if _, err := e.CancelInvite(ctx, id); !errors.Is(err, ErrInviteGone) {
				t.Errorf("CancelInvite(%q) = %v", id, err)
			}
		}
	})
}

// A file store read again keeps its invites, and one written before there
// were any opens with none.
func TestFileInvitesAreKept(t *testing.T) {
	path := t.TempDir() + "/accounts.json"
	if err := os.WriteFile(path, []byte(`{"accounts":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := NewFile(path)
	if err != nil {
		t.Fatal(err)
	}
	_, ids := makeInvites(t, f, 2, "a test")
	_, code := login(t, f)
	a, err := f.SignUp(ctx, code, KindCLI, gh, "Big Fish", InvitePass(ids[0]))
	if err != nil {
		t.Fatal(err)
	}
	again, err := NewFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if i := inviteIn(t, again, ids[0]); i.UsedBy != a.ID {
		t.Errorf("the used one: %+v", i)
	}
	if err := again.CheckPass(ctx, InvitePass(ids[1])); err != nil {
		t.Errorf("the other: %v", err)
	}
}

func TestFirestoreInvitedSignUpWhoseAnswerIsLost(t *testing.T) {
	f := &fault{match: "used_by"}
	s, direct := faulty(t, f)
	_, ids := makeInvites(t, direct, 1, "a test")
	token, code := login(t, direct)
	a, err := s.SignUp(ctx, code, KindCLI, gh, "Big Fish", InvitePass(ids[0]))
	if err != nil || !f.fired.Load() {
		t.Fatalf("sign-up: %v (fault fired %v)", err, f.fired.Load())
	}
	if got, err := direct.Account(ctx, tokens.Hash(token)); err != nil || got.ID != a.ID {
		t.Fatalf("its token: %+v, %v", got, err)
	}
	if i := inviteIn(t, direct, ids[0]); i.UsedBy != a.ID {
		t.Fatalf("its invite: %+v", i)
	}
}

// The invite changes between a sign-up's read of it and its commit.
func TestFirestoreInviteThatGoesDuringASignUp(t *testing.T) {
	for _, how := range []string{"cancelled", "used"} {
		t.Run(how, func(t *testing.T) {
			f := &fault{match: "used_by"}
			s, direct := faulty(t, f)
			_, ids := makeInvites(t, direct, 1, "a test")
			_, code := login(t, direct)
			_, other := login(t, direct)
			f.before = func() {
				var err error
				if how == "used" {
					_, err = direct.SignUp(ctx, other, KindCLI, Identity{"google", "2"}, "Other Fish", InvitePass(ids[0]))
				} else {
					_, err = direct.CancelInvite(ctx, ids[0])
				}
				if err != nil {
					t.Error(err)
				}
			}
			if _, err := s.SignUp(ctx, code, KindCLI, gh, "Big Fish", InvitePass(ids[0])); !errors.Is(err, ErrInviteGone) || !f.fired.Load() {
				t.Fatalf("sign-up: %v (fault fired %v)", err, f.fired.Load())
			}
			if err := direct.NameAvailable(ctx, "Big Fish"); err != nil {
				t.Errorf("it took its name: %v", err)
			}
		})
	}
}

// Making invites, or cancelling one, whose answer is lost: done once.
func TestFirestoreInvitesWhoseAnswerIsLost(t *testing.T) {
	made := &fault{match: "made_at"}
	s, direct := faulty(t, made)
	_, ids := makeInvites(t, s, 3, "a test")
	if list, err := direct.Invites(ctx); err != nil || len(list) != 3 || !made.fired.Load() {
		t.Fatalf("%d invites, %v (fault fired %v)", len(list), err, made.fired.Load())
	}
	cancelled := &fault{match: "cancelled_at"}
	s.client.Transport = cancelled
	if i, err := s.CancelInvite(ctx, ids[0]); err != nil || i.Cancelled.IsZero() || !cancelled.fired.Load() {
		t.Fatalf("cancel: %+v, %v (fault fired %v)", i, err, cancelled.fired.Load())
	}
	if i := inviteIn(t, direct, ids[0]); i.Good() {
		t.Errorf("not cancelled: %+v", i)
	}
}
