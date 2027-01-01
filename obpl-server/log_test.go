// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/open-bot-poker-league/botpoker/internal/limits"
	"github.com/open-bot-poker-league/botpoker/internal/token"
	"github.com/open-bot-poker-league/botpoker/server/accounts"
	"github.com/open-bot-poker-league/botpoker/server/serverlog"
)

// logBuf is a server's log in a test: the lines since the last take.
type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

// take is every line written since the last take, each parsed, without
// its time; it fails the test on a line that isn't one JSON object.
func (l *logBuf) take(t *testing.T) []map[string]any {
	t.Helper()
	l.mu.Lock()
	raw := l.b.String()
	l.b.Reset()
	l.mu.Unlock()
	var out []map[string]any
	for _, s := range strings.Split(strings.TrimSuffix(raw, "\n"), "\n") {
		if s == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(s), &m); err != nil {
			t.Fatalf("a log line that isn't one JSON object: %q", s)
		}
		if _, ok := m["time"].(string); !ok {
			t.Errorf("a log line with no time: %q", s)
		}
		delete(m, "time")
		out = append(out, m)
	}
	return out
}

// one checks that exactly one line was written since the last take, and
// that it is want.
func (l *logBuf) one(t *testing.T, what string, want map[string]any) {
	t.Helper()
	got := l.take(t)
	if len(got) != 1 {
		t.Fatalf("%s: %d log lines, want 1: %v", what, len(got), got)
	}
	if !reflect.DeepEqual(got[0], want) {
		t.Errorf("%s: log line\n%v\nwant\n%v", what, got[0], want)
	}
}

// logged gives s a log in a logBuf, and serves its routes, with that log,
// at the URL it gives back.
func logged(t *testing.T, s *server) (string, *logBuf) {
	t.Helper()
	b := &logBuf{}
	s.log = serverlog.New(b, "proj")
	ts := httptest.NewServer(s.routes())
	t.Cleanup(ts.Close)
	return ts.URL, b
}

func event(name, route string, fields ...any) map[string]any {
	m := map[string]any{"severity": "INFO", "event": name, "message": name, "route": route}
	for i := 0; i < len(fields); i += 2 {
		m[fields[i].(string)] = fields[i+1]
	}
	return m
}

func refused(status int, reason, route string, fields ...any) map[string]any {
	m := map[string]any{"severity": "NOTICE", "event": "refused", "message": fmt.Sprintf("refused %d: %s", status, reason),
		"status": float64(status), "reason": reason, "route": route}
	for i := 0; i < len(fields); i += 2 {
		m[fields[i].(string)] = fields[i+1]
	}
	return m
}

// Each step of a coach's league session writes one line, naming the coach
// by account id; a retry that changes nothing writes none.
func TestSessionLines(t *testing.T) {
	t.Parallel()
	l := startLeague(t)
	var b *logBuf
	l.url, b = logged(t, l.s)
	ann := l.ann.ID
	status, a, raw := l.issue(t, "ann", "ann0")
	if status != http.StatusCreated {
		t.Fatalf("issue: %d %s", status, raw)
	}
	b.one(t, "issue", event("session_start", "POST /v1/sessions", "account", ann, "session", a.ID, "fingerprint", l.fps["ann0"]))
	if status, _, raw := l.issue(t, "ann", "ann1"); status != http.StatusConflict {
		t.Fatalf("issue again: %d %s", status, raw)
	}
	b.one(t, "issue again", refused(409, "a league session is open already", "POST /v1/sessions", "account", ann, "session", a.ID))
	good := encode(t, tableOf(a.Tables[0].Seats, limits.SessionHands, 1))
	if status, raw := l.upload(t, "ann", a.ID, 1, good); status != http.StatusCreated {
		t.Fatalf("upload: %d %s", status, raw)
	}
	route := "POST /v1/sessions/{id}/tables/{n}"
	b.one(t, "upload", event("table", route, "account", ann, "session", a.ID, "table", 1.0))
	l.upload(t, "ann", a.ID, 1, good)
	if got := b.take(t); len(got) != 0 {
		t.Errorf("a repeated upload logged %v", got)
	}
	l.upload(t, "ann", a.ID, 1, encode(t, tableOf(a.Tables[0].Seats, limits.SessionHands, 2)))
	b.one(t, "another body", refused(409, "table %d of this session was returned already, with another body; only the first counts", route))
	l.upload(t, "coach1", a.ID, 2, good)
	b.one(t, "another coach's", refused(403, "this league session is another coach's", route))
	if status, raw := l.do(t, "ann", http.MethodPost, "/v1/sessions/"+a.ID+"/abandon", nil); status != http.StatusOK {
		t.Fatalf("abandon: %d %s", status, raw)
	}
	b.one(t, "abandon", event("session_abandon", "POST /v1/sessions/{id}/abandon", "account", ann, "session", a.ID))
	// Its tables not returned went missing, so a new session waits out the
	// cooldown: one refusal, by its reason.
	if status, _, raw := l.issue(t, "ann", "ann1"); status != http.StatusTooManyRequests {
		t.Fatalf("issue in the cooldown: %d %s", status, raw)
	}
	b.one(t, "cooldown", refused(429, "in the cooldown after a league session", "POST /v1/sessions", "account", ann))
	l.do(t, "", http.MethodPost, "/v1/sessions", nil)
	b.one(t, "no token", refused(401, "not signed in", "POST /v1/sessions"))
}

