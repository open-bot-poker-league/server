// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/client"
)

// keepTo keeps s to list.
func keepTo(t *testing.T, s *server, list string) {
	t.Helper()
	if err := s.setAllowed(list, true); err != nil {
		t.Fatal(err)
	}
}

// Who gets in: behind Cloud Run's front end the last address in
// X-Forwarded-For decides, whatever the sender wrote before it; elsewhere the
// connection's address, whatever the header says.
func TestOnlyAllowedSendersGetIn(t *testing.T) {
	t.Parallel()
	const list = "203.0.113.7, 198.51.100.0/24\n2001:db8:1:2::/64 2001:db8:9::1 ::ffff:192.0.2.77"
	for _, c := range []struct {
		proxied bool
		remote  string
		xff     []string
		in      bool
	}{
		{true, "", []string{"203.0.113.7"}, true},
		{true, "", []string{"192.0.2.1, 203.0.113.7"}, true},
		{true, "", []string{"192.0.2.1, 192.0.2.2, 203.0.113.7"}, true},
		{true, "", []string{"::ffff:203.0.113.7"}, true},
		{true, "", []string{"198.51.100.200"}, true},
		{true, "", []string{"2001:db8:1:2:aaaa::1"}, true},
		{true, "", []string{"2001:db8:9::1"}, true},
		{true, "", []string{"192.0.2.77"}, true},
		{true, "", []string{"203.0.113.8"}, false},
		{true, "", []string{"198.51.101.1"}, false},
		{true, "", []string{"2001:db8:1:3::1"}, false},
		{true, "", []string{"2001:db8:9::2"}, false}, // in the /64 of one on the list
		// What the sender wrote, then the front end's own entry.
		{true, "", []string{"203.0.113.7, 192.0.2.1"}, false},
		{true, "", []string{"203.0.113.7", "192.0.2.1"}, false},
		{true, "", []string{"203.0.113.7,203.0.113.7,192.0.2.1"}, false},
		{true, "", []string{"203.0.113.7, not-an-address"}, false},
		{true, "", []string{"203.0.113.7,"}, false},
		{true, "203.0.113.7:4321", nil, false}, // the connection is the front end's
		{true, "203.0.113.7:4321", []string{"192.0.2.1"}, false},
		{false, "203.0.113.7:4321", []string{"192.0.2.1"}, true},
		{false, "[2001:db8:1:2::5]:4321", nil, true},
		{false, "192.0.2.1:4321", []string{"203.0.113.7"}, false},
		{false, "@", []string{"203.0.113.7"}, false},
	} {
		s := &server{proxied: c.proxied}
		keepTo(t, s, list)
		r := httptest.NewRequest(http.MethodGet, "/v1/pool", nil)
		if c.remote != "" {
			r.RemoteAddr = c.remote
		}
		r.Header["X-Forwarded-For"] = c.xff
		for _, h := range []string{"X-Real-Ip", "Forwarded", "X-Client-Ip", "True-Client-Ip"} {
			r.Header.Set(h, "203.0.113.7") // nobody reads these
		}
		in := false
		w := httptest.NewRecorder()
		s.onlyAllowed(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { in = true })).ServeHTTP(w, r)
		if in != c.in || !in && w.Code != http.StatusForbidden {
			t.Errorf("proxied %v, remote %q, X-Forwarded-For %q: in %v with %d, want in %v", c.proxied, r.RemoteAddr, c.xff, in, w.Code, c.in)
		}
	}
}

