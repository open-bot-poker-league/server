// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/testfs"
	"github.com/open-bot-poker-league/botpoker/internal/testtier"
	tokens "github.com/open-bot-poker-league/botpoker/internal/token"
	"github.com/open-bot-poker-league/botpoker/server/accounts/firestoretest"
)

// Each store test runs on both stores: the File store, and the Firestore
// store against the emulator (push tier; see firestoretest).

func TestMain(m *testing.M) {
	testtier.MemoryTemp()
	code := m.Run()
	firestoretest.Stop()
	os.Exit(code)
}

// clock is a store's clock, moved by hand.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// env is one store under test, with its clock and a dump of everything it
// holds.
type env struct {
	Store
	clock *clock
	dump  func(t *testing.T) string
	// lastUsed reads a token's last_used_at as stored.
	lastUsed func(tokenHash [32]byte) (time.Time, error)
	// token reads a token's record as stored.
	token func(tokenHash [32]byte) (storedToken, error)
	// plant writes a record as an older (or a broken) server left it: a
	// token of account with kind field kind ("" for none), or, with
	// account "", a pending sign-in code for the token. It gives back the
	// code it planted.
	plant func(t *testing.T, tokenHash [32]byte, account, kind string) string
}

// storedToken is the fields of a token record the tests read.
type storedToken struct {
	Kind     string
	LastUsed time.Time
	Expires  time.Time
}

// stores runs test once on each store, each with a store of its own.
func stores(t *testing.T, test func(t *testing.T, e *env)) {
	t.Run("file", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "accounts.json")
		f, err := NewFile(path)
		if err != nil {
			t.Fatal(err)
		}
		c := &clock{t: time.Date(2027, 1, 4, 12, 0, 0, 0, time.UTC)}
		f.now = c.now
		test(t, &env{f, c, func(t *testing.T) string {
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			return string(raw)
		}, func(h [32]byte) (time.Time, error) {
			var tok fileToken
			err := f.read(func(d *fileData) error {
				var ok bool
				if tok, ok = d.Tokens[hexHash(h)]; !ok {
					return ErrNoToken
				}
				return nil
			})
			return tok.LastUsed, err
		}, func(h [32]byte) (storedToken, error) {
			var tok fileToken
			err := f.read(func(d *fileData) error {
				var ok bool
				if tok, ok = d.Tokens[hexHash(h)]; !ok {
					return ErrNoToken
				}
				return nil
			})
			return storedToken{tok.Kind, tok.LastUsed, tok.Expires}, err
		}, func(t *testing.T, h [32]byte, account, kind string) string {
			t.Helper()
			code, _ := newCode()
			err := f.change(func(d *fileData) error {
				now := f.now().UTC()
				if account == "" {
					d.Codes[code] = fileCode{Status: "pending", TokenHash: hexHash(h), Kind: kind, ExpiresAt: now.Add(CodeLife)}
				} else {
					d.Tokens[hexHash(h)] = fileToken{Account: account, Created: now, LastUsed: now, Kind: kind}
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			return code
		}})
	})
	t.Run("firestore", func(t *testing.T) {
		testtier.Push(t)
		t.Parallel()
		f := firestore(t, http.DefaultTransport)
		c := &clock{t: time.Date(2027, 1, 4, 12, 0, 0, 0, time.UTC)}
		f.now = c.now
		test(t, &env{f, c, func(t *testing.T) string { return dumpFirestore(t, f, "") }, func(h [32]byte) (time.Time, error) {
			d, err := f.get(ctx, "tokens/"+hexHash(h))
			if err == nil && d == nil {
				err = ErrNoToken
			}
			if err != nil {
				return time.Time{}, err
			}
			return d.time("last_used_at"), nil
		}, func(h [32]byte) (storedToken, error) {
			d, err := f.get(ctx, "tokens/"+hexHash(h))
			if err == nil && d == nil {
				err = ErrNoToken
			}
			if err != nil {
				return storedToken{}, err
			}
			var exp time.Time
			if _, ok := d.Fields["expires_at"]; ok {
				exp = d.time("expires_at")
			}
			return storedToken{d.str("kind"), d.time("last_used_at"), exp}, nil
		}, func(t *testing.T, h [32]byte, account, kind string) string {
			t.Helper()
			code, _ := newCode()
			now := f.now()
			path, fields := "device_codes/"+code, map[string]value{
				"status": str("pending"), "token_hash": str(hexHash(h)), "label": str(""), "expires_at": timestamp(now.Add(CodeLife)),
			}
			if account != "" {
				path, fields = "tokens/"+hexHash(h), map[string]value{
					"account_id": str(account), "created_at": timestamp(now), "last_used_at": timestamp(now), "label": str(""),
				}
			}
			if kind != "" {
				fields["kind"] = str(kind)
			}
			if err := f.commit(ctx, "planting a record", f.create(path, fields)); err != nil {
				t.Fatal(err)
			}
			return code
		}})
	})
}

// firestore is a Firestore store on the emulator, in a project of its own,
// sending its requests through rt.
func firestore(t *testing.T, rt http.RoundTripper) *Firestore {
	t.Helper()
	u, err := firestoretest.URL()
	if err != nil {
		t.Fatal(err)
	}
	if u == "" {
		t.Skip(firestoretest.Env + " is not set")
	}
	// "owner" is the emulator's admin token, as the service account is on
	// Cloud Run: security rules don't apply to it.
	owner := func(context.Context) (string, error) { return "owner", nil }
	f, err := open(context.Background(), u, firestoretest.Project(), &http.Client{Transport: rt, Timeout: 30 * time.Second}, owner)
	if err != nil {
		t.Fatal(err)
	}
	f.pause = func(int) time.Duration { return time.Millisecond }
	return f
}

// dumpFirestore is every document under parent ("" for the root), as
// JSON, one per line.
func dumpFirestore(t *testing.T, f *Firestore, parent string) string {
	t.Helper()
	ctx := context.Background()
	at := f.docs
	if parent != "" {
		at += "/" + parent
	}
	var ids struct {
		CollectionIDs []string `json:"collectionIds"`
	}
	if err := f.do(ctx, "listing collections", http.MethodPost, at+":listCollectionIds", map[string]any{"pageSize": 1000}, &ids); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for _, c := range ids.CollectionIDs {
		var page struct {
			Documents []*doc `json:"documents"`
		}
		if err := f.do(ctx, "listing "+c, http.MethodGet, at+"/"+c+"?pageSize=1000", nil, &page); err != nil {
			t.Fatal(err)
		}
		for _, d := range page.Documents {
			raw, _ := json.Marshal(d)
			out.Write(raw)
			out.WriteByte('\n')
			// Only accounts have collections under them (and other ids,
			// "github:1001", don't fit a URL's path).
			if c == "accounts" {
				out.WriteString(dumpFirestore(t, f, strings.TrimPrefix(d.Name, f.root+"/")))
			}
		}
	}
	return out.String()
}

var ctx = context.Background()

// login starts a sign-in as botpoker does: a new token, and its code.
func login(t *testing.T, s Store) (token, code string) {
	t.Helper()
	token, err := tokens.New()
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.StartLogin(ctx, tokens.Hash(token), "botpoker on linux/amd64", KindCLI)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := ParseCode(c.Code); !ok {
		t.Fatalf("code %q", c.Code)
	}
	return token, c.Code
}

// signUp makes an account for id named coach, signed in with a token it
// gives back.
func signUp(t *testing.T, s Store, id Identity, coach string) (Account, string) {
	t.Helper()
	token, code := login(t, s)
	a, err := s.SignUp(ctx, code, KindCLI, id, coach, OpenPass())
	if err != nil {
		t.Fatal(err)
	}
	return a, token
}

var gh = Identity{"github", "1001"}

func TestSignUpThenSignIn(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		token, code := login(t, e)
		c, err := e.PendingCode(ctx, code, KindCLI)
		if err != nil || !c.ExpiresAt.Equal(e.clock.now().Add(CodeLife)) {
			t.Fatalf("pending code: %+v, %v", c, err)
		}
		if done, _, err := e.Poll(ctx, code, tokens.Hash(token)); done || err != nil {
			t.Fatalf("poll before sign-in: done=%v, %v", done, err)
		}
		if _, err := e.SignIn(ctx, code, KindCLI, gh); !errors.Is(err, ErrNoAccount) {
			t.Fatalf("sign-in with no account: %v", err)
		}
		if _, err := e.Account(ctx, tokens.Hash(token)); !errors.Is(err, ErrNoToken) {
			t.Fatalf("a pending code's token: %v", err)
		}
		a, err := e.SignUp(ctx, code, KindCLI, gh, "Big Fish", OpenPass())
		if err != nil || a.Coach != "Big Fish" || a.Provider != "github" || len(a.ID) != 16 || a.ActiveBots != 0 {
			t.Fatalf("sign-up: %+v, %v", a, err)
		}
		if done, coach, err := e.Poll(ctx, code, tokens.Hash(token)); !done || coach != "Big Fish" || err != nil {
			t.Fatalf("poll after sign-up: %v %q %v", done, coach, err)
		}
		if got, err := e.Account(ctx, tokens.Hash(token)); err != nil || got.ID != a.ID || got.Coach != "Big Fish" {
			t.Fatalf("the token's account: %+v, %v", got, err)
		}
		if _, err := e.PendingCode(ctx, code, KindCLI); !errors.Is(err, ErrCodeUsed) {
			t.Fatalf("a done code is pending: %v", err)
		}

		// The same identity, from another computer: signs in to the same account.
		token2, code2 := login(t, e)
		got, err := e.SignIn(ctx, code2, KindCLI, gh)
		if err != nil || got.ID != a.ID {
			t.Fatalf("second sign-in: %+v, %v", got, err)
		}
		if got, err := e.Account(ctx, tokens.Hash(token2)); err != nil || got.ID != a.ID {
			t.Fatalf("second token: %+v, %v", got, err)
		}
		if err := e.Logout(ctx, tokens.Hash(token)); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Account(ctx, tokens.Hash(token)); !errors.Is(err, ErrNoToken) {
			t.Fatalf("after logout: %v", err)
		}
		if _, err := e.Account(ctx, tokens.Hash(token2)); err != nil {
			t.Fatalf("logout of one token ended another: %v", err)
		}
		if err := e.Logout(ctx, tokens.Hash(token)); err != nil {
			t.Fatalf("a second logout: %v", err)
		}
	})
}

