// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/open-bot-poker-league/botpoker/internal/version"
	sdkpkg "github.com/open-bot-poker-league/botpoker/sdk"
)

// request sends method to url as ua with the test coach's token and
// gives back the answer's status, headers and body.
func request(t *testing.T, method, url, ua string, body []byte) (int, http.Header, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	if ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(raw)
}

// Every /v1 answer, a refusal too, names the current botpoker (the one
// the server was built with until it is told another) and the minimum,
// when it has one (none until it is told one).
func TestEveryAnswerNamesTheBotpokerVersions(t *testing.T) {
	t.Parallel()
	url, _, s := startWith(t, "")
	for _, path := range []string{"/v1/pool", "/v1/me", "/v1/bots/" + strings.Repeat("0", 64) + "/wasm"} {
		_, h, _ := request(t, http.MethodGet, url+path, "", nil)
		if h.Get(version.HeaderCurrent) != sdkpkg.Version || h.Values(version.HeaderMinimum) != nil {
			t.Fatalf("%s: %v", path, h)
		}
	}
	if err := s.setVersions("9.1.0", "9.0.0"); err != nil {
		t.Fatal(err)
	}
	if _, h, _ := request(t, http.MethodGet, url+"/v1/pool", "", nil); h.Get(version.HeaderCurrent) != "9.1.0" || h.Get(version.HeaderMinimum) != "9.0.0" {
		t.Fatalf("after setVersions: %v", h)
	}
}

func TestSetVersionsRefusesWhatIsNotAVersion(t *testing.T) {
	t.Parallel()
	var s server
	for _, c := range [][2]string{{"1.2", ""}, {"", "v1.0.0"}, {"1.0.0", "2.0.0"}} {
		if err := s.setVersions(c[0], c[1]); err == nil {
			t.Errorf("setVersions(%q, %q) took them", c[0], c[1])
		}
	}
	if err := s.setVersions("", ""); err != nil {
		t.Fatal(err)
	}
	if cur, min := s.versions(); cur != sdkpkg.Version || min != "" {
		t.Fatalf("defaults %s %q", cur, min)
	}
}

// Unset, the minimum is none: a server built with a newer botpoker takes
// publishes and league tables from an older one, and tells it it is behind.
func TestAnUnsetMinimumRefusesNoOne(t *testing.T) {
	t.Parallel()
	url, _, s := startWith(t, "")
	if err := s.setVersions("", ""); err != nil {
		t.Fatal(err)
	}
	old := "botpoker/0.0.1"
	wasm := wasmOf("perch")
	code, ans := postAs(t, url, testToken, old, metaPart("perch", fpOf(t, wasm, nil)), part{"wasm", bytes.NewReader(wasm)})
	if code != http.StatusCreated {
		t.Fatalf("a publish from %s: %d %v", old, code, ans)
	}
	code, h, body := request(t, http.MethodPost, url+"/v1/sessions", old, []byte("{}"))
	if code == http.StatusUpgradeRequired || h.Get(version.HeaderCurrent) != sdkpkg.Version || h.Values(version.HeaderMinimum) != nil {
		t.Fatalf("a session from %s: %d %v %s", old, code, h, body)
	}
}

// A botpoker older than the minimum is refused a publish and the league session routes,
// with 426 and how to update, before anything is read; it can still read
// the pool. A request naming no botpoker version is let through.
func TestABotpokerBelowTheMinimumCannotUpload(t *testing.T) {
	t.Parallel()
	url, _, s := startWith(t, "")
	if err := s.setVersions("9.0.0", "9.0.0"); err != nil {
		t.Fatal(err)
	}
	old := "botpoker/" + sdkpkg.Version
	wasm := wasmOf("perch")
	for _, c := range []struct {
		name   string
		status func() (int, string)
	}{
		{"publish", func() (int, string) {
			code, ans := postAs(t, url, testToken, old, metaPart("perch", fpOf(t, wasm, nil)), part{"wasm", bytes.NewReader(wasm)})
			return code, fmt.Sprint(ans["error"])
		}},
		{"a session", func() (int, string) {
			code, _, body := request(t, http.MethodPost, url+"/v1/sessions", old, []byte("{}"))
			return code, body
		}},
		{"a table", func() (int, string) {
			code, _, body := request(t, http.MethodPost, url+"/v1/sessions/x/tables/1", old, []byte("{}"))
			return code, body
		}},
		{"an abandon", func() (int, string) {
			code, _, body := request(t, http.MethodPost, url+"/v1/sessions/x/abandon", old, nil)
			return code, body
		}},
	} {
		code, msg := c.status()
		if code != http.StatusUpgradeRequired || !strings.Contains(msg, "botpoker "+sdkpkg.Version+" is older than 9.0.0") ||
			!strings.Contains(msg, "get the SDK again from https://github.com/open-bot-poker-league/botpoker and build") {
			t.Errorf("%s: %d %s", c.name, code, msg)
		}
	}
	if code, _, body := request(t, http.MethodGet, url+"/v1/pool", old, nil); code != http.StatusOK {
		t.Fatalf("the pool for an old botpoker: %d %s", code, body)
	}
	if code, ans := postAs(t, url, testToken, "", metaPart("perch", fpOf(t, wasm, nil)), part{"wasm", bytes.NewReader(wasm)}); code != http.StatusCreated {
		t.Fatalf("a publish naming no botpoker: %d %v", code, ans)
	}
	if code, ans := postAs(t, url, testToken, "botpoker/9.0.0", metaPart("bass", fpOf(t, wasmOf("bass"), nil)), part{"wasm", bytes.NewReader(wasmOf("bass"))}); code != http.StatusCreated {
		t.Fatalf("a publish from the minimum: %d %v", code, ans)
	}
}
