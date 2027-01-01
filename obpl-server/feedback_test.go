// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/limits"
	"github.com/open-bot-poker-league/botpoker/internal/scores"
	"github.com/open-bot-poker-league/botpoker/internal/token"
	"github.com/open-bot-poker-league/botpoker/server/accounts"
)

// postFeedback posts body to the server at url as feedback, with
// header's headers, and gives back the status and the answer.
func postFeedback(t *testing.T, url string, body []byte, header http.Header) (int, map[string]any, http.Header) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url+"/v1/feedback", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range header {
		req.Header[k] = v
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	code, got := answer(t, resp)
	return code, got, resp.Header
}

// notesIn is every feedback file under the server's directory dir.
func notesIn(t *testing.T, dir string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(filepath.Join(dir, "feedback"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			files = append(files, p)
		}
		return err
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return files
}

func jsonOf(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A message is filed under feedback/<UTC day>/<id>.json with what it said
// and when it arrived; nothing of the request itself (the sender's
// address, a header) is kept. A field the server doesn't know is ignored.
func TestFeedbackIsFiledWithNothingOfTheRequest(t *testing.T) {
	t.Parallel()
	url, dir := start(t)
	body := jsonOf(t, map[string]any{"text": "the league table\nwas slow", "sdk_version": "0.1.0", "os": "linux", "arch": "amd64",
		"coach": "Ada", "run": map[string]any{"hands": 10000, "nested_zz": "198.51.100.4", "tables": []any{map[string]any{"table": 1, "hands": 10000, "zz_table": "x"}}},
		"received_at": "1999-01-01T00:00:00Z", "newer_field": "x", "contact": "not a CLI field"})
	code, got, _ := postFeedback(t, url, body, http.Header{"X-Forwarded-For": {"203.0.113.9"}, "User-Agent": {"agent-zz9"}})
	id, _ := got["id"].(string)
	if code != http.StatusCreated || id == "" {
		t.Fatalf("%d %v", code, got)
	}
	files := notesIn(t, dir)
	if day := id[:4] + "-" + id[4:6] + "-" + id[6:8]; len(files) != 1 || files[0] != filepath.Join(dir, "feedback", day, id+".json") {
		t.Fatalf("filed %v as %s", files, id)
	}
	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var n map[string]any
	if err := json.Unmarshal(raw, &n); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"text": "the league table\nwas slow", "sdk_version": "0.1.0", "os": "linux", "arch": "amd64", "coach": "Ada",
		"run": anyOf(t, scores.Scores{Hands: 10000, Tables: []scores.Table{{Table: 1, Hands: 10000}}}), "received_at": "2026-12-19T08:00:01Z"}
	if len(n) != len(want) {
		t.Fatalf("filed %s", raw)
	}
	for k, v := range want {
		if a, b := jsonOf(t, n[k]), jsonOf(t, v); !bytes.Equal(a, b) {
			t.Errorf("%s: %s, want %s", k, a, b)
		}
	}
	for _, s := range []string{"127.0.0.1", "203.0.113.9", "agent-zz9", "newer_field", "nested_zz", "198.51.100.4", "zz_table"} {
		if strings.Contains(string(raw), s) {
			t.Errorf("the note keeps %q: %s", s, raw)
		}
	}
}

// filedNote is the one feedback message under the server's directory dir.
func filedNote(t *testing.T, dir string) map[string]any {
	t.Helper()
	files := notesIn(t, dir)
	if len(files) != 1 {
		t.Fatalf("filed %v", files)
	}
	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var n map[string]any
	if err := json.Unmarshal(raw, &n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A message from a signed-in coach is filed with their account's id and
// coach name, as the server knows them; a sender can't name an account
// or a page itself. A token that is no one's files the message without
// an account, as does no token: feedback needs no sign-in.
func TestFeedbackFilesTheSignedInAccount(t *testing.T) {
	t.Parallel()
	stranger, err := token.New()
	if err != nil {
		t.Fatal(err)
	}
	forged := map[string]any{"text": "hello", "sdk_version": "0.3.4", "os": "linux", "arch": "amd64", "coach": "Someone Else",
		"account": map[string]any{"id": "0123456789abcdef", "coach": "Forged"}, "via": "web"}
	for _, c := range []struct {
		name, auth string
		signedIn   bool
	}{{"signed in", "Bearer " + testToken, true}, {"no one's token", "Bearer " + stranger, false}, {"no token", "", false}, {"not a token", "Bearer zz", false}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			url, dir, s := startWith(t, "")
			h := http.Header{}
			if c.auth != "" {
				h.Set("Authorization", c.auth)
			}
			if code, got, _ := postFeedback(t, url, jsonOf(t, forged), h); code != http.StatusCreated {
				t.Fatalf("%d %v", code, got)
			}
			n := filedNote(t, dir)
			if _, ok := n["via"]; ok {
				t.Errorf("filed a sender's via: %v", n)
			}
			if n["coach"] != "Someone Else" {
				t.Errorf("coach %v: the sender's coach field is kept as sent", n["coach"])
			}
			acc, ok := n["account"].(map[string]any)
			if !c.signedIn {
				if ok || n["account"] != nil {
					t.Fatalf("filed an account: %v", n)
				}
				return
			}
			ann, err := s.accounts.Account(t.Context(), token.Hash(testToken))
			if err != nil {
				t.Fatal(err)
			}
			if !ok || len(acc) != 2 || acc["id"] != ann.ID || acc["coach"] != "ann" {
				t.Fatalf("account %v, want id %s coach ann", n["account"], ann.ID)
			}
		})
	}
}

// accountsDown is an account store whose token lookups fail.
type accountsDown struct{ accounts.Store }

func (accountsDown) Account(ctx context.Context, h [32]byte) (accounts.Account, error) {
	return accounts.Account{}, errors.New("account store down")
}

// An account store that fails doesn't stop feedback: the message is
// filed without an account.
func TestFeedbackWhenTheAccountStoreFails(t *testing.T) {
	t.Parallel()
	url, dir, s := startWith(t, "")
	s.accounts = accountsDown{s.accounts}
	body := jsonOf(t, map[string]any{"text": "hello", "sdk_version": "0.3.4", "os": "linux", "arch": "amd64"})
	if code, got, _ := postFeedback(t, url, body, http.Header{"Authorization": {"Bearer " + testToken}}); code != http.StatusCreated {
		t.Fatalf("%d %v", code, got)
	}
	if n := filedNote(t, dir); n["account"] != nil || n["text"] != "hello" {
		t.Fatalf("filed %v", n)
	}
}

// Each limit, at it and one past it; a refused message files nothing.
func TestFeedbackLimits(t *testing.T) {
	t.Parallel()
	url, dir, s := startWith(t, "")
	s.feedbackLimit.n = 1000 // this test is about the other limits
	msg := func(text string, extra map[string]any) []byte {
		m := map[string]any{"text": text, "sdk_version": "0.1.0", "os": "linux", "arch": "amd64"}
		for k, v := range extra {
			m[k] = v
		}
		return jsonOf(t, m)
	}
	// atBody is a message of exactly n bytes, padded in its run.
	atBody := func(n int) []byte {
		b := msg("hi", map[string]any{"run": map[string]any{"pad": ""}})
		return msg("hi", map[string]any{"run": map[string]any{"pad": strings.Repeat("x", n-len(b))}})
	}
	field := strings.Repeat("v", limits.FeedbackFieldBytes)
	filed := 0
	for _, c := range []struct {
		name string
		body []byte
		want int
		says string
	}{
		{"text at its limit", msg(strings.Repeat("é", limits.FeedbackTextBytes/2), nil), http.StatusCreated, ""},
		{"text past it", msg(strings.Repeat("a", limits.FeedbackTextBytes+1), nil), http.StatusRequestEntityTooLarge, "over the limit of 4096"},
		{"body at its limit", atBody(limits.FeedbackBytes), http.StatusCreated, ""},
		{"body past it", atBody(limits.FeedbackBytes + 1), http.StatusRequestEntityTooLarge, "over 16384 bytes"},
		{"a field at its limit", msg("hi", map[string]any{"coach": field, "os": field}), http.StatusCreated, ""},
		{"a field past it", msg("hi", map[string]any{"coach": field + "v"}), http.StatusBadRequest, "coach is 201 bytes"},
		{"a control character", msg("hi", map[string]any{"os": "linux\n"}), http.StatusBadRequest, "control character"},
		{"no text", msg(" \n ", nil), http.StatusBadRequest, "no text"},
		{"a run that is not an object", msg("hi", map[string]any{"run": []int{1}}), http.StatusBadRequest, "not one JSON object"},
		{"a run naming an opponent by anything else", msg("hi", map[string]any{"run": map[string]any{"opponents": []any{map[string]any{"fingerprint": "203.0.113.9"}}}}), http.StatusBadRequest, `opponent "203.0.113.9"`},
		{"a run naming opponents by fingerprint", msg("hi", map[string]any{"run": map[string]any{"opponents": []any{map[string]any{"fingerprint": strings.Repeat("ab", 32)}}}}), http.StatusCreated, ""},
		{"a run of null", msg("hi", map[string]any{"run": nil}), http.StatusCreated, ""},
		{"not JSON", []byte("text=hi"), http.StatusBadRequest, "not one JSON object"},
		{"two JSON values", []byte(`{"text":"a"}{"text":"b"}`), http.StatusBadRequest, "more follows"},
	} {
		code, got, _ := postFeedback(t, url, c.body, nil)
		if code != c.want || !strings.Contains(jsonString(got["error"]), c.says) {
			t.Errorf("%s (%d bytes): %d %v", c.name, len(c.body), code, got)
		}
		if code == http.StatusCreated {
			filed++
		}
		if n := len(notesIn(t, dir)); n != filed {
			t.Fatalf("%s: %d notes filed, want %d", c.name, n, filed)
		}
	}
}

// anyOf is v as JSON decodes it into an any.
func anyOf(t *testing.T, v any) any {
	var a any
	if err := json.Unmarshal(jsonOf(t, v), &a); err != nil {
		t.Fatal(err)
	}
	return a
}

func jsonString(v any) string { s, _ := v.(string); return s }

// The eleventh message in an hour from one address is refused, saying
// when to try again, and files nothing; another address is not held up;
// an hour after its first, the address may send again.
func TestFeedbackRateLimit(t *testing.T) {
	t.Parallel()
	url, dir, s := startWith(t, "")
	s.proxied = true // as on Cloud Run: the sender is X-Forwarded-For's last address
	clock := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return clock }
	from := func(addr string) http.Header { return http.Header{"X-Forwarded-For": {"198.51.100.7, " + addr}} }
	body := jsonOf(t, map[string]any{"text": "hi", "sdk_version": "0.1.0", "os": "linux", "arch": "amd64"})
	for i := range limits.FeedbackPerHour {
		if code, got, _ := postFeedback(t, url, body, from("192.0.2.1")); code != http.StatusCreated {
			t.Fatalf("message %d: %d %v", i+1, code, got)
		}
		clock = clock.Add(time.Minute)
	}
	code, got, h := postFeedback(t, url, body, from("192.0.2.1"))
	if code != http.StatusTooManyRequests || !strings.Contains(jsonString(got["error"]), "try again in 51 minutes") || h.Get("Retry-After") != "3001" {
		t.Fatalf("the eleventh: %d %v Retry-After %q", code, got, h.Get("Retry-After"))
	}
	if n := len(notesIn(t, dir)); n != limits.FeedbackPerHour {
		t.Fatalf("%d notes filed", n)
	}
	if code, got, _ := postFeedback(t, url, body, from("192.0.2.2")); code != http.StatusCreated {
		t.Fatalf("another address: %d %v", code, got)
	}
	clock = time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC) // an hour after its first: a new hour, counted afresh
	for i := range limits.FeedbackPerHour {
		if code, got, _ := postFeedback(t, url, body, from("192.0.2.1")); code != http.StatusCreated {
			t.Fatalf("an hour on, message %d: %d %v", i+1, code, got)
		}
	}
	if code, got, _ := postFeedback(t, url, body, from("192.0.2.1")); code != http.StatusTooManyRequests {
		t.Fatalf("an hour on, the eleventh: %d %v", code, got)
	}
}

