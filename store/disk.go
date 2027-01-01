// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/open-bot-poker-league/botpoker/server/serverlog"
)

// Disk keeps a Store in a directory:
//
//	blobs/<upload>/bot.wasm, data.tar   a kept upload's files
//	tables/<session>/<n>-<sha256>.json a league table's body as returned
//	results/<id>.json                  a result from before league sessions: kept, read by nothing
//	feedback/<day>/<id>.json           a feedback message
//	files/<name>                       a file the server publishes as it is, put there by the operator (File)
//	.obpl-tmp-<random>/                writes in progress
//
// An upload is written in a directory in the scratch directory (see
// Scratch) and renamed into blobs/ in one step. Ids, an upload's and a
// feedback message's, are the time they were made (UTC) and random hex, so they
// sort oldest first.
type Disk struct {
	dir string
	tmp string // its scratch directory
	now func() time.Time
}

var _ Store = (*Disk)(nil)

// NewDisk opens (and makes, if need be) a Disk store in dir. One process
// keeps a directory: a scratch directory an earlier run left goes (see
// Scratch).
func NewDisk(dir string) (*Disk, error) {
	for _, sub := range []string{"blobs"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			return nil, err
		}
	}
	tmp, err := Scratch(dir, ".obpl-tmp-")
	if err != nil {
		return nil, err
	}
	return &Disk{dir: dir, tmp: tmp, now: time.Now}, nil
}

// owned names the marker file Scratch writes in each directory it makes.
const owned = ".obpl-owned"

// Scratch makes a new scratch directory in dir, named prefix and random
// characters, for one process's files in progress. First it removes the
// scratch directories an earlier run left in dir: those named prefix*
// that hold the marker file Scratch writes. Nothing else in dir is
// touched: no plain file, no symlink, no directory without the marker.
// Two processes must not share dir: a second one's start would remove the
// first one's scratch.
func Scratch(dir, prefix string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		old := filepath.Join(dir, e.Name())
		if !strings.HasPrefix(e.Name(), prefix) || !e.IsDir() { // IsDir is false for a symlink
			continue
		}
		if fi, err := os.Lstat(filepath.Join(old, owned)); err != nil || !fi.Mode().IsRegular() {
			continue
		}
		if err := os.RemoveAll(old); err != nil {
			return "", err
		}
	}
	tmp, err := os.MkdirTemp(dir, prefix)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(tmp, owned), nil, 0o600); err != nil {
		os.RemoveAll(tmp)
		return "", err
	}
	return tmp, nil
}

func (d *Disk) blobDir(upload string) string { return filepath.Join(d.dir, "blobs", upload) }

func (d *Disk) NewUpload(context.Context) (Upload, error) {
	id, err := newID(d.now())
	if err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp(d.tmp, "share-")
	if err != nil {
		return nil, err
	}
	return &diskUpload{d: d, id: id, dir: tmp, written: map[string]bool{}}, nil
}

// diskUpload is an upload in a directory of the scratch directory, renamed
// into blobs/ whole when kept.
type diskUpload struct {
	d       *Disk
	id      string
	dir     string
	written map[string]bool
	kept    bool
	lost    bool
}

func (s *diskUpload) ID() string { return s.id }

func (s *diskUpload) Write(_ context.Context, part string, r io.Reader) (int64, error) {
	if part != PartWasm && part != PartData {
		return 0, fmt.Errorf("store: no part %q", part)
	}
	if s.written[part] || s.kept {
		return 0, fmt.Errorf("store: %s written twice, or after keeping", part)
	}
	s.written[part] = true
	return writeFile(filepath.Join(s.dir, part), r)
}

func (s *diskUpload) Keep(ctx context.Context) error {
	if s.kept {
		return nil
	}
	for _, part := range []string{PartWasm, PartData} {
		if !s.written[part] {
			if _, err := s.Write(ctx, part, strings.NewReader("")); err != nil {
				return err
			}
		}
	}
	parent, err := os.Open(filepath.Join(s.d.dir, "blobs"))
	if err != nil {
		return err
	}
	defer parent.Close()
	if err := os.Rename(s.dir, s.d.blobDir(s.id)); err != nil {
		return err
	}
	s.kept = true
	synced(parent)
	return nil
}

func (s *diskUpload) Lost() { s.lost = true }

// Drop removes the upload's directory: all of it if not kept; once kept
// (renamed away), only if lost.
func (s *diskUpload) Drop() {
	os.RemoveAll(s.dir)
	if s.kept && s.lost {
		if err := os.RemoveAll(s.d.blobDir(s.id)); err != nil {
			serverlog.Problem(slog.LevelWarn, "store: dropping an upload's files", err)
		}
	}
}