// A code works as people type it: with or without its dash, any case;
// and starting a sign-in makes one code.
func TestCodesAsTyped(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		token, code := login(t, e)
		if n := strings.Count(e.dump(t), "token_hash"); n != 1 {
			t.Fatalf("one sign-in started made %d codes", n)
		}
		typed := strings.ToLower(Show(code))
		if c, err := e.PendingCode(ctx, typed, KindCLI); err != nil || c.Code != code {
			t.Fatalf("pending %q: %+v, %v", typed, c, err)
		}
		if _, err := e.SignUp(ctx, typed, KindCLI, gh, "Big Fish", OpenPass()); err != nil {
			t.Fatalf("sign-up with %q: %v", typed, err)
		}
		for _, c := range []string{typed, Show(code), code} {
			if done, coach, err := e.Poll(ctx, c, tokens.Hash(token)); !done || coach != "Big Fish" || err != nil {
				t.Errorf("poll %q: %v %q %v", c, done, coach, err)
			}
		}
		if _, err := e.PendingCode(ctx, code, KindCLI); !errors.Is(err, ErrCodeUsed) {
			t.Errorf("the code, once done: %v", err)
		}
	})
}

func TestCodesRefused(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		token, code := login(t, e)
		other, _ := tokens.New()
		if _, _, err := e.Poll(ctx, code, tokens.Hash(other)); !errors.Is(err, ErrNoCode) {
			t.Errorf("poll with another token: %v", err)
		}
		for _, bad := range []string{"ABCDEFGH", "abc", "", "../tokens"} {
			if _, _, err := e.Poll(ctx, bad, tokens.Hash(token)); !errors.Is(err, ErrNoCode) {
				t.Errorf("poll of %q: %v", bad, err)
			}
			if _, err := e.PendingCode(ctx, bad, KindCLI); !errors.Is(err, ErrNoCode) {
				t.Errorf("pending %q: %v", bad, err)
			}
			if _, err := e.SignUp(ctx, bad, KindCLI, gh, "Big Fish", OpenPass()); !errors.Is(err, ErrNoCode) {
				t.Errorf("sign-up with %q: %v", bad, err)
			}
		}

		// Expired: refused everywhere, and nothing made.
		e.clock.add(CodeLife)
		if _, err := e.PendingCode(ctx, code, KindCLI); !errors.Is(err, ErrCodeExpired) {
			t.Errorf("pending at expiry: %v", err)
		}
		if _, _, err := e.Poll(ctx, code, tokens.Hash(token)); !errors.Is(err, ErrCodeExpired) {
			t.Errorf("poll at expiry: %v", err)
		}
		if _, err := e.SignUp(ctx, code, KindCLI, gh, "Big Fish", OpenPass()); !errors.Is(err, ErrCodeExpired) {
			t.Errorf("sign-up at expiry: %v", err)
		}
		// A sign-in with no account yet hears about the code first: the
		// page mustn't ask for a name it can't use.
		if _, err := e.SignIn(ctx, code, KindCLI, gh); !errors.Is(err, ErrCodeExpired) {
			t.Errorf("sign-in at expiry, no account: %v", err)
		}
		if err := e.NameAvailable(ctx, "Big Fish"); err != nil {
			t.Errorf("an expired sign-up took the name: %v", err)
		}

		// Done, then expired: still done for its poll; used for the web.
		signUp(t, e, gh, "Big Fish")
		_, code3 := login(t, e)
		if _, err := e.SignIn(ctx, code3, KindCLI, gh); err != nil {
			t.Fatal(err)
		}
		if _, err := e.SignIn(ctx, code3, KindCLI, gh); !errors.Is(err, ErrCodeUsed) {
			t.Errorf("a used code signed in again: %v", err)
		}
		if _, err := e.SignUp(ctx, code3, KindCLI, Identity{"google", "x"}, "Other Fish", OpenPass()); !errors.Is(err, ErrCodeUsed) {
			t.Errorf("a used code signed up: %v", err)
		}
	})
}