// Who sent a request: behind Cloud Run, X-Forwarded-For's last address,
// whatever the client wrote before it; elsewhere, the connection's. An
// IPv6 address counts as its /64; anything that is not an address counts
// as one shared unknown sender.
func TestTheSender(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		proxied bool
		remote  string
		xff     []string
		want    string
	}{
		{true, "", []string{"203.0.113.9"}, "203.0.113.9"},
		{true, "", []string{"10.0.0.1, 203.0.113.9"}, "203.0.113.9"},
		{true, "", []string{"10.0.0.1", "10.0.0.2,203.0.113.9 "}, "203.0.113.9"},
		{true, "", []string{"10.0.0.1, ::ffff:203.0.113.9"}, "203.0.113.9"},
		{true, "", []string{"2001:db8:1:2:aaaa::1"}, "2001:db8:1:2::/64"},
		{true, "", []string{"2001:DB8:1:2:bbbb::9%eth0"}, "2001:db8:1:2::/64"},
		{true, "", []string{"10.0.0.1, not-an-address"}, unknownSender},
		{true, "", []string{"10.0.0.1, 203.0.113.9:443"}, unknownSender},
		{true, "", []string{"203.0.113.9,"}, unknownSender},
		{true, "", nil, unknownSender}, // the connection is the front end's, not the sender's
		{false, "", []string{"203.0.113.9"}, "192.0.2.50"},
		{false, "[2001:db8::7]:4321", nil, "2001:db8::/64"},
		{false, "@", nil, unknownSender},
	} {
		r := httptest.NewRequest(http.MethodPost, "/v1/feedback", nil)
		r.RemoteAddr = "192.0.2.50:4321"
		if c.remote != "" {
			r.RemoteAddr = c.remote
		}
		r.Header["X-Forwarded-For"] = c.xff
		if got := (&server{proxied: c.proxied}).sender(r); got != c.want {
			t.Errorf("proxied %v, remote %q, X-Forwarded-For %q: %q, want %q", c.proxied, r.RemoteAddr, c.xff, got, c.want)
		}
	}
}

