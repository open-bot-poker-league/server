// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package accounts

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/testtier"
	tokens "github.com/open-bot-poker-league/botpoker/internal/token"
)

// fault sends requests on, and once, for the first commit whose body
// holds match, does before and then loses the answer: the commit happens,
// and the store is told the connection broke. With read set it does so
// for the first read (a batchGet) whose body holds match instead.
type fault struct {
	match  string
	read   bool
	before func()
	fired  atomic.Bool
}

func (f *fault) RoundTrip(r *http.Request) (*http.Response, error) {
	kind := ":commit"
	if f.read {
		kind = ":batchGet"
	}
	if !strings.HasSuffix(r.URL.Path, kind) || f.fired.Load() {
		return http.DefaultTransport.RoundTrip(r)
	}
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	if !strings.Contains(string(body), f.match) || !f.fired.CompareAndSwap(false, true) {
		return http.DefaultTransport.RoundTrip(r)
	}
	if f.before != nil {
		f.before()
	}
	resp, err := http.DefaultTransport.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	resp.Body.Close()
	return nil, errors.New("connection reset (the test's)")
}

// faulty is a Firestore store whose commits go through f, and one that
// reads the same database directly.
func faulty(t *testing.T, f *fault) (*Firestore, *Firestore) {
	testtier.Push(t)
	t.Parallel()
	s := firestore(t, f)
	direct := *s
	direct.client = &http.Client{Timeout: 30 * time.Second}
	return s, &direct
}

func TestFirestoreSignUpWhoseAnswerIsLost(t *testing.T) {
	f := &fault{match: "coach_names/"}
	s, direct := faulty(t, f)
	token, code := login(t, s)
	a, err := s.SignUp(ctx, code, KindCLI, gh, "Big Fish", OpenPass())
	if err != nil || !f.fired.Load() {
		t.Fatalf("sign-up: %v (fault fired %v)", err, f.fired.Load())
	}
	if got, err := direct.Account(ctx, tokens.Hash(token)); err != nil || got.ID != a.ID {
		t.Fatalf("its token: %+v, %v", got, err)
	}
	if n := strings.Count(dumpFirestore(t, direct, ""), `"provider_uid"`); n != 1 {
		t.Fatalf("%d accounts", n)
	}
}

func TestFirestoreSignInWhoseAnswerIsLost(t *testing.T) {
	f := &fault{match: "/tokens/"}
	s, direct := faulty(t, f)
	_, code := login(t, direct)
	a, err := direct.SignUp(ctx, code, KindCLI, gh, "Big Fish", OpenPass())
	if err != nil {
		t.Fatal(err)
	}
	token, code := login(t, direct)
	if got, err := s.SignIn(ctx, code, KindCLI, gh); err != nil || got.ID != a.ID || !f.fired.Load() {
		t.Fatalf("sign-in: %+v, %v (fault fired %v)", got, err, f.fired.Load())
	}
	if got, err := direct.Account(ctx, tokens.Hash(token)); err != nil || got.ID != a.ID {
		t.Fatalf("its token: %+v, %v", got, err)
	}
}

func TestFirestorePublishWhoseAnswerIsLost(t *testing.T) {
	f := &fault{match: "fingerprints/"}
	s, direct := faulty(t, f)
	a, token := signUp(t, direct, gh, "Big Fish")
	b, _, err := s.Publish(ctx, a.ID, testBot("fp1"))
	if err != nil || b.Account != a.ID || !f.fired.Load() {
		t.Fatalf("publish: %+v, %v (fault fired %v)", b, err, f.fired.Load())
	}
	// Counted once: the retry saw its own bot, and didn't publish again.
	if got, _ := direct.Account(ctx, tokens.Hash(token)); got.ActiveBots != 1 {
		t.Fatalf("active_bots %d", got.ActiveBots)
	}
	// Another publish of the same fingerprint from the same account, but a
	// different upload, is a second publish: refused.
	again := testBot("fp1")
	again.Upload = "another"
	var ex *ExistsError
	if _, _, err := direct.Publish(ctx, a.ID, again); !errors.As(err, &ex) || ex.Existing.Upload != b.Upload {
		t.Fatalf("a second upload of a published bot: %v", err)
	}
}