func TestPollAfterExpiryOfADoneCode(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		token, code := login(t, e)
		if _, err := e.SignUp(ctx, code, KindCLI, gh, "Big Fish", OpenPass()); err != nil {
			t.Fatal(err)
		}
		e.clock.add(time.Hour)
		if done, coach, err := e.Poll(ctx, code, tokens.Hash(token)); !done || coach != "Big Fish" || err != nil {
			t.Errorf("a late poll of a done code: %v %q %v", done, coach, err)
		}
	})
}

func TestNames(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		signUp(t, e, gh, "Big Fish")
		for _, name := range []string{"Big Fish", "big_fish", "BIG--FISH", "big - fish"} {
			var ne *NameError
			if err := e.NameAvailable(ctx, name); !errors.As(err, &ne) || ne.Reason != "taken" {
				t.Errorf("available %q: %v", name, err)
			}
			_, code := login(t, e)
			if _, err := e.SignUp(ctx, code, KindCLI, Identity{"google", name}, name, OpenPass()); !errors.As(err, &ne) || ne.Reason != "taken" {
				t.Errorf("sign-up %q: %v", name, err)
			}
			// The refused sign-up's code can still be used.
			if _, err := e.PendingCode(ctx, code, KindCLI); err != nil {
				t.Errorf("a refused sign-up spent its code: %v", err)
			}
		}
		if err := e.NameAvailable(ctx, "Big Fishes"); err != nil {
			t.Errorf("Big Fishes: %v", err)
		}
		var ne *NameError
		if err := e.NameAvailable(ctx, "OBPL Team"); !errors.As(err, &ne) || ne.Reason != "reserved" {
			t.Errorf("OBPL Team: %v", err)
		}
		_, code := login(t, e)
		if _, err := e.SignUp(ctx, code, KindCLI, Identity{"google", "2"}, "obpl_team", OpenPass()); !errors.As(err, &ne) || ne.Reason != "reserved" {
			t.Errorf("sign-up obpl_team: %v", err)
		}
		if _, err := e.SignUp(ctx, code, KindCLI, Identity{"google", "2"}, "x", OpenPass()); !errors.As(err, &ne) || ne.Reason != "3 to 24 characters" {
			t.Errorf("sign-up x: %v", err)
		}
	})
}

// Two coaches sign up for one name at once, in many rounds: each round
// makes exactly one account with it, and the other is told it's taken.
func TestTwoSignUpsForOneName(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		for round := range 8 {
			name := fmt.Sprintf("Racer %d", round)
			_, c1 := login(t, e)
			_, c2 := login(t, e)
			var wg sync.WaitGroup
			errs := make([]error, 2)
			for i, c := range []string{c1, c2} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					spelt := []string{name, strings.ToLower(strings.ReplaceAll(name, " ", "_"))}[i]
					_, errs[i] = e.SignUp(ctx, c, KindCLI, Identity{"github", fmt.Sprintf("r%d-%d", round, i)}, spelt, OpenPass())
				}()
			}
			wg.Wait()
			var ne *NameError
			won := 0
			for _, err := range errs {
				switch {
				case err == nil:
					won++
				case errors.As(err, &ne) && ne.Reason == "taken":
				default:
					t.Fatalf("round %d: %v", round, err)
				}
			}
			if won != 1 {
				t.Fatalf("round %d: %d sign-ups won (%v)", round, won, errs)
			}
		}
		if n := strings.Count(strings.ToLower(e.dump(t)), "racer"); n < 8 {
			t.Errorf("%d racers stored", n)
		}
	})
}

