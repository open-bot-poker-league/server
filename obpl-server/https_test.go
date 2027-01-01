// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

// With an https address every kind of answer, from whichever part of the
// server, tells the browser to come back only by https; with an http one none
// does.
func TestEveryAnswerKeepsBrowsersOnHTTPS(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		origin, cookie string
		want           []string
	}{
		{"https://league.example", "__Host-obpl_session", []string{"max-age=86400"}},
		{"http://127.0.0.1:8080", "obpl_session", nil},
	} {
		l := startWebLeague(t)
		if err := l.s.signIns(c.origin); err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		hs := httpServer(ln.Addr().String(), l.s.routes())
		go hs.Serve(ln)
		t.Cleanup(func() { hs.Close() })
		_, host, _ := strings.Cut(c.origin, "://")
		file, modified := "/v1/bots/"+publishForCoach(t, l.s, l.url, "River")+"/wasm", ""
		check := func(what string, status int) {
			t.Helper()
			method, path, _ := strings.Cut(what, " ")
			for major := 1; major <= 2; major++ {
				u := &url.URL{Scheme: "http", Host: ln.Addr().String(), Path: path}
				if path == "*" {
					u.Path, u.Opaque = "", path
				}
				r := (&http.Request{Method: method, URL: u, Host: host, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}"))}).WithContext(t.Context())
				r.Header.Set("Authorization", "Bearer "+testToken)
				r.AddCookie(&http.Cookie{Name: c.cookie, Value: l.cookies["ann"]})
				if status == http.StatusNotModified {
					r.Header.Set("If-Modified-Since", modified)
				}
				var p http.Protocols
				p.SetHTTP1(major == 1)
				p.SetUnencryptedHTTP2(major == 2)
				tr := &http.Transport{Protocols: &p}
				hc := &http.Client{Transport: tr, Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
				resp, err := hc.Do(r)
				if err != nil {
					t.Errorf("%s: %s, HTTP/%d: %v", c.origin, what, major, err)
					continue
				}
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				tr.CloseIdleConnections()
				if got := resp.Header.Values("Strict-Transport-Security"); resp.StatusCode != status || !slices.Equal(got, c.want) {
					t.Errorf("%s: %s, HTTP/%d: status %d, %q; want %d, %q", c.origin, what, major, resp.StatusCode, got, status, c.want)
				}
				if m := resp.Header.Get("Last-Modified"); m != "" {
					modified = m
				}
			}
		}
		for _, a := range []struct {
			what   string
			status int
		}{
			{"GET /", 200},
			{"HEAD /", 200},
			{"GET /boards/", 200},
			{"GET /bots", 200},
			{"GET /signin/name", 400},
			{"GET /style.css", 200},
			{"GET /style.css", 304},
			{"GET /login/form.css", 200},
			{"GET /v1/pool", 200},
			{"GET /v1/me", 200},
			{"GET " + file, 200},
			{"GET /v1/bots/" + l.fps["ann0"] + "/wasm", 500}, // its files are missing
			{"GET /obpl-sdk.tar.gz", 302},
			{"GET //v1/pool", 307},
			{"GET /invite/" + strings.Repeat("0", 32), 303},
			{"POST /v1/login", 400},
			{"GET /v1/sessions/current", 404},
			{"GET /v1/nothing", 404},
			{"GET /nothing", 404},
			{"PUT /v1/pool", 405},
			{"OPTIONS *", 400},
		} {
			check(a.what, a.status)
		}
		keepTo(t, l.s, "203.0.113.7")
		for _, what := range []string{"GET /", "GET /v1/pool", "OPTIONS *"} {
			check(what, 403)
		}
	}
}
