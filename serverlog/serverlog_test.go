// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package serverlog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

// lines is every line l wrote to buf, each parsed; it fails the test on a
// line that isn't one JSON object.
func lines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, s := range strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n") {
		if s == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(s), &m); err != nil {
			t.Fatalf("a line that isn't one JSON object: %q", s)
		}
		out = append(out, m)
	}
	return out
}

func request(t *testing.T, l *Logger, r *http.Request, write func(*http.Request)) {
	t.Helper()
	Into(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { write(r) })).ServeHTTP(httptest.NewRecorder(), r)
}

const (
	account = "0123456789abcdef"
	fp      = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	session = "0123456789abcdef0123456789abcdef"
	traceID = "105445aa7843bc8bf206b12000100000"
)

// Each call writes exactly one line, with these fields and no others.
func TestOneLineEach(t *testing.T) {
	for _, c := range []struct {
		name     string
		write    func(*http.Request)
		severity string
		want     map[string]any
	}{
		{"event", func(r *http.Request) { Event(r, Publish, Account(account), Fingerprint(fp), Bytes(1234)) }, "INFO",
			map[string]any{"event": "publish", "message": "publish", "account": account, "fingerprint": fp, "bytes": 1234.0}},
		{"session", func(r *http.Request) { Event(r, Table, Account(account), Session(session), TableNumber(7)) }, "INFO",
			map[string]any{"event": "table", "message": "table", "account": account, "session": session, "table": 7.0}},
		{"sign-up", func(r *http.Request) { Event(r, SignUp, Account(account), Provider("github")) }, "INFO",
			map[string]any{"event": "sign_up", "message": "sign_up", "account": account, "provider": "github"}},
		{"warning", func(r *http.Request) {
			Warning(r, MemoryLimit, Account(account), Session(session), TableNumber(7), Chair(0), Fingerprint(fp), SentBytes(5), ExpectedBytes(1<<30))
		}, "WARNING", map[string]any{"event": "memory_limit", "message": "memory_limit", "account": account, "session": session, "table": 7.0,
			"chair": 0.0, "fingerprint": fp, "sent_bytes": 5.0, "expected_bytes": float64(1 << 30)}},
		{"refused", func(r *http.Request) { Refused(r, 429, "too many sessions; try again in %d minutes") }, "NOTICE",
			map[string]any{"event": "refused", "message": "refused 429: too many sessions; try again in %d minutes", "status": 429.0, "reason": "too many sessions; try again in %d minutes"}},
		{"failed", func(r *http.Request) { Failed(r, fmt.Errorf("reading the pool: %w", indexMissing{})) }, "ERROR",
			map[string]any{"event": "failed", "message": "failed: missing_index", "category": "missing_index",
				"error_type": "serverlog.indexMissing", "status": 400.0, "code": "FAILED_PRECONDITION"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var buf bytes.Buffer
			r := httptest.NewRequest("POST", "/v1/sessions/"+session+"/tables/7", nil)
			r.Pattern = "POST /v1/sessions/{id}/tables/{n}"
			r.Header.Set("X-Cloud-Trace-Context", traceID+"/1;o=1")
			request(t, New(&buf, "proj"), r, c.write)
			got := lines(t, &buf)
			if len(got) != 1 {
				t.Fatalf("%d lines, want 1:\n%s", len(got), buf.String())
			}
			m := got[0]
			if _, ok := m["time"].(string); !ok {
				t.Errorf("no time: %v", m)
			}
			delete(m, "time")
			want := map[string]any{"severity": c.severity, "route": "POST /v1/sessions/{id}/tables/{n}",
				"logging.googleapis.com/trace":         "projects/proj/traces/" + traceID,
				"logging.googleapis.com/spanId":        "0000000000000001",
				"logging.googleapis.com/trace_sampled": true}
			for k, v := range c.want {
				want[k] = v
			}
			if !reflect.DeepEqual(m, want) {
				t.Errorf("line\n%v\nwant\n%v", m, want)
			}
		})
	}
}

func TestSeverity(t *testing.T) {
	for l, want := range map[slog.Level]string{
		slog.LevelDebug: "DEBUG", slog.LevelInfo: "INFO", LevelNotice: "NOTICE", slog.LevelWarn: "WARNING",
		slog.LevelError: "ERROR", slog.LevelError + 4: "ERROR", slog.LevelInfo + 1: "INFO", slog.LevelWarn - 1: "NOTICE",
	} {
		if got := Severity(l); got != want {
			t.Errorf("Severity(%v) = %s, want %s", l, got, want)
		}
	}
	// And through the logger, for a line no request is behind.
	var buf bytes.Buffer
	l := New(&buf, "")
	l.Slog().Warn("store: dropping blobs/x")
	l.Slog().Log(context.Background(), LevelNotice, "n")
	got := lines(t, &buf)
	if len(got) != 2 || got[0]["severity"] != "WARNING" || got[0]["message"] != "store: dropping blobs/x" || got[1]["severity"] != "NOTICE" {
		t.Errorf("lines %v", got)
	}
}