// One identity signs up from two computers at once: one account, and both
// sign-ins complete for it.
func TestOneIdentitySignsUpTwiceAtOnce(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		var wg sync.WaitGroup
		accounts := make([]Account, 2)
		toks := make([]string, 2)
		errs := make([]error, 2)
		codes := make([]string, 2)
		for i := range 2 {
			toks[i], codes[i] = login(t, e)
		}
		for i := range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				accounts[i], errs[i] = e.SignUp(ctx, codes[i], KindCLI, gh, []string{"First Name", "Second Name"}[i], OpenPass())
			}()
		}
		wg.Wait()
		if errs[0] != nil || errs[1] != nil || accounts[0].ID != accounts[1].ID || accounts[0].Coach != accounts[1].Coach {
			t.Fatalf("two sign-ups of one identity: %+v %v / %+v %v", accounts[0], errs[0], accounts[1], errs[1])
		}
		for i := range 2 {
			if a, err := e.Account(ctx, tokens.Hash(toks[i])); err != nil || a.ID != accounts[0].ID {
				t.Errorf("token %d: %+v, %v", i, a, err)
			}
		}
		loser := "Second Name"
		if accounts[0].Coach == loser {
			loser = "First Name"
		}
		if err := e.NameAvailable(ctx, loser); err != nil {
			t.Errorf("the losing sign-up's name was taken: %v", err)
		}
	})
}

func TestATokenCompletesOneCode(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		token, _ := tokens.New()
		c1, _ := e.StartLogin(ctx, tokens.Hash(token), "", KindCLI)
		c2, _ := e.StartLogin(ctx, tokens.Hash(token), "", KindCLI)
		if _, err := e.SignUp(ctx, c1.Code, KindCLI, gh, "Big Fish", OpenPass()); err != nil {
			t.Fatal(err)
		}
		if _, err := e.SignUp(ctx, c2.Code, KindCLI, Identity{"google", "g"}, "Other Fish", OpenPass()); !errors.Is(err, ErrTokenTaken) {
			t.Fatalf("a second code for one token: %v", err)
		}
		if err := e.NameAvailable(ctx, "Other Fish"); err != nil {
			t.Errorf("the refused sign-up took its name: %v", err)
		}
	})
}

func testBot(fp string) Bot {
	return Bot{Fingerprint: fp, Name: "fish " + fp, Version: "1.0.0", Upload: "share-" + fp, WasmBytes: 10, DataBytes: 20, SDK: "botpoker/1.0.0"}
}

// A dozen publishes from one account at once: exactly MaxActiveBots filed.
func TestTheCapHoldsUnderConcurrentPublishes(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		a, _ := signUp(t, e, gh, "Big Fish")
		var wg sync.WaitGroup
		var ok, atCap atomic.Int64
		for i := range MaxActiveBots + 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				switch _, _, err := e.Publish(ctx, a.ID, testBot(fmt.Sprintf("fp%02d", i))); {
				case err == nil:
					ok.Add(1)
				case errors.Is(err, ErrAtCap):
					atCap.Add(1)
				default:
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		if ok.Load() != MaxActiveBots || atCap.Load() != 2 {
			t.Fatalf("%d filed, %d at the cap", ok.Load(), atCap.Load())
		}
		mine, _ := e.Bots(ctx, a.ID)
		pool, _ := e.Pool(ctx)
		if len(mine) != MaxActiveBots || len(pool) != MaxActiveBots {
			t.Fatalf("%d bots listed, %d in the pool", len(mine), len(pool))
		}
		token, code := login(t, e)
		e.SignIn(ctx, code, KindCLI, gh)
		if got, _ := e.Account(ctx, tokens.Hash(token)); got.ActiveBots != MaxActiveBots {
			t.Fatalf("active_bots %d", got.ActiveBots)
		}
	})
}

// Two accounts publish one bot at once: one has it, the other is told whose.
func TestOneFingerprintTwoAccounts(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		a1, _ := signUp(t, e, gh, "Big Fish")
		a2, _ := signUp(t, e, Identity{"google", "g"}, "Small Fish")
		var wg sync.WaitGroup
		errs := make([]error, 2)
		got := make([]Bot, 2)
		for i, acc := range []string{a1.ID, a2.ID} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				b := testBot("same")
				b.Upload = acc
				got[i], _, errs[i] = e.Publish(ctx, acc, b)
			}()
		}
		wg.Wait()
		w := 0
		if errs[0] != nil {
			w = 1
		}
		var ex *ExistsError
		if errs[w] != nil || !errors.As(errs[1-w], &ex) || ex.Existing.Account != got[w].Account || ex.Existing.Upload != got[w].Upload {
			t.Fatalf("one fingerprint, two accounts: %v / %v", errs[0], errs[1])
		}
		b, err := e.Bot(ctx, "same")
		if err != nil || b.Account != got[w].Account || b.Coach != got[w].Coach || !b.Active || b.Upload != got[w].Upload || !b.PublishedAt.Equal(e.clock.now()) {
			t.Fatalf("the bot: %+v, %v", b, err)
		}
		loser := []Account{a1, a2}[1-w]
		if bots, _ := e.Bots(ctx, loser.ID); len(bots) != 0 {
			t.Fatalf("the losing account lists %v", bots)
		}
	})
}