// active is how many of account's bots are active, as listed.
func active(t *testing.T, s Store, account string) int {
	t.Helper()
	bots, err := s.Bots(ctx, account)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, b := range bots {
		if b.Active {
			n++
		}
	}
	return n
}

// A retire whose answer is lost is tried again, sees its own work, and
// counts the bot off once.
func TestFirestoreRetireWhoseAnswerIsLost(t *testing.T) {
	f := &fault{match: "/bots/fp1"}
	s, direct := faulty(t, f)
	a, token := signUp(t, direct, gh, "Big Fish")
	for _, fp := range []string{"fp1", "fp2"} {
		if _, _, err := direct.Publish(ctx, a.ID, testBot(fp)); err != nil {
			t.Fatal(err)
		}
	}
	f.fired.Store(false) // the publishes went direct, but be sure
	b, after, err := s.Retire(ctx, a.ID, "fp1")
	if err != nil || b.Active || after.ActiveBots != 1 || !f.fired.Load() {
		t.Fatalf("retire: %+v, %+v, %v (fault fired %v)", b, after, err, f.fired.Load())
	}
	if got, _ := direct.Account(ctx, tokens.Hash(token)); got.ActiveBots != 1 || active(t, direct, a.ID) != 1 {
		t.Fatalf("active_bots %d, %d active bots", got.ActiveBots, active(t, direct, a.ID))
	}
	// And the caller's own retry, as after a lost HTTP answer: the same.
	b, after, err = direct.Retire(ctx, a.ID, "fp1")
	if err != nil || b.Active || after.ActiveBots != 1 {
		t.Fatalf("retried: %+v, %+v, %v", b, after, err)
	}
}

// Another retire of the same bot lands between a retire's read and its
// commit: the bot comes off the count once.
func TestFirestoreTwoRetiresOfOneBot(t *testing.T) {
	f := &fault{match: "/bots/fp1"}
	s, direct := faulty(t, f)
	a, token := signUp(t, direct, gh, "Big Fish")
	for _, fp := range []string{"fp1", "fp2"} {
		if _, _, err := direct.Publish(ctx, a.ID, testBot(fp)); err != nil {
			t.Fatal(err)
		}
	}
	f.before = func() {
		if _, after, err := direct.Retire(ctx, a.ID, "fp1"); err != nil || after.ActiveBots != 1 {
			t.Errorf("the retire in between: %+v, %v", after, err)
		}
	}
	if b, after, err := s.Retire(ctx, a.ID, "fp1"); err != nil || b.Active || after.ActiveBots != 1 || !f.fired.Load() {
		t.Fatalf("retire: %+v, %+v, %v (fault fired %v)", b, after, err, f.fired.Load())
	}
	if got, _ := direct.Account(ctx, tokens.Hash(token)); got.ActiveBots != 1 || active(t, direct, a.ID) != 1 {
		t.Fatalf("active_bots %d, %d active bots", got.ActiveBots, active(t, direct, a.ID))
	}
}

// Another retire of an account's only active bot lands between a retire's
// read of the bot and its read of the account, which then counts none
// active: that is a retire that lost a race, not a count gone wrong. It
// reads again and answers as for a bot retired already.
func TestFirestoreTwoRetiresOfTheLastBot(t *testing.T) {
	f := &fault{match: "no read holds this", read: true}
	s, direct := faulty(t, f)
	a, token := signUp(t, direct, gh, "Big Fish")
	if _, _, err := direct.Publish(ctx, a.ID, testBot("fp1")); err != nil {
		t.Fatal(err)
	}
	f.before = func() {
		if _, after, err := direct.Retire(ctx, a.ID, "fp1"); err != nil || after.ActiveBots != 0 {
			t.Errorf("the retire in between: %+v, %v", after, err)
		}
	}
	f.match = "/accounts/" + a.ID + `"` // the account's own document, not one under it
	b, after, err := s.Retire(ctx, a.ID, "fp1")
	if err != nil || b.Active || after.ActiveBots != 0 || !f.fired.Load() {
		t.Fatalf("retire: %+v, %+v, %v (fault fired %v)", b, after, err, f.fired.Load())
	}
	if got, _ := direct.Account(ctx, tokens.Hash(token)); got.ActiveBots != 0 || active(t, direct, a.ID) != 0 {
		t.Fatalf("active_bots %d, %d active bots", got.ActiveBots, active(t, direct, a.ID))
	}
}

