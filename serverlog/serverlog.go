// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

// Package serverlog is obpl-server's log: one JSON object per line, in
// the shape Cloud Logging reads. Each line has a severity (DEBUG, INFO,
// NOTICE, WARNING or ERROR), a message and a time; a line about a request
// also has the request's route (its pattern, such as
// "POST /v1/sessions/{id}/tables/{n}", never its path) and the request's
// trace, so Cloud Logging shows the line with its request.
//
// A request line holds only the following: an event's name, a refusal's
// status and reason, what Describe says of an error (never its text), and
// fields made by this package's constructors, each of which checks its
// value's shape. Before a line is
// written, every credential the request carries is replaced with
// "(redacted)": the Authorization header and the token in it, every cookie,
// the code and state query parameters, a sign-in code in the path or the
// form, and the sender's addresses. A line never holds a header,
// a query string or an email address.
//
// The events, and what each line records beyond its event, route and
// trace, are the constants below. Every refusal is one "refused" line, at
// NOTICE: its status and its reason. The reason is a constant from the
// code, never the text sent back, which can quote the request. Every
// failure is one "failed" line, at ERROR, which never holds the error's
// text (it can quote a store's or a provider's answer, and so anything
// they hold): only what Describe allows, a category from a closed set,
// the error's Go type, and the HTTP status and status code it carries.
package serverlog

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// The events a request line can name, with the fields each records.
const (
	// LoginStart: a sign-in code was made for botpoker login. No fields.
	LoginStart = "login_start"
	// SignUp: a sign-in finished by making an account. Account, provider.
	SignUp = "sign_up"
	// Login: a sign-in finished on an existing account. Account, provider.
	Login = "login"
	// Logout: a token was ended. Account.
	Logout = "logout"
	// WebLogin: a sign-in on the website finished on an existing account.
	// Account, provider. (One that made an account is SignUp.)
	WebLogin = "web_login"
	// WebLogout: a browser signed out of the website (its session cookie
	// was a website token, now ended if it was anyone's). No fields: the
	// sign-out doesn't read whose it was.
	WebLogout = "web_logout"
	// Publish: a bot was published. Account, fingerprint, bytes (its wasm's
	// size and its data's, as its fingerprint counts them).
	Publish = "publish"
	// Retire: a bot was retired. Account, fingerprint.
	Retire = "retire"
	// SessionStart: a league session was issued. Account, session,
	// fingerprint (the bot that plays it).
	SessionStart = "session_start"
	// Table: a league table's results were accepted. Account, session,
	// table.
	Table = "table"
	// MemoryLimit: an accepted league table says a bot's memory was held to
	// another number than the server works out, so one of the two is wrong.
	// Account, session, table, chair, fingerprint, sent_bytes,
	// expected_bytes. A WARNING.
	MemoryLimit = "memory_limit"
	// BadFigures: the figures in an accepted league table (its bots' totals,
	// for the website) don't check, and won't be shown. Account, session,
	// table. A WARNING.
	BadFigures = "bad_figures"
	// SessionAbandon: a coach stopped their league session. Account,
	// session.
	SessionAbandon = "session_abandon"
	// Feedback: feedback was received from botpoker or another API
	// client. Bytes (the text's size); account, when the sender was signed
	// in.
	Feedback = "feedback"
	// WebFeedback: feedback was received from the site's Feedback page.
	// Bytes (the text's size); account, when the visitor was signed in.
	WebFeedback = "web_feedback"
)

// The categories of a failure: a closed set. A failure no error in its
// chain names (with a LogCategory method) is timeout, canceled, network
// or filesystem when it is one of those, else internal.
const (
	StoreUnavailable = "store_unavailable" // the store didn't answer, or was busy (429, 5xx)
	StoreConflict    = "store_conflict"    // a write lost a race, after its tries
	MissingIndex     = "missing_index"     // a query whose index is missing or still building
	StoreError       = "store_error"       // the store refused a call for another reason
	Storage          = "storage"           // the file store (Cloud Storage) refused a call
	ProviderFailure  = "provider"          // a sign-in provider failed
	Timeout          = "timeout"
	Canceled         = "canceled"
	Network          = "network"
	Filesystem       = "filesystem"
	Internal         = "internal"
)

var categories = map[string]bool{StoreUnavailable: true, StoreConflict: true, MissingIndex: true, StoreError: true,
	Storage: true, ProviderFailure: true, Timeout: true, Canceled: true, Network: true, Filesystem: true, Internal: true}

// The events Refused and Failed name.
const (
	refused = "refused"
	failed  = "failed"
)

// LevelNotice is Cloud Logging's NOTICE, between INFO and WARNING: a
// refusal's level.
const LevelNotice = slog.Level(2)

