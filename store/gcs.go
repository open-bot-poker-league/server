// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/open-bot-poker-league/botpoker/server/gcpauth"
	"github.com/open-bot-poker-league/botpoker/server/serverlog"
	"time"
)

// GCS keeps a Store in a Cloud Storage bucket:
//
//	uploads/<upload>/bot.wasm, data.tar   an upload's files while it arrives
//	blobs/<upload>/bot.wasm, data.tar     a kept upload's files, never rewritten
//	tables/<session>/<n>-<sha256>.json   a league table's body as returned
//	results/<id>.json                    a result from before league sessions: kept, read by nothing
//	feedback/<day>/<id>.json             a feedback message
//	config/beginner.txt                  the Starter Bots (Beginner)
//	files/<name>                         a file the server publishes as it is (File)
//
// An upload is a random id per upload, so two uploads never write the same
// object. Its files stream into uploads/ as they arrive; keeping copies
// them into blobs/. The uploads/ objects go once the upload is done with,
// and its blobs/ too if it was lost. What a killed process leaves in
// uploads/ is for the bucket's lifecycle rule; an upload killed between its
// copy and the accounts store's filing leaves blobs/<upload>/ named by no
// bot, which nothing reads. Objects an older server wrote under bots/
// (each bot's entry.json) are read by nothing.
//
// It speaks Cloud Storage's JSON API over HTTP: on Cloud Run, with the
// service account's token from the metadata server; with
// STORAGE_EMULATOR_HOST set, to that emulator, with no token (refused on
// Cloud Run). Calls safe to repeat are tried again on a 429 or 5xx; a
// streamed part's upload can't be.
type GCS struct {
	bucket string
	api    string // the JSON API's root, "https://storage.googleapis.com"
	client *http.Client
	token  func(context.Context) (string, error) // nil: no Authorization
	now    func() time.Time
	pause  func(n int) time.Duration // before retry n
}

var _ Store = (*GCS)(nil)

// NewGCS opens the store in bucket, and checks it can list it.
func NewGCS(ctx context.Context, bucket string) (*GCS, error) {
	g := &GCS{bucket: bucket, api: "https://storage.googleapis.com", client: &http.Client{}, now: time.Now, pause: pause}
	if host := os.Getenv("STORAGE_EMULATOR_HOST"); host != "" {
		// Cloud Run sets K_SERVICE: there a leftover emulator setting would
		// send the bucket's writes to that host, with no token.
		if _, onRun := os.LookupEnv("K_SERVICE"); onRun {
			return nil, errors.New("store: STORAGE_EMULATOR_HOST is set on Cloud Run (K_SERVICE is set): refusing to send the bucket's objects to an emulator")
		}
		if !strings.Contains(host, "://") {
			host = "http://" + host
		}
		g.api = strings.TrimSuffix(host, "/")
	} else {
		g.token = gcpauth.Token(g.client)
	}
	if _, err := g.list(ctx, "blobs/", 1); err != nil {
		return nil, fmt.Errorf("store: bucket %s: %w", bucket, err)
	}
	return g, nil
}

func (g *GCS) NewUpload(context.Context) (Upload, error) {
	id, err := newID(g.now())
	if err != nil {
		return nil, err
	}
	return &gcsUpload{g: g, id: id, written: map[string]bool{}}, nil
}

type gcsUpload struct {
	g       *GCS
	id      string
	written map[string]bool
	kept    bool
	lost    bool // no bot's: its copies go too
}

func (s *gcsUpload) ID() string                { return s.id }
func (s *gcsUpload) upload(part string) string { return "uploads/" + s.id + "/" + part }
func (s *gcsUpload) blob(part string) string   { return "blobs/" + s.id + "/" + part }

func (s *gcsUpload) Write(ctx context.Context, part string, r io.Reader) (int64, error) {
	if part != PartWasm && part != PartData {
		return 0, fmt.Errorf("store: no part %q", part)
	}
	if s.written[part] || s.kept {
		return 0, fmt.Errorf("store: %s written twice, or after keeping", part)
	}
	s.written[part] = true
	return s.g.create(ctx, s.upload(part), "application/octet-stream", r)
}

// Keep copies the uploads into blobs/ (a part never written as an empty
// one), each copy create-only (see copy). The upload is kept once both
// copies are there.
func (s *gcsUpload) Keep(ctx context.Context) error {
	if s.kept {
		return nil
	}
	g := s.g
	for _, part := range []string{PartWasm, PartData} {
		if !s.written[part] {
			s.written[part] = true
			if err := g.createBytes(ctx, s.upload(part), "application/octet-stream", []byte{}, true); err != nil {
				return err
			}
		}
		if err := g.copy(ctx, s.upload(part), s.blob(part)); err != nil {
			return err
		}
	}
	s.kept = true
	return nil
}