// A publish lands between a retire's read and its commit, and a retire
// between a publish's: each decides again on what is there, and the count
// is the number of active bots.
func TestFirestoreARetireAndAPublishCross(t *testing.T) {
	f := &fault{match: "/bots/fp1"}
	s, direct := faulty(t, f)
	a, token := signUp(t, direct, gh, "Big Fish")
	for _, fp := range []string{"fp1", "fp2", "fp3"} {
		if _, _, err := direct.Publish(ctx, a.ID, testBot(fp)); err != nil {
			t.Fatal(err)
		}
	}
	f.before = func() {
		if _, _, err := direct.Publish(ctx, a.ID, testBot("fp4")); err != nil {
			t.Errorf("the publish in between: %v", err)
		}
	}
	if _, after, err := s.Retire(ctx, a.ID, "fp1"); err != nil || after.ActiveBots != 3 || !f.fired.Load() {
		t.Fatalf("a retire a publish crossed: %+v, %v (fault fired %v)", after, err, f.fired.Load())
	}
	if got, _ := direct.Account(ctx, tokens.Hash(token)); got.ActiveBots != 3 || active(t, direct, a.ID) != 3 {
		t.Fatalf("active_bots %d, %d active bots", got.ActiveBots, active(t, direct, a.ID))
	}

	f.match, f.before = "fingerprints/fp5", func() {
		if _, _, err := direct.Retire(ctx, a.ID, "fp2"); err != nil {
			t.Errorf("the retire in between: %v", err)
		}
	}
	f.fired.Store(false)
	if _, _, err := s.Publish(ctx, a.ID, testBot("fp5")); err != nil || !f.fired.Load() {
		t.Fatalf("a publish a retire crossed: %v (fault fired %v)", err, f.fired.Load())
	}
	if got, _ := direct.Account(ctx, tokens.Hash(token)); got.ActiveBots != 3 || active(t, direct, a.ID) != 3 {
		t.Fatalf("active_bots %d, %d active bots", got.ActiveBots, active(t, direct, a.ID))
	}
}

func TestFirestoreStartLoginWhoseAnswerIsLost(t *testing.T) {
	f := &fault{match: "device_codes/"}
	s, _ := faulty(t, f)
	token, code := login(t, s)
	if !f.fired.Load() {
		t.Fatal("the fault didn't fire")
	}
	if done, _, err := s.Poll(ctx, code, tokens.Hash(token)); done || err != nil {
		t.Fatalf("the code given after a lost answer: %v %v", done, err)
	}
	if n := strings.Count(dumpFirestore(t, s, ""), "token_hash"); n != 1 {
		t.Fatalf("a sign-in whose answer was lost made %d codes", n)
	}
}

// A token logged out between Account's read and its note of the use stays
// logged out.
func TestFirestoreATokensUseIsNotNotedAfterLogout(t *testing.T) {
	var token string
	f := &fault{match: "last_used_at"}
	s, direct := faulty(t, f)
	c := &clock{t: time.Date(2027, 1, 4, 12, 0, 0, 0, time.UTC)}
	s.now, direct.now = c.now, c.now
	_, token = signUp(t, direct, gh, "Big Fish")
	f.match = `"updateMask"` // only the note has a mask and no other write
	f.before = func() { direct.Logout(ctx, tokens.Hash(token)) }
	c.add(25 * time.Hour)
	if _, err := s.Account(ctx, tokens.Hash(token)); err != nil || !f.fired.Load() {
		t.Fatalf("the use: %v (fault fired %v)", err, f.fired.Load())
	}
	if _, err := direct.Account(ctx, tokens.Hash(token)); !errors.Is(err, ErrNoToken) {
		t.Fatalf("the logged-out token: %v", err)
	}
}

// counted counts the requests it sends on.
type counted struct{ n atomic.Int64 }

func (c *counted) RoundTrip(r *http.Request) (*http.Response, error) {
	c.n.Add(1)
	return http.DefaultTransport.RoundTrip(r)
}

// A commit that succeeds ends its operation: nothing is read again or
// tried again after it.
func TestFirestoreASuccessfulCommitEndsIt(t *testing.T) {
	testtier.Push(t)
	t.Parallel()
	c := &counted{}
	s := firestore(t, c)
	c.n.Store(0)
	login(t, s)
	if n := c.n.Load(); n != 1 {
		t.Fatalf("starting a sign-in sent %d requests, want its one commit", n)
	}
}