// Logger writes lines to one writer. Its project is the Google Cloud
// project whose traces its request lines join; with none, they carry no
// trace.
type Logger struct {
	log     *slog.Logger
	project string
}

// New is a Logger writing to w, its request lines joining project's
// traces ("" for none).
func New(w io.Writer, project string) *Logger {
	h := slog.NewJSONHandler(w, &slog.HandlerOptions{Level: slog.LevelDebug, ReplaceAttr: cloud})
	return &Logger{log: slog.New(h), project: project}
}

// cloud renames slog's keys to Cloud Logging's: level to severity (its
// name), msg to message, and the time in UTC.
func cloud(groups []string, a slog.Attr) slog.Attr {
	if len(groups) > 0 {
		return a
	}
	switch a.Key {
	case slog.TimeKey:
		return slog.String("time", a.Value.Time().UTC().Format(time.RFC3339Nano))
	case slog.LevelKey:
		l, _ := a.Value.Any().(slog.Level)
		return slog.String("severity", Severity(l))
	case slog.MessageKey:
		a.Key = "message"
	}
	return a
}

// Severity is the Cloud Logging severity of a slog level.
func Severity(l slog.Level) string {
	switch {
	case l < slog.LevelInfo:
		return "DEBUG"
	case l < LevelNotice:
		return "INFO"
	case l < slog.LevelWarn:
		return "NOTICE"
	case l < slog.LevelError:
		return "WARNING"
	}
	return "ERROR"
}

var std atomic.Pointer[Logger]

// fallback is the Logger before any is made the default: standard error,
// no trace.
var fallback = New(os.Stderr, "")

// SetDefault makes l the process's log: slog's default (and so the log
// package's, at INFO) and the Logger of request lines from requests that
// Into didn't give one.
func (l *Logger) SetDefault() {
	std.Store(l)
	slog.SetDefault(l.log)
}

// Slog is l as a slog.Logger, for lines no request is behind.
func (l *Logger) Slog() *slog.Logger { return l.log }

// ErrorLog is a log.Logger for an http.Server's ErrorLog: each line at
// ERROR, as its kind alone ("http server: panic", "http server: accept",
// "http server: http2", else "http server: error"), never its text, which
// names the sender and can quote the request or a panic's value. A
// panic's stack (function names, files and lines, no values) is kept.
func (l *Logger) ErrorLog() *log.Logger { return log.New(errorLog{l}, "", 0) }

type errorLog struct{ l *Logger }

func (e errorLog) Write(p []byte) (int, error) {
	s := string(p)
	kind := "error"
	switch {
	case strings.HasPrefix(s, "http: panic serving"):
		kind = "panic"
	case strings.HasPrefix(s, "http: Accept error"):
		kind = "accept"
	case strings.HasPrefix(s, "http2:"):
		kind = "http2"
	}
	var attrs []slog.Attr
	if i := strings.Index(s, "\ngoroutine "); kind == "panic" && i >= 0 {
		attrs = append(attrs, slog.String("stack", strings.TrimRight(s[i+1:], "\n")))
	}
	e.l.log.LogAttrs(context.Background(), slog.LevelError, "http server: "+kind, attrs...)
	return len(p), nil
}

type loggerKey struct{}

// Into is h with every request's lines written by l (nil: the default).
func Into(l *Logger, h http.Handler) http.Handler {
	if l == nil {
		return h
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), loggerKey{}, l)))
	})
}

func from(r *http.Request) *Logger {
	if l, ok := r.Context().Value(loggerKey{}).(*Logger); ok {
		return l
	}
	if l := std.Load(); l != nil {
		return l
	}
	return fallback
}

// Field is one field of a request line, made by a constructor below.
type Field struct {
	key   string
	value any
}

// Account is an account's id (16 lowercase hex digits; anything else is
// logged as "(not an id)"). Coach names are public but change; the id
// doesn't.
func Account(id string) Field { return Field{"account", shaped(id, 16)} }

// Fingerprint is a bot's fingerprint (64 lowercase hex digits).
func Fingerprint(fp string) Field { return Field{"fingerprint", shaped(fp, 64)} }

// Session is a league session's id (32 lowercase hex digits).
func Session(id string) Field { return Field{"session", shaped(id, 32)} }

// TableNumber is a league table's number in its session.
func TableNumber(n int) Field { return Field{"table", n} }

// Chair is a chair's number at a table, from 0.
func Chair(n int) Field { return Field{"chair", n} }

// Provider is the sign-in provider used: github or google ("(other)" for
// anything else).
func Provider(name string) Field {
	if name != "github" && name != "google" {
		name = "(other)"
	}
	return Field{"provider", name}
}

// Bytes is a size in bytes.
func Bytes(n int64) Field { return Field{"bytes", n} }

