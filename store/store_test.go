// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// kit is one Store under test, with what its tests need to see inside it.
type kit struct {
	Store
	// setNow sets the store's clock.
	setNow func(func() time.Time)
	// held lists what the store holds for uploads not kept: once every
	// upload is kept or dropped, nothing.
	held func(t *testing.T) []string
	// object is what the store holds under name, a path from its root
	// ("feedback/2026-12-19/x.json").
	object func(t *testing.T, name string) string
	// feedback is the store's Feedback.
	feedback func(ctx context.Context, since time.Time) ([]Note, error)
	// putObject puts body under name, a path from its root, as the
	// operator does.
	putObject func(t *testing.T, name string, body []byte)
}

// kits are the stores the tests in this file run against, by name: Disk
// always, others where their tests can reach them.
var kits = []struct {
	name string
	make func(t *testing.T) kit
}{{"disk", diskKit}}

func diskKit(t *testing.T) kit {
	d, err := NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return kit{
		Store:  d,
		setNow: func(now func() time.Time) { d.now = now },
		held:   func(*testing.T) []string { return inProgress(d) },
		object: func(t *testing.T, name string) string {
			raw, err := os.ReadFile(filepath.Join(d.dir, filepath.FromSlash(name)))
			if err != nil {
				t.Fatal(err)
			}
			return string(raw)
		},
		feedback: d.Feedback,
		putObject: func(t *testing.T, name string, body []byte) {
			p := filepath.Join(d.dir, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, body, 0o644); err != nil {
				t.Fatal(err)
			}
		},
	}
}

// eachStore runs test against each store kits has.
func eachStore(t *testing.T, test func(t *testing.T, k kit)) {
	for _, s := range kits {
		t.Run(s.name, func(t *testing.T) { test(t, s.make(t)) })
	}
}

// put stores files wasm and data as the server does: an upload, its two
// parts, kept, dropped. It gives back the upload's id.
func put(s Store, wasm, data io.Reader) (string, error) {
	ctx := context.Background()
	sh, err := s.NewUpload(ctx)
	if err != nil {
		return "", err
	}
	defer sh.Drop()
	if _, err := sh.Write(ctx, PartWasm, wasm); err != nil {
		return "", err
	}
	if _, err := sh.Write(ctx, PartData, data); err != nil {
		return "", err
	}
	return sh.ID(), sh.Keep(ctx)
}