// before is a transport that runs once, the first time the store lists
// an account's bots, before that request goes out: what another caller
// does between a publish's count and its listing.
type before struct{ once func() error }

func (b *before) RoundTrip(r *http.Request) (*http.Response, error) {
	if b.once != nil && strings.Contains(r.URL.Path, "/accounts/") && strings.HasSuffix(r.URL.Path, ":runQuery") {
		fn := b.once
		b.once = nil
		if err := fn(); err != nil {
			return nil, err
		}
	}
	return http.DefaultTransport.RoundTrip(r)
}

// A bot of the name filed between a publish's count and its listing:
// the publish reads again and replaces it, rather than
// calling the count wrong.
func TestFirestoreAPublishBetweenTheCountAndTheListing(t *testing.T) {
	rt := &before{}
	f := firestore(t, rt)
	a, _ := signUp(t, f, gh, "Big Fish")
	direct := *f
	direct.client = &http.Client{Timeout: 10 * time.Second}
	rt.once = func() error {
		_, _, err := direct.Publish(ctx, a.ID, named("first", "Perch"))
		return err
	}
	_, retired, err := f.Publish(ctx, a.ID, named("second", "PERCH"))
	if rt.once != nil || err != nil || len(retired) != 1 || retired[0].Fingerprint != "first" {
		t.Fatalf("retired %+v, %v", retired, err)
	}
}

// botReads counts the bot documents the store is answered with.
type botReads struct{ n atomic.Int64 }

func (b *botReads) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return nil, err
	}
	b.n.Add(int64(len(botDocument.FindAll(raw, -1))))
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	return resp, nil
}

var botDocument = regexp.MustCompile(`"name": *"[^"]*/documents/accounts/[^/"]+/bots/[^/"]+"`)

// A publish reads the coach's active bots, not the retired ones, however
// many versions there have been; and it still replaces the old version.
func TestFirestoreAPublishReadsNoRetiredBots(t *testing.T) {
	testtier.Push(t)
	t.Parallel()
	reads := &botReads{}
	f := firestore(t, reads)
	a, _ := signUp(t, f, gh, "Big Fish")
	if _, _, err := f.Publish(ctx, a.ID, named("other", "Other")); err != nil {
		t.Fatal(err)
	}
	const versions = 12
	for i := range versions {
		reads.n.Store(0)
		_, retired, err := f.Publish(ctx, a.ID, named(fmt.Sprintf("v%02d", i), "Perch"))
		if err != nil || len(retired) != min(i, 1) {
			t.Fatalf("version %d: retired %+v, %v", i, retired, err)
		}
		if n, want := reads.n.Load(), int64(1+min(i, 1)); n != want {
			t.Fatalf("version %d read %d of the coach's bots, want the %d active", i, n, want)
		}
	}
	reads.n.Store(0)
	active, err := f.ActiveBots(ctx, a.ID)
	if err != nil || len(active) != 2 || reads.n.Load() != 2 {
		t.Fatalf("active bots: %+v, %v, %d read", active, err, reads.n.Load())
	}
	if all, err := f.Bots(ctx, a.ID); err != nil || len(all) != versions+1 {
		t.Fatalf("all bots: %d, %v", len(all), err)
	}
}

// At the cap, the old bot of the name retired between a publish's count
// and its listing: the publish reads again and is filed
// into the room the retire made, not refused.
func TestFirestoreARetireBetweenTheCountAndTheListing(t *testing.T) {
	rt := &before{}
	f := firestore(t, rt)
	a, token := signUp(t, f, gh, "Big Fish")
	direct := *f
	direct.client = &http.Client{Timeout: 10 * time.Second}
	for i := range MaxActiveBots - 1 {
		if _, _, err := f.Publish(ctx, a.ID, named(fmt.Sprintf("other%d", i), fmt.Sprintf("Other %d", i))); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := f.Publish(ctx, a.ID, named("original", "Perch")); err != nil {
		t.Fatal(err)
	}
	rt.once = func() error {
		_, _, err := direct.Retire(ctx, a.ID, "original")
		return err
	}
	b, retired, err := f.Publish(ctx, a.ID, named("newperch", "PERCH"))
	if rt.once != nil || err != nil || !b.Active || len(retired) != 0 {
		t.Fatalf("%+v, retired %+v, %v", b, retired, err)
	}
	counts(t, &env{Store: f}, token, MaxActiveBots)
}

// commits counts the commits whose body holds match, doing before ahead
// of the first one.
type commits struct {
	match  string
	before func()
	n      atomic.Int32
}

func (c *commits) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasSuffix(r.URL.Path, ":commit") {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		if strings.Contains(string(body), c.match) && c.n.Add(1) == 1 && c.before != nil {
			c.before()
		}
	}
	return http.DefaultTransport.RoundTrip(r)
}