// A sender is forgotten when its window ends, by its own request, anyone's
// or a sweep; the limit holds at most max senders, and past that refuses
// a new one as busy until the oldest window ends.
func TestTheRateLimitForgetsSenders(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	clock := at
	l := &rateLimit{n: 1, window: time.Hour, max: 2, now: func() time.Time { return clock }, by: map[string]rateWindow{}}
	allow := func(s string, when time.Time) (time.Duration, bool) {
		clock = when
		_, wait, busy := l.allow(s)
		return wait, busy
	}
	sweep := func(when time.Time) { clock = when; l.sweep() }
	for i, s := range []string{"a", "b"} {
		if wait, _ := allow(s, at.Add(time.Duration(i)*time.Minute)); wait != 0 {
			t.Fatalf("%s refused", s)
		}
	}
	if wait, busy := allow("c", at.Add(2*time.Minute)); wait != 58*time.Minute || !busy {
		t.Fatalf("a third sender: wait %v busy %v", wait, busy)
	}
	sweep(at.Add(time.Hour - time.Nanosecond))
	if len(l.by) != 2 {
		t.Fatalf("swept before the hour: %v", l.by)
	}
	sweep(at.Add(time.Hour))
	if _, ok := l.by["a"]; ok || len(l.by) != 1 || len(l.order) != 1 {
		t.Fatalf("a's window ended; held %v %v", l.by, l.order)
	}
	if wait, _ := allow("c", at.Add(time.Hour+time.Minute)); wait != 0 || len(l.by) != 1 {
		t.Fatalf("c an hour on: wait %v, held %v (b's window ended with it)", wait, l.by)
	}
	if wait, _ := allow("c", at.Add(time.Hour+2*time.Minute)); wait == 0 {
		t.Fatal("c's second in its window")
	}
	sweep(at.Add(3 * time.Hour))
	if len(l.by) != 0 || len(l.order) != 0 {
		t.Fatalf("held three hours on: %v %v", l.by, l.order)
	}
}

