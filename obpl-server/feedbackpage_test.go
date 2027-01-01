// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"context"
	"crypto/tls"
	"errors"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/limits"
	"github.com/open-bot-poker-league/botpoker/internal/token"
	"github.com/open-bot-poker-league/botpoker/server/accounts"
	"github.com/open-bot-poker-league/botpoker/server/serverlog"
	"github.com/open-bot-poker-league/botpoker/server/site"
)

// feedbackSite is a server with the site and web sign-in, on the origin
// it listens at, and a coach signed in on the web.
type feedbackSite struct {
	ts         *httptest.Server
	s          *server
	dir        string
	coach      accounts.Account
	credential string // the coach's session cookie
	log        *logBuf
}

// webFeedbackSite starts a feedbackSite; wrap, if not nil, wraps the
// account store before sign-in is set up.
func webFeedbackSite(t *testing.T, wrap func(accounts.Store) accounts.Store) feedbackSite {
	t.Helper()
	dir := t.TempDir()
	s, err := open(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	clock := time.Date(2026, 12, 21, 18, 0, 0, 0, time.UTC)
	s.now = func() time.Time { clock = clock.Add(time.Second); return clock }
	ts := httptest.NewUnstartedServer(nil)
	t.Cleanup(ts.Close)
	credential, err := token.NewWeb()
	if err != nil {
		t.Fatal(err)
	}
	code, err := s.accounts.StartLogin(t.Context(), token.Hash(credential), "browser fixture", accounts.KindWeb)
	if err != nil {
		t.Fatal(err)
	}
	coach, err := s.accounts.SignUp(t.Context(), code.Code, accounts.KindWeb, accounts.Identity{Provider: "github", UID: "bass"}, "Bass Coach", accounts.OpenPass())
	if err != nil {
		t.Fatal(err)
	}
	if wrap != nil {
		s.accounts = wrap(s.accounts)
	}
	if err := s.signIns("http://" + ts.Listener.Addr().String()); err != nil {
		t.Fatal(err)
	}
	tree := t.TempDir()
	if err := os.MkdirAll(filepath.Join(tree, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, "docs", "overview.md"), []byte("# Test league\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if s.site, err = site.New(tree); err != nil {
		t.Fatal(err)
	}
	log := &logBuf{}
	s.log = serverlog.New(log, "")
	ts.Config.Handler = s.routes()
	ts.Start()
	return feedbackSite{ts: ts, s: s, dir: dir, coach: coach, credential: credential, log: log}
}

// send posts the form with text as the browser on origin would, with
// the session cookie when signedIn; it doesn't follow a redirect.
func (f feedbackSite) send(t *testing.T, origin, text string, signedIn bool) (*http.Response, string) {
	t.Helper()
	return f.sendForm(t, "/feedback", origin, url.Values{"text": {text}}, signedIn)
}

func (f feedbackSite) sendForm(t *testing.T, path, origin string, values url.Values, signedIn bool) (*http.Response, string) {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, f.ts.URL+path, strings.NewReader(values.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	if signedIn {
		r.AddCookie(&http.Cookie{Name: "obpl_session", Value: f.credential})
	}
	return f.do(t, r)
}

func (f feedbackSite) get(t *testing.T, path string, signedIn bool) (*http.Response, string) {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, f.ts.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if signedIn {
		r.AddCookie(&http.Cookie{Name: "obpl_session", Value: f.credential})
	}
	return f.do(t, r)
}

func (f feedbackSite) do(t *testing.T, r *http.Request) (*http.Response, string) {
	t.Helper()
	c := *f.ts.Client()
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := c.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(body)
}

// The header's Feedback button opens the page; the page's policy lets
// its form post to the site, and other pages' still don't, signed out.
func TestTheFeedbackPage(t *testing.T) {
	f := webFeedbackSite(t, nil)
	resp, body := f.get(t, "/", false)
	if mast := strings.SplitN(body, "</header>", 2)[0]; resp.StatusCode != 200 || !strings.Contains(mast, `<a class="header-button" href="/feedback">Feedback</a>`) || strings.Contains(mast, "disabled") {
		t.Fatalf("home: %d\n%s", resp.StatusCode, mast)
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "form-action 'none'") || resp.Header.Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("home policy %q, referrer %q", csp, resp.Header.Get("Referrer-Policy"))
	}
	for _, signedIn := range []bool{false, true} {
		resp, body := f.get(t, "/feedback", signedIn)
		if resp.StatusCode != 200 || !strings.Contains(body, `<form class="feedback-form" method="post" action="/feedback">`) || !strings.Contains(body, `name="text"`) || !strings.Contains(body, `type="text" name="contact" maxlength="200"`) {
			t.Fatalf("signed in %v: %d\n%s", signedIn, resp.StatusCode, body)
		}
		if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "form-action 'self'") || resp.Header.Get("Cache-Control") != "private, no-store" || resp.Header.Get("Referrer-Policy") != "same-origin" {
			t.Fatalf("signed in %v: policy %q, cache %q, referrer %q (the form's POST needs its Origin)", signedIn, csp, resp.Header.Get("Cache-Control"), resp.Header.Get("Referrer-Policy"))
		}
		linked := strings.Contains(body, "It goes with your coach name, Bass Coach, and your account.")
		unlinked := strings.Contains(body, "You aren't signed in, so it won't be linked to a coach.") && strings.Contains(body, `<a href="`+f.s.origin+`/signin">Sign in</a>`)
		if linked != signedIn || unlinked == signedIn {
			t.Fatalf("signed in %v: says linked %v, unlinked %v\n%s", signedIn, linked, unlinked, body)
		}
		if strings.Contains(body, "Thanks") {
			t.Fatalf("thanks before anything was sent")
		}
	}
	if _, body := f.get(t, "/feedback?sent=1", false); !strings.Contains(body, "Thanks: your message reached the league's operators.") {
		t.Fatalf("no thanks:\n%s", body)
	}
}

// A message sent from the page is filed as a feedback message from the
// web, with the signed-in coach's account; the browser is sent back to
// the page, so a reload doesn't send it again. Signed out, it is filed
// without an account.
func TestTheFeedbackFormFilesAMessage(t *testing.T) {
	t.Parallel()
	f := webFeedbackSite(t, nil)
	for _, signedIn := range []bool{true, false} {
		resp, _ := f.send(t, f.s.origin, "the docs\r\nwere unclear", signedIn)
		if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/feedback?sent=1" {
			t.Fatalf("signed in %v: %d %q", signedIn, resp.StatusCode, resp.Header.Get("Location"))
		}
		n := filedNote(t, f.dir)
		want := map[string]any{"text": "the docs\nwere unclear", "sdk_version": "", "os": "", "arch": "", "via": "web", "received_at": n["received_at"]}
		if signedIn {
			want["account"] = map[string]any{"id": f.coach.ID, "coach": "Bass Coach"}
		}
		if string(jsonOf(t, n)) != string(jsonOf(t, want)) {
			t.Fatalf("signed in %v: filed %v, want %v", signedIn, n, want)
		}
		for _, p := range notesIn(t, f.dir) {
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestFeedbackPreservesBothFieldsAboveTheAPIBodyLimit(t *testing.T) {
	t.Parallel()
	f := webFeedbackSite(t, nil)
	message := strings.Repeat("文", 1800)
	for _, tc := range []struct {
		text, contact string
		above         bool
	}{
		{message, strings.Repeat("x", 169), false},
		{message, strings.Repeat("x", 171), true},
		{strings.Repeat("文", limits.FeedbackTextBytes), strings.Repeat("文", limits.FeedbackFieldBytes), true},
	} {
		values := url.Values{"text": {tc.text}, "contact": {tc.contact}}
		if n := len(values.Encode()); (n > limits.FeedbackBytes) != tc.above || n > feedbackFormBytes {
			t.Fatalf("unexpected fixture size %d", n)
		}
		resp, body := f.sendForm(t, "/feedback", f.s.origin, values, false)
		if resp.StatusCode != http.StatusRequestEntityTooLarge || !strings.Contains(body, "The feedback&#39;s text is") ||
			!strings.Contains(body, ">\n"+tc.text+"</textarea>") || !strings.Contains(body, `value="`+tc.contact+`"`) {
			t.Fatalf("%d encoded bytes: status %d, draft or decoded-limit refusal missing", len(values.Encode()), resp.StatusCode)
		}
	}
	if files := notesIn(t, f.dir); len(files) != 0 {
		t.Fatalf("refusals filed %v", files)
	}
}

func TestFeedbackContactOnlySpacesIsOmitted(t *testing.T) {
	t.Parallel()
	f := webFeedbackSite(t, nil)
	resp, _ := f.sendForm(t, "/feedback", f.s.origin, url.Values{"text": {"a message"}, "contact": {"   "}}, false)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("spaces-only contact: %d", resp.StatusCode)
	}
	if n := filedNote(t, f.dir); n["text"] != "a message" {
		t.Fatalf("filed %v", n)
	} else if _, present := n["contact"]; present {
		t.Fatalf("filed a contact field: %v", n)
	}
}

func TestContactIsOptionalAndPrivate(t *testing.T) {
	t.Parallel()
	f := webFeedbackSite(t, nil)
	f.log.take(t)
	const marker = "reply-marker@example.test"
	const msg = "\nkeep <both> texts"
	contact := marker + ` " <&> `
	for _, c := range []struct {
		value, says string
	}{
		{contact + strings.Repeat("é", limits.FeedbackFieldBytes/2), "over the limit"},
		{contact + "\nsecond line", "holds a control character"},
		{contact + "\tinside", "holds a control character"},
	} {
		resp, body := f.sendForm(t, "/feedback", f.s.origin, url.Values{"text": {msg}, "contact": {c.value}}, true)
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, c.says) ||
			!strings.Contains(body, ">\n"+html.EscapeString(msg)+"</textarea>") ||
			!strings.Contains(body, `value="`+html.EscapeString(c.value)+`"`) || resp.Header.Get("Cache-Control") != "private, no-store" {
			t.Fatalf("refused contact: %d\n%s", resp.StatusCode, body)
		}
	}
	if files := notesIn(t, f.dir); len(files) != 0 {
		t.Fatalf("refusals filed %v", files)
	}
	contact += strings.Repeat("x", limits.FeedbackFieldBytes-len(contact)) // exactly the byte limit
	resp, body := f.sendForm(t, "/feedback", f.s.origin, url.Values{"text": {msg}, "contact": {"  " + contact + "\t"}}, true)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/feedback?sent=1" || strings.Contains(body, marker) {
		t.Fatalf("valid contact: %d %q %s", resp.StatusCode, resp.Header.Get("Location"), body)
	}
	if n := filedNote(t, f.dir); n["text"] != msg || n["contact"] != contact || n["account"].(map[string]any)["id"] != f.coach.ID {
		t.Fatalf("filed %v", n)
	}
	if _, body := f.get(t, "/feedback?sent=1", true); strings.Contains(body, marker) {
		t.Fatal("the thank-you page shows the contact")
	}
	logs := f.log.take(t)
	if len(logs) == 0 || strings.Contains(string(jsonOf(t, logs)), marker) {
		t.Fatalf("contact not private in logs: %v", logs)
	}
}

