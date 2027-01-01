// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/open-bot-poker-league/botpoker/internal/testfs"
	"github.com/open-bot-poker-league/botpoker/server/treetest"
)

const module = "github.com/open-bot-poker-league/botpoker"

// serverDir is the folder under the server's licence, with all that is in it.
// Everything else published is under the SDK's, as LICENSING.md says.
const serverDir = "server"

// serverRepo is where serverDir is published, as a repository of its own.
const serverRepo = "https://github.com/open-bot-poker-league/server"

// inServer is whether p, a path from the module's root, is serverDir or in it.
func inServer(p string) bool { return p == serverDir || strings.HasPrefix(p, serverDir+"/") }

// An importing is a file, as a path from the module's root, and one of the
// module's packages it imports, as its folder.
type importing struct{ file, dir string }

// importsIn reads every Go file in tree: tests, testdata and those built for
// other systems too, which go list would leave out. A symbolic link is an
// error: Go would build server code through one under a name outside
// serverDir.
func importsIn(tree treetest.Tree) (all []importing, err error) {
	err = tree.Walk(func(rel string, d fs.DirEntry) error {
		if d.Type()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%s is a symbolic link, which would hide what it leads to from this test: put the files themselves there", rel)
		}
		if !strings.HasSuffix(rel, ".go") {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), tree.Path(rel), nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, x := range f.Imports {
			name, err := strconv.Unquote(x.Path.Value)
			if err != nil {
				return err
			}
			if dir, ok := strings.CutPrefix(name, module+"/"); ok {
				all = append(all, importing{rel, dir})
			}
		}
		return nil
	})
	return all, err
}

// crossings are the imports that bring server code into a file outside
// serverDir. As no such file may have one, none gets there through
// another package either.
func crossings(all []importing) (bad []string) {
	for _, x := range all {
		if !inServer(x.file) && inServer(x.dir) {
			bad = append(bad, x.file+" imports "+x.dir)
		}
	}
	return bad
}

// The SDK, botpoker and the Starter Bots are under a licence of their own, so
// they can't be built from code under the server's.
func TestNoServerCodeInTheSDK(t *testing.T) {
	t.Parallel()
	all, err := importsIn(treetest.Here(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range crossings(all) {
		t.Errorf("%s, which is under the server's licence", x)
	}

	// The other way round: what the server is built from and nothing else
	// uses belongs in serverDir, so new server code isn't given away unseen.
	used, elsewhere := map[string]bool{}, map[string]bool{}
	for _, p := range packages(t, ".") {
		if dir, ok := strings.CutPrefix(p, module+"/"); ok {
			used[dir] = true
		}
	}
	for _, x := range all {
		if !inServer(x.file) && !strings.HasSuffix(x.file, "_test.go") {
			elsewhere[x.dir] = true
		}
	}
	for dir := range used {
		if !inServer(dir) && !elsewhere[dir] {
			t.Errorf("only the server uses %s: put it in server/, or say here why it is under the SDK's licence", dir)
		}
	}
}

// crossings sees an import in a test, in a file for another
// system, in testdata and through a package of its own, and none where it's
// allowed.
func TestCrossingsAreSeen(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for file, imports := range map[string]string{
		"cmd/botpoker/main.go":            "internal/play",
		"server/obpl-server/main.go":      "server/accounts",
		"server/accounts/a.go":            "server/gcpauth",
		"serverx/a.go":                    "internal/limits",
		"internal/arena/a_plan9.go":       "server/store",
		"internal/play/a_test.go":         "server/accounts/firestoretest",
		"internal/play/play.go":           "internal/run",
		"internal/run/run.go":             "server/boards",
		"private" + "/tool/main.go":       "server/store", // not published
		"sdk/bot.go":                      "serverx",
		"sdk/testdata/bot/main.go":        "server/site",
		"server/store/gcstest/gcstest.go": "server/store",
	} {
		p := filepath.Join(root, filepath.FromSlash(file))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, fmt.Appendf(nil, "package p\n\nimport _ %q\n", module+"/"+imports), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	all, err := importsIn(treetest.Tree{Botpoker: root, Server: filepath.Join(root, "server")})
	if err != nil {
		t.Fatal(err)
	}
	got := crossings(all)
	slices.Sort(got)
	want := []string{
		"internal/arena/a_plan9.go imports server/store",
		"internal/play/a_test.go imports server/accounts/firestoretest",
		"internal/run/run.go imports server/boards",
		"sdk/testdata/bot/main.go imports server/site",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// A symbolic link in what is published is refused, whatever it leads to; one
// in a folder that isn't published is not.
func TestSymlinksAreRefused(t *testing.T) {
	t.Parallel()
	for link, refused := range map[string]bool{
		"internal/alias":     true, // to a folder
		"sdk/alias.go":       true, // to a file
		"docs/alias.md":      true, // to nothing
		"private" + "/alias": false,
		".git/alias":         false,
	} {
		t.Run(link, func(t *testing.T) {
			root := t.TempDir()
			for _, dir := range []string{"internal", "server/store", "sdk", "docs", "private", ".git"} {
				if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(dir)), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(root, "server", "store", "store.go"), []byte("package store\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			to := map[string]string{"sdk/alias.go": "../server/store/store.go", "docs/alias.md": "nowhere.md"}[link]
			if to == "" {
				to = "../server/store"
			}
			testfs.Symlink(t, filepath.FromSlash(to), filepath.Join(root, filepath.FromSlash(link)))
			_, err := importsIn(treetest.Tree{Botpoker: root, Server: filepath.Join(root, "server")})
			if got := err != nil && strings.Contains(err.Error(), link+" is a symbolic link"); got != refused || err != nil && !refused {
				t.Errorf("importsIn: %v; refused should be %v", err, refused)
			}
		})
	}
}
