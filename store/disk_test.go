// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package store

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-bot-poker-league/botpoker/internal/testfs"
)

func TestOpeningRemovesOnlyItsOwnLeftovers(t *testing.T) {
	dir := t.TempDir()
	d, err := NewDisk(dir)
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(d.tmp, "share-123"), 0o755) // an unfinished write
	os.WriteFile(filepath.Join(d.tmp, "share-123", "bot.wasm"), []byte("w"), 0o644)
	// Not the store's: no marker, or not a directory. They stay.
	theirs := []string{".obpl-tmp-theirs/bot.wasm", ".obpl-tmp-file", "bot-456/bot.wasm", "notes.txt"}
	for _, f := range theirs {
		os.MkdirAll(filepath.Dir(filepath.Join(dir, f)), 0o755)
		os.WriteFile(filepath.Join(dir, f), []byte("mine"), 0o644)
	}
	elsewhere := t.TempDir() // a marked directory, but only linked from dir
	os.WriteFile(filepath.Join(elsewhere, owned), nil, 0o600)
	testfs.Symlink(t, elsewhere, filepath.Join(dir, ".obpl-tmp-link"))
	d2, err := NewDisk(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(d.tmp); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the earlier run's scratch: %v", err)
	}
	for _, f := range append(theirs, ".obpl-tmp-link") {
		if _, err := os.Lstat(filepath.Join(dir, f)); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
	if _, err := os.Stat(filepath.Join(elsewhere, owned)); err != nil {
		t.Errorf("the linked directory: %v", err)
	}
	if left := inProgress(d2); len(left) != 0 {
		t.Fatalf("a new scratch holds %v", left)
	}
}

// inProgress is what d's scratch directory holds beside its marker.
func inProgress(d *Disk) []string {
	entries, _ := os.ReadDir(d.tmp)
	var names []string
	for _, e := range entries {
		if e.Name() != owned {
			names = append(names, e.Name())
		}
	}
	return names
}

// A directory the store can't open to sync fails the write before
// anything is published, so an error always means nothing was kept.
func TestAWriteThatCantBeMadeDurableKeepsNothing(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	testfs.NeedModeBits(t)
	d, _ := NewDisk(dir)
	os.MkdirAll(filepath.Join(dir, "tables", "s1"), 0o755)
	for _, sub := range []string{"blobs", "tables/s1"} {
		os.Chmod(filepath.Join(dir, sub), 0o300) // write and search, no read
		defer os.Chmod(filepath.Join(dir, sub), 0o755)
	}
	id, err := put(d, strings.NewReader("w"), strings.NewReader("d"))
	if err == nil {
		t.Fatal("the upload was kept")
	}
	if _, err := os.Stat(filepath.Join(dir, "blobs", id)); err == nil {
		t.Fatal("the upload failed but published its files")
	}
	if _, err := d.PutTable(ctx, "s1", 1, []byte("{}")); err == nil {
		t.Fatal("PutTable succeeded")
	}
	os.Chmod(filepath.Join(dir, "tables", "s1"), 0o755)
	if files, _ := os.ReadDir(filepath.Join(dir, "tables", "s1")); len(files) != 0 {
		t.Fatalf("PutTable failed but filed %d tables", len(files))
	}
}