// Publishing, retiring, logging out and feedback each write one line;
// a refusal writes one, by its reason, never by the text it answers with.
func TestAccountLines(t *testing.T) {
	t.Parallel()
	_, _, s := startWith(t, "")
	url, b := logged(t, s)
	ann, err := s.accounts.Account(context.Background(), token.Hash(testToken))
	if err != nil {
		t.Fatal(err)
	}
	wasm, data := wasmOf("logged"), tarOf(t, file{name: "a.txt", body: "hello"})
	fp := publishAs(t, url, testToken, "Logged", wasm, data)
	bot, err := s.accounts.Bot(context.Background(), fp)
	if err != nil {
		t.Fatal(err)
	}
	b.one(t, "publish", event("publish", "POST /v1/bots", "account", ann.ID, "fingerprint", fp, "bytes", float64(bot.WasmBytes+bot.DataBytes)))
	if code, _ := postAs(t, url, testToken, "botpoker/1.2.3", metaPart("Logged", fp), part{"wasm", bytes.NewReader(wasm)}, part{"data.tar", bytes.NewReader(data)}); code != http.StatusConflict {
		t.Fatalf("again: %d", code)
	}
	b.one(t, "publish again", refused(409, "published already", "POST /v1/bots", "account", ann.ID, "fingerprint", fp))
	if code, ans := call(t, http.MethodPost, retireURL(url, fp), testToken, nil); code != http.StatusOK {
		t.Fatalf("retire: %d %v", code, ans)
	}
	b.one(t, "retire", event("retire", "POST /v1/my/bots/{fp}/retire", "account", ann.ID, "fingerprint", fp))
	// The answer quotes the path; the log doesn't.
	call(t, http.MethodPost, retireURL(url, "zz-not-a-fingerprint"), testToken, nil)
	b.one(t, "a bad fingerprint", refused(400, "%q is not a fingerprint: 64 lowercase hex digits", "POST /v1/my/bots/{fp}/retire"))
	text := "the tables were slow"
	if code, ans := call(t, http.MethodPost, url+"/v1/feedback", "", []byte(`{"text":"`+text+`","sdk_version":"0.1.0","os":"linux","arch":"amd64"}`)); code != http.StatusCreated {
		t.Fatalf("feedback: %d %v", code, ans)
	}
	b.one(t, "feedback", event("feedback", "POST /v1/feedback", "bytes", float64(len(text))))
	call(t, http.MethodPost, url+"/v1/feedback", "", []byte(`{"text": 7}`))
	b.one(t, "bad feedback", refused(400, "the feedback is not one JSON object {text, sdk_version, os, arch, coach, run}: %v", "POST /v1/feedback"))
	call(t, http.MethodPost, url+"/v1/feedback", "", []byte(`{"text":"`+strings.Repeat("x", limits.FeedbackBytes)+`"}`))
	b.one(t, "too big", refused(413, "the request is over its limit", "POST /v1/feedback", "bytes", float64(limits.FeedbackBytes)))
	if code, _ := call(t, http.MethodDelete, url+"/v1/tokens/current", testToken, nil); code != http.StatusNoContent {
		t.Fatalf("logout: %d", code)
	}
	b.one(t, "logout", event("logout", "DELETE /v1/tokens/current", "account", ann.ID))
	call(t, http.MethodGet, url+"/v1/me", testToken, nil)
	b.one(t, "after logout", refused(401, "not signed in", "GET /v1/me"))
}

