// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package accounts

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	tokens "github.com/open-bot-poker-league/botpoker/internal/token"
)

// webLogin starts a sign-in as the website does: a new web token, and its
// code of kind web.
func webLogin(t *testing.T, s Store) (token, code string) {
	t.Helper()
	token, err := tokens.NewWeb()
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.StartLogin(ctx, tokens.Hash(token), "web browser", KindWeb)
	if err != nil {
		t.Fatal(err)
	}
	return token, c.Code
}

// webSignUp makes id's account named coach through the website, and gives
// back its web token.
func webSignUp(t *testing.T, s Store, id Identity, coach string) (Account, string) {
	t.Helper()
	token, code := webLogin(t, s)
	a, err := s.SignUp(ctx, code, KindWeb, id, coach, OpenPass())
	if err != nil {
		t.Fatal(err)
	}
	return a, token
}

// Codes and tokens carry the kind the server gave the code; neither path
// completes or reads the other's.
func TestKindsDontCross(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		if _, err := e.StartLogin(ctx, [32]byte{1}, "", Kind("admin")); err == nil {
			t.Error("a code of an unknown kind was made")
		}
		a, cliToken := signUp(t, e, gh, "Big Fish")

		// A web code, on the botpoker path: no code there, in every state.
		webToken, webCode := webLogin(t, e)
		if _, err := e.PendingCode(ctx, webCode, KindCLI); !errors.Is(err, ErrNoCode) {
			t.Errorf("PendingCode(web code, cli) = %v", err)
		}
		if _, err := e.SignIn(ctx, webCode, KindCLI, gh); !errors.Is(err, ErrNoCode) {
			t.Errorf("SignIn(web code, cli) = %v", err)
		}
		if _, err := e.SignUp(ctx, webCode, KindCLI, Identity{"google", "w"}, "Web Fish", OpenPass()); !errors.Is(err, ErrNoCode) {
			t.Errorf("SignUp(web code, cli) = %v", err)
		}
		if _, err := e.token(tokens.Hash(webToken)); !errors.Is(err, ErrNoToken) {
			t.Fatalf("a refused completion bound the token: %v", err)
		}
		// Still the website's to complete.
		if got, err := e.SignIn(ctx, webCode, KindWeb, gh); err != nil || got.ID != a.ID {
			t.Fatalf("SignIn(web code, web) = %v, %v", got, err)
		}
		if row, err := e.token(tokens.Hash(webToken)); err != nil || row.Kind != "web" || !row.Expires.Equal(e.clock.now().Add(WebLife)) {
			t.Fatalf("web token record %+v, %v", row, err)
		}
		// Done now; still no code on the botpoker path (not "used").
		if _, err := e.PendingCode(ctx, webCode, KindCLI); !errors.Is(err, ErrNoCode) {
			t.Errorf("PendingCode(done web code, cli) = %v", err)
		}

		// A botpoker code, on the website's path.
		_, cliCode := login(t, e)
		if _, err := e.PendingCode(ctx, cliCode, KindWeb); !errors.Is(err, ErrNoCode) {
			t.Errorf("PendingCode(cli code, web) = %v", err)
		}
		if _, err := e.SignIn(ctx, cliCode, KindWeb, gh); !errors.Is(err, ErrNoCode) {
			t.Errorf("SignIn(cli code, web) = %v", err)
		}
		if _, err := e.SignUp(ctx, cliCode, KindWeb, Identity{"google", "c"}, "Cli Fish", OpenPass()); !errors.Is(err, ErrNoCode) {
			t.Errorf("SignUp(cli code, web) = %v", err)
		}
		if _, err := e.PendingCode(ctx, cliCode, KindCLI); err != nil {
			t.Errorf("the cli code is gone: %v", err)
		}

		// Each lookup reads only its own kind.
		if _, err := e.Account(ctx, tokens.Hash(webToken)); !errors.Is(err, ErrNoToken) {
			t.Errorf("Account(web token) = %v", err)
		}
		if _, _, err := e.AccountForWeb(ctx, tokens.Hash(cliToken)); !errors.Is(err, ErrNoToken) {
			t.Errorf("AccountForWeb(cli token) = %v", err)
		}
		if got, err := e.Account(ctx, tokens.Hash(cliToken)); err != nil || got.ID != a.ID {
			t.Errorf("Account(cli token) = %v, %v", got, err)
		}
		if got, _, err := e.AccountForWeb(ctx, tokens.Hash(webToken)); err != nil || got.ID != a.ID {
			t.Errorf("AccountForWeb(web token) = %v, %v", got, err)
		}
		if row, _ := e.token(tokens.Hash(cliToken)); row.Kind != "cli" || !row.Expires.IsZero() {
			t.Errorf("cli token record %+v", row)
		}
	})
}

