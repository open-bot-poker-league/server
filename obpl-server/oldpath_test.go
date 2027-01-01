// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-bot-poker-league/botpoker/server/site"
	"github.com/open-bot-poker-league/botpoker/server/treetest"
)

// League results come only as a session's tables: no code outside the
// tests names the route results came by before, or its client and store
// halves.
func TestNoOldResultPath(t *testing.T) {
	t.Parallel()
	eachSource(t, func(f, text string) {
		for _, old := range []string{"/v1/results", "PostResults", "PutResult"} {
			if strings.Contains(text, old) {
				t.Errorf("%s names %s: league results come as a session's tables", f, old)
			}
		}
	})
}

// eachSource calls visit with every Go file of the source that isn't a test.
func eachSource(t *testing.T, visit func(f, text string)) {
	t.Helper()
	tree := treetest.Here(t)
	if err := tree.Walk(func(f string, _ fs.DirEntry) error {
		if !strings.HasSuffix(f, ".go") || strings.HasSuffix(f, "_test.go") {
			return nil
		}
		raw, err := os.ReadFile(tree.Path(f))
		if err != nil {
			return err
		}
		visit(f, string(raw))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// The route results came by before is not there: the server's router
// answers a POST to it, 404 Not Found, or with a site 405 Method Not
// Allowed (the site takes only GET), before any handler runs. A botpoker
// from before sessions stops at it with its upload kept on disk.
func TestTheOldResultRouteIsGone(t *testing.T) {
	t.Parallel()
	url, _, s := startWith(t, "")
	post := func(base string) (int, http.Header, string) {
		req, err := http.NewRequest(http.MethodPost, base+"/v1/results", strings.NewReader(`{"challenger":"x"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+testToken)
		req.Header.Set("User-Agent", "botpoker/0.1.0")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header, string(body)
	}
	if code, _, body := post(url); code != http.StatusNotFound || strings.Contains(body, `"error"`) {
		t.Fatalf("without a site: %d %s", code, body)
	}
	tree := t.TempDir()
	if err := os.MkdirAll(filepath.Join(tree, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, "docs", "overview.md"), []byte("# Open Bot Poker League\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var err error
	if s.site, err = site.New(tree); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	t.Cleanup(ts.Close)
	if code, h, body := post(ts.URL); code != http.StatusMethodNotAllowed || !strings.Contains(h.Get("Allow"), "GET") || strings.Contains(body, `"error"`) {
		t.Fatalf("with a site: %d %v %s", code, h, body)
	}
}
