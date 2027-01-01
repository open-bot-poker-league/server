// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"bytes"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/open-bot-poker-league/botpoker/server/treetest"
)

// LICENSING.md names the server's repository. The server's folder, which is all
// of that repository, holds the AGPL's text, each
// source file in it opens with the notice ADDITIONAL-TERMS.md asks for,
// and no file outside it has that notice.
func TestLicenceNotices(t *testing.T) {
	t.Parallel()
	tree := treetest.Here(t)
	read := func(f string) string {
		b, err := os.ReadFile(tree.Path(f))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if !strings.Contains(read("LICENSING.md"), "The server is everything in [its own repo]("+serverRepo+")") {
		t.Errorf("LICENSING.md doesn't say that the server is everything in %s", serverRepo)
	}
	if !strings.Contains(read(serverDir+"/LICENSE"), "GNU AFFERO GENERAL PUBLIC LICENSE") {
		t.Errorf("%s/LICENSE isn't the AGPL", serverDir)
	}

	_, notice, ok := strings.Cut(read(serverDir+"/ADDITIONAL-TERMS.md"), "```text\n")
	notice, _, closed := strings.Cut(notice, "```")
	lines := strings.Split(strings.TrimSpace(strings.ReplaceAll(notice, "// ", "")), "\n")
	if !ok || !closed || len(lines) != 3 {
		t.Fatalf("ADDITIONAL-TERMS.md's notice: %q", lines)
	}
	seen := 0
	err := tree.Walk(func(rel string, _ fs.DirEntry) error {
		if !slices.Contains([]string{".go", ".js", ".css", ".html"}, path.Ext(rel)) && path.Base(rel) != "Dockerfile" {
			return nil
		}
		text := read(rel)
		top := strings.Join(strings.SplitN(text, "\n", 5)[:min(4, strings.Count(text, "\n"))], "\n")
		has := 0
		for _, l := range lines {
			if strings.Contains(top, l) {
				has++
			}
		}
		if server := inServer(rel); server && has != len(lines) {
			t.Errorf("%s doesn't open with the notice", rel)
		} else if !server && has > 0 {
			t.Errorf("%s has the server's notice", rel)
		} else if server {
			seen++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if seen < 100 {
		t.Errorf("only %d source files seen", seen)
	}
}

// THIRD-PARTY.md lists the modules the server program is built from, at their
// versions, and Go; and the notices beside it are those botpoker ships.
func TestThirdPartyNotices(t *testing.T) {
	t.Parallel()
	tree := treetest.Here(t)
	page, err := os.ReadFile(tree.Path("server/THIRD-PARTY.md"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "list", "-deps", "-f", "{{with .Module}}{{if .Main}}| 0 | {{.GoVersion}} |{{else}}| `{{.Path}}` | {{.Version}} |{{end}}{{end}}", ".")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, row := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		row = strings.TrimSpace(row)
		if v, ok := strings.CutPrefix(row, "| 0 |"); ok {
			row = "| Go's runtime and standard library, with the `golang.org/x` packages inside it |" + v
		}
		// botpoker's own packages: another module where the server's source
		// is published alone.
		if row != "" && !strings.HasPrefix(row, "| `"+module+"` |") && !slices.Contains(want, row) {
			want = append(want, row)
		}
	}
	_, table, _ := strings.Cut(string(page), "|---|---|---|---|\n")
	table, _, _ = strings.Cut(table, "\n\n")
	var got []string
	for _, row := range strings.Split(strings.TrimSpace(table), "\n") {
		if c := strings.Split(row, "|"); len(c) > 3 {
			got = append(got, "|"+c[1]+"|"+c[2]+"|")
		}
	}
	slices.Sort(want)
	slices.Sort(got)
	if len(want) < 2 || !slices.Equal(got, want) {
		t.Errorf("THIRD-PARTY.md lists %q, and the server is built from %q", got, want)
	}

	texts, err := os.ReadDir(tree.Path("server/third-party"))
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range texts {
		f := "third-party/" + d.Name()
		here, err := os.ReadFile(tree.Path("server/" + f))
		if err != nil {
			t.Fatal(err)
		}
		if there, err := os.ReadFile(tree.Path(f)); err != nil || !bytes.Equal(here, there) {
			t.Errorf("server/%s isn't botpoker's %s: %v", f, f, err)
		}
		if !strings.Contains(string(page), "("+f+")") {
			t.Errorf("THIRD-PARTY.md doesn't link to %s", f)
		}
	}
}