func TestParseTrace(t *testing.T) {
	for _, c := range []struct {
		h           string
		id, span    string
		sampled, ok bool
	}{
		{traceID + "/1;o=1", traceID, "0000000000000001", true, true},
		{traceID + "/18446744073709551615;o=0", traceID, "ffffffffffffffff", false, true},
		{strings.ToUpper(traceID) + "/255", traceID, "00000000000000ff", false, true},
		{traceID, traceID, "", false, true},
		{traceID + "/", traceID, "", false, true},
		{"", "", "", false, false},
		{traceID[:31] + "/1;o=1", "", "", false, false},
		{traceID + "0/1", "", "", false, false},
		{"zz5445aa7843bc8bf206b12000100000/1", "", "", false, false},
		{traceID + "/18446744073709551616", "", "", false, false},
		{traceID + "/-1", "", "", false, false},
		{traceID + "/12ab", "", "", false, false},
	} {
		id, span, sampled, ok := ParseTrace(c.h)
		if id != c.id || span != c.span || sampled != c.sampled || ok != c.ok {
			t.Errorf("ParseTrace(%q) = %q %q %v %v, want %q %q %v %v", c.h, id, span, sampled, ok, c.id, c.span, c.sampled, c.ok)
		}
	}
	// No project, or no header: no trace fields.
	for _, c := range []struct{ project, header string }{{"", traceID + "/1;o=1"}, {"proj", ""}, {"proj", "junk"}} {
		var buf bytes.Buffer
		r := httptest.NewRequest("GET", "/v1/me", nil)
		if c.header != "" {
			r.Header.Set("X-Cloud-Trace-Context", c.header)
		}
		request(t, New(&buf, c.project), r, func(r *http.Request) { Event(r, Logout, Account(account)) })
		for k := range lines(t, &buf)[0] {
			if strings.HasPrefix(k, "logging.googleapis.com/") {
				t.Errorf("%+v: field %s", c, k)
			}
		}
	}
}

// A request carrying a token, cookies, an OAuth code and state, a sign-in
// code (in its path, query and form) and its sender's addresses: none of
// them appears in any line, even when an error's text or a field quotes
// them.
func TestSecretsNeverLogged(t *testing.T) {
	const (
		tok    = "obpl_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
		cookie = "ticket-sealed-value-123456"
		other  = "web-session-0987654321"
		oauth  = "4/0Ab-oauth-code-xyz"
		state  = "state-nonce-55667788"
		code   = "ABCDEFGH"
		ip     = "203.0.113.77"
		xff    = "198.51.100.23"
	)
	q := url.Values{"code": {oauth}, "state": {state}}
	r := httptest.NewRequest("POST", "/login/github/callback?"+q.Encode(), nil)
	r.Pattern = "GET /v1/login/{code}"
	r.SetPathValue("code", "abcd-efgh")
	r.PostForm = url.Values{"code": {"wxyz-2345"}}
	r.Header.Set("Authorization", "Bearer "+tok)
	r.Header.Set("Cookie", "obpl_login="+cookie+"; obpl_web="+other)
	r.Header.Set("X-Forwarded-For", "10.1.2.3, "+xff)
	r.RemoteAddr = ip + ":51234"
	quoted := strings.Join([]string{tok, cookie, other, oauth, state, code, "ABCD-EFGH", "abcd-efgh", "WXYZ2345", ip, xff, "10.1.2.3"}, " ")
	var buf bytes.Buffer
	request(t, New(&buf, "proj"), r, func(r *http.Request) {
		Failed(r, errors.New("accounts: reading device_codes/"+code+": "+quoted))
		Refused(r, 404, "no such sign-in code "+quoted)
		Event(r, Login, Account(tok), Fingerprint(quoted), Session(code), Provider(oauth))
	})
	out := buf.String()
	if n := len(lines(t, &buf)); n != 3 {
		t.Fatalf("%d lines", n)
	}
	for _, s := range []string{tok, cookie, other, oauth, state, code, "ABCD-EFGH", "abcd-efgh", "WXYZ2345", ip, xff, "10.1.2.3"} {
		if strings.Contains(out, s) {
			t.Errorf("%q logged:\n%s", s, out)
		}
	}
	if !strings.Contains(out, "(redacted)") || !strings.Contains(out, "(not an id)") || !strings.Contains(out, `"provider":"(other)"`) {
		t.Errorf("lines:\n%s", out)
	}
}