func (s *gcsUpload) Lost() { s.lost = true }

// Drop deletes the upload's uploads/ objects (once kept, the blobs hold its files;
// before, nothing should) and, if lost, its copies too: all within
// cleanupTime. An upload that failed while keeping leaves whatever it
// copied: nothing names it.
func (s *gcsUpload) Drop() {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTime)
	defer cancel()
	objects := []string{}
	for part := range s.written {
		objects = append(objects, s.upload(part))
	}
	if s.kept && s.lost {
		objects = append(objects, s.blob(PartWasm), s.blob(PartData))
	}
	for _, o := range objects {
		if err := s.g.delete(ctx, o); err != nil {
			serverlog.Problem(slog.LevelWarn, "store: dropping an upload's object", err)
		}
	}
}

// cleanupTime bounds deleting what an upload leaves: it runs whether or not
// the upload's request is still there, and gives up rather than hang.
const cleanupTime = 30 * time.Second

func (g *GCS) open(ctx context.Context, upload, part string) (io.ReadCloser, error) {
	if err := name(upload); err != nil {
		return nil, ErrNotFound
	}
	return g.get(ctx, "blobs/"+upload+"/"+part)
}

func (g *GCS) Wasm(ctx context.Context, upload string) (io.ReadCloser, error) {
	return g.open(ctx, upload, PartWasm)
}

func (g *GCS) Data(ctx context.Context, upload string) (io.ReadCloser, error) {
	return g.open(ctx, upload, PartData)
}

func (g *GCS) PutTable(ctx context.Context, session string, n int, body []byte) (string, error) {
	if err := name(session); err != nil {
		return "", err
	}
	object := TableName(session, n, body)
	// The name is the body's: one there already holds this body.
	if err := g.createBytes(ctx, object, "application/json", body, true); err != nil && !errors.Is(err, errTaken) {
		return "", err
	}
	return object, nil
}

func (g *GCS) Table(ctx context.Context, table string) ([]byte, error) {
	if err := tableName(table); err != nil {
		return nil, err
	}
	return g.read(ctx, table, tableBytes)
}

func (g *GCS) PutSums(ctx context.Context, session, form string, raw []byte) error {
	if err := errors.Join(name(session), name(form)); err != nil {
		return err
	}
	err := g.createBytes(ctx, SumsName(session, form), "application/json", raw, false)
	if errors.Is(err, errTaken) {
		return nil
	}
	return err
}

func (g *GCS) Sums(ctx context.Context, session, form string) ([]byte, error) {
	if err := errors.Join(name(session), name(form)); err != nil {
		return nil, err
	}
	return g.read(ctx, SumsName(session, form), sumsBytes)
}

func (g *GCS) PutFeedback(ctx context.Context, note []byte) (string, error) {
	id, err := newID(g.now())
	if err != nil {
		return "", err
	}
	if err := g.createBytes(ctx, feedbackName(id), "application/json", note, true); err != nil {
		return "", err
	}
	return id, nil
}

// Feedback is every feedback message filed on since's UTC day or later,
// newest first.
func (g *GCS) Feedback(ctx context.Context, since time.Time) ([]Note, error) {
	names, err := g.list(ctx, "feedback/", 0)
	if err != nil {
		return nil, err
	}
	var notes []Note
	for _, n := range names {
		day, file, _ := strings.Cut(strings.TrimPrefix(n, "feedback/"), "/")
		id, ok := noteFile(day, file, since)
		if !ok {
			continue
		}
		raw, err := g.read(ctx, n, noteBytes)
		if err != nil {
			return nil, err
		}
		notes = append(notes, Note{id, raw})
	}
	newestNotesFirst(notes)
	return notes, nil
}

func (g *GCS) File(ctx context.Context, file string) (io.ReadCloser, error) {
	if err := name(file); err != nil {
		return nil, ErrNotFound
	}
	return g.get(ctx, "files/"+file)
}

// Beginner is config/beginner.txt, the operator's list of Starter Bots;
// none there is an empty list.
func (g *GCS) Beginner(ctx context.Context) ([]byte, error) {
	raw, err := g.read(ctx, "config/beginner.txt", 1<<20)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	return raw, err
}

// The JSON API calls the store makes.

// errTaken is a create-only write of an object that is there (412).
var errTaken = errors.New("the object is there already")

// errEnded stops the copy into a write whose request has ended.
var errEnded = errors.New("the request ended")

// apiError is a call the API answered with an error status: the call,
// the status and the error's reason code ("notFound", say) if it gave
// one. The answer's text is not kept: it is Google's, and errors reach
// the logs.
type apiError struct {
	op     string
	status int
	reason string
}

func (e *apiError) Error() string {
	if e.reason == "" {
		return fmt.Sprintf("store: %s: HTTP %d", e.op, e.status)
	}
	return fmt.Sprintf("store: %s: HTTP %d (%s)", e.op, e.status, e.reason)
}

