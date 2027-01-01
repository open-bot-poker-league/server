// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/limits"
	"github.com/open-bot-poker-league/botpoker/internal/testtier"
	"github.com/open-bot-poker-league/botpoker/internal/token"
	"github.com/open-bot-poker-league/botpoker/server/accounts"
	"github.com/open-bot-poker-league/botpoker/server/accounts/firestoretest"
	"github.com/open-bot-poker-league/botpoker/server/store/gcstest"
)

// call sends a request with tok as its bearer token ("" for none), and
// gives back the status and the JSON answer (nil for none).
func call(t *testing.T, method, url, tok string, body []byte) (int, any) {
	t.Helper()
	req, err := http.NewRequest(method, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var v any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &v); err != nil {
			t.Fatalf("%s %s: %d, not JSON: %q", method, url, resp.StatusCode, raw)
		}
	}
	return resp.StatusCode, v
}

func newToken(t *testing.T) string {
	tok, err := token.New()
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// Every route that needs a coach answers 401, saying to sign in, to no
// token, a token that is no one's, and one logged out; an old botpoker
// reads the error.
func TestRoutesThatNeedSignIn(t *testing.T) {
	t.Parallel()
	url, _, s := startWith(t, "")
	gone := newToken(t)
	signUp(t, s, "gone", gone)
	if code, _ := call(t, http.MethodDelete, url+"/v1/tokens/current", gone, nil); code != http.StatusNoContent {
		t.Fatalf("logout: %d", code)
	}
	for _, tok := range []string{"", "not-a-token", newToken(t), gone, testToken[:len(testToken)-1]} {
		for _, route := range []struct{ method, path string }{
			{http.MethodPost, "/v1/bots"}, {http.MethodGet, "/v1/me"},
			{http.MethodPost, "/v1/sessions"}, {http.MethodGet, "/v1/sessions/current"},
			{http.MethodPost, "/v1/sessions/x/tables/1"}, {http.MethodPost, "/v1/sessions/x/abandon"},
			{http.MethodGet, "/v1/my/bots"}, {http.MethodDelete, "/v1/tokens/current"},
			{http.MethodPost, "/v1/my/bots/" + fpOf(t, wasmOf("any"), nil) + "/retire"},
		} {
			code, ans := call(t, route.method, url+route.path, tok, []byte("{}"))
			m, _ := ans.(map[string]any)
			if code != http.StatusUnauthorized || m["login"] != true || !strings.Contains(fmt.Sprint(m["error"]), "botpoker login") {
				t.Errorf("%s %s with token %.10q: %d %v", route.method, route.path, tok, code, ans)
			}
		}
	}
	// Open to all: the pool, downloads, feedback.
	if code, _ := call(t, http.MethodGet, url+"/v1/pool", "", nil); code != http.StatusOK {
		t.Errorf("pool: %d", code)
	}
}

func TestMeMyBotsAndLogout(t *testing.T) {
	t.Parallel()
	url, _, s := startWith(t, "")
	bob := newToken(t)
	signUp(t, s, "Big Bob", bob)
	code, ans := call(t, http.MethodGet, url+"/v1/me", bob, nil)
	if m, _ := ans.(map[string]any); code != http.StatusOK || m["coach"] != "Big Bob" || m["active_bots"] != float64(0) || m["max_active_bots"] != float64(10) {
		t.Fatalf("me: %d %v", code, ans)
	}
	publish(t, url, "perch", wasmOf("perch"), nil) // ann's
	fps := []string{}
	for _, n := range []string{"one", "two"} {
		fps = append(fps, publishAs(t, url, bob, n, wasmOf(n), nil))
	}
	code, ans = call(t, http.MethodGet, url+"/v1/my/bots", bob, nil)
	list, _ := ans.([]any)
	if code != http.StatusOK || len(list) != 2 {
		t.Fatalf("my bots: %d %v", code, ans)
	}
	first, _ := list[0].(map[string]any)
	if first["fingerprint"] != fps[1] || first["name"] != "two" || first["active"] != true || first["version"] != "1.0.0" || first["shared_at"] == nil || len(first) != 5 {
		t.Fatalf("my newest bot: %v", first)
	}
	if code, ans := call(t, http.MethodGet, url+"/v1/me", bob, nil); code != http.StatusOK || ans.(map[string]any)["active_bots"] != float64(2) {
		t.Fatalf("me after two publishes: %d %v", code, ans)
	}
	if code, _ := call(t, http.MethodDelete, url+"/v1/tokens/current", bob, nil); code != http.StatusNoContent {
		t.Fatalf("logout: %d", code)
	}
	if code, _ := call(t, http.MethodGet, url+"/v1/me", bob, nil); code != http.StatusUnauthorized {
		t.Fatalf("me after logout: %d", code)
	}
	if code, _ := call(t, http.MethodGet, url+"/v1/me", testToken, nil); code != http.StatusOK {
		t.Fatalf("another coach's token after a logout: %d", code)
	}
}

// retireURL is the route that retires the bot with fingerprint fp.
func retireURL(url, fp string) string { return url + "/v1/my/bots/" + fp + "/retire" }

// A coach retires one of their own bots: it leaves the pool and the
// coach's count, once however often it is asked; runs that hold it can
// still download it and return their tables; its files can't be published again.
func TestRetire(t *testing.T) {
	t.Parallel()
	url, _, s := startWith(t, "")
	bob := newToken(t)
	signUp(t, s, "Big Bob", bob)
	anns := publish(t, url, "perch", wasmOf("perch"), nil)
	var bobs []string
	for _, n := range []string{"a", "b", "c", "d", "e", "f"} {
		bobs = append(bobs, publishAs(t, url, bob, n, wasmOf(n), nil))
	}
	want := map[string]any{"fingerprint": bobs[1], "name": "b", "version": "1.0.0", "active": false, "active_bots": float64(5), "max_active_bots": float64(10)}
	for range 2 { // the second is a retry: the same answer
		code, ans := call(t, http.MethodPost, retireURL(url, bobs[1]), bob, nil)
		if code != http.StatusOK || !reflect.DeepEqual(ans, any(want)) {
			t.Fatalf("retire: %d %v, want %v", code, ans, want)
		}
		if code, ans := call(t, http.MethodGet, url+"/v1/me", bob, nil); code != http.StatusOK || ans.(map[string]any)["active_bots"] != float64(5) {
			t.Fatalf("me after a retire: %d %v", code, ans)
		}
	}
	_, pool := get(t, url+"/v1/pool")
	if strings.Contains(string(pool), bobs[1]) || strings.Count(string(pool), `"coach":"Big Bob"`) != 5 || !strings.Contains(string(pool), anns) {
		t.Fatalf("the pool after a retire: %s", pool)
	}
	_, ans := call(t, http.MethodGet, url+"/v1/my/bots", bob, nil)
	list, _ := ans.([]any)
	states := map[string]any{}
	for _, b := range list {
		states[b.(map[string]any)["fingerprint"].(string)] = b.(map[string]any)["active"]
	}
	if len(states) != 6 || states[bobs[1]] != false || states[bobs[0]] != true {
		t.Fatalf("bob's bots after a retire: %v", ans)
	}

	// A session that drew it already: its files still download, and its
	// tables, which seat it, are still taken.
	if code, got := get(t, url+"/v1/bots/"+bobs[1]+"/wasm"); code != http.StatusOK || !bytes.Equal(got, wasmOf("b")) {
		t.Fatalf("a retired bot's wasm: %d %q", code, got)
	}
	ann, _ := s.accounts.Account(t.Context(), token.Hash(testToken))
	ss := accounts.Session{ID: "s-retired", Account: ann.ID, Challenger: anns, Defenders: []string{bobs[1]}, State: accounts.SessionOpen,
		ExpiresAt: s.clock().Add(time.Hour), Tables: []accounts.Table{{N: 1, Hands: 10, Seats: []string{anns, bobs[1]}, Status: accounts.TableIssued}}}
	if _, err := s.accounts.IssueSession(t.Context(), ss); err != nil {
		t.Fatal(err)
	}
	if code, ans := call(t, http.MethodPost, url+"/v1/sessions/s-retired/tables/1", testToken, encode(t, tableOf(ss.Tables[0].Seats, 10, 1))); code != http.StatusCreated {
		t.Fatalf("a table with a retired defender: %d %v", code, ans)
	}
	// Its files can't be published again, by anyone, and the refusal says why;
	// a bot still in the pool is refused without that mark.
	for _, tok := range []string{bob, testToken} {
		code, ans := postAs(t, url, tok, "", metaPart("b", bobs[1]), part{"wasm", bytes.NewReader(wasmOf("b"))})
		old, _ := ans["existing"].(map[string]any)
		if code != http.StatusConflict || ans["retired"] != true || !strings.Contains(fmt.Sprint(ans["error"]), "has been retired") || old["fingerprint"] != bobs[1] || old["coach"] != "Big Bob" || len(ans) != 3 {
			t.Fatalf("a retired bot published again: %d %v", code, ans)
		}
	}
	if code, ans := postAs(t, url, bob, "", metaPart("a", bobs[0]), part{"wasm", bytes.NewReader(wasmOf("a"))}); code != http.StatusConflict || len(ans) != 2 || strings.Contains(fmt.Sprint(ans["error"]), "retired") {
		t.Fatalf("a pool bot published again: %d %v", code, ans)
	}

	// Not bob's to retire: ann's bot and no one's get one answer, 404,
	// and ann's bot stays; what is not a fingerprint is told so.
	nobodys := fpOf(t, wasmOf("nobody's"), nil)
	var said []string
	for _, fp := range []string{anns, nobodys} {
		code, ans := call(t, http.MethodPost, retireURL(url, fp), bob, nil)
		m, _ := ans.(map[string]any)
		if code != http.StatusNotFound || len(m) != 1 {
			t.Fatalf("retiring %s as bob: %d %v", fp, code, ans)
		}
		said = append(said, strings.ReplaceAll(fmt.Sprint(m["error"]), fp[:12], "FP"))
	}
	if said[0] != said[1] || !strings.Contains(said[0], "you have no bot FP") {
		t.Fatalf("another coach's bot and no one's are told apart: %q", said)
	}
	for _, fp := range []string{bobs[0][:12], strings.ToUpper(bobs[0]), bobs[0] + "0", strings.Repeat("g", 64), "x"} {
		code, ans := call(t, http.MethodPost, retireURL(url, fp), bob, nil)
		if m, _ := ans.(map[string]any); code != http.StatusBadRequest || !strings.Contains(fmt.Sprint(m["error"]), "not a fingerprint") {
			t.Errorf("retiring %q: %d %v", fp, code, ans)
		}
	}
	if code, ans := call(t, http.MethodGet, url+"/v1/me", testToken, nil); code != http.StatusOK || ans.(map[string]any)["active_bots"] != float64(1) {
		t.Fatalf("ann after bob's tries: %d %v", code, ans)
	}
	if code, ans := call(t, http.MethodGet, url+"/v1/me", bob, nil); code != http.StatusOK || ans.(map[string]any)["active_bots"] != float64(5) {
		t.Fatalf("bob after his tries: %d %v", code, ans)
	}
}

// A coach at the cap is told how to make room, and a retire makes it.
func TestRetireMakesRoomForAPublish(t *testing.T) {
	t.Parallel()
	url, _, s := startWith(t, "")
	tok := newToken(t)
	signUp(t, s, "Full", tok)
	var fps []string
	for i := range accounts.MaxActiveBots {
		fps = append(fps, publishAs(t, url, tok, fmt.Sprint("bot", i), wasmOf(fmt.Sprint("bot", i)), nil))
	}
	wasm := wasmOf("eleventh")
	code, ans := postAs(t, url, tok, "", metaPart("eleventh", fpOf(t, wasm, nil)), part{"wasm", bytes.NewReader(wasm)})
	if code != http.StatusForbidden || !strings.Contains(fmt.Sprint(ans["error"]), "`botpoker retire`") || strings.Contains(fmt.Sprint(ans["error"]), "later") {
		t.Fatalf("an eleventh publish: %d %v", code, ans)
	}
	if code, ans := call(t, http.MethodPost, retireURL(url, fps[4]), tok, nil); code != http.StatusOK || ans.(map[string]any)["active_bots"] != float64(accounts.MaxActiveBots-1) {
		t.Fatalf("retire at the cap: %d %v", code, ans)
	}
	publishAs(t, url, tok, "eleventh", wasm, nil)
	if code, ans := call(t, http.MethodGet, url+"/v1/me", tok, nil); code != http.StatusOK || ans.(map[string]any)["active_bots"] != float64(accounts.MaxActiveBots) {
		t.Fatalf("me, full again: %d %v", code, ans)
	}
}

// publishAs is publish as the coach with token tok, sending botpoker's
// User-Agent.
func publishAs(t *testing.T, url, tok, name string, wasm, data []byte) string {
	t.Helper()
	fp := fpOf(t, wasm, data)
	code, ans := postAs(t, url, tok, "botpoker/1.2.3", metaPart(name, fp), part{"wasm", bytes.NewReader(wasm)}, part{"data.tar", bytes.NewReader(data)})
	if code != http.StatusCreated {
		t.Fatalf("publish %s: %d %v", name, code, ans)
	}
	return fp
}

// A bot is its signed-in coach's, whatever its meta says, and keeps the
// botpoker that published it.
func TestAPublishedBotIsItsCoachs(t *testing.T) {
	t.Parallel()
	url, _, s := startWith(t, "")
	bob := newToken(t)
	b := signUp(t, s, "Big Bob", bob)
	fp := publishAs(t, url, bob, "perch", wasmOf("perch"), nil) // its meta says coach ann
	got, err := s.accounts.Bot(context.Background(), fp)
	if err != nil || got.Coach != "Big Bob" || got.Account != b.ID || got.SDK != "botpoker/1.2.3" {
		t.Fatalf("the bot: %+v, %v", got, err)
	}
	_, body := get(t, url+"/v1/pool")
	if !strings.Contains(string(body), `"coach":"Big Bob"`) || strings.Contains(string(body), "ann") {
		t.Fatalf("pool: %s", body)
	}
	for ua, want := range map[string]string{"botpoker/1.2.3": "botpoker/1.2.3", "curl/8": "", "botpoker/": "", "botpoker/1 2": "", "botpoker/" + strings.Repeat("1", 65): ""} {
		r, _ := http.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set("User-Agent", ua)
		if got := sdk(r); got != want {
			t.Errorf("sdk(%q) = %q", ua, got)
		}
	}
}

// A coach at the cap is refused once the meta part names a bot that
// replaces none of theirs, before the wasm is read: nothing is stored.
func TestTheCapRefusesBeforeTheUpload(t *testing.T) {
	t.Parallel()
	url, _, s := startWith(t, "")
	ctx := context.Background()
	full := newToken(t)
	full2 := signUp(t, s, "Full Two", full)
	for i := range accounts.MaxActiveBots {
		if _, _, err := s.accounts.Publish(ctx, full2.ID, accounts.Bot{Fingerprint: fmt.Sprintf("%064x", i), Name: fmt.Sprint("bot ", i), Upload: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	var stored atomic.Int64
	s.store = counting{s.store, &stored}
	wasm := wasmOf("eleventh")
	code, ans := postAs(t, url, full, "", metaPart("eleventh", fpOf(t, wasm, nil)), part{"wasm", bytes.NewReader(wasm)})
	if code != http.StatusForbidden || !strings.Contains(fmt.Sprint(ans["error"]), "10 bots") || stored.Load() != 0 {
		t.Fatalf("an eleventh publish: %d %v, %d bytes stored", code, ans, stored.Load())
	}
}

// At the cap, a bot named as one of the coach's (ignoring case) replaces
// it: filed, the old one retired and named in the answer, the count still
// at the cap. Another coach's bot of the name is untouched.
func TestAtTheCapABotReplacesOneOfItsName(t *testing.T) {
	t.Parallel()
	url, _, s := startWith(t, "")
	ctx := context.Background()
	tok := newToken(t)
	a := signUp(t, s, "Full", tok)
	for i := range accounts.MaxActiveBots {
		if _, _, err := s.accounts.Publish(ctx, a.ID, accounts.Bot{Fingerprint: fmt.Sprintf("%064x", i), Name: fmt.Sprint("bot ", i), Version: "1", Upload: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	theirs := signUp(t, s, "Other", newToken(t))
	if _, _, err := s.accounts.Publish(ctx, theirs.ID, accounts.Bot{Fingerprint: fmt.Sprintf("%064x", 99), Name: "bot 3", Upload: "x"}); err != nil {
		t.Fatal(err)
	}
	wasm := wasmOf("bot 3, again")
	fp := fpOf(t, wasm, nil)
	code, ans := postAs(t, url, tok, "", metaPart("BOT 3", fp), part{"wasm", bytes.NewReader(wasm)})
	old := fmt.Sprintf("%064x", 3)
	retired, _ := ans["retired_bots"].([]any)
	if code != http.StatusCreated || ans["fingerprint"] != fp || len(retired) != 1 || retired[0].(map[string]any)["fingerprint"] != old {
		t.Fatalf("a replacement at the cap: %d %v", code, ans)
	}
	if b, err := s.accounts.Bot(ctx, old); err != nil || b.Active {
		t.Fatalf("the old bot 3: %+v %v", b, err)
	}
	if b, err := s.accounts.Bot(ctx, fmt.Sprintf("%064x", 99)); err != nil || !b.Active {
		t.Fatalf("the other coach's bot 3: %+v %v", b, err)
	}
	if got, err := s.accounts.Account(ctx, token.Hash(tok)); err != nil || got.ActiveBots != accounts.MaxActiveBots {
		t.Fatalf("after: %+v %v", got, err)
	}
	// A bot of a new name is still refused.
	w2 := wasmOf("eleventh")
	if code, ans := postAs(t, url, tok, "", metaPart("eleventh", fpOf(t, w2, nil)), part{"wasm", bytes.NewReader(w2)}); code != http.StatusForbidden || !strings.Contains(fmt.Sprint(ans["error"]), "under its name, which replaces it") {
		t.Fatalf("a new name at the cap: %d %v", code, ans)
	}
}

// Two publishes at once from a coach one short of the cap: one is filed,
// the other refused, and its kept files go.
func TestTheCapUnderTwoPublishesAtOnce(t *testing.T) {
	t.Parallel()
	url, dir, s := startWith(t, "")
	ctx := context.Background()
	tok := newToken(t)
	a := signUp(t, s, "Nearly", tok)
	for i := range accounts.MaxActiveBots - 1 {
		if _, _, err := s.accounts.Publish(ctx, a.ID, accounts.Bot{Fingerprint: fmt.Sprintf("%064x", i), Name: fmt.Sprint("bot ", i), Upload: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	// Both pass the cap check at the door and keep their files before
	// either is filed: the accounts store decides.
	var arrived sync.WaitGroup
	arrived.Add(2)
	s.accounts = waiting{s.accounts, func() { arrived.Done(); arrived.Wait() }}
	codes := make([]int, 2)
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := wasmOf(fmt.Sprint("race", i))
			codes[i], _ = postAs(t, url, tok, "", metaPart(fmt.Sprint("r", i), fpOf(t, w, nil)), part{"wasm", bytes.NewReader(w)})
		}()
	}
	wg.Wait()
	if codes[0]+codes[1] != http.StatusCreated+http.StatusForbidden {
		t.Fatalf("two publishes at the cap's edge: %v", codes)
	}
	blobs, _ := os.ReadDir(filepath.Join(dir, "blobs"))
	if len(blobs) != 1 {
		t.Fatalf("blobs/ holds %d uploads, want the one filed", len(blobs))
	}
}

// A coach at the cap when signed in whose bot is retired before the meta
// part is read: the new name goes into the room made, not refused.
func TestTheCapCheckSeesARetireAfterSignIn(t *testing.T) {
	t.Parallel()
	url, _, s := startWith(t, "")
	ctx := context.Background()
	tok := newToken(t)
	a := signUp(t, s, "Full", tok)
	for i := range accounts.MaxActiveBots {
		if _, _, err := s.accounts.Publish(ctx, a.ID, accounts.Bot{Fingerprint: fmt.Sprintf("%064x", i), Name: fmt.Sprint("bot ", i), Upload: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	listing := &listed{Store: s.accounts}
	listing.first = func() {
		if _, _, err := listing.Store.Retire(ctx, a.ID, fmt.Sprintf("%064x", 3)); err != nil {
			t.Error(err)
		}
	}
	s.accounts = listing
	wasm := wasmOf("eleventh")
	if code, ans := postAs(t, url, tok, "", metaPart("eleventh", fpOf(t, wasm, nil)), part{"wasm", bytes.NewReader(wasm)}); code != http.StatusCreated || listing.first != nil {
		t.Fatalf("a new name after a retire: %d %v (listed %v)", code, ans, listing.first == nil)
	}
}

// listed is an accounts store that runs first once, before its first
// listing of an account's active bots. It lists the retired ones to nobody: a
// publish has no use for them.
type listed struct {
	accounts.Store
	first func()
}

func (l *listed) Bots(context.Context, string) ([]accounts.Bot, error) {
	return nil, errors.New("the account's retired bots were read")
}

func (l *listed) ActiveBots(ctx context.Context, account string) ([]accounts.Bot, error) {
	if l.first != nil {
		fn := l.first
		l.first = nil
		fn()
	}
	return l.Store.ActiveBots(ctx, account)
}

// waiting is an accounts store whose Publish calls wait first.
type waiting struct {
	accounts.Store
	wait func()
}

func (w waiting) Publish(ctx context.Context, account string, b accounts.Bot) (accounts.Bot, []accounts.Bot, error) {
	w.wait()
	return w.Store.Publish(ctx, account, b)
}

// The server as it runs on Cloud Run: files in a bucket, accounts in
// Firestore (both emulators; push tier). A publish, the pool, a download,
// a result, and a second publish refused.
func TestAServerOnTheCloudStores(t *testing.T) {
	testtier.Push(t)
	fs, err := firestoretest.URL()
	if err != nil {
		t.Fatal(err)
	}
	emu, stop, err := gcstest.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if fs == "" || emu == "" {
		t.Skip(firestoretest.Env + " or " + gcstest.Env + " is not set")
	}
	bucket, err := gcstest.Bucket(emu)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("STORAGE_EMULATOR_HOST", emu)
	t.Setenv("FIRESTORE_EMULATOR_HOST", strings.TrimPrefix(fs, "http://"))
	s, err := openCloud(context.Background(), bucket, firestoretest.Project())
	if err != nil {
		t.Fatal(err)
	}
	signUp(t, s, "ann", testToken)
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	url := ts.URL
	wasm, data := wasmOf("perch"), tarOf(t, file{name: "a", body: "1"})
	fp := publish(t, url, "perch", wasm, data)
	for _, n := range []string{"a", "b", "c", "d", "e"} {
		publishForCoach(t, s, url, n)
	}
	if _, body := get(t, url+"/v1/pool"); strings.Count(string(body), `"coach":"ann"`) != 1 || strings.Count(string(body), `"coach":"Coach `) != 5 {
		t.Fatalf("pool: %s", body)
	}
	if code, got := get(t, url+"/v1/bots/"+fp+"/data.tar"); code != http.StatusOK || !bytes.Equal(got, data) {
		t.Fatalf("data.tar: %d %q", code, got)
	}
	if code, ans := publish2(t, url, "perch", wasm, data); code != http.StatusConflict {
		t.Fatalf("published twice: %d %v", code, ans)
	}
	// A league session on the cloud stores: issued, a table returned (its
	// body in the bucket), the rest abandoned.
	if err := s.setSessions(2, 10); err != nil {
		t.Fatal(err)
	}
	code, ans := call(t, http.MethodPost, url+"/v1/sessions", testToken, []byte(`{"challenger":"`+fp+`"}`))
	if code != http.StatusCreated {
		t.Fatalf("session: %d %v", code, ans)
	}
	var sa sessionAnswer
	raw, _ := json.Marshal(ans)
	json.Unmarshal(raw, &sa)
	if len(sa.Bots) != 6 || sa.Bots[0] != (botAnswer{fp, "perch", sa.Bots[0].Version, int64(len(wasm)), 1}) {
		t.Fatalf("the session's bots: %+v", sa.Bots)
	}
	// A defender is retired: the session names its bots as before.
	gone, err := s.accounts.Bot(t.Context(), sa.Defenders[2])
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.accounts.Retire(t.Context(), gone.Account, gone.Fingerprint); err != nil {
		t.Fatal(err)
	}
	code, ans = call(t, http.MethodGet, url+"/v1/sessions/current", testToken, nil)
	var open sessionAnswer
	raw, _ = json.Marshal(ans)
	json.Unmarshal(raw, &open)
	if code != http.StatusOK || !slices.Equal(open.Bots, sa.Bots) {
		t.Fatalf("the open session: %d %v, want bots %+v", code, ans, sa.Bots)
	}
	table := failedAt(tableOf(sa.Tables[0].Seats, 10, 1), 1, "trap", 4)
	decision := int64(6)
	table.Seats[1].FaultDecision = &decision
	for c, st := range table.Seats {
		b, err := s.accounts.Bot(t.Context(), st.Fingerprint)
		if err != nil {
			t.Fatal(err)
		}
		m := limits.MemoryLimit(b.MemoryPeak, b.DataBytes)
		table.Seats[c].MemoryLimit = &m
	}
	sent := encode(t, table)
	if code, ans := call(t, http.MethodPost, fmt.Sprintf("%s/v1/sessions/%s/tables/1", url, sa.ID), testToken, sent); code != http.StatusCreated {
		t.Fatalf("table 1: %d %v", code, ans)
	}
	if code, ans := call(t, http.MethodPost, url+"/v1/sessions/"+sa.ID+"/abandon", testToken, nil); code != http.StatusOK || ans.(map[string]any)["missing"] != float64(1) {
		t.Fatalf("abandon: %d %v", code, ans)
	}
	// Closed, it is still there to ask for, with what counted.
	code, ans = call(t, http.MethodGet, url+"/v1/sessions/"+sa.ID, testToken, nil)
	var closed sessionAnswer
	raw, _ = json.Marshal(ans)
	json.Unmarshal(raw, &closed)
	if sum := sha256.Sum256(sent); code != http.StatusOK || closed.State != accounts.SessionAbandoned || !slices.Equal(closed.Bots, sa.Bots) ||
		closed.Tables[0].BodySHA256 != hex.EncodeToString(sum[:]) || closed.Tables[1].Status != accounts.TableMissing {
		t.Fatalf("the closed session: %d %v", code, ans)
	}
	stored, err := s.accounts.Session(context.Background(), sa.ID)
	if err != nil || stored.Tables[0].Return == nil {
		t.Fatalf("stored session: %+v, %v", stored, err)
	}
	if code, got := get(t, emu+"/storage/v1/b/"+bucket+"/o/"+neturl.PathEscape(stored.Tables[0].Return.Body)+"?alt=media"); code != http.StatusOK || !bytes.Equal(got, sent) {
		t.Fatalf("the table's body in the bucket: %d %q", code, got)
	}
	spare := publish(t, url, "spare", wasmOf("spare"), nil)
	if code, ans := call(t, http.MethodGet, url+"/v1/me", testToken, nil); code != http.StatusOK || ans.(map[string]any)["active_bots"] != float64(2) {
		t.Fatalf("me: %d %v", code, ans)
	}
	for range 2 {
		if code, ans := call(t, http.MethodPost, retireURL(url, spare), testToken, nil); code != http.StatusOK || ans.(map[string]any)["active"] != false || ans.(map[string]any)["active_bots"] != float64(1) {
			t.Fatalf("retire: %d %v", code, ans)
		}
	}
	if _, body := get(t, url+"/v1/pool"); strings.Count(string(body), `"coach":"ann"`) != 1 || strings.Contains(string(body), spare) {
		t.Fatalf("pool after a retire: %s", body)
	}
	if code, got := get(t, url+"/v1/bots/"+spare+"/wasm"); code != http.StatusOK || !bytes.Equal(got, wasmOf("spare")) {
		t.Fatalf("a retired bot's wasm: %d %q", code, got)
	}
}

// Only an account the operators issued as the team's makes its bots the
// Team's in a session's draw: not the name alone (an account of another
// kind named OBPL Team), and not a bot whose account is gone.
func TestTheDrawsTeamIsTheTeamAccount(t *testing.T) {
	t.Parallel()
	_, _, s := startWith(t, "")
	team := newToken(t)
	teamAccount, err := s.accounts.Issue(t.Context(), accounts.Identity{Provider: "team", UID: "obpl"}, limits.TeamCoach, token.Hash(team), "test")
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if _, _, err := s.accounts.Publish(t.Context(), teamAccount.ID, accounts.Bot{Fingerprint: fpFor(fmt.Sprint("team", i)), Name: fmt.Sprint("team", i), Version: "1", Upload: fmt.Sprint("u", i)}); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name  string
		store accounts.Store
		team  bool
	}{
		{"the team account", s.accounts, true},
		{"a QA account named OBPL Team", legacyQA{Store: s.accounts, id: teamAccount.ID}, false},
		{"an account that is gone", orphanedAccount{Store: s.accounts, id: teamAccount.ID}, false},
	} {
		other := *s
		other.accounts = c.store
		pool, err := c.store.Pool(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		bots, err := other.drawable(t.Context(), pool)
		if err != nil || len(bots) != 2 {
			t.Fatalf("%s: %v, %v", c.name, bots, err)
		}
		for _, b := range bots {
			if b.Team != c.team {
				t.Errorf("%s: %s Team %v", c.name, b.Name, b.Team)
			}
		}
	}
}

// orphanedAccount preserves the bot records but sends the owner lookup to
// a missing account in the backing store.
type orphanedAccount struct {
	accounts.Store
	id string
}

func (o orphanedAccount) AccountByID(ctx context.Context, id string) (accounts.Account, error) {
	if id == o.id {
		id = "absent-account"
	}
	return o.Store.AccountByID(ctx, id)
}

// legacyQA presents a previously issued account of the wrong kind.
type legacyQA struct {
	accounts.Store
	id string
}

func (l legacyQA) AccountByID(ctx context.Context, id string) (accounts.Account, error) {
	a, err := l.Store.AccountByID(ctx, id)
	if id == l.id {
		a.Provider = "qa"
	}
	return a, err
}