// counts checks the one thing nothing repairs: the account's active_bots,
// read with its token, is the number of its bots that are active, want of
// them; and the pool holds as many of its bots.
func counts(t *testing.T, e *env, token string, want int) {
	t.Helper()
	a, err := e.Account(ctx, tokens.Hash(token))
	if err != nil {
		t.Fatal(err)
	}
	mine, err := e.Bots(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	active := 0
	for _, b := range mine {
		if b.Active {
			active++
		}
	}
	pool, err := e.Pool(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pooled := 0
	for _, b := range pool {
		if b.Account == a.ID {
			pooled++
		}
	}
	if a.ActiveBots != want || active != want || pooled != want {
		t.Fatalf("active_bots %d, %d active bots listed, %d in the pool; want %d of each", a.ActiveBots, active, pooled, want)
	}
}

// A retired bot is out of the pool and off its account's count, once,
// however often it is retired; it is still its account's, still found,
// and its fingerprint is still taken.
func TestRetire(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		a, token := signUp(t, e, gh, "Big Fish")
		other, otherToken := signUp(t, e, Identity{"google", "g"}, "Small Fish")
		var published []Bot
		for i, acc := range []string{a.ID, a.ID, a.ID, other.ID} {
			e.clock.add(time.Second)
			b, _, err := e.Publish(ctx, acc, testBot(fmt.Sprintf("fp%d", i)))
			if err != nil {
				t.Fatal(err)
			}
			published = append(published, b)
		}
		want := published[1]
		want.Active = false
		b, after, err := e.Retire(ctx, a.ID, "fp1")
		if err != nil || b != want || after.ID != a.ID || after.Coach != "Big Fish" || after.ActiveBots != 2 {
			t.Fatalf("retire: %+v, %+v, %v; want %+v and 2 active", b, after, err, want)
		}
		counts(t, e, token, 2)
		if got, err := e.Bot(ctx, "fp1"); err != nil || got != want {
			t.Fatalf("the retired bot: %+v, %v", got, err)
		}
		mine, _ := e.Bots(ctx, a.ID)
		if len(mine) != 3 || mine[1] != want || !mine[0].Active || !mine[2].Active {
			t.Fatalf("its account's bots: %+v", mine)
		}

		// Again: the same answer, and not one record written.
		before := e.dump(t)
		b, after, err = e.Retire(ctx, a.ID, "fp1")
		if err != nil || b != want || after.ActiveBots != 2 {
			t.Fatalf("retired twice: %+v, %+v, %v", b, after, err)
		}
		if got := e.dump(t); got != before {
			t.Fatalf("retiring a retired bot wrote:\n%s\nwas:\n%s", got, before)
		}

		// Another account's bot, no one's, and no fingerprint at all: all
		// one answer, and nothing changed.
		for _, c := range []struct{ account, fp string }{{a.ID, "fp3"}, {other.ID, "fp1"}, {other.ID, "fp0"}, {a.ID, "fp9"}, {a.ID, "no/t"}, {a.ID, ""}} {
			if b, after, err := e.Retire(ctx, c.account, c.fp); !errors.Is(err, ErrNotFound) || b != (Bot{}) || after != (Account{}) {
				t.Errorf("account %s retiring %q: %+v, %+v, %v", c.account, c.fp, b, after, err)
			}
		}
		if got := e.dump(t); got != before {
			t.Fatalf("refused retires wrote:\n%s\nwas:\n%s", got, before)
		}
		counts(t, e, token, 2)
		counts(t, e, otherToken, 1)

		// Its files can't be published again, by its account or another.
		for _, acc := range []string{a.ID, other.ID} {
			again := testBot("fp1")
			again.Upload = "another upload"
			var ex *ExistsError
			if _, _, err := e.Publish(ctx, acc, again); !errors.As(err, &ex) || ex.Existing != want {
				t.Errorf("a retired bot published again: %v", err)
			}
		}
		counts(t, e, token, 2)
	})
}

func TestFileMutationsWithMissingAccount(t *testing.T) {
	f, err := NewFile(filepath.Join(t.TempDir(), "accounts.json"))
	if err != nil {
		t.Fatal(err)
	}
	a, _ := signUp(t, f, gh, "Big Fish")
	if _, _, err := f.Publish(ctx, a.ID, testBot("fp1")); err != nil {
		t.Fatal(err)
	}
	// Leave the published bot's record in place without its coach record.
	if err := f.change(func(d *fileData) error {
		delete(d.Accounts, a.ID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.Publish(ctx, a.ID, testBot("fp2")); !errors.Is(err, ErrAccountNotFound) {
		t.Errorf("publish with missing account: %v", err)
	}
	if _, _, err := f.Retire(ctx, a.ID, "fp1"); !errors.Is(err, ErrAccountNotFound) {
		t.Errorf("retire with missing account: %v", err)
	}
	if _, _, err := f.Retire(ctx, a.ID, "fp2"); !errors.Is(err, ErrNotFound) {
		t.Errorf("retire with missing bot: %v", err)
	}
}

// Retiring a retired bot on the File store saves nothing: the file is the
// very one it was, and the retire succeeds where nothing can be saved.
func TestFileRetireOfARetiredBotSavesNothing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "accounts.json")
	f, err := NewFile(path)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := signUp(t, f, gh, "Big Fish")
	for _, fp := range []string{"fp1", "fp2"} {
		if _, _, err := f.Publish(ctx, a.ID, testBot(fp)); err != nil {
			t.Fatal(err)
		}
	}
	first, _, err := f.Retire(ctx, a.ID, "fp1")
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// No file can be made in the directory now, so nothing can be saved.
	testfs.NeedModeBits(t)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)
	if _, _, err := f.Retire(ctx, a.ID, "fp2"); err == nil {
		t.Fatal("a retire that changes the file succeeded where nothing can be saved: the test proves nothing")
	}
	b, after, err := f.Retire(ctx, a.ID, "fp1")
	if err != nil || b != first || after.ActiveBots != 1 {
		t.Fatalf("retired again: %+v, %+v, %v", b, after, err)
	}
	now, err := os.Stat(path)
	if err != nil || !os.SameFile(before, now) || !now.ModTime().Equal(before.ModTime()) {
		t.Fatalf("retiring a retired bot replaced %s (%v)", path, err)
	}
}

// named is testBot(fp) under name.
func named(fp, name string) Bot {
	b := testBot(fp)
	b.Name = name
	return b
}

