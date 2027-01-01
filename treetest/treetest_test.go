// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package treetest

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// The tree looks the same whether the server's folder is in botpoker's or
// beside it, and nothing around them is in it.
func TestWalk(t *testing.T) {
	t.Parallel()
	want := []string{"README.md", "sdk/server/a.go", "server/LICENSE", "server/private" + "/a.go", "server/site/site.go"}
	for name, server := range map[string]string{"in one": "botpoker/server", "side by side": "server"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			for _, f := range []string{
				"other/main.go", "botpoker/README.md", "botpoker/sdk/server/a.go", "botpoker/private" + "/a.go", "botpoker/.git/x.go",
				server + "/LICENSE", server + "/site/site.go", server + "/private" + "/a.go", server + "/.git/x.go",
			} {
				p := filepath.Join(root, filepath.FromSlash(f))
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			tree := Tree{filepath.Join(root, "botpoker"), filepath.Join(root, filepath.FromSlash(server))}
			var got []string
			if err := tree.Walk(func(f string, _ fs.DirEntry) error {
				if _, err := os.Stat(tree.Path(f)); err != nil {
					t.Error(err)
				}
				got = append(got, f)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, want) {
				t.Errorf("got %q, want %q", got, want)
			}
		})
	}
}

// Here finds this package's own source, and botpoker's.
func TestHere(t *testing.T) {
	t.Parallel()
	tree := Here(t)
	for _, f := range []string{"go.mod", "docs/overview.md", "server/LICENSE", "server/treetest/treetest_test.go"} {
		if _, err := os.Stat(tree.Path(f)); err != nil {
			t.Error(err)
		}
	}
}