// Records from before kinds are botpoker's: a code completes on the
// botpoker path only, and a token reads as botpoker's. A kind no server
// writes is neither path's.
func TestRecordsWithoutKindAreCLI(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		a, _ := signUp(t, e, gh, "Big Fish")
		old, _ := tokens.New()
		e.plant(t, tokens.Hash(old), a.ID, "")
		if got, err := e.Account(ctx, tokens.Hash(old)); err != nil || got.ID != a.ID {
			t.Errorf("Account(token without kind) = %v, %v", got, err)
		}
		if _, _, err := e.AccountForWeb(ctx, tokens.Hash(old)); !errors.Is(err, ErrNoToken) {
			t.Errorf("AccountForWeb(token without kind) = %v", err)
		}
		pending, _ := tokens.New()
		code := e.plant(t, tokens.Hash(pending), "", "")
		if _, err := e.SignIn(ctx, code, KindWeb, gh); !errors.Is(err, ErrNoCode) {
			t.Errorf("SignIn(code without kind, web) = %v", err)
		}
		if got, err := e.SignIn(ctx, code, KindCLI, gh); err != nil || got.ID != a.ID {
			t.Fatalf("SignIn(code without kind, cli) = %v, %v", got, err)
		}
		if got, err := e.Account(ctx, tokens.Hash(pending)); err != nil || got.ID != a.ID {
			t.Errorf("its token: %v, %v", got, err)
		}

		odd, _ := tokens.New()
		e.plant(t, tokens.Hash(odd), a.ID, "admin")
		if _, err := e.Account(ctx, tokens.Hash(odd)); !errors.Is(err, ErrNoToken) {
			t.Errorf("Account(kind admin) = %v", err)
		}
		if _, _, err := e.AccountForWeb(ctx, tokens.Hash(odd)); !errors.Is(err, ErrNoToken) {
			t.Errorf("AccountForWeb(kind admin) = %v", err)
		}
		oddCode := e.plant(t, [32]byte{9}, "", "admin")
		for _, k := range []Kind{KindCLI, KindWeb} {
			if _, err := e.SignIn(ctx, oddCode, k, gh); !errors.Is(err, ErrNoCode) {
				t.Errorf("SignIn(code of kind admin, %s) = %v", k, err)
			}
		}
	})
}