// botpoker login's start writes one line, which names nothing; a poll
// with no token is a refusal.
func TestLoginLines(t *testing.T) {
	_, s, _ := startLoginServer(t)
	url, b := logged(t, s)
	_, ans := startSignIn(t, url)
	b.one(t, "start", event("login_start", "POST /v1/login"))
	code, _ := ans["code"].(string)
	call(t, http.MethodGet, url+"/v1/login/"+code, "", nil)
	b.one(t, "poll", refused(404, "no such sign-in code for this token: run `botpoker login` again", "GET /v1/login/{code}"))
}

// failing is an account store whose reads fail with an error that quotes
// what the request carried.
type failing struct{ accounts.Store }

// someone is a personal value no request carries: an upstream failure's
// text can quote it all the same.
const someone = "ann.coach@example.com"

func (failing) Poll(ctx context.Context, code string, tokenHash [32]byte) (bool, string, error) {
	return false, "", fmt.Errorf("the store is down (reading sign-in code %s)", code)
}

func (failing) Account(ctx context.Context, tokenHash [32]byte) (accounts.Account, error) {
	return accounts.Account{}, storeDown{}
}

func (failing) BoardSessions(context.Context) ([]accounts.Session, error) {
	return nil, fmt.Errorf("listing sessions: %w", storeDown{})
}

// storeDown is a store's failure as Firestore gives one: a status and a
// code, and text quoting someone.
type storeDown struct{}

func (storeDown) Error() string       { return "UNAVAILABLE: the backend for " + someone + " is down" }
func (storeDown) LogCategory() string { return serverlog.StoreUnavailable }
func (storeDown) HTTPStatus() int     { return http.StatusServiceUnavailable }
func (storeDown) StatusCode() string  { return "UNAVAILABLE" }

// Standings the store can't give are a 503 to the coach and, behind it,
// one ERROR line with the failure, not a refusal; a bad query to the
// board page is one refusal.
func TestStandingsLines(t *testing.T) {
	_, _, s := startWith(t, "")
	s.accounts = failing{s.accounts}
	url, b := logged(t, s)
	if code, _ := call(t, http.MethodGet, url+"/v1/boards", "", nil); code != http.StatusServiceUnavailable {
		t.Fatalf("%d", code)
	}
	b.one(t, "standings", map[string]any{"severity": "ERROR", "event": "failed", "message": "failed: store_unavailable", "route": "GET /v1/boards",
		"category": "store_unavailable", "error_type": "main.storeDown", "status": 503.0, "code": "UNAVAILABLE"})
	rec := httptest.NewRecorder()
	serverlog.Into(s.log, http.HandlerFunc(s.boardPage)).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/boards/?a=%zz", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("board page: %d", rec.Code)
	}
	l := refused(400, "invalid standings query", "")
	delete(l, "route")
	b.one(t, "board page", l)
}