// An Authorization header or Cookie header of no shape the server reads
// is still never logged.
func TestOddCredentialsNeverLogged(t *testing.T) {
	const auth, cookie = "nospace-credential-0001", "unparsable cookie header 0002"
	r := httptest.NewRequest("GET", "/v1/me", nil)
	r.Header.Set("Authorization", auth)
	r.Header.Set("Cookie", cookie)
	var buf bytes.Buffer
	request(t, New(&buf, ""), r, func(r *http.Request) { Failed(r, errors.New(auth+" "+cookie)) })
	if out := buf.String(); strings.Contains(out, auth) || strings.Contains(out, cookie) {
		t.Errorf("logged:\n%s", out)
	}
}

func TestFieldsCheckTheirShape(t *testing.T) {
	for _, c := range []struct {
		f    Field
		want any
	}{
		{Account(account), account}, {Account(strings.ToUpper(account)), "(not an id)"}, {Account(account + "0"), "(not an id)"},
		{Account("someone@example.com"), "(not an id)"}, {Fingerprint(fp), fp}, {Fingerprint(fp[1:]), "(not an id)"},
		{Session(session), session}, {Session(account), "(not an id)"}, {Provider("google"), "google"}, {Provider("GitHub"), "(other)"},
	} {
		if c.f.value != c.want {
			t.Errorf("%s: %v, want %v", c.f.key, c.f.value, c.want)
		}
	}
}

// An http.Server's error lines are ERROR, by kind alone: no address, no
// panic value, no text; a panic keeps its stack.
func TestErrorLog(t *testing.T) {
	var buf bytes.Buffer
	l := New(&buf, "").ErrorLog()
	l.Printf("http: panic serving 203.0.113.9:4567: ann@example.com\ngoroutine 1 [running]:\nmain.f()")
	l.Printf("http2: server: error reading preface from client [2001:db8::1]:443: EOF")
	l.Printf("http: Accept error: too many open files; retrying in 5ms")
	l.Printf("http: superfluous response.WriteHeader call from ann@example.com\ngoroutine 2 [running]:\nmain.g()")
	got := lines(t, &buf)
	want := []string{"http server: panic", "http server: http2", "http server: accept", "http server: error"}
	if len(got) != len(want) {
		t.Fatalf("lines %v", got)
	}
	for i, m := range got {
		if m["severity"] != "ERROR" || m["message"] != want[i] {
			t.Errorf("line %d: %v", i, m)
		}
	}
	if got[0]["stack"] != "goroutine 1 [running]:\nmain.f()" || got[1]["stack"] != nil || got[3]["stack"] != nil {
		t.Errorf("stacks %q, %q, %q", got[0]["stack"], got[1]["stack"], got[3]["stack"])
	}
	for _, s := range []string{"203.0.113", "2001:db8", "example.com", "too many"} {
		if strings.Contains(buf.String(), s) {
			t.Errorf("%q logged:\n%s", s, buf.String())
		}
	}
}

// indexMissing is a store's error for a query with no index, its text
// quoting someone.
type indexMissing struct{}

func (indexMissing) Error() string       { return "index missing; see ann@example.com" }
func (indexMissing) LogCategory() string { return MissingIndex }
func (indexMissing) HTTPStatus() int     { return 400 }
func (indexMissing) StatusCode() string  { return "FAILED_PRECONDITION" }

// odd names a category not in the set, a code not one word and a status
// no HTTP answer has.
type odd struct{}

func (odd) Error() string       { return "odd ann@example.com" }
func (odd) LogCategory() string { return "ann@example.com" }
func (odd) StatusCode() string  { return "not one word ann@example.com" }
func (odd) HTTPStatus() int     { return 5551234 }

// madeUp's code has a code's shape but is no code: a name.
type madeUp struct{}

func (madeUp) Error() string      { return "x" }
func (madeUp) StatusCode() string { return "ANN_COACH_EXAMPLE" }
func (madeUp) HTTPStatus() int    { return 503 }

// noCode gave no code (Cloud Storage's error with no reason) and a
// status below any HTTP status.
type noCode struct{}

func (noCode) Error() string      { return "x" }
func (noCode) StatusCode() string { return "" }
func (noCode) HTTPStatus() int    { return 42 }

// gcsReason is a Cloud Storage reason code.
type gcsReason struct{}

func (gcsReason) Error() string      { return "x" }
func (gcsReason) StatusCode() string { return "rateLimitExceeded" }