// SentBytes is a size a request gave, and ExpectedBytes what the server
// makes it.
func SentBytes(n uint64) Field     { return Field{"sent_bytes", n} }
func ExpectedBytes(n uint64) Field { return Field{"expected_bytes", n} }

func shaped(s string, n int) string {
	if len(s) != n {
		return "(not an id)"
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return "(not an id)"
		}
	}
	return s
}

// Event writes one INFO line: event (one of the constants above) happened
// in answering r.
func Event(r *http.Request, event string, fields ...Field) {
	line(r, slog.LevelInfo, event, event, fields)
}

// Warning writes one WARNING line: event (one of the constants above), which
// someone should look into, though r was answered.
func Warning(r *http.Request, event string, fields ...Field) {
	line(r, slog.LevelWarn, event, event, fields)
}

// Refused writes one NOTICE line: r was refused with status, for reason, a
// constant from the code (never the text sent back).
func Refused(r *http.Request, status int, reason string, fields ...Field) {
	fs := append([]Field{{"status", status}, {"reason", reason}}, fields...)
	line(r, LevelNotice, fmt.Sprintf("refused %d: %s", status, reason), refused, fs)
}

// Failed writes one ERROR line: answering r failed with err. The line
// says what Describe says of err, never err's text.
func Failed(r *http.Request, err error, fields ...Field) {
	d := Describe(err)
	line(r, slog.LevelError, "failed: "+d[0].Value.String(), failed, fields, d...)
}

// Problem writes one line no request is behind, at level: what, a
// constant from the code ("store: dropping an upload's files"), went
// wrong with err, as Describe says of it, never err's text.
func Problem(level slog.Level, what string, err error, fields ...Field) {
	l := std.Load()
	if l == nil {
		l = fallback
	}
	d := Describe(err)
	attrs := d
	for _, f := range fields {
		attrs = append(attrs, slog.Any(f.key, f.value))
	}
	l.log.LogAttrs(context.Background(), level, what+": "+d[0].Value.String(), attrs...)
}

// Categorized is err with category (one of the constants above) as its
// category, for a failure whose own type names none: a provider's,
// say.
func Categorized(category string, err error) error { return &categorized{category, err} }

type categorized struct {
	category string
	err      error
}

func (c *categorized) Error() string       { return c.err.Error() }
func (c *categorized) Unwrap() error       { return c.err }
func (c *categorized) LogCategory() string { return c.category }

// codes are the status codes a line may name: gRPC's canonical codes, as
// Firestore's errors give them, and the reason codes Cloud Storage's
// JSON API documents. Any other code is logged as "other": a code is the
// upstream's text, and only a known one is known to name no one.
var codes = map[string]bool{
	"OK": true, "CANCELLED": true, "UNKNOWN": true, "INVALID_ARGUMENT": true, "DEADLINE_EXCEEDED": true,
	"NOT_FOUND": true, "ALREADY_EXISTS": true, "PERMISSION_DENIED": true, "RESOURCE_EXHAUSTED": true,
	"FAILED_PRECONDITION": true, "ABORTED": true, "OUT_OF_RANGE": true, "UNIMPLEMENTED": true,
	"INTERNAL": true, "UNAVAILABLE": true, "DATA_LOSS": true, "UNAUTHENTICATED": true,
	"badRequest": true, "invalid": true, "invalidArgument": true, "required": true, "authError": true,
	"unauthorized": true, "forbidden": true, "insufficientPermissions": true, "notFound": true,
	"conflict": true, "conditionNotMet": true, "preconditionFailed": true, "rateLimitExceeded": true,
	"userRateLimitExceeded": true, "quotaExceeded": true, "backendError": true, "internalError": true,
	"serviceUnavailable": true, "gatewayTimeout": true,
}

// Describe is what a log line may say of err, never its text:
//   - category: the first LogCategory() string in err's chain that is
//     one of the categories above, else timeout, canceled, network or
//     filesystem if err is one, else internal; always first;
//   - error_type: the Go type of the innermost error in the chain;
//   - status: the first HTTPStatus() int in the chain, if it is an HTTP
//     status (100-599; else 0);
//   - code: the first non-empty StatusCode() string in the chain, if one
//     of codes, else "other".
func Describe(err error) []slog.Attr {
	category := Internal
	var named interface{ LogCategory() string }
	var ne net.Error
	var pe *fs.PathError
	switch {
	case errors.As(err, &named) && categories[named.LogCategory()]:
		category = named.LogCategory()
	case errors.Is(err, context.DeadlineExceeded):
		category = Timeout
	case errors.Is(err, context.Canceled):
		category = Canceled
	case errors.As(err, &ne):
		category = Network
	case errors.As(err, &pe):
		category = Filesystem
	}
	inner := err
	for {
		next := errors.Unwrap(inner)
		if next == nil {
			break
		}
		inner = next
	}
	attrs := []slog.Attr{slog.String("category", category), slog.String("error_type", fmt.Sprintf("%T", inner))}
	var st interface{ HTTPStatus() int }
	if errors.As(err, &st) {
		n := st.HTTPStatus()
		if n < 100 || n > 599 {
			n = 0
		}
		attrs = append(attrs, slog.Int("status", n))
	}
	var code interface{ StatusCode() string }
	if errors.As(err, &code) && code.StatusCode() != "" {
		c := code.StatusCode()
		if !codes[c] {
			c = "other"
		}
		attrs = append(attrs, slog.String("code", c))
	}
	return attrs
}