// A bot of a name the coach has active retires that one in the same
// write: the count stays, the old bot is out of the pool and comes back
// retired. Names match ignoring case only; another coach's bot of the
// name stays.
func TestABotOfTheSameNameRetiresTheOld(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		a, token := signUp(t, e, gh, "Big Fish")
		b, other := signUp(t, e, Identity{"google", "g"}, "Small Fish")
		for _, s := range []struct {
			acc, fp, name string
		}{{a.ID, "v1", "Shape Shifter"}, {a.ID, "keep1", "Shape-Shifter"}, {a.ID, "keep2", "ShapeShifter"}, {b.ID, "theirs", "Shape Shifter"}} {
			if _, retired, err := e.Publish(ctx, s.acc, named(s.fp, s.name)); err != nil || len(retired) != 0 {
				t.Fatalf("%s: %v, retired %+v", s.fp, err, retired)
			}
		}
		before := e.dump(t)
		got, retired, err := e.Publish(ctx, a.ID, named("v2", "shape SHIFTER"))
		if err != nil || !got.Active || len(retired) != 1 || retired[0].Fingerprint != "v1" || retired[0].Active || retired[0].Name != "Shape Shifter" {
			t.Fatalf("%+v, retired %+v, %v", got, retired, err)
		}
		if after := e.dump(t); after == before {
			t.Fatal("nothing written")
		}
		if old, err := e.Bot(ctx, "v1"); err != nil || old.Active {
			t.Fatalf("the old bot: %+v, %v", old, err)
		}
		for _, fp := range []string{"keep1", "keep2", "theirs"} {
			if b, err := e.Bot(ctx, fp); err != nil || !b.Active {
				t.Fatalf("%s: %+v, %v", fp, b, err)
			}
		}
		counts(t, e, token, 3)
		counts(t, e, other, 1)
	})
}

// At the cap, a bot that replaces one of its name is filed (the count
// stays at the cap); one of a new name is refused.
func TestTheCapTakesABotThatReplacesOneOfItsName(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		a, token := signUp(t, e, gh, "Big Fish")
		for i := range MaxActiveBots {
			if _, _, err := e.Publish(ctx, a.ID, named(fmt.Sprintf("fp%02d", i), fmt.Sprintf("Bot %d", i))); err != nil {
				t.Fatal(err)
			}
		}
		before := e.dump(t)
		if _, _, err := e.Publish(ctx, a.ID, named("new", "Bot 10")); !errors.Is(err, ErrAtCap) {
			t.Fatalf("a new name at the cap: %v", err)
		}
		if after := e.dump(t); after != before {
			t.Fatalf("a refused publish wrote:\n%s", after)
		}
		if _, retired, err := e.Publish(ctx, a.ID, named("bot3v2", "BOT 3")); err != nil || len(retired) != 1 || retired[0].Fingerprint != "fp03" {
			t.Fatalf("a replacement at the cap: retired %+v, %v", retired, err)
		}
		counts(t, e, token, MaxActiveBots)
	})
}

// Bots of one name filed at once, from 1 active and from the cap: after,
// one of that name is active (the last filed), each other one retired
// once, and the count is the number of active bots.
func TestBotsOfOneNameFiledAtOnce(t *testing.T) {
	for _, start := range []int{1, MaxActiveBots} {
		t.Run(fmt.Sprint("from ", start), func(t *testing.T) {
			stores(t, func(t *testing.T, e *env) {
				a, token := signUp(t, e, gh, "Big Fish")
				for i := range start - 1 {
					if _, _, err := e.Publish(ctx, a.ID, named(fmt.Sprintf("other%02d", i), fmt.Sprintf("Other %d", i))); err != nil {
						t.Fatal(err)
					}
				}
				if _, _, err := e.Publish(ctx, a.ID, named("v00", "Same")); err != nil {
					t.Fatal(err)
				}
				const n = 6
				var wg sync.WaitGroup
				errs := make([]error, n)
				retiredBy := make([][]Bot, n)
				for i := range n {
					wg.Add(1)
					go func() {
						defer wg.Done()
						_, retiredBy[i], errs[i] = e.Publish(ctx, a.ID, named(fmt.Sprintf("v%02d", i+1), "same"))
					}()
				}
				wg.Wait()
				seen := map[string]int{}
				for i, err := range errs {
					if err != nil {
						t.Fatalf("publish %d: %v", i, err)
					}
					for _, b := range retiredBy[i] {
						seen[b.Fingerprint]++
					}
				}
				mine, err := e.Bots(ctx, a.ID)
				if err != nil {
					t.Fatal(err)
				}
				active := 0
				for _, b := range mine {
					if SameName(b.Name, "same") && b.Active {
						active++
					}
				}
				if active != 1 || len(seen) != n {
					t.Fatalf("%d of the name active, %d retired (%v)", active, len(seen), seen)
				}
				for fp, k := range seen {
					if k != 1 {
						t.Errorf("%s retired %d times", fp, k)
					}
				}
				counts(t, e, token, start)
			})
		})
	}
}

// A coach at the cap makes room by retiring: one bot out, one in.
func TestRetireMakesRoomAtTheCap(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		a, token := signUp(t, e, gh, "Big Fish")
		for i := range MaxActiveBots {
			if _, _, err := e.Publish(ctx, a.ID, testBot(fmt.Sprintf("fp%02d", i))); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := e.Publish(ctx, a.ID, testBot("one-more")); !errors.Is(err, ErrAtCap) {
			t.Fatalf("an eleventh bot: %v", err)
		}
		if _, after, err := e.Retire(ctx, a.ID, "fp03"); err != nil || after.ActiveBots != MaxActiveBots-1 {
			t.Fatalf("retire at the cap: %+v, %v", after, err)
		}
		if _, _, err := e.Publish(ctx, a.ID, testBot("one-more")); err != nil {
			t.Fatalf("a publish into the room made: %v", err)
		}
		if _, _, err := e.Publish(ctx, a.ID, testBot("two-more")); !errors.Is(err, ErrAtCap) {
			t.Fatalf("a publish past the room made: %v", err)
		}
		counts(t, e, token, MaxActiveBots)
	})
}