// LogCategory, HTTPStatus and StatusCode are what the server's log says
// of e (serverlog.Describe), in place of its text.
func (e *apiError) LogCategory() string { return serverlog.Storage }
func (e *apiError) HTTPStatus() int     { return e.status }
func (e *apiError) StatusCode() string  { return e.reason }

// reasonOf is the reason code of a JSON API error answer: one word of
// letters, at most 40 of them, or "".
func reasonOf(r io.Reader) string {
	var a struct {
		Error struct {
			Errors []struct {
				Reason string `json:"reason"`
			} `json:"errors"`
		} `json:"error"`
	}
	if json.NewDecoder(io.LimitReader(r, 4096)).Decode(&a) != nil || len(a.Error.Errors) == 0 {
		return ""
	}
	reason := a.Error.Errors[0].Reason
	if len(reason) == 0 || len(reason) > 40 {
		return ""
	}
	for _, c := range reason {
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z') {
			return ""
		}
	}
	return reason
}

func (g *GCS) objectURL(object string) string {
	return g.api + "/storage/v1/b/" + url.PathEscape(g.bucket) + "/o/" + url.PathEscape(object)
}

// call sends req with the store's token and gives back the response if its
// status is ok, else an *apiError (the response closed).
func (g *GCS) call(req *http.Request, op string, ok ...int) (*http.Response, error) {
	if g.token != nil {
		tok, err := g.token(req.Context())
		if err != nil {
			return nil, fmt.Errorf("store: %s: %w", op, err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := g.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("store: %s: %w", op, err)
	}
	for _, s := range ok {
		if resp.StatusCode == s {
			return resp, nil
		}
	}
	reason := reasonOf(resp.Body)
	resp.Body.Close()
	return nil, &apiError{op, resp.StatusCode, reason}
}

func status(err error) int {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.status
	}
	return 0
}

// attempts is how many times a call that is safe to repeat is made
// before its error stands.
const attempts = 3

// transient says whether a call's failure is worth one more try, as
// Google advises: 429, a 5xx, or no answer at all (a broken connection,
// a token not fetched), unless the caller gave up.
func transient(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	if s := status(err); s != 0 {
		return s == http.StatusTooManyRequests || s >= 500
	}
	return true
}

// pause is the wait before try n+1 (n from 1): about 0.25 s, then 0.5 s,
// each between half and one and a half times that.
func pause(n int) time.Duration {
	d := 250 * time.Millisecond << (n - 1)
	return d/2 + time.Duration(rand.Int64N(int64(d)))
}

// retried runs try, which makes one call that is safe to repeat, again
// while it fails transiently, up to attempts times. try is told which
// attempt it is (0 first).
func (g *GCS) retried(ctx context.Context, try func(n int) error) error {
	var err error
	for n := 0; n < attempts; n++ {
		if n > 0 {
			select {
			case <-time.After(g.pause(n)):
			case <-ctx.Done():
				return err
			}
		}
		if err = try(n); err == nil || !transient(ctx, err) {
			return err
		}
	}
	return err
}

// request is call on a new request with a body held in memory (nil for
// none), made again for each try; ok as for call.
func (g *GCS) request(ctx context.Context, op, method, u string, body []byte, contentType string, ok ...int) (*http.Response, error) {
	var resp *http.Response
	err := g.retried(ctx, func(int) error {
		var r io.Reader
		if body != nil {
			r = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, u, r)
		if err != nil {
			return err
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		resp, err = g.call(req, op, ok...)
		return err
	})
	return resp, err
}

// create writes object from r, create-only (ifGenerationMatch=0), as one
// streamed request: no length up front, nothing held in memory, and so no
// second try: what was read can't be read again. Its callers name objects
// unique to the write; create-only keeps a collision from overwriting
// another write's object all the same. It reads r on the caller's
// goroutine, to its end or the first failure, and gives back how many
// bytes it read; a failure of r breaks the request off, so nothing is
// written.
func (g *GCS) create(ctx context.Context, object, contentType string, r io.Reader) (int64, error) {
	op := "writing " + object
	q := url.Values{"uploadType": {"media"}, "name": {object}, "ifGenerationMatch": {"0"}}
	pr, pw := io.Pipe()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.api+"/upload/storage/v1/b/"+url.PathEscape(g.bucket)+"/o?"+q.Encode(), pr)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", contentType)
	done := make(chan error, 1)
	go func() {
		resp, err := g.call(req, op, http.StatusOK)
		pr.CloseWithError(errEnded) // stops the copy below
		if err == nil {
			resp.Body.Close()
		}
		done <- err
	}()
	n, cerr := io.Copy(pw, r)
	pw.CloseWithError(cerr) // nil: the request body ends cleanly
	err = <-done
	if cerr != nil && !errors.Is(cerr, errEnded) {
		return n, cerr // r's failure, whatever the transport made of it
	}
	return n, err
}

// get opens object for reading, or ErrNotFound.
func (g *GCS) get(ctx context.Context, object string) (io.ReadCloser, error) {
	resp, err := g.request(ctx, "reading "+object, http.MethodGet, g.objectURL(object)+"?alt=media", nil, "", http.StatusOK)
	if status(err) == http.StatusNotFound {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// read is object's bytes, at most max of them.
func (g *GCS) read(ctx context.Context, object string, max int64) ([]byte, error) {
	r, err := g.get(ctx, object)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	raw, err := io.ReadAll(io.LimitReader(r, max+1))
	if err == nil && int64(len(raw)) > max {
		err = fmt.Errorf("store: %s is over %d bytes", object, max)
	}
	return raw, err
}

// createBytes writes object from raw, create-only, trying again on a
// transient failure. An object there already is errTaken; but if it is
// found there only on a later try and its name is unique to this write,
// it is the first try's, whose answer was lost: done.
func (g *GCS) createBytes(ctx context.Context, object, contentType string, raw []byte, unique bool) error {
	op := "writing " + object
	q := url.Values{"uploadType": {"media"}, "name": {object}, "ifGenerationMatch": {"0"}}
	u := g.api + "/upload/storage/v1/b/" + url.PathEscape(g.bucket) + "/o?" + q.Encode()
	return g.retried(ctx, func(n int) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(raw))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", contentType)
		resp, err := g.call(req, op, http.StatusOK)
		switch {
		case status(err) == http.StatusPreconditionFailed && n > 0 && unique:
			return nil
		case status(err) == http.StatusPreconditionFailed:
			return errTaken
		case err != nil:
			return err
		}
		resp.Body.Close()
		return nil
	})
}

// copy copies object src to dst inside the bucket, create-only; dst's
// name is unique to this copy. A copy can take several calls; each goes
// on from the token the last gave, and each is tried again on a transient
// failure. dst found there on a later try is this copy's own, its answer
// lost.
func (g *GCS) copy(ctx context.Context, src, dst string) error {
	op := "copying " + src + " to " + dst
	token := ""
	for {
		q := url.Values{"ifGenerationMatch": {"0"}}
		if token != "" {
			q.Set("rewriteToken", token)
		}
		u := g.objectURL(src) + "/rewriteTo/b/" + url.PathEscape(g.bucket) + "/o/" + url.PathEscape(dst) + "?" + q.Encode()
		var r struct {
			Done         bool   `json:"done"`
			RewriteToken string `json:"rewriteToken"`
		}
		err := g.retried(ctx, func(n int) error {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, nil)
			if err != nil {
				return err
			}
			resp, err := g.call(req, op, http.StatusOK)
			if status(err) == http.StatusPreconditionFailed && n > 0 {
				r.Done = true
				return nil
			}
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
				return &apiError{op, http.StatusBadGateway, "notJSON"}
			}
			return nil
		})
		switch {
		case err != nil:
			return err
		case r.Done:
			return nil
		case r.RewriteToken == "":
			return fmt.Errorf("store: %s: not done, and no token to go on", op)
		}
		token = r.RewriteToken
	}
}