// A window that ends leaves no trace of its sender in the array under
// the queue: the slot is cleared, not just sliced past.
func TestAnEndedWindowsSlotIsCleared(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	clock := at
	l := &rateLimit{n: 1, window: time.Hour, max: 10, now: func() time.Time { return clock }, by: map[string]rateWindow{}}
	l.allow("198.51.100.1")
	clock = at.Add(time.Minute)
	l.allow("198.51.100.2")
	under := l.order // the same array, seen whole
	clock = at.Add(time.Hour)
	l.sweep()
	if under[0] != (opened{}) || under[1].sender != "198.51.100.2" {
		t.Fatalf("after the first window ended, the array holds %+v", under)
	}
	clock = at.Add(2 * time.Hour)
	l.sweep()
	if under[1] != (opened{}) || l.order != nil {
		t.Fatalf("after both ended, the array holds %+v; order %v", under, l.order)
	}
}

// The limit reads its clock only with its lock held, so windows join the
// queue in the order they start and a sweep, which stops at the first
// window still open, misses none that ended: under many requests at
// once, the queue is in time order.
func TestTheClockIsReadUnderTheLock(t *testing.T) {
	t.Parallel()
	var tick atomic.Int64
	at := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	var l *rateLimit
	var unlocked atomic.Bool
	l = &rateLimit{n: 1, window: time.Hour, max: 1000, by: map[string]rateWindow{}, now: func() time.Time {
		if l.mu.TryLock() {
			l.mu.Unlock()
			unlocked.Store(true)
		}
		return at.Add(time.Duration(tick.Add(1)) * time.Millisecond)
	}}
	var wg sync.WaitGroup
	for i := range 200 {
		wg.Add(1)
		go func() { defer wg.Done(); l.allow(fmt.Sprint("192.0.2.", i)) }()
	}
	wg.Wait()
	l.sweep()
	if unlocked.Load() {
		t.Fatal("the clock was read without the lock")
	}
	for i := 1; i < len(l.order); i++ {
		if l.order[i].start.Before(l.order[i-1].start) {
			t.Fatalf("window %d started %v, before window %d's %v", i, l.order[i].start, i-1, l.order[i-1].start)
		}
	}
}

// sweepEvery sweeps with no request coming in, and stops with its context.
func TestSweepEvery(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	clock := at
	l := newFeedbackLimit(func() time.Time { return clock })
	l.allow("a")
	clock = at.Add(time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.sweepEvery(ctx, time.Millisecond)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		l.mu.Lock()
		n := len(l.by)
		l.mu.Unlock()
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("not swept in 10 s")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("sweepEvery did not stop with its context")
	}
}