// Retires and publishes at once on an account at the cap, each bot retired
// by two callers: every retire succeeds, each bot comes off the count
// once, a publish is filed only into room a retire made, and the count is
// the number of active bots after.
func TestRetiresAndPublishesAtOnce(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		a, token := signUp(t, e, gh, "Big Fish")
		for i := range MaxActiveBots {
			if _, _, err := e.Publish(ctx, a.ID, testBot(fmt.Sprintf("fp%02d", i))); err != nil {
				t.Fatal(err)
			}
		}
		const retires, publishes = 3, 5
		var wg sync.WaitGroup
		var filed atomic.Int64
		for i := range retires {
			for range 2 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					fp := fmt.Sprintf("fp%02d", i)
					if b, _, err := e.Retire(ctx, a.ID, fp); err != nil || b.Fingerprint != fp || b.Active {
						t.Errorf("retire %s: %+v, %v", fp, b, err)
					}
				}()
			}
		}
		for i := range publishes {
			wg.Add(1)
			go func() {
				defer wg.Done()
				switch _, _, err := e.Publish(ctx, a.ID, testBot(fmt.Sprintf("new%02d", i))); {
				case err == nil:
					filed.Add(1)
				case errors.Is(err, ErrAtCap):
				default:
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		if filed.Load() > retires {
			t.Fatalf("%d publishes filed into the room of %d retires", filed.Load(), retires)
		}
		counts(t, e, token, MaxActiveBots-retires+int(filed.Load()))
		// The room left is real: it fills to the cap and no further.
		for i := range retires - int(filed.Load()) + 1 {
			_, _, err := e.Publish(ctx, a.ID, testBot(fmt.Sprintf("late%02d", i)))
			if full := i == retires-int(filed.Load()); full != errors.Is(err, ErrAtCap) || (!full && err != nil) {
				t.Fatalf("late publish %d: %v", i, err)
			}
		}
		counts(t, e, token, MaxActiveBots)
	})
}

// A count that is already wrong (an active bot on an account whose
// active_bots is 0) is not made worse: the retire fails, and writes
// nothing.
func TestRetireRefusesACountBelowItsBots(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		a, _ := signUp(t, e, gh, "Big Fish")
		if _, _, err := e.Publish(ctx, a.ID, testBot("fp1")); err != nil {
			t.Fatal(err)
		}
		switch s := e.Store.(type) {
		case *File:
			s.change(func(d *fileData) error {
				acc := d.Accounts[a.ID]
				acc.ActiveBots = 0
				d.Accounts[a.ID] = acc
				return nil
			})
		case *Firestore:
			_, ad, err := s.account(ctx, a.ID)
			if err == nil {
				err = s.commit(ctx, "breaking the count", s.update(ad, map[string]value{"active_bots": integer(0)}))
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		before := e.dump(t)
		if _, _, err := e.Retire(ctx, a.ID, "fp1"); err == nil || errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "active_bots 0") {
			t.Fatalf("retire on a broken count: %v", err)
		}
		if got := e.dump(t); got != before {
			t.Fatalf("it wrote:\n%s\nwas:\n%s", got, before)
		}
	})
}

func TestBotsAreListedNewestFirst(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		a, _ := signUp(t, e, gh, "Big Fish")
		b, _ := signUp(t, e, Identity{"google", "g"}, "Small Fish")
		for i, acc := range []string{a.ID, b.ID, a.ID} {
			e.clock.add(time.Second)
			want := testBot(fmt.Sprintf("fp%d", i))
			got, _, err := e.Publish(ctx, acc, want)
			want.Coach, want.PublishedAt, want.Active, want.Account = []string{"Big Fish", "Small Fish", "Big Fish"}[i], e.clock.now(), true, acc
			if err != nil || got != want {
				t.Fatalf("publish: %+v, %v; want %+v", got, err, want)
			}
		}
		fps := func(bots []Bot, err error) string {
			if err != nil {
				t.Fatal(err)
			}
			var s []string
			for _, b := range bots {
				s = append(s, b.Fingerprint)
			}
			return strings.Join(s, " ")
		}
		if got := fps(e.Pool(ctx)); got != "fp2 fp1 fp0" {
			t.Errorf("pool %s", got)
		}
		if got := fps(e.Bots(ctx, a.ID)); got != "fp2 fp0" {
			t.Errorf("a's bots %s", got)
		}
		if got := fps(e.ActiveBots(ctx, a.ID)); got != "fp2 fp0" {
			t.Errorf("a's active bots %s", got)
		}
		if _, _, err := e.Retire(ctx, a.ID, "fp2"); err != nil {
			t.Fatal(err)
		}
		if all, active := fps(e.Bots(ctx, a.ID)), fps(e.ActiveBots(ctx, a.ID)); all != "fp2 fp0" || active != "fp0" {
			t.Errorf("after a retire: a's bots %s, the active %s", all, active)
		}
		if _, err := e.Bot(ctx, "nope"); !errors.Is(err, ErrNotFound) {
			t.Errorf("no such bot: %v", err)
		}
	})
}

func TestOnlyTeamCanBeIssuedTheTeamName(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		signUp(t, e, gh, "Big Fish") // materialize the file before comparing snapshots
		tok, err := tokens.New()
		if err != nil {
			t.Fatal(err)
		}
		hash := tokens.Hash(tok)
		before := e.dump(t)
		for _, tc := range []struct{ provider, name string }{
			{"qa", "OBPL Team"}, {"qa", "obpl_team"}, {"team", "obpl-team"},
		} {
			var ne *NameError
			if _, err := e.Issue(ctx, Identity{tc.provider, "obpl"}, tc.name, hash, ""); !errors.As(err, &ne) || !strings.Contains(ne.Reason, "reserved") {
				t.Fatalf("issue %s %q: %v", tc.provider, tc.name, err)
			}
		}
		if e.dump(t) != before {
			t.Fatal("a refused issue wrote records")
		}
		a, err := e.Issue(ctx, Identity{"team", "obpl"}, "OBPL Team", hash, "")
		if err != nil {
			t.Fatal(err)
		}
		if got, err := e.AccountByID(ctx, a.ID); err != nil || got != a {
			t.Fatalf("account by ID: %+v, %v; want %+v", got, err, a)
		}
	})
}

func TestMissingAccountByID(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		if _, err := e.AccountByID(ctx, "absent-account"); !errors.Is(err, ErrAccountNotFound) {
			t.Fatalf("missing account by ID: %v", err)
		}
	})
}