// delete deletes object; one that isn't there is no error.
func (g *GCS) delete(ctx context.Context, object string) error {
	resp, err := g.request(ctx, "deleting "+object, http.MethodDelete, g.objectURL(object), nil, "", http.StatusNoContent, http.StatusOK)
	if status(err) == http.StatusNotFound {
		return nil
	}
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// list names the objects under prefix: all of them, or the first max.
func (g *GCS) list(ctx context.Context, prefix string, max int) ([]string, error) {
	var names []string
	token := ""
	for {
		q := url.Values{"prefix": {prefix}, "fields": {"items(name),nextPageToken"}}
		if max > 0 {
			q.Set("maxResults", fmt.Sprint(max))
		}
		if token != "" {
			q.Set("pageToken", token)
		}
		resp, err := g.request(ctx, "listing "+prefix, http.MethodGet, g.api+"/storage/v1/b/"+url.PathEscape(g.bucket)+"/o?"+q.Encode(), nil, "", http.StatusOK)
		if err != nil {
			return nil, err
		}
		var page struct {
			Items []struct {
				Name string `json:"name"`
			} `json:"items"`
			NextPageToken string `json:"nextPageToken"`
		}
		err = json.NewDecoder(resp.Body).Decode(&page)
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("store: listing %s: %w", prefix, err)
		}
		for _, it := range page.Items {
			names = append(names, it.Name)
		}
		if page.NextPageToken == "" || (max > 0 && len(names) >= max) {
			return names, nil
		}
		token = page.NextPageToken
	}
}