// Unset, the server is open to all. Set, a list that names nobody or has an
// entry nobody could match is refused by that entry's name, and changes nothing.
func TestTheListOfAddresses(t *testing.T) {
	t.Parallel()
	s := &server{}
	if err := s.setAllowed("", false); err != nil || s.allowed != nil {
		t.Errorf("unset: %v, %v", err, s.allowed)
	}
	for list, names := range map[string]string{
		"":                                 "names no address",
		" ,\n":                             "names no address",
		"203.0.113.7, 203.0.113":           `"203.0.113"`,
		"203.0.113.7;192.0.2.1":            `"203.0.113.7;192.0.2.1"`,
		"203.0.113.0/33":                   `"203.0.113.0/33"`,
		"203.0.113.7:443":                  `"203.0.113.7:443"`,
		"[2001:db8::1]":                    `"[2001:db8::1]"`,
		"2001:db8::1%eth0":                 `"2001:db8::1%eth0"`,
		"home.example":                     `"home.example"`,
		"*":                                `"*"`,
		"203.0.113.7/24":                   "203.0.113.0/24",
		"2001:db8:1:2::5/64":               "2001:db8:1:2::/64",
		"192.0.2.1 ::ffff:203.0.113.0/120": `"::ffff:203.0.113.0/120"`,
	} {
		if err := s.setAllowed(list, true); err == nil || !strings.Contains(err.Error(), names) || !strings.Contains(err.Error(), allowedEnv) || s.allowed != nil {
			t.Errorf("%q: %v (%v), want an error with %s", list, err, s.allowed, names)
		}
	}
}

// The process reads the setting: with a bad list it ends before it serves.
func TestABadListOfAddressesDoesNotStart(t *testing.T) {
	t.Parallel()
	for _, c := range [][2]string{{"", "names no address"}, {"203.0.113.7,nonsense", "nonsense"}} {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^$")
		cmd.Env = append(os.Environ(), "OBPL_TEST_MAIN=--dir "+t.TempDir()+" --addr 127.0.0.1:0", allowedEnv+"="+c[0])
		cmd.WaitDelay = time.Second
		timer := time.AfterFunc(20*time.Second, func() { cmd.Process.Kill() })
		out, err := cmd.CombinedOutput()
		timer.Stop()
		if err == nil || !strings.Contains(string(out), c[1]) || !strings.Contains(string(out), `"severity":"ERROR"`) || strings.Contains(string(out), "serving") {
			t.Errorf("%q: %v: %s", c[0], err, out)
		}
	}
}

// "OPTIONS *", which net/http would answer before any handler, is behind the
// list too, in HTTP/1.1 and in h2c. Who gets past it, or a server without a
// list, has the mux's 400.
func TestTheListCoversOptionsStar(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, list string
		want       int
	}{
		{"no list", "", http.StatusBadRequest},
		{"listed", "203.0.113.7,127.0.0.1", http.StatusBadRequest},
		{"not listed", "203.0.113.7", http.StatusForbidden},
	} {
		s, err := open(t.TempDir(), "")
		if err != nil {
			t.Fatal(err)
		}
		if c.list != "" {
			keepTo(t, s, c.list)
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		hs := httpServer(ln.Addr().String(), s.routes())
		go hs.Serve(ln)
		t.Cleanup(func() { hs.Close() })
		for major := 1; major <= 2; major++ {
			var p http.Protocols
			p.SetHTTP1(major == 1)
			p.SetUnencryptedHTTP2(major == 2)
			hc := &http.Client{Transport: &http.Transport{Protocols: &p}, Timeout: 20 * time.Second}
			resp, err := hc.Do(&http.Request{Method: http.MethodOptions, URL: &url.URL{Scheme: "http", Host: ln.Addr().String(), Opaque: "*"}})
			if err != nil {
				t.Errorf("%s, HTTP/%d: %v", c.name, major, err)
				continue
			}
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			hc.CloseIdleConnections()
			told := strings.Contains(string(body), "your address, 127.0.0.1, is not on its list")
			if err != nil || resp.ProtoMajor != major || resp.StatusCode != c.want || told != (c.want == http.StatusForbidden) {
				t.Errorf("%s, HTTP/%d: %s %d %q %v", c.name, major, resp.Proto, resp.StatusCode, body, err)
			}
		}
	}
}