func TestIssue(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		token, _ := tokens.New()
		a, err := e.Issue(ctx, Identity{"team", "obpl"}, "OBPL Team", tokens.Hash(token), "operator tool")
		if err != nil || a.Coach != "OBPL Team" || a.Provider != "team" {
			t.Fatalf("issue: %+v, %v", a, err)
		}
		if got, err := e.Account(ctx, tokens.Hash(token)); err != nil || got.ID != a.ID {
			t.Fatalf("issued token: %+v, %v", got, err)
		}
		t2, _ := tokens.New()
		if _, err := e.Issue(ctx, Identity{"qa", "a"}, "obpl team", tokens.Hash(t2), ""); err == nil {
			t.Error("issued a taken name")
		}
		if _, err := e.Issue(ctx, Identity{"team", "obpl"}, "QA Alpha", tokens.Hash(t2), ""); err == nil {
			t.Error("issued a second account for one identity")
		}
		if _, err := e.Issue(ctx, Identity{"qa", "b"}, "QA Beta", tokens.Hash(token), ""); !errors.Is(err, ErrTokenTaken) {
			t.Errorf("issued a token in use: %v", err)
		}
		if _, err := e.Issue(ctx, Identity{"github", "9"}, "QA Gamma", tokens.Hash(t2), ""); err == nil {
			t.Error("issued a github account")
		}
		if _, err := e.Issue(ctx, Identity{"qa", "c"}, "QA Gamma", tokens.Hash(t2), ""); err != nil {
			t.Error(err)
		}
	})
}

// What is stored holds no token, only hashes.
func TestNoTokenIsStored(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		tok1, code1 := login(t, e)
		tok2, _ := login(t, e)
		e.SignUp(ctx, code1, KindCLI, gh, "Big Fish", OpenPass())
		tok3, _ := tokens.New()
		e.Issue(ctx, Identity{"qa", "q"}, "QA Alpha", tokens.Hash(tok3), "")
		dump := e.dump(t)
		if !strings.Contains(dump, "Big Fish") {
			t.Fatalf("the dump holds no account:\n%s", dump)
		}
		for _, tok := range []string{tok1, tok2, tok3} {
			if strings.Contains(dump, tok) || strings.Contains(dump, strings.TrimPrefix(tok, tokens.Prefix)) {
				t.Errorf("a token is stored")
			}
		}
		if strings.Contains(dump, "@") {
			t.Errorf("something like an email is stored:\n%s", dump)
		}
	})
}

func TestATokensUseIsNotedOnceADay(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		_, token := signUp(t, e, gh, "Big Fish")
		created := e.clock.now()
		lastUsed := func() time.Time {
			t.Helper()
			got, err := e.lastUsed(tokens.Hash(token))
			if err != nil {
				t.Fatal(err)
			}
			return got
		}
		e.clock.add(23 * time.Hour)
		e.Account(ctx, tokens.Hash(token))
		if got := lastUsed(); !got.Equal(created) {
			t.Errorf("after 23 hours: last used %v, want %v", got, created)
		}
		e.clock.add(time.Hour)
		e.Account(ctx, tokens.Hash(token))
		if got := lastUsed(); !got.Equal(e.clock.now()) {
			t.Errorf("after a day: last used %v, want %v", got, e.clock.now())
		}
		// A token logged out between its read and its use's note doesn't
		// come back: the note is only for a token still there.
		e.clock.add(25 * time.Hour)
		e.Logout(ctx, tokens.Hash(token))
		e.Account(ctx, tokens.Hash(token))
		if _, err := e.lastUsed(tokens.Hash(token)); !errors.Is(err, ErrNoToken) {
			t.Fatalf("logout left the token: %v", err)
		}
	})
}

// A bot's memory peak is kept as it was published, and a bot published
// without one has none.
func TestABotsMemoryPeakIsKept(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		a, _ := signUp(t, e, gh, "Big Fish")
		measured, not := testBot("fp1"), testBot("fp2")
		measured.MemoryPeak = 5 << 20
		for _, b := range []Bot{measured, not} {
			if _, _, err := e.Publish(ctx, a.ID, b); err != nil {
				t.Fatal(err)
			}
			if got, err := e.Bot(ctx, b.Fingerprint); err != nil || got.MemoryPeak != b.MemoryPeak {
				t.Errorf("%s: a peak of %d, %v", b.Fingerprint, got.MemoryPeak, err)
			}
		}
		pool, err := e.Pool(ctx)
		if err != nil || len(pool) != 2 || pool[0].MemoryPeak+pool[1].MemoryPeak != 5<<20 {
			t.Errorf("pool: %+v, %v", pool, err)
		}
	})
}

// SetMemoryPeak gives a bot its first peak and changes nothing else of it;
// a bot that has one keeps it, and nothing is written.
func TestSetMemoryPeak(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		a, _ := signUp(t, e, gh, "Big Fish")
		for _, fp := range []string{"fp1", "fp2"} {
			if _, _, err := e.Publish(ctx, a.ID, testBot(fp)); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := e.Retire(ctx, a.ID, "fp2"); err != nil {
			t.Fatal(err)
		}
		for _, fp := range []string{"fp1", "fp2"} { // a retired bot's too: it stays retired
			want, err := e.Bot(ctx, fp)
			if err != nil {
				t.Fatal(err)
			}
			want.MemoryPeak = 5 << 20
			got, err := e.SetMemoryPeak(ctx, fp, 5<<20)
			if err != nil || got != want {
				t.Fatalf("%+v, %v; want %+v", got, err, want)
			}
			before := e.dump(t)
			if got, err = e.SetMemoryPeak(ctx, fp, 9<<20); err != nil || got != want {
				t.Errorf("again: %+v, %v; want %+v", got, err, want)
			}
			if got, err = e.Bot(ctx, fp); err != nil || got != want {
				t.Errorf("kept: %+v, %v; want %+v", got, err, want)
			}
			if e.dump(t) != before {
				t.Error("a second peak wrote something")
			}
		}
		if _, err := e.SetMemoryPeak(ctx, "fp3", 5<<20); !errors.Is(err, ErrNotFound) {
			t.Errorf("a bot never published: %v", err)
		}
		if _, err := e.SetMemoryPeak(ctx, "fp1", 0); err == nil {
			t.Error("filed no peak as one")
		}
	})
}