// A form not sent from the site's own pages (another origin, or none:
// a cross-site form or a script elsewhere) is refused and files nothing,
// with the visitor's cookie or without.
func TestTheFeedbackFormOnlyFromTheSite(t *testing.T) {
	f := webFeedbackSite(t, nil)
	for _, origin := range []string{"", "https://evil.example", "null", strings.Replace(f.s.origin, "http://", "https://", 1), f.s.origin + ".example.com", f.s.origin + "0"} {
		resp, body := f.send(t, origin, "spam", true)
		if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "This form must be sent from the league") {
			t.Fatalf("origin %q: %d\n%s", origin, resp.StatusCode, body)
		}
		if strings.Contains(strings.SplitN(body, "</header>", 2)[0], "Bass Coach") {
			t.Fatalf("origin %q: the refusal reads the visitor's session", origin)
		}
	}
	if files := notesIn(t, f.dir); len(files) != 0 {
		t.Fatalf("filed %v", files)
	}
}

// The page and botpoker share one rate limit per sender: past it, the
// page refuses with the text still in the form, and files nothing.
// Refusals of the text itself keep it too.
func TestTheFeedbackFormsRefusals(t *testing.T) {
	t.Parallel()
	f := webFeedbackSite(t, nil)
	long := strings.Repeat("é", limits.FeedbackTextBytes/2+1)
	for _, c := range []struct {
		text, says string
		status     int
	}{
		{"   ", "The feedback has no text.", http.StatusBadRequest},
		{long, "The feedback's text is 4098 bytes, over the limit of 4096.", http.StatusRequestEntityTooLarge},
	} {
		resp, body := f.send(t, f.s.origin, c.text, true)
		if resp.StatusCode != c.status || !strings.Contains(body, html.EscapeString(c.says)) || !strings.Contains(body, ">\n"+html.EscapeString(c.text)+"</textarea>") {
			t.Fatalf("%q: %d\n%s", c.text[:3], resp.StatusCode, body)
		}
	}
	if resp, body := f.send(t, f.s.origin, strings.Repeat("x", feedbackFormBytes+1), true); resp.StatusCode != http.StatusRequestEntityTooLarge || !strings.Contains(body, "The message is too long") {
		t.Fatalf("over the body limit: %d\n%s", resp.StatusCode, body)
	}
	// The two text refusals counted, as botpoker's do; the unreadable
	// body didn't (it was refused before the count).
	for i := range limits.FeedbackPerHour - 3 {
		body := jsonOf(t, map[string]any{"text": "from botpoker", "sdk_version": "0.3.4", "os": "linux", "arch": "amd64"})
		if code, got, _ := postFeedback(t, f.ts.URL, body, nil); code != http.StatusCreated {
			t.Fatalf("message %d: %d %v", i, code, got)
		}
	}
	if resp, _ := f.send(t, f.s.origin, "the last one", true); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("the hour's last message: %d", resp.StatusCode)
	}
	resp, body := f.send(t, f.s.origin, "one <b>too</b> many", true)
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" || !strings.Contains(body, "This address has sent 10 feedback messages in the last hour") || !strings.Contains(body, ">\none &lt;b&gt;too&lt;/b&gt; many</textarea>") {
		t.Fatalf("past the limit: %d\n%s", resp.StatusCode, body)
	}
	if files := notesIn(t, f.dir); len(files) != limits.FeedbackPerHour-2 {
		t.Fatalf("filed %d, want %d", len(files), limits.FeedbackPerHour-2)
	}
}