// synced makes a rename into the open directory dir last through a power
// cut. The rename has happened, so the write stands either way: a failed
// sync is logged, not returned, or a caller would retry a write that is
// already there.
func synced(dir *os.File) {
	if err := dir.Sync(); err != nil {
		serverlog.Problem(slog.LevelWarn, "store: syncing a directory", err)
	}
}

func writeFile(path string, r io.Reader) (int64, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(f, r)
	if err != nil {
		f.Close()
		return n, err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return n, err
	}
	return n, f.Close()
}

func (d *Disk) open(upload, file string) (io.ReadCloser, error) {
	if err := name(upload); err != nil {
		return nil, ErrNotFound
	}
	f, err := os.Open(filepath.Join(d.blobDir(upload), file))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	return f, err
}

func (d *Disk) Wasm(_ context.Context, upload string) (io.ReadCloser, error) {
	return d.open(upload, PartWasm)
}

func (d *Disk) Data(_ context.Context, upload string) (io.ReadCloser, error) {
	return d.open(upload, PartData)
}

// File opens files/<file> in the store's directory: a plain file, put
// there by the operator.
func (d *Disk) File(_ context.Context, file string) (io.ReadCloser, error) {
	if err := name(file); err != nil {
		return nil, ErrNotFound
	}
	f, err := os.Open(filepath.Join(d.dir, "files", file))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		f.Close()
		if err == nil {
			err = fmt.Errorf("store: files/%s is not a plain file", file)
		}
		return nil, err
	}
	return f, nil
}

func (d *Disk) PutTable(_ context.Context, session string, n int, body []byte) (string, error) {
	if err := name(session); err != nil {
		return "", err
	}
	object := TableName(session, n, body)
	// The same body again renames the same bytes over the first.
	return object, d.put(filepath.FromSlash(object), body)
}

func (d *Disk) Table(_ context.Context, table string) ([]byte, error) {
	if err := tableName(table); err != nil {
		return nil, err
	}
	return d.read(table, tableBytes)
}

func (d *Disk) PutSums(_ context.Context, session, form string, raw []byte) error {
	if err := errors.Join(name(session), name(form)); err != nil {
		return err
	}
	// A link is made only if nothing has the name, whoever else tries.
	err := d.place(filepath.FromSlash(SumsName(session, form)), raw, os.Link)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	return err
}

func (d *Disk) Sums(_ context.Context, session, form string) ([]byte, error) {
	if err := errors.Join(name(session), name(form)); err != nil {
		return nil, err
	}
	return d.read(SumsName(session, form), sumsBytes)
}

// read is the file object's bytes, at most max of them, or ErrNotFound.
func (d *Disk) read(object string, max int64) ([]byte, error) {
	f, err := os.Open(filepath.Join(d.dir, filepath.FromSlash(object)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, max+1))
	if err == nil && int64(len(raw)) > max {
		err = fmt.Errorf("store: %s is over %d bytes", object, max)
	}
	return raw, err
}

func (d *Disk) PutFeedback(_ context.Context, note []byte) (string, error) {
	id, err := newID(d.now())
	if err != nil {
		return "", err
	}
	return id, d.put(filepath.FromSlash(feedbackName(id)), note)
}

// put writes raw to the file rel, under the store's directory, which it
// must not be yet: written and synced in the scratch directory, then
// renamed into place, its folder made if need be.
func (d *Disk) put(rel string, raw []byte) error { return d.place(rel, raw, os.Rename) }

// place is put, with move to bring the written file into place.
func (d *Disk) place(rel string, raw []byte, move func(from, to string) error) error {
	tmp, err := os.CreateTemp(d.tmp, "put-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	dst := filepath.Join(d.dir, rel)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	parent, err := os.Open(filepath.Dir(dst))
	if err != nil {
		return err
	}
	defer parent.Close()
	if err := move(tmp.Name(), dst); err != nil {
		return err
	}
	synced(parent)
	return nil
}

// Feedback is every feedback message filed on since's UTC day or later,
// newest first.
func (d *Disk) Feedback(_ context.Context, since time.Time) ([]Note, error) {
	days, err := os.ReadDir(filepath.Join(d.dir, "feedback"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var notes []Note
	for _, day := range days {
		files, err := os.ReadDir(filepath.Join(d.dir, "feedback", day.Name()))
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			id, ok := noteFile(day.Name(), f.Name(), since)
			if !ok {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(d.dir, "feedback", day.Name(), f.Name()))
			if err != nil {
				return nil, err
			}
			notes = append(notes, Note{id, raw})
		}
	}
	newestNotesFirst(notes)
	return notes, nil
}