// Another session's return, filed between this return's read and its
// commit, adds to the same defenders' stats and voids nothing: the
// return commits at its first try, and both are counted.
func TestFirestoreReturnsOfTwoSessionsSharingDefenders(t *testing.T) {
	testtier.Push(t)
	t.Parallel()
	c := &commits{match: "no commit yet"}
	e := firestore(t, c)
	direct := *e
	direct.client = &http.Client{Timeout: 30 * time.Second}
	var accs []string
	for k := range 2 {
		a, _ := signUp(t, e, Identity{"github", fmt.Sprint(7100 + k)}, fmt.Sprintf("Fish %d", k))
		s := newSession(fmt.Sprintf("s%d", k), a.ID, 2, e.now())
		s.Challenger = fmt.Sprintf("ch%d", k)
		for i := range s.Tables {
			s.Tables[i].Seats[0] = s.Challenger
		}
		if _, err := e.IssueSession(ctx, s); err != nil {
			t.Fatal(err)
		}
		accs = append(accs, a.ID)
	}
	seats := func(k int) []string { return []string{fmt.Sprintf("ch%d", k), "d0", "d1", "d2", "d3", "d4"} }
	c.before = func() {
		if o, err := direct.ReturnTable(ctx, accs[1], "s1", 1, returned(seats(1), "b", e.now())); o != Accepted || err != nil {
			t.Errorf("the other session's return: %v %v", o, err)
		}
	}
	c.match = "sessions/s0"
	if o, err := e.ReturnTable(ctx, accs[0], "s0", 1, returned(seats(0), "a", e.now())); o != Accepted || err != nil {
		t.Fatalf("the return: %v %v", o, err)
	}
	if n := c.n.Load(); n != 1 {
		t.Fatalf("the return took %d commits", n)
	}
	if st, _ := direct.BotStats(ctx, "d0"); st.Rows != 2 || st.Sum != -2 {
		t.Fatalf("d0: %+v", st)
	}
}

// A touch that loses its answer, and one racing a logout: the visitor is
// signed in for that request, not renewed, and an ended token stays ended.
func TestFirestoreWebTouchThatFails(t *testing.T) {
	t.Run("answer lost", func(t *testing.T) {
		f := &fault{match: "expires_at"}
		s, direct := faulty(t, f)
		c := &clock{t: time.Date(2027, 1, 4, 12, 0, 0, 0, time.UTC)}
		s.now, direct.now = c.now, c.now
		a, web := webSignUp(t, direct, gh, "Big Fish")
		c.add(2 * 24 * time.Hour)
		got, renewed, err := s.AccountForWeb(ctx, tokens.Hash(web))
		if err != nil || got.ID != a.ID || renewed || !f.fired.Load() {
			t.Fatalf("AccountForWeb = %v, %v, %v (fired %v)", got, renewed, err, f.fired.Load())
		}
	})
	t.Run("logged out meanwhile", func(t *testing.T) {
		f := &fault{match: "expires_at"}
		s, direct := faulty(t, f)
		c := &clock{t: time.Date(2027, 1, 4, 12, 0, 0, 0, time.UTC)}
		s.now, direct.now = c.now, c.now
		_, web := webSignUp(t, direct, gh, "Big Fish")
		f.before = func() { direct.Logout(ctx, tokens.Hash(web)) }
		c.add(2 * 24 * time.Hour)
		if _, renewed, _ := s.AccountForWeb(ctx, tokens.Hash(web)); renewed || !f.fired.Load() {
			t.Fatalf("renewed %v (fired %v)", renewed, f.fired.Load())
		}
		if d, err := direct.get(ctx, "tokens/"+hexHash(tokens.Hash(web))); err != nil || d != nil {
			t.Fatalf("the touch brought back a logged-out token: %v, %v", d, err)
		}
	})
	t.Run("expired ends without a touch", func(t *testing.T) {
		f := &fault{match: "last_used_at"}
		s, direct := faulty(t, f)
		c := &clock{t: time.Date(2027, 1, 4, 12, 0, 0, 0, time.UTC)}
		s.now, direct.now = c.now, c.now
		_, web := webSignUp(t, direct, gh, "Big Fish")
		c.add(WebLife + time.Second)
		if _, _, err := s.AccountForWeb(ctx, tokens.Hash(web)); !errors.Is(err, ErrNoToken) {
			t.Fatalf("AccountForWeb = %v", err)
		}
		if f.fired.Load() {
			t.Fatal("an expired token's lookup wrote its last use")
		}
		if d, err := direct.get(ctx, "tokens/"+hexHash(tokens.Hash(web))); err != nil || d != nil {
			t.Fatalf("the expired token is still there: %v, %v", d, err)
		}
	})
}