// webAccountsDown is an account store that can't say whose a website
// session is.
type webAccountsDown struct{ accounts.Store }

func (webAccountsDown) AccountForWeb(ctx context.Context, h [32]byte) (accounts.Account, bool, error) {
	return accounts.Account{}, false, errors.New("account store down")
}

// When the visitor's sign-in can't be read, the message is not filed
// as if they were signed out: the page asks for it again, text kept.
func TestTheFeedbackFormWhenSignInIsUnavailable(t *testing.T) {
	t.Parallel()
	f := webFeedbackSite(t, func(s accounts.Store) accounts.Store { return webAccountsDown{s} })
	resp, body := f.send(t, f.s.origin, "keep me", true)
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, "Your sign-in could not be checked just now") || !strings.Contains(body, ">\nkeep me</textarea>") {
		t.Fatalf("%d\n%s", resp.StatusCode, body)
	}
	if files := notesIn(t, f.dir); len(files) != 0 {
		t.Fatalf("filed %v", files)
	}
	// Signed out, nothing needs the account store.
	if resp, _ := f.send(t, f.s.origin, "anonymous", false); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("signed out: %d", resp.StatusCode)
	}
}

// On a host other than the sign-in origin's, the page sends the browser
// to the origin's, where its form can be sent from.
func TestTheFeedbackPageOnAnotherHost(t *testing.T) {
	f := webFeedbackSite(t, nil)
	r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, f.ts.URL+"/feedback", nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Host = "other.example"
	resp, _ := f.do(t, r)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != f.s.origin+"/feedback" {
		t.Fatalf("%d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
}

// The site's own forms are sent from the sign-in origin if the server signs
// coaches in, else from the server's own address as the coach reached it.
func TestSiteOrigin(t *testing.T) {
	t.Parallel()
	r := httptest.NewRequest(http.MethodPost, "/v1/bots", nil)
	r.Host = "poker.local:8790"
	for _, c := range []struct {
		name    string
		s       server
		tls     bool
		forward string
		want    string
	}{
		{"origin", server{origin: "https://league.example"}, false, "", "https://league.example"},
		{"plain", server{}, false, "", "http://poker.local:8790"},
		{"TLS", server{}, true, "", "https://poker.local:8790"},
		{"behind Cloud Run", server{proxied: true}, false, "https", "https://poker.local:8790"},
		{"a forwarded proto not trusted", server{}, false, "https", "http://poker.local:8790"},
	} {
		r := r.Clone(r.Context())
		if c.tls {
			r.TLS = &tls.ConnectionState{}
		}
		if c.forward != "" {
			r.Header.Set("X-Forwarded-Proto", c.forward)
		}
		if got := c.s.siteOrigin(r); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}