// The start says who the server is open to, also when the setting is missing or
// its name is mistyped.
func TestTheStartSaysWhoIsAllowed(t *testing.T) {
	t.Parallel()
	const every, only = "open to every sender (OBPL_ALLOWED_ADDRESSES is not set)", "open only to the senders in OBPL_ALLOWED_ADDRESSES (entries: 2)"
	for _, c := range [][3]string{
		{"OBPL_ALLOWED_ADRESSES=203.0.113.7", every, only},
		{allowedEnv + "=203.0.113.7,2001:db8:1:2::/64", only, every},
	} {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^$")
		cmd.Env = append(os.Environ(), "OBPL_TEST_MAIN=--dir "+t.TempDir()+" --addr 127.0.0.1:0", c[0])
		pipe, err := cmd.StderrPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		timer := time.AfterFunc(20*time.Second, func() { cmd.Process.Kill() })
		said, lines := "", bufio.NewScanner(pipe)
		for lines.Scan() {
			said += lines.Text() + "\n"
			if strings.Contains(lines.Text(), `"message":"serving `) {
				break
			}
		}
		timer.Stop()
		cmd.Process.Kill()
		cmd.Wait()
		if strings.Count(said, `"message":"`+c[1]+`"`) != 1 || strings.Contains(said, c[2]) || !strings.Contains(said, `"message":"serving `) {
			t.Errorf("%s: %s", c[0], said)
		}
	}
}