// A web token lasts WebLife unused: checked before its use is noted, so an
// expired one is ended, never renewed.
func TestWebTokenExpiry(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		a, web := webSignUp(t, e, gh, "Big Fish")
		h := tokens.Hash(web)
		row := func() storedToken {
			t.Helper()
			r, err := e.token(h)
			if err != nil {
				t.Fatal(err)
			}
			return r
		}
		created := e.clock.now()

		// Used within a day: no note, not renewed.
		e.clock.add(23 * time.Hour)
		if got, renewed, err := e.AccountForWeb(ctx, h); err != nil || got.ID != a.ID || renewed {
			t.Fatalf("at 23 h: %v, %v, %v", got, renewed, err)
		}
		if r := row(); !r.LastUsed.Equal(created) || !r.Expires.Equal(created.Add(WebLife)) {
			t.Fatalf("at 23 h the record moved: %+v", r)
		}
		// At 29 days: renewed, last use and expiry moved.
		e.clock.add(29*24*time.Hour - 23*time.Hour)
		if got, renewed, err := e.AccountForWeb(ctx, h); err != nil || got.ID != a.ID || !renewed {
			t.Fatalf("at 29 d: %v, %v, %v", got, renewed, err)
		}
		used := e.clock.now()
		if r := row(); !r.LastUsed.Equal(used) || !r.Expires.Equal(used.Add(WebLife)) {
			t.Fatalf("at 29 d: %+v", r)
		}
		// Exactly WebLife unused still counts (and renews).
		e.clock.add(WebLife)
		if _, renewed, err := e.AccountForWeb(ctx, h); err != nil || !renewed {
			t.Fatalf("at exactly WebLife: %v, %v", renewed, err)
		}
		// WebLife and a second: ended, with no use noted first.
		used = e.clock.now()
		e.clock.add(WebLife + time.Second)
		if _, renewed, err := e.AccountForWeb(ctx, h); !errors.Is(err, ErrNoToken) || renewed {
			t.Fatalf("past WebLife: %v, %v", renewed, err)
		}
		if _, err := e.token(h); !errors.Is(err, ErrNoToken) {
			t.Fatalf("an expired web token is still there: %v", err)
		}
		if _, _, err := e.AccountForWeb(ctx, h); !errors.Is(err, ErrNoToken) {
			t.Fatalf("again: %v", err)
		}

		// A botpoker token unused for 31 days is not this rule's.
		_, cli := signUp(t, e, Identity{"google", "2"}, "Other Fish")
		e.clock.add(31 * 24 * time.Hour)
		if _, _, err := e.AccountForWeb(ctx, tokens.Hash(cli)); !errors.Is(err, ErrNoToken) {
			t.Fatalf("AccountForWeb(cli) = %v", err)
		}
		if r, err := e.token(tokens.Hash(cli)); err != nil || r.LastUsed.Equal(e.clock.now()) {
			t.Fatalf("the web lookup touched a cli token: %+v, %v", r, err)
		}
		if _, err := e.Account(ctx, tokens.Hash(cli)); err != nil {
			t.Fatalf("a 31-day cli token: %v", err)
		}
	})
}

// A web token whose use can't be saved still signs the visitor in; it is
// only not renewed.
func TestFileWebTouchThatFails(t *testing.T) {
	dir := t.TempDir()
	f, err := NewFile(filepath.Join(dir, "accounts.json"))
	if err != nil {
		t.Fatal(err)
	}
	c := &clock{t: time.Date(2027, 1, 4, 12, 0, 0, 0, time.UTC)}
	f.now = c.now
	a, web := webSignUp(t, f, gh, "Big Fish")
	c.add(2 * 24 * time.Hour)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	if err := f.save(&f.d); err == nil {
		t.Skip("the store's folder is writable even read-only (root?)")
	}
	got, renewed, err := f.AccountForWeb(ctx, tokens.Hash(web))
	if err != nil || got.ID != a.ID || renewed {
		t.Fatalf("AccountForWeb with a failing save = %v, %v, %v", got, renewed, err)
	}
}

// LogoutWeb ends web tokens only; botpoker's sign-out is unchanged.
func TestLogoutWebEndsOnlyWebTokens(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		a, cli := signUp(t, e, gh, "Big Fish")
		if err := e.LogoutWeb(ctx, tokens.Hash(cli)); err != nil {
			t.Fatal(err)
		}
		if got, err := e.Account(ctx, tokens.Hash(cli)); err != nil || got.ID != a.ID {
			t.Fatalf("LogoutWeb ended a botpoker token: %v, %v", got, err)
		}
		old, _ := tokens.New()
		e.plant(t, tokens.Hash(old), a.ID, "")
		if err := e.LogoutWeb(ctx, tokens.Hash(old)); err != nil {
			t.Fatal(err)
		}
		if _, err := e.token(tokens.Hash(old)); err != nil {
			t.Fatalf("LogoutWeb ended a token without kind: %v", err)
		}
		_, web := webSignUp(t, e, Identity{"google", "w"}, "Web Fish")
		if err := e.LogoutWeb(ctx, tokens.Hash(web)); err != nil {
			t.Fatal(err)
		}
		if _, err := e.token(tokens.Hash(web)); !errors.Is(err, ErrNoToken) {
			t.Fatalf("the web token is still there: %v", err)
		}
		if err := e.LogoutWeb(ctx, tokens.Hash(web)); err != nil {
			t.Fatalf("ending it again: %v", err)
		}
		// Botpoker's own sign-out still ends its token.
		if err := e.Logout(ctx, tokens.Hash(cli)); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Account(ctx, tokens.Hash(cli)); !errors.Is(err, ErrNoToken) {
			t.Fatalf("Logout: %v", err)
		}
	})
}
