// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-bot-poker-league/botpoker/server/formbody"
)

// hurried is a ResponseWriter that notes the read deadline its handler asks
// for, and gives it hurry instead while slow is set.
type hurried struct {
	http.ResponseWriter
	asked *atomic.Int64 // the time asked for, in ns; -1 for none, taken back
	slow  *atomic.Bool
}

const hurry = 50 * time.Millisecond

func (h hurried) Unwrap() http.ResponseWriter { return h.ResponseWriter }
func (h hurried) SetReadDeadline(at time.Time) error {
	c := http.NewResponseController(h.ResponseWriter)
	if at.IsZero() {
		h.asked.Store(-1)
		return c.SetReadDeadline(at)
	}
	h.asked.Store(int64(time.Until(at)))
	if h.slow.Load() {
		at = time.Now().Add(hurry)
	}
	return c.SetReadDeadline(at)
}

// trickle is a body whose sender stops after its first bytes, until it is
// closed; a server that waits for the rest sees it break off after 5 seconds.
type trickle struct {
	first io.Reader
	end   chan struct{}
	once  sync.Once
}

func (t *trickle) Close() error { t.once.Do(func() { close(t.end) }); return nil }
func (t *trickle) Read(p []byte) (int, error) {
	if n, err := t.first.Read(p); err == nil {
		return n, nil
	}
	select {
	case <-t.end:
	case <-time.After(5 * time.Second):
	}
	return 0, io.ErrUnexpectedEOF
}

// Every small form that needs no sign-in has formbody.Time for its body, over
// HTTP/1 and HTTP/2: a slower one is answered, and its place is free. One
// that arrives has no deadline left, and an upload never has one.
func TestSlowForms(t *testing.T) {
	t.Parallel()
	l := startWebLeague(t)
	var asked atomic.Int64
	var slow atomic.Bool
	var held atomic.Int32
	routes := l.s.routes()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hs := httpServer("", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		held.Add(1)
		defer held.Add(-1)
		r.Host = strings.TrimPrefix(l.url, "http://") // where the forms are sent from
		routes.ServeHTTP(hurried{w, &asked, &slow}, r)
	}))
	go hs.Serve(ln)
	t.Cleanup(func() { hs.Close() })
	at := "http://" + ln.Addr().String()

	const form, js = "application/x-www-form-urlencoded", "application/json"
	for _, proto := range []string{"HTTP/1", "HTTP/2"} {
		var p http.Protocols
		p.SetHTTP1(proto == "HTTP/1")
		p.SetUnencryptedHTTP2(proto == "HTTP/2")
		tr := &http.Transport{Protocols: &p}
		t.Cleanup(tr.CloseIdleConnections)
		c := &http.Client{Transport: tr, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		send := func(path, origin, ctype, tok string, body io.Reader, size int64) (int, string) {
			t.Helper()
			r, err := http.NewRequest(http.MethodPost, at+path, body)
			if err != nil {
				t.Fatal(err)
			}
			r.ContentLength = size
			r.Header.Set("Content-Type", ctype)
			if origin != "" {
				r.Header.Set("Origin", origin)
			}
			if tok != "" {
				r.Header.Set("Authorization", "Bearer "+tok)
			}
			resp, err := c.Do(r)
			if err != nil {
				t.Fatalf("%s %s: %v", proto, path, err)
			}
			defer resp.Body.Close()
			raw, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("%s %s: the answer: %v", proto, path, err)
			}
			return resp.StatusCode, string(raw)
		}
		free := func(what string) {
			t.Helper()
			for end := time.Now().Add(5 * time.Second); held.Load() != 0; time.Sleep(5 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatalf("%s %s: its place isn't free", proto, what)
				}
			}
		}
		slow.Store(true)
		for _, f := range []struct{ path, origin, ctype, says string }{
			{"/v1/login", "", js, "took longer than 30 seconds"},
			{"/v1/feedback", "", js, "took longer than 30 seconds"},
			{"/feedback", l.url, form, "The form could not be read."},
			{"/feedback", "http://evil.example", form, "The form could not be read."},
			{"/login/github", l.url, form, "Invalid sign-in form"},
			{"/login/name", l.url, form, "Invalid sign-in form"},
			{"/signin/github", l.url, form, "Invalid sign-in form"},
			{"/signin/github", "http://evil.example", form, "Invalid sign-in form"},
			{"/signin/name", l.url, form, "Invalid sign-in form"},
			{"/signout", l.url, form, "Invalid sign-in form"},
		} {
			for _, size := range []int64{2000, -1} { // told beforehand, and not
				asked.Store(0)
				sent := &trickle{first: strings.NewReader("a"), end: make(chan struct{})}
				code, body := send(f.path, f.origin, f.ctype, "", sent, size)
				if code != http.StatusRequestTimeout || !strings.Contains(body, f.says) {
					t.Errorf("%s %s of size %d, slow: %d %s", proto, f.path, size, code, body)
				}
				if d := time.Duration(asked.Load()); d < formbody.Time-5*time.Second || d > formbody.Time {
					t.Errorf("%s %s: %v to arrive, want %v", proto, f.path, d, formbody.Time)
				}
				free(f.path)
			}
		}

		// Whole, and over its limit: answered as ever.
		slow.Store(false)
		for _, f := range []struct {
			path, origin, ctype, body string
			want                      int
			left                      bool // the deadline stands
		}{
			{"/signin/github", l.url, form, "", http.StatusSeeOther, false},
			{"/signin/github", l.url, form, "a=" + strings.Repeat("b", 3000), http.StatusBadRequest, false},
			{"/v1/login", "", js, "{}", http.StatusBadRequest, false},
			{"/v1/login", "", js, `{"label":"` + strings.Repeat("b", 5000), http.StatusRequestEntityTooLarge, false},
			{"/v1/feedback", "", js, `{"text":"` + strings.Repeat("b", 100_000), http.StatusRequestEntityTooLarge, true},
		} {
			code, body := send(f.path, f.origin, f.ctype, "", strings.NewReader(f.body), int64(len(f.body)))
			if code != f.want || (asked.Load() == -1) == f.left {
				t.Errorf("%s %s with %d bytes: %d, want %d (deadline %d): %s", proto, f.path, len(f.body), code, f.want, asked.Load(), body)
			}
		}

		// An upload that stops for longer than a form may take goes on.
		slow.Store(true)
		asked.Store(0)
		wasm := wasmOf("slow " + proto)
		fp := fpOf(t, wasm, nil)
		pr, pw := io.Pipe()
		head := "--b\r\nContent-Disposition: form-data; name=\"meta\"\r\n\r\n" + `{"name":"slow","version":"1.0.0","coach":"ann","fingerprint":"` + fp + `"}` + "\r\n--b\r\nContent-Disposition: form-data; name=\"wasm\"\r\n\r\n"
		go func() {
			io.WriteString(pw, head)
			time.Sleep(2 * hurry)
			pw.Write(wasm)
			io.WriteString(pw, "\r\n--b--\r\n")
			pw.Close()
		}()
		if code, body := send("/v1/bots", "", "multipart/form-data; boundary=b", testToken, pr, -1); code != http.StatusCreated || asked.Load() != 0 {
			t.Errorf("%s: a slow upload: %d %s (deadline %d)", proto, code, body, asked.Load())
		}
	}
}