// LogoutWeb deletes on the version it checked: a use noted in between
// makes it read again and still end the token; a lost answer is fine.
func TestFirestoreLogoutWebRaces(t *testing.T) {
	t.Run("used meanwhile", func(t *testing.T) {
		f := &fault{match: "delete"}
		s, direct := faulty(t, f)
		c := &clock{t: time.Date(2027, 1, 4, 12, 0, 0, 0, time.UTC)}
		s.now, direct.now = c.now, c.now
		_, web := webSignUp(t, direct, gh, "Big Fish")
		c.add(2 * 24 * time.Hour)
		f.before = func() {
			if _, renewed, err := direct.AccountForWeb(ctx, tokens.Hash(web)); err != nil || !renewed {
				t.Errorf("the use in between: %v, %v", renewed, err)
			}
		}
		if err := s.LogoutWeb(ctx, tokens.Hash(web)); err != nil || !f.fired.Load() {
			t.Fatalf("LogoutWeb = %v (fired %v)", err, f.fired.Load())
		}
		if d, err := direct.get(ctx, "tokens/"+hexHash(tokens.Hash(web))); err != nil || d != nil {
			t.Fatalf("the token outlived its sign-out: %v, %v", d, err)
		}
	})
	t.Run("answer lost", func(t *testing.T) {
		f := &fault{match: "delete"}
		s, direct := faulty(t, f)
		_, web := webSignUp(t, direct, gh, "Big Fish")
		if err := s.LogoutWeb(ctx, tokens.Hash(web)); err != nil || !f.fired.Load() {
			t.Fatalf("LogoutWeb = %v (fired %v)", err, f.fired.Load())
		}
		if d, _ := direct.get(ctx, "tokens/"+hexHash(tokens.Hash(web))); d != nil {
			t.Fatal("still there")
		}
	})
}

// The commit's answer is lost, or another write to the bot lands between
// the read and the commit: the peak is filed once, over nothing else.
func TestFirestoreSetMemoryPeakRaces(t *testing.T) {
	for _, how := range []string{"the answer is lost", "a retire lands first", "another peak lands first"} {
		t.Run(how, func(t *testing.T) {
			f := &fault{match: "memory_peak"}
			s, direct := faulty(t, f)
			a, _ := signUp(t, direct, gh, "Big Fish")
			if _, _, err := direct.Publish(ctx, a.ID, testBot("fp1")); err != nil {
				t.Fatal(err)
			}
			want := int64(5 << 20)
			switch how {
			case "a retire lands first":
				f.before = func() {
					if _, _, err := direct.Retire(ctx, a.ID, "fp1"); err != nil {
						t.Error(err)
					}
				}
			case "another peak lands first":
				want = 9 << 20
				f.before = func() {
					if _, err := direct.SetMemoryPeak(ctx, "fp1", want); err != nil {
						t.Error(err)
					}
				}
			}
			got, err := s.SetMemoryPeak(ctx, "fp1", 5<<20)
			if err != nil || got.MemoryPeak != want || !f.fired.Load() {
				t.Fatalf("%+v, %v (fault fired %v)", got, err, f.fired.Load())
			}
			kept, err := direct.Bot(ctx, "fp1")
			if err != nil || kept != got || kept.Active != (how != "a retire lands first") {
				t.Errorf("kept %+v, %v; answered %+v", kept, err, got)
			}
		})
	}
}