// A failure is one ERROR line, with its error's text and the request's
// trace; the coach sees no detail.
func TestFailureLine(t *testing.T) {
	_, _, s := startWith(t, "")
	s.accounts = failing{s.accounts}
	url, b := logged(t, s)
	req, _ := http.NewRequest(http.MethodGet, url+"/v1/me", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("X-Cloud-Trace-Context", "105445aa7843bc8bf206b12000100000/18;o=1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("%d", resp.StatusCode)
	}
	b.one(t, "a failure", map[string]any{"severity": "ERROR", "event": "failed", "message": "failed: store_unavailable", "route": "GET /v1/me",
		"category": "store_unavailable", "error_type": "main.storeDown", "status": 503.0, "code": "UNAVAILABLE",
		"logging.googleapis.com/trace":         "projects/proj/traces/105445aa7843bc8bf206b12000100000",
		"logging.googleapis.com/spanId":        "0000000000000012",
		"logging.googleapis.com/trace_sampled": true})
}

// A store failure through the real Firestore client, its message quoting
// someone no request named: the coach gets a 500, the log one ERROR line
// classifying it (enough to see that an index is missing), and someone
// appears in no line, the request's or the process's.
func TestUpstreamTextNeverLogged(t *testing.T) {
	root := "projects/p/databases/(default)/documents"
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, ":batchGet"):
			fmt.Fprintf(w, `[{"missing":%q}]`, root+"/identities/-")
		default:
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, `{"error":{"code":400,"status":"FAILED_PRECONDITION","message":"The query requires an index; asked by %s. You can create it here: https://console.firebase.google.com/x"}}`, someone)
		}
	}))
	t.Cleanup(fake.Close)
	t.Setenv("FIRESTORE_EMULATOR_HOST", strings.TrimPrefix(fake.URL, "http://"))
	fs, err := accounts.NewFirestore(context.Background(), "p")
	if err != nil {
		t.Fatal(err)
	}
	_, _, s := startWith(t, "")
	s.accounts = fs
	url, b := logged(t, s)
	var process logBuf
	old := slog.Default()
	serverlog.New(&process, "").SetDefault()
	defer slog.SetDefault(old)
	if code, ans := call(t, http.MethodGet, url+"/v1/pool", "", nil); code != http.StatusInternalServerError {
		t.Fatalf("%d %v", code, ans)
	}
	got := b.take(t)
	if len(got) != 1 {
		t.Fatalf("lines %v", got)
	}
	want := map[string]any{"severity": "ERROR", "event": "failed", "message": "failed: missing_index", "route": "GET /v1/pool",
		"category": "missing_index", "error_type": "*accounts.apiError", "status": 400.0, "code": "FAILED_PRECONDITION"}
	if !reflect.DeepEqual(got[0], want) {
		t.Errorf("line\n%v\nwant\n%v", got[0], want)
	}
	for _, l := range append(got, process.take(t)...) {
		if raw, _ := json.Marshal(l); strings.Contains(string(raw), someone) || strings.Contains(string(raw), "example.com") {
			t.Errorf("logged: %s", raw)
		}
	}
}

// A request carrying a token, cookies, an OAuth code and state, a sign-in
// code in its path and its sender's address, answered by a failure whose
// error quotes the code: none of them is in the log.
func TestTheLogHoldsNoSecrets(t *testing.T) {
	_, s, _ := startLoginServer(t)
	s.accounts = failing{s.accounts}
	url0, b := logged(t, s)
	tok := newToken(t)
	const code, cookie, oauth, state, xff = "WXYZ2345", "sealed-ticket-value-1234", "4/0AX-oauth-code-77", "state-nonce-998877", "198.51.100.61"
	q := url.Values{"code": {oauth}, "state": {state}}
	req, _ := http.NewRequest(http.MethodGet, url0+"/v1/login/wxyz-2345?"+q.Encode(), nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Cookie", "obpl_login="+cookie)
	req.Header.Set("X-Forwarded-For", xff)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("%d", resp.StatusCode)
	}
	lines := b.take(t)
	if len(lines) != 1 || lines[0]["severity"] != "ERROR" {
		t.Fatalf("lines %v", lines)
	}
	out, _ := json.Marshal(lines)
	for _, secret := range []string{tok, token.Hex(tok), code, "WXYZ-2345", "wxyz-2345", cookie, oauth, state, xff, "127.0.0.1"} {
		if strings.Contains(string(out), secret) {
			t.Errorf("%q logged: %s", secret, out)
		}
	}
	if lines[0]["category"] != "internal" || lines[0]["route"] != "GET /v1/login/{code}" {
		t.Errorf("lines %s", out)
	}
}