func line(r *http.Request, level slog.Level, msg, event string, fields []Field, extra ...slog.Attr) {
	l := from(r)
	secrets := secretsOf(r)
	attrs := make([]slog.Attr, 0, len(fields)+5)
	attrs = append(attrs, slog.String("event", event))
	if r.Pattern != "" {
		attrs = append(attrs, slog.String("route", redact(r.Pattern, secrets)))
	}
	for _, f := range fields {
		if s, ok := f.value.(string); ok {
			attrs = append(attrs, slog.String(f.key, redact(s, secrets)))
		} else {
			attrs = append(attrs, slog.Any(f.key, f.value))
		}
	}
	attrs = append(attrs, extra...)
	attrs = append(attrs, l.trace(r)...)
	l.log.LogAttrs(context.Background(), level, redact(msg, secrets), attrs...)
}

// secretsOf is every credential, sign-in code and address r carries, as
// it may appear in a line, longest first. A value under six bytes is left
// out: replacing it would garble the line and it can't be a credential.
func secretsOf(r *http.Request) []string {
	var s []string
	add := func(v string) {
		if len(v) >= 6 {
			s = append(s, v)
		}
	}
	addCode := func(v string) {
		add(v)
		c := strings.ToUpper(strings.ReplaceAll(v, "-", ""))
		add(c)
		if len(c) == 8 {
			add(c[:4] + "-" + c[4:])
		}
	}
	if a := r.Header.Get("Authorization"); a != "" {
		add(a)
		if _, t, ok := strings.Cut(a, " "); ok {
			add(t)
		}
	}
	add(r.Header.Get("Cookie"))
	for _, c := range r.Cookies() {
		add(c.Value)
	}
	q := r.URL.Query()
	for _, v := range q["state"] {
		add(v)
	}
	for _, v := range q["code"] {
		addCode(v)
	}
	addCode(r.PathValue("code"))
	for _, v := range r.PostForm["code"] {
		addCode(v)
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		add(host)
	} else {
		add(r.RemoteAddr)
	}
	for _, xff := range r.Header.Values("X-Forwarded-For") {
		for _, a := range strings.Split(xff, ",") {
			add(strings.TrimSpace(a))
		}
	}
	sort.Slice(s, func(i, j int) bool { return len(s[i]) > len(s[j]) })
	return s
}

func redact(s string, secrets []string) string {
	for _, v := range secrets {
		s = strings.ReplaceAll(s, v, "(redacted)")
	}
	return s
}

// trace is the fields that join a line to r's request in Cloud Logging,
// from Cloud Run's X-Cloud-Trace-Context header (TRACE/SPAN;o=1): none
// with no project or no well-formed header.
func (l *Logger) trace(r *http.Request) []slog.Attr {
	if l.project == "" {
		return nil
	}
	id, span, sampled, ok := ParseTrace(r.Header.Get("X-Cloud-Trace-Context"))
	if !ok {
		return nil
	}
	a := []slog.Attr{slog.String("logging.googleapis.com/trace", "projects/"+l.project+"/traces/"+id)}
	if span != "" {
		a = append(a, slog.String("logging.googleapis.com/spanId", span))
	}
	return append(a, slog.Bool("logging.googleapis.com/trace_sampled", sampled))
}

// ParseTrace reads an X-Cloud-Trace-Context header, TRACE_ID/SPAN_ID;o=1:
// the trace id (32 hex digits, lowercased), the span id as Cloud Logging
// wants it (16 hex digits; "" if the header has none) and whether the
// trace is sampled. ok is false for anything else.
func ParseTrace(h string) (id, span string, sampled, ok bool) {
	h, opts, hasOpts := strings.Cut(h, ";")
	id, spanDec, hasSpan := strings.Cut(h, "/")
	id = strings.ToLower(id)
	if shaped(id, 32) != id {
		return "", "", false, false
	}
	if hasSpan && spanDec != "" {
		n, err := strconv.ParseUint(spanDec, 10, 64)
		if err != nil {
			return "", "", false, false
		}
		span = fmt.Sprintf("%016x", n)
	}
	return id, span, hasOpts && opts == "o=1", true
}