type netErr struct{}

func (netErr) Error() string   { return "dial ann@example.com" }
func (netErr) Timeout() bool   { return false }
func (netErr) Temporary() bool { return false }

// A failure line says what Describe says, never the error's text: an
// error that quotes someone's address, absent from the request, never
// reaches the log.
func TestFailuresNeverLogTheirText(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, c := range []struct {
		err  error
		want map[string]any
	}{
		{fmt.Errorf("a: %w", indexMissing{}), map[string]any{"category": "missing_index", "error_type": "serverlog.indexMissing", "status": 400.0, "code": "FAILED_PRECONDITION"}},
		{odd{}, map[string]any{"category": "internal", "error_type": "serverlog.odd", "status": 0.0, "code": "other"}},
		{madeUp{}, map[string]any{"category": "internal", "error_type": "serverlog.madeUp", "status": 503.0, "code": "other"}},
		{noCode{}, map[string]any{"category": "internal", "error_type": "serverlog.noCode", "status": 0.0}},
		{gcsReason{}, map[string]any{"category": "internal", "error_type": "serverlog.gcsReason", "code": "rateLimitExceeded"}},
		{errors.New("ann@example.com"), map[string]any{"category": "internal", "error_type": "*errors.errorString"}},
		{fmt.Errorf("ann@example.com: %w", context.DeadlineExceeded), map[string]any{"category": "timeout", "error_type": "context.deadlineExceededError"}},
		{fmt.Errorf("ann@example.com: %w", ctx.Err()), map[string]any{"category": "canceled", "error_type": "*errors.errorString"}},
		{fmt.Errorf("x: %w", netErr{}), map[string]any{"category": "network", "error_type": "serverlog.netErr"}},
		{&fs.PathError{Op: "open", Path: "/home/ann@example.com", Err: fs.ErrNotExist}, map[string]any{"category": "filesystem", "error_type": "*errors.errorString"}},
		{Categorized(ProviderFailure, errors.New("ann@example.com")), map[string]any{"category": "provider", "error_type": "*errors.errorString"}},
		{Categorized("nonsense", errors.New("x")), map[string]any{"category": "internal", "error_type": "*errors.errorString"}},
	} {
		var buf bytes.Buffer
		request(t, New(&buf, ""), httptest.NewRequest("GET", "/v1/me", nil), func(r *http.Request) { Failed(r, c.err) })
		got := lines(t, &buf)
		if len(got) != 1 {
			t.Fatalf("%v: %d lines", c.err, len(got))
		}
		m := got[0]
		delete(m, "time")
		want := map[string]any{"severity": "ERROR", "event": "failed", "message": "failed: " + c.want["category"].(string)}
		for k, v := range c.want {
			want[k] = v
		}
		if !reflect.DeepEqual(m, want) {
			t.Errorf("%T: line\n%v\nwant\n%v", c.err, m, want)
		}
		if strings.Contains(buf.String(), "example.com") || strings.Contains(buf.String(), "ANN_COACH") || strings.Contains(buf.String(), "5551234") {
			t.Errorf("%T: logged its text:\n%s", c.err, buf.String())
		}
	}
}

// A line no request is behind says what went wrong and what Describe
// says, never the error's text.
func TestProblem(t *testing.T) {
	var buf bytes.Buffer
	old := std.Load()
	defer func() { std.Store(old) }()
	std.Store(New(&buf, ""))
	Problem(slog.LevelWarn, "store: dropping an upload's files", indexMissing{}, Session(session))
	got := lines(t, &buf)
	if len(got) != 1 {
		t.Fatalf("lines %v", got)
	}
	delete(got[0], "time")
	want := map[string]any{"severity": "WARNING", "message": "store: dropping an upload's files: missing_index", "category": "missing_index",
		"error_type": "serverlog.indexMissing", "status": 400.0, "code": "FAILED_PRECONDITION", "session": session}
	if !reflect.DeepEqual(got[0], want) {
		t.Errorf("line\n%v\nwant\n%v", got[0], want)
	}
	if strings.Contains(buf.String(), "example.com") {
		t.Errorf("logged:\n%s", buf.String())
	}
}

// A request Into gave no Logger logs through the default one.
func TestDefault(t *testing.T) {
	var buf bytes.Buffer
	old := std.Load()
	defer func() { std.Store(old) }()
	std.Store(New(&buf, ""))
	Event(httptest.NewRequest("GET", "/", nil), Feedback, Bytes(3))
	if got := lines(t, &buf); len(got) != 1 || got[0]["event"] != "feedback" {
		t.Errorf("lines %v", got)
	}
}
