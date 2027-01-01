// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

// Package treetest finds the source for tests that read it. The server's
// source is published apart from botpoker's, and worked on together with it
// in one tree, in the folder server. A Tree looks like that one tree in both.
package treetest

import (
	"io/fs"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const module = "github.com/open-bot-poker-league/botpoker"

// A Tree is botpoker's folder and the server's. Paths in it are slash-separated:
// the server's files are under server/, and all others are botpoker's.
type Tree struct{ Botpoker, Server string }

// Here is the source that the running test is built from: where Go finds it,
// not where the test's own folder happens to lie.
func Here(t testing.TB) Tree {
	t.Helper()
	cmd := exec.Command("go", "list", "-f", "{{.Dir}}", module+"/internal/config", module+"/server/treetest")
	out, err := cmd.Output()
	if err != nil {
		if e, ok := err.(*exec.ExitError); ok {
			out = e.Stderr
		}
		t.Fatalf("go list: %v\n%s", err, out)
	}
	dirs := strings.Split(strings.ReplaceAll(strings.TrimSpace(string(out)), "\r\n", "\n"), "\n")
	if len(dirs) != 2 {
		t.Fatalf("go list: %q", dirs)
	}
	return Tree{filepath.Dir(filepath.Dir(dirs[0])), filepath.Dir(dirs[1])}
}

// Path is where file f of the tree is on this computer.
func (tr Tree) Path(f string) string {
	if f == "server" {
		return tr.Server
	}
	if rest, ok := strings.CutPrefix(f, "server/"); ok {
		return filepath.Join(tr.Server, filepath.FromSlash(rest))
	}
	return filepath.Join(tr.Botpoker, filepath.FromSlash(f))
}

// Walk calls visit for everything in the tree that isn't a folder, with its
// path in the tree. It passes by the repositories' own files and the folder
// private, which isn't published.
func (tr Tree) Walk(visit func(f string, d fs.DirEntry) error) error {
	for _, x := range []struct {
		dir, prefix string
		skip        []string
	}{
		{tr.Botpoker, "", []string{"private", "server"}},
		{tr.Server, "server/", nil},
	} {
		if err := filepath.WalkDir(x.dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(x.dir, p)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			if !d.IsDir() {
				return visit(x.prefix+rel, d)
			}
			if d.Name() == ".git" {
				return fs.SkipDir
			}
			for _, s := range x.skip {
				if rel == s {
					return fs.SkipDir
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}