// Every route is behind the list: somebody else gets the same short answer
// everywhere, signed in or not, whether or not there is such a page.
func TestTheListCoversEveryRoute(t *testing.T) {
	t.Parallel()
	l := startWebLeague(t)
	l.s.proxied = true
	keepTo(t, l.s, "203.0.113.7")
	fp := l.fps["ann0"]
	id := strings.Repeat("0", 32)
	ask := func(from, method, path string) (int, string, http.Header) {
		r, err := http.NewRequestWithContext(t.Context(), method, l.url+path, strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("X-Forwarded-For", from)
		r.Header.Set("Authorization", "Bearer "+testToken)
		r.AddCookie(&http.Cookie{Name: "obpl_session", Value: l.cookies["ann"]})
		resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, string(raw), resp.Header
	}
	const told = "his server is not open to everybody, and your address, 192.0.2.1, is not on its list"
	for _, c := range []string{
		"POST /v1/bots", "GET /v1/pool", "GET /v1/boards", "GET /v1/bots/" + fp + "/wasm", "GET /v1/bots/" + fp + "/data.tar",
		"GET /v1/me", "GET /v1/my/bots", "POST /v1/my/bots/" + fp + "/retire", "DELETE /v1/tokens/current",
		"POST /v1/login", "GET /v1/login/WXYZ2345", "GET /v1/coach-names/Someone",
		"POST /v1/sessions", "GET /v1/sessions/current", "GET /v1/sessions/" + id, "POST /v1/sessions/" + id + "/tables/1", "POST /v1/sessions/" + id + "/abandon",
		"POST /v1/feedback", "GET /v1/nothing", "PUT /v1/pool",
		"GET /files/x", "GET /", "GET /style.css", "GET /obpl-sdk.tar.gz", "GET /docs/all.md", "GET /robots.txt", "GET /healthz", "GET /nothing", "GET /v1",
		"GET /boards/", "GET /coaches/" + id, "GET /sessions", "GET /sessions/" + id, "GET /bots", "GET /bots/" + fp, "GET /feedback", "POST /feedback",
		"GET /login", "GET /login/github/callback?code=x&state=y", "POST /login/github", "GET /login/name", "GET /login/form.css",
		"GET /invite/" + id, "GET /signin", "POST /signin/github", "GET /signin/name", "POST /signin/name", "POST /signout", "GET /signout",
		"GET //v1/pool", "OPTIONS /v1/pool",
	} {
		method, path, _ := strings.Cut(c, " ")
		want := fmt.Sprintf(notOpenPage, "T"+told)
		if strings.HasPrefix(path, "/v1/") {
			want = `{"error":"t` + told + `"}` + "\n"
		}
		status, body, h := ask("203.0.113.7, 192.0.2.1", method, path)
		if status != http.StatusForbidden || body != want || h.Get("Set-Cookie") != "" || h.Get("Cache-Control") != "no-store" {
			t.Errorf("%s from somebody else: %d %q %v", c, status, body, h)
		}
	}
	for _, path := range []string{"/", "/v1/pool", "/bots", "/signin", "/v1/me"} {
		if status, body, _ := ask("192.0.2.1, 203.0.113.7", http.MethodGet, path); status != http.StatusOK || strings.Contains(body, told) {
			t.Errorf("%s from the one on the list: %d %.200q", path, status, body)
		}
	}
}

// The log says that somebody was turned away, and why, but not from where.
func TestTheLogOfATurnedAwaySender(t *testing.T) {
	t.Parallel()
	_, _, s := startWith(t, "")
	s.proxied = true
	keepTo(t, s, "203.0.113.7")
	url, b := logged(t, s)
	for _, c := range [][3]string{
		{"/v1/pool", "203.0.113.7, 192.0.2.61", "a sender who is not on the list of addresses"},
		{"/sessions", "203.0.113.7, 192.0.2.61", "a sender who is not on the list of addresses"},
		{"/sessions", "203.0.113.7, 192.0.2.61:80", "a sender whose address can't be read"},
	} {
		r, _ := http.NewRequest(http.MethodGet, url+c[0], nil)
		r.Header.Set("X-Forwarded-For", c[1])
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		want := refused(http.StatusForbidden, c[2], "")
		delete(want, "route")
		b.one(t, c[0]+" from "+c[1], want)
	}
}

// To a botpoker with a session open, being turned away is no word of the
// league's: not that the session is over, unknown or another coach's, not that
// a table was refused, a bot is gone or the sign-in no longer counts.
func TestBeingTurnedAwaySaysNothingOfASession(t *testing.T) {
	t.Parallel()
	l := startLeague(t)
	c, err := client.New(l.url)
	if err != nil {
		t.Fatal(err)
	}
	c = c.WithToken(testToken)
	ctx := t.Context()
	key := strings.Repeat("ab", 32)
	status, sess, _ := l.start(t, "ann", "ann0", key)
	if status != http.StatusCreated {
		t.Fatalf("a session: %d", status)
	}
	keepTo(t, l.s, "203.0.113.7") // which this computer isn't
	for what, ask := range map[string]func() error{
		"the open session": func() error { _, _, err := c.CurrentSession(ctx); return err },
		"the session":      func() error { _, err := c.OwnSession(ctx, sess.ID); return err },
		"a start again":    func() error { _, err := c.StartSession(ctx, l.fps["ann0"], key); return err },
		"a table":          func() error { return c.UploadTable(ctx, sess.ID, 1, []byte("{}")) },
		"giving it up":     func() error { _, err := c.Abandon(ctx, sess.ID); return err },
		"the pool":         func() error { _, err := c.Pool(ctx); return err },
		"the coach":        func() error { _, err := c.Me(ctx); return err },
	} {
		err := ask()
		var no *client.Error
		if !errors.As(err, &no) || no.Status != http.StatusForbidden || !strings.Contains(no.Message, "your address, 127.0.0.1, is not on its list") {
			t.Errorf("%s: %v", what, err)
			continue
		}
		_, cools := client.CooldownOf(err)
		_, rests := client.RestingOf(err)
		_, open := client.OpenSessionOf(err)
		_, closed := client.ClosedSessionOf(err)
		if client.Refusal(err) != "" || errors.Is(err, client.ErrNoSession) || errors.Is(err, client.ErrNotYours) || client.NeedsSignIn(err) || client.Gone(err) || cools || rests || open || closed || no.RetryAfter != 0 {
			t.Errorf("%s: %v is taken for the league's word (%q)", what, err, client.Refusal(err))
		}
	}
	keepTo(t, l.s, "127.0.0.1")
	if code, body := l.do(t, "ann", http.MethodGet, "/v1/sessions/current", nil); code != http.StatusOK || !strings.Contains(string(body), sess.ID) {
		t.Errorf("back on the list: %d %.200s", code, body)
	}
}
