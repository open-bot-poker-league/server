// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

// Package store keeps the files the obpl server holds: each published bot's
// wasm module and data.tar, the league tables coaches return, and the feedback
// they send. Store is the interface; Disk keeps it in a directory, GCS in
// a Cloud Storage bucket. Which bot is which, and whose, is the accounts
// store's (server/accounts): it names each bot's files by their upload.
//
// A bot's files arrive as a Upload: written as the upload comes in, held
// aside while the server checks them, then kept under the upload's id,
// never rewritten. Keeping comes before the accounts store files the bot,
// so a bot it lists always has its files; an upload the accounts store
// refused for certain is Lost, and its kept files go when it is dropped.
package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
)

// ErrNotFound: no such upload's files.
var ErrNotFound = errors.New("no such files")

// The two files of an upload, by name.
const (
	PartWasm = "bot.wasm"
	PartData = "data.tar"
)

// Upload is one bot's files on their way in, held aside until kept.
type Upload interface {
	// ID names the upload's files once kept: Store.Wasm and Data take it.
	// Every upload's id is new (its time and random bits), never reused:
	// the accounts store relies on it to know its own retry.
	ID() string
	// Write keeps part (PartWasm or PartData), read from r to its end,
	// and gives back its length. Each part is written at most once; a part
	// never written is empty. After a failed Write, the upload can only be
	// dropped.
	Write(ctx context.Context, part string, r io.Reader) (int64, error)
	// Keep makes both parts available to Wasm(ID()) and Data(ID()), using
	// an empty file for any part not written. Disk makes both files visible
	// at once by renaming the upload directory. GCS copies each part
	// separately; if Keep fails, any copies already made remain and Drop
	// does not remove them. Do not file a bot for an upload unless Keep
	// succeeds.
	Keep(ctx context.Context) error
	// Lost says the kept files are no bot's (another upload is, or none
	// will be): Drop deletes them too. Call it only when that is certain;
	// files kept for a bot that was filed after all would be lost.
	Lost()
	// Drop cleans up temporary upload files and, after a successful Keep
	// followed by Lost, the kept files. Call it once the upload is done with.
	Drop()
}

// Store is the server's storage of files.
type Store interface {
	// NewUpload starts an upload: a place for one bot's files while they
	// arrive and are checked.
	NewUpload(ctx context.Context) (Upload, error)
	// Wasm and Data open a kept upload's files, or ErrNotFound.
	Wasm(ctx context.Context, upload string) (io.ReadCloser, error)
	Data(ctx context.Context, upload string) (io.ReadCloser, error)
	// PutTable files the body of a league table as it was returned,
	// table n of session, and gives back its name: TableName(session, n,
	// body). The same body again is filed already, and no error.
	PutTable(ctx context.Context, session string, n int, body []byte) (string, error)
	// Table is the body PutTable filed under name, or ErrNotFound.
	Table(ctx context.Context, name string) ([]byte, error)
	// PutSums files what the server worked out from the tables of a session
	// that has closed, in the form named form: SumsName(session, form). A
	// session closed doesn't change, so what is there already stays, and is no
	// error.
	PutSums(ctx context.Context, session, form string, raw []byte) error
	// Sums is what PutSums filed, or ErrNotFound.
	Sums(ctx context.Context, session, form string) ([]byte, error)
	// PutFeedback files one feedback message, a JSON document, under a
	// new id, which it returns: feedback/<UTC day>/<id>.json (feedbackName).
	PutFeedback(ctx context.Context, note []byte) (string, error)
	// File opens a file the operator publishes as it is, files/<name>
	// under the store's root, or ErrNotFound. The server names the files
	// it serves; name is never a request's text.
	File(ctx context.Context, name string) (io.ReadCloser, error)
}

// TableName is where the body of table n of session is filed, under the
// store's root: tables/<session>/<n>-<the body's sha256, hex>.json. A
// name of its own for each body: a body that is refused never takes the
// place of the one that counts.
func TableName(session string, n int, body []byte) string {
	sum := sha256.Sum256(body)
	return fmt.Sprintf("tables/%s/%d-%s.json", session, n, hex.EncodeToString(sum[:]))
}

// SumsName is where a session's sums in the form named form are filed, beside
// its tables: tables/<session>/sums-<form>.json. They can be made again from
// the tables at any time.
func SumsName(session, form string) string {
	return fmt.Sprintf("tables/%s/sums-%s.json", session, form)
}

// tableBytes and sumsBytes are the most a table or a session's sums are read
// back as: far more than either has.
const (
	tableBytes = 1 << 20
	sumsBytes  = 4 << 20
)

// tableName is nil if s can be a TableName.
func tableName(s string) error {
	parts := strings.Split(s, "/")
	if len(parts) != 3 || parts[0] != "tables" || name(parts[1]) != nil || name(parts[2]) != nil {
		return fmt.Errorf("store: bad table name %q", s)
	}
	return nil
}

// Note is one feedback message as filed: its id and its JSON document.
type Note struct {
	ID   string
	JSON []byte
}

// feedbackName is where a feedback message with id is filed, under the
// store's root: feedback/<the id's UTC day, 2006-01-02>/<id>.json.
func feedbackName(id string) string {
	return "feedback/" + id[:4] + "-" + id[4:6] + "-" + id[6:8] + "/" + id + ".json"
}

// noteFile is the id of the note filed as file name (<id>.json) in day
// folder day, and whether it is one filed since since (its UTC day on or
// after since's): a name that is not a note's is not.
func noteFile(day, file string, since time.Time) (string, bool) {
	id, ok := strings.CutSuffix(file, ".json")
	if !ok || name(id) != nil || len(id) < len("20060102T150405") || feedbackName(id) != "feedback/"+day+"/"+file {
		return "", false
	}
	return id, day >= since.UTC().Format("2006-01-02")
}

// newestNotesFirst sorts notes newest first: by id, which starts with the
// time it was filed.
func newestNotesFirst(notes []Note) {
	sort.Slice(notes, func(i, j int) bool { return notes[i].ID > notes[j].ID })
}

// noteBytes is the most a stored note is read back as; the server files
// none over 16 KiB.
const noteBytes = 1 << 20

// name keeps an id from being a path: the ids a store is asked for come
// from the accounts store, but the store checks them itself.
func name(s string) error {
	if s == "" || strings.ContainsAny(s, `/\`) || s == "." || s == ".." {
		return fmt.Errorf("store: bad name %q", s)
	}
	return nil
}

// newID is a new id filed at now: its time (UTC) and random hex, so ids
// sort oldest first.
func newID(now time.Time) (string, error) {
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return "", err
	}
	return now.UTC().Format("20060102T150405.000000000Z") + "-" + hex.EncodeToString(rnd[:]), nil
}