func read(t *testing.T, open func(context.Context, string) (io.ReadCloser, error), upload string) string {
	t.Helper()
	r, err := open(context.Background(), upload)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

type failing struct{}

func (failing) Read([]byte) (int, error) { return 0, errors.New("connection dropped") }

func TestAnUploadsFilesAreKeptWholeAndReadBack(t *testing.T) {
	eachStore(t, func(t *testing.T, k kit) {
		ctx := context.Background()
		id, err := put(k, strings.NewReader("wasm"), strings.NewReader("tar"))
		if err != nil {
			t.Fatal(err)
		}
		if s := read(t, k.Wasm, id); s != "wasm" {
			t.Fatalf("wasm %q", s)
		}
		if s := read(t, k.Data, id); s != "tar" {
			t.Fatalf("data %q", s)
		}
		other, _ := put(k, strings.NewReader("w2"), strings.NewReader(""))
		if other == id || read(t, k.Wasm, other) != "w2" || read(t, k.Wasm, id) != "wasm" {
			t.Fatalf("a second upload, %s, beside %s", other, id)
		}
		for _, bad := range []string{"bb", "..", "a/b", ""} {
			if _, err := k.Wasm(ctx, bad); !errors.Is(err, ErrNotFound) {
				t.Fatalf("Wasm(%q): %v", bad, err)
			}
			if _, err := k.Data(ctx, bad); !errors.Is(err, ErrNotFound) {
				t.Fatalf("Data(%q): %v", bad, err)
			}
		}
		if held := k.held(t); len(held) != 0 {
			t.Fatalf("held after keeping: %v", held)
		}
	})
}

func TestAPartNeverWrittenIsEmpty(t *testing.T) {
	eachStore(t, func(t *testing.T, k kit) {
		ctx := context.Background()
		sh, err := k.NewUpload(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer sh.Drop()
		if _, err := sh.Write(ctx, PartWasm, strings.NewReader("w")); err != nil {
			t.Fatal(err)
		}
		if err := sh.Keep(ctx); err != nil {
			t.Fatal(err)
		}
		if s := read(t, k.Data, sh.ID()); s != "" {
			t.Fatalf("data %q", s)
		}
		if _, err := sh.Write(ctx, PartData, strings.NewReader("late")); err == nil {
			t.Fatal("a part written after keeping")
		}
		other, _ := k.NewUpload(ctx)
		defer other.Drop()
		if _, err := other.Write(ctx, "notes.txt", strings.NewReader("x")); err == nil {
			t.Fatal("a part that is not one")
		}
		other.Write(ctx, PartWasm, strings.NewReader("w"))
		if _, err := other.Write(ctx, PartWasm, strings.NewReader("w")); err == nil {
			t.Fatal("a part written twice")
		}
	})
}

// A kept upload stays when dropped, unless it is lost: then its files go.
func TestALostUploadLeavesNothing(t *testing.T) {
	eachStore(t, func(t *testing.T, k kit) {
		ctx := context.Background()
		kept, _ := put(k, strings.NewReader("kept"), strings.NewReader(""))
		sh, _ := k.NewUpload(ctx)
		sh.Write(ctx, PartWasm, strings.NewReader("lost"))
		if err := sh.Keep(ctx); err != nil {
			t.Fatal(err)
		}
		if s := read(t, k.Wasm, sh.ID()); s != "lost" {
			t.Fatalf("kept wasm %q", s)
		}
		sh.Lost()
		sh.Drop()
		if _, err := k.Wasm(ctx, sh.ID()); !errors.Is(err, ErrNotFound) {
			t.Fatalf("a lost upload's wasm: %v", err)
		}
		if _, err := k.Data(ctx, sh.ID()); !errors.Is(err, ErrNotFound) {
			t.Fatalf("a lost upload's data: %v", err)
		}
		if s := read(t, k.Wasm, kept); s != "kept" {
			t.Fatalf("the other upload's wasm %q", s)
		}
		if held := k.held(t); len(held) != 0 {
			t.Fatalf("held: %v", held)
		}
		// Lost before it was kept: as any upload dropped unkept.
		early, _ := k.NewUpload(ctx)
		early.Write(ctx, PartWasm, strings.NewReader("w"))
		early.Lost()
		early.Drop()
		if held := k.held(t); len(held) != 0 {
			t.Fatalf("held: %v", held)
		}
	})
}

func TestAFailedUploadKeepsNothing(t *testing.T) {
	eachStore(t, func(t *testing.T, k kit) {
		ctx := context.Background()
		id, err := put(k, strings.NewReader("w"), failing{})
		if err == nil {
			t.Fatal("an upload with a failing reader succeeded")
		}
		if _, err := k.Wasm(ctx, id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Wasm after a failed upload: %v", err)
		}
		if held := k.held(t); len(held) != 0 {
			t.Fatalf("held: %v", held)
		}
		// Dropped before it was kept, as for a refused upload.
		sh, _ := k.NewUpload(ctx)
		sh.Write(ctx, PartWasm, strings.NewReader("w"))
		sh.Drop()
		if _, err := k.Wasm(ctx, sh.ID()); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Wasm after a drop: %v", err)
		}
		if held := k.held(t); len(held) != 0 {
			t.Fatalf("held after a drop: %v", held)
		}
	})
}

// A feedback message is filed whole under feedback/<its UTC day>/<id>.json;
// Feedback reads back those filed since a day, newest first.
// A table's body is filed under a name of its own: the same body again
// is no error and changes nothing, and another body of the same table
// never takes its place.
func TestTablesAreFiledByTheirBody(t *testing.T) {
	eachStore(t, func(t *testing.T, k kit) {
		ctx := context.Background()
		a, err := k.PutTable(ctx, "s1", 3, []byte(`{"a":1}`))
		if err != nil || a != TableName("s1", 3, []byte(`{"a":1}`)) || !strings.HasPrefix(a, "tables/s1/3-") {
			t.Fatalf("first: %q, %v", a, err)
		}
		if again, err := k.PutTable(ctx, "s1", 3, []byte(`{"a":1}`)); err != nil || again != a {
			t.Fatalf("again: %q, %v", again, err)
		}
		b, err := k.PutTable(ctx, "s1", 3, []byte(`{"a":2}`))
		if err != nil || b == a {
			t.Fatalf("another body: %q, %v", b, err)
		}
		if got := k.object(t, a); got != `{"a":1}` {
			t.Fatalf("%s holds %q", a, got)
		}
		if _, err := k.PutTable(ctx, "../x", 1, []byte("{}")); err == nil {
			t.Fatal("a session id that is a path was taken")
		}
	})
}

// A table's body reads back as it was filed. A session's sums are filed once:
// what is there stays.
func TestTablesAndSumsReadBack(t *testing.T) {
	eachStore(t, func(t *testing.T, k kit) {
		ctx := context.Background()
		name, err := k.PutTable(ctx, "s1", 3, []byte(`{"a":1}`))
		if err != nil {
			t.Fatal(err)
		}
		if got, err := k.Table(ctx, name); err != nil || string(got) != `{"a":1}` {
			t.Fatalf("read back: %q, %v", got, err)
		}
		if _, err := k.Table(ctx, TableName("s1", 4, nil)); !errors.Is(err, ErrNotFound) {
			t.Fatalf("a table never filed: %v", err)
		}
		k.putObject(t, "files/x.json", []byte("private"))
		for _, bad := range []string{"", "files/x.json", "tables/../files/x.json", "tables/s1/../../files/x.json", "tables/x.json", `tables/s1/..\x`} {
			if got, err := k.Table(ctx, bad); err == nil || errors.Is(err, ErrNotFound) {
				t.Errorf("Table(%q): %q, %v; want it refused", bad, got, err)
			}
		}

		if _, err := k.Sums(ctx, "s1", "1-1"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("no sums yet: %v", err)
		}
		for _, raw := range []string{`{"first":1}`, `{"second":1}`} {
			if err := k.PutSums(ctx, "s1", "1-1", []byte(raw)); err != nil {
				t.Fatal(err)
			}
			if got, err := k.Sums(ctx, "s1", "1-1"); err != nil || string(got) != `{"first":1}` {
				t.Fatalf("after %s: %q, %v", raw, got, err)
			}
		}
		// Of many at once, one is filed, and every one reads that.
		var wg sync.WaitGroup
		read := make([]string, 16)
		for i := range read {
			wg.Go(func() {
				if err := k.PutSums(ctx, "s2", "1-1", fmt.Appendf(nil, `{"n":%d}`, i)); err != nil {
					t.Error(err)
				}
				raw, err := k.Sums(ctx, "s2", "1-1")
				if err != nil {
					t.Error(err)
				}
				read[i] = string(raw)
			})
		}
		wg.Wait()
		for _, got := range read {
			if got != read[0] {
				t.Fatalf("the sums changed after they were filed: %q", read)
			}
		}
		if _, err := k.Sums(ctx, "s1", "1-2"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("another form: %v", err)
		}
		if err := k.PutSums(ctx, "../s1", "1-1", nil); err == nil {
			t.Error("a session id that is a path was taken")
		}
	})
}

func TestFeedbackIsFiledByDayAndReadBackNewestFirst(t *testing.T) {
	eachStore(t, func(t *testing.T, k kit) {
		ctx := context.Background()
		clock := time.Date(2026, 12, 18, 23, 59, 59, 0, time.FixedZone("PST", -8*3600))
		k.setNow(func() time.Time { return clock })
		var ids []string
		for i, body := range []string{`{"text":"one"}`, `{"text":"two"}`, `{"text":"three"}`} {
			id, err := k.PutFeedback(ctx, []byte(body))
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
			if i == 0 {
				clock = clock.Add(48 * time.Hour) // 12-20 23:59:59 PST: 12-21 in UTC
			}
		}
		if got := k.object(t, "feedback/2026-12-19/"+ids[0]+".json"); got != `{"text":"one"}` {
			t.Fatalf("the first note, filed 12-19 07:59:59 UTC: %q", got)
		}
		if got := k.object(t, "feedback/2026-12-21/"+ids[2]+".json"); got != `{"text":"three"}` {
			t.Fatalf("the third note: %q", got)
		}
		all, err := k.feedback(ctx, time.Time{})
		if err != nil || len(all) != 3 || all[0].ID != max(ids[1], ids[2]) || all[2].ID != ids[0] {
			t.Fatalf("all notes: %v %+v (filed %v)", err, all, ids)
		}
		recent, err := k.feedback(ctx, time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC))
		if err != nil || len(recent) != 2 || string(recent[1].JSON) == `{"text":"one"}` {
			t.Fatalf("notes since 12-20: %v %+v", err, recent)
		}
		if held := k.held(t); len(held) != 0 {
			t.Fatalf("held: %v", held)
		}
	})
}

// A published file reads back whole from files/<name>; one not there, or a
// name that is not one file's, is ErrNotFound, and never reaches past
// files/.
func TestPublishedFilesReadBackWhole(t *testing.T) {
	eachStore(t, func(t *testing.T, k kit) {
		ctx := context.Background()
		if _, err := k.File(ctx, "ckpt.pt"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("before it is put: %v, want ErrNotFound", err)
		}
		body := make([]byte, 3<<20+17)
		for i := range body {
			body[i] = byte(i * 7)
		}
		k.putObject(t, "files/ckpt.pt", body)
		k.putObject(t, "config/secret.txt", []byte("not published"))
		if got := read(t, k.File, "ckpt.pt"); got != string(body) {
			t.Fatalf("read back %d bytes, want %d", len(got), len(body))
		}
		for _, bad := range []string{"", ".", "..", "../config/secret.txt", "x/../../config/secret.txt", `..\config\secret.txt`, "secret.txt"} {
			if r, err := k.File(ctx, bad); !errors.Is(err, ErrNotFound) {
				if r != nil {
					r.Close()
				}
				t.Errorf("File(%q): %v, want ErrNotFound", bad, err)
			}
		}
	})
}
