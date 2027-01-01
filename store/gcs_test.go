// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-bot-poker-league/botpoker/server/gcpauth"
	"github.com/open-bot-poker-league/botpoker/server/store/gcstest"
)

// The GCS store's tests run against fake-gcs-server when
// OBPL_GCS_EMULATOR names its binary (see gcstest); without it they are
// skipped. Each test gets a bucket of its own on one emulator.
var emulator string // its URL, once started

func TestMain(m *testing.M) {
	url, stop, err := gcstest.Start()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if emulator = url; emulator != "" {
		kits = append(kits, struct {
			name string
			make func(t *testing.T) kit
		}{"gcs", gcsKit})
	}
	code := m.Run()
	stop()
	os.Exit(code)
}

// newBucket makes a fresh bucket on the emulator and opens a GCS store in
// it through api (the emulator, or a proxy in front of it).
func newBucket(t *testing.T, api string) *GCS {
	t.Helper()
	if emulator == "" {
		t.Skip(gcstest.Env + " is not set")
	}
	bucket, err := gcstest.Bucket(emulator)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("STORAGE_EMULATOR_HOST", api)
	g, err := NewGCS(context.Background(), bucket)
	if err != nil {
		t.Fatal(err)
	}
	g.pause = func(int) time.Duration { return time.Millisecond }
	return g
}

func gcsKit(t *testing.T) kit {
	g := newBucket(t, emulator)
	return kit{
		Store:  g,
		setNow: func(now func() time.Time) { g.now = now },
		held:   func(t *testing.T) []string { return held(t, g) },
		object: func(t *testing.T, name string) string {
			raw, err := g.read(context.Background(), name, 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			return string(raw)
		},
		feedback: g.Feedback,
		putObject: func(t *testing.T, name string, body []byte) {
			if err := g.createBytes(context.Background(), name, "application/octet-stream", body, false); err != nil {
				t.Fatal(err)
			}
		},
	}
}

// held is what g holds for uploads not kept: their uploads/ objects.
func held(t *testing.T, g *GCS) []string {
	t.Helper()
	uploads, err := g.list(context.Background(), "uploads/", 0)
	if err != nil {
		t.Fatal(err)
	}
	return uploads
}

// fault is a proxy in front of the emulator that does, to the first
// times requests matching match (1 if times is 0; -1: every one), what do
// says. hits counts the matching requests, done to or not.
type fault struct {
	match func(*http.Request) bool
	do    func(w http.ResponseWriter, r *http.Request, next http.Handler)
	times int64
	fired atomic.Bool
	hits  atomic.Int64
}

func proxy(t *testing.T, f *fault) string {
	t.Helper()
	u, _ := url.Parse(emulator)
	next := httputil.NewSingleHostReverseProxy(u)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.match(r) {
			times := f.times
			if times == 0 {
				times = 1
			}
			if n := f.hits.Add(1); times < 0 || n <= times {
				f.fired.Store(true)
				f.do(w, r, next)
				return
			}
		}
		next.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	return ts.URL
}

// An upload whose copies fail every try isn't kept, and leaves no upload.
func TestGCSAnUploadWhoseCopyFailsIsNotKept(t *testing.T) {
	if emulator == "" {
		t.Skip(gcstest.Env + " is not set")
	}
	f := &fault{match: func(r *http.Request) bool { return strings.Contains(r.URL.Path, "/rewriteTo/") },
		do: unavailable, times: -1}
	g := newBucket(t, proxy(t, f))
	id, err := put(g, strings.NewReader("one"), strings.NewReader(""))
	if err == nil || f.hits.Load() != attempts {
		t.Fatalf("an upload whose copy failed: %v after %d tries", err, f.hits.Load())
	}
	if _, err := g.Wasm(context.Background(), id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("its wasm: %v", err)
	}
	if h := held(t, g); len(h) != 0 {
		t.Fatalf("held: %v", h)
	}
}

// A read the bucket breaks off mid-file is an error to the reader, never
// a clean end.
func TestGCSADownloadBrokenOffIsAnError(t *testing.T) {
	if emulator == "" {
		t.Skip(gcstest.Env + " is not set")
	}
	f := &fault{match: func(r *http.Request) bool {
		return r.URL.Query().Get("alt") == "media" && strings.Contains(r.URL.Path, "blobs")
	},
		do: func(w http.ResponseWriter, r *http.Request, next http.Handler) {
			rec := httptest.NewRecorder()
			next.ServeHTTP(rec, r)
			w.Header().Set("Content-Length", fmt.Sprint(rec.Body.Len()))
			w.WriteHeader(http.StatusOK)
			w.Write(rec.Body.Bytes()[:rec.Body.Len()/2])
			panic(http.ErrAbortHandler)
		}}
	g := newBucket(t, proxy(t, f))
	wasm := strings.Repeat("w", 1<<20)
	id, err := put(g, strings.NewReader(wasm), strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	r, err := g.Wasm(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r)
	r.Close()
	if err == nil || len(got) >= len(wasm) || !f.fired.Load() {
		t.Fatalf("a broken read: %d bytes, %v", len(got), err)
	}
}

// Off the emulator: the store asks the metadata server for a token, once
// while it lasts, and sends it with every call.
func TestGCSUsesTheMetadataServersToken(t *testing.T) {
	var asked atomic.Int64
	md := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Metadata-Flavor") != "Google" || r.URL.Path != "/computeMetadata/v1/instance/service-accounts/default/token" {
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		asked.Add(1)
		json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "expires_in": 3600})
	}))
	defer md.Close()
	var auth []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		w.Write([]byte(`{"items":[]}`))
	}))
	defer api.Close()
	t.Setenv("GCE_METADATA_HOST", strings.TrimPrefix(md.URL, "http://"))
	g := &GCS{bucket: "b", api: api.URL, client: &http.Client{}, now: time.Now, pause: pause}
	g.token = gcpauth.Token(g.client)
	for range 2 {
		if _, err := g.list(context.Background(), "bots/", 0); err != nil {
			t.Fatal(err)
		}
	}
	if asked.Load() != 1 || strings.Join(auth, ",") != "Bearer tok,Bearer tok" {
		t.Fatalf("token asked %d times, sent %v", asked.Load(), auth)
	}
}

// unavailable answers 503 without passing the request on.
func unavailable(w http.ResponseWriter, r *http.Request, next http.Handler) {
	w.WriteHeader(http.StatusServiceUnavailable)
}

// lostAnswer passes the request on, then answers 503 as if the answer was
// lost on the way.
func lostAnswer(w http.ResponseWriter, r *http.Request, next http.Handler) {
	next.ServeHTTP(httptest.NewRecorder(), r)
	w.WriteHeader(http.StatusServiceUnavailable)
}

// never tried again.
func TestGCSRetries(t *testing.T) {
	if emulator == "" {
		t.Skip(gcstest.Env + " is not set")
	}
	ctx := context.Background()
	isGet := func(r *http.Request) bool {
		return r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/blobs/")
	}

	// A read failing twice, then answered.
	f := &fault{match: isGet, do: unavailable, times: 2}
	g := newBucket(t, emulator)
	id, err := put(g, strings.NewReader("w"), strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	g.api = proxy(t, f)
	if s := read(t, g.Wasm, id); s != "w" || f.hits.Load() != 3 {
		t.Fatalf("a read failing twice: %q after %d tries", s, f.hits.Load())
	}
	// Failing every time: three tries, then the error.
	f = &fault{match: isGet, do: unavailable, times: -1}
	g.api = proxy(t, f)
	if _, err := g.Wasm(ctx, id); status(err) != http.StatusServiceUnavailable || f.hits.Load() != 3 {
		t.Fatalf("a read failing for good: %v after %d tries", err, f.hits.Load())
	}
	// A 404 is an answer: one try.
	f = &fault{match: isGet, do: func(w http.ResponseWriter, r *http.Request, next http.Handler) { http.NotFound(w, r) }, times: -1}
	g.api = proxy(t, f)
	if _, err := g.Wasm(ctx, "zz"); !errors.Is(err, ErrNotFound) || f.hits.Load() != 1 {
		t.Fatalf("missing files: %v after %d tries", err, f.hits.Load())
	}

	// A table written whose answer is lost: the second try finds it there
	// (412) and knows it as its own, its name being its body's. Filed once.
	g = newBucket(t, emulator)
	f = &fault{match: func(r *http.Request) bool { return strings.HasPrefix(r.URL.Query().Get("name"), "tables/") }, do: lostAnswer}
	g.api = proxy(t, f)
	name, err := g.PutTable(ctx, "s1", 1, []byte(`{"a":1}`))
	if err != nil || f.hits.Load() != 2 {
		t.Fatalf("a table whose answer was lost: %v after %d tries", err, f.hits.Load())
	}
	if names, _ := g.list(ctx, "tables/", 0); len(names) != 1 || names[0] != name {
		t.Fatalf("tables: %v", names)
	}

	// A copy whose answer is lost: the same.
	f = &fault{match: func(r *http.Request) bool { return strings.Contains(r.URL.Path, "/rewriteTo/") }, do: lostAnswer}
	g.api = proxy(t, f)
	id, err = put(g, strings.NewReader("w"), strings.NewReader("d"))
	if err != nil {
		t.Fatal(err)
	}
	if s := read(t, g.Wasm, id); s != "w" || f.hits.Load() < 2 {
		t.Fatalf("a copy whose answer was lost: %q after %d tries", s, f.hits.Load())
	}

	// A streamed part: one try, its error the upload's.
	f = &fault{match: func(r *http.Request) bool { return strings.HasPrefix(r.URL.Query().Get("name"), "uploads/") }, do: unavailable, times: -1}
	g.api = proxy(t, f)
	sh, _ := g.NewUpload(ctx)
	defer sh.Drop()
	if _, err := sh.Write(ctx, PartWasm, strings.NewReader("w")); status(err) != http.StatusServiceUnavailable || f.hits.Load() != 1 {
		t.Fatalf("a streamed part: %v after %d tries", err, f.hits.Load())
	}
}

// The waits between tries grow and are jittered within bounds.
func TestPausesGrow(t *testing.T) {
	for n, base := range []time.Duration{250 * time.Millisecond, 500 * time.Millisecond} {
		for range 50 {
			if d := pause(n + 1); d < base/2 || d >= base*3/2 {
				t.Fatalf("pause(%d) = %v", n+1, d)
			}
		}
	}
}

// On Cloud Run (K_SERVICE set) an emulator setting is refused: a leftover
// variable mustn't send the bucket's objects to another host.
func TestGCSRefusesAnEmulatorOnCloudRun(t *testing.T) {
	t.Setenv("STORAGE_EMULATOR_HOST", "127.0.0.1:1")
	for _, svc := range []string{"obpl-server", ""} {
		t.Setenv("K_SERVICE", svc)
		if _, err := NewGCS(context.Background(), "obpl-test"); err == nil || !strings.Contains(err.Error(), "K_SERVICE") {
			t.Fatalf("NewGCS with K_SERVICE=%q: %v", svc, err)
		}
	}
}

// A copy Cloud Storage answers in more than one call (done false, with a
// token) goes on from each token until done. The emulator always copies
// in one call; this stub doesn't.
func TestGCSACopyGoesOnUntilDone(t *testing.T) {
	var calls []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.URL.Query().Get("rewriteToken"))
		if len(calls) < 3 {
			fmt.Fprintf(w, `{"done":false,"rewriteToken":"t%d"}`, len(calls))
			return
		}
		w.Write([]byte(`{"done":true}`))
	}))
	defer api.Close()
	g := &GCS{bucket: "b", api: api.URL, client: &http.Client{}, now: time.Now, pause: pause}
	if err := g.copy(context.Background(), "uploads/s/bot.wasm", "blobs/s/bot.wasm"); err != nil {
		t.Fatal(err)
	}
	if strings.Join(calls, ",") != ",t1,t2" {
		t.Fatalf("tokens sent: %q", calls)
	}
}

// Opening a store checks it can list its bucket, so a wrong bucket or a
// missing grant stops the server at start, not at its first request.
func TestGCSOpeningAMissingBucketFails(t *testing.T) {
	if emulator == "" {
		t.Skip(gcstest.Env + " is not set")
	}
	t.Setenv("STORAGE_EMULATOR_HOST", emulator)
	if _, err := NewGCS(context.Background(), "obpl-no-such-bucket"); err == nil || !strings.Contains(err.Error(), "obpl-no-such-bucket") {
		t.Fatalf("NewGCS of a missing bucket: %v", err)
	}
}

// An error answer's text stays out of the store's errors (they reach the
// logs): the call, the status and the reason code only.
func TestGCSErrorsCarryNoAnswerText(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"error":{"code":403,"message":"SECRET-in-the-message","errors":[{"reason":"forbidden","message":"SECRET-again"}]}}`))
	}))
	defer api.Close()
	g := &GCS{bucket: "b", api: api.URL, client: &http.Client{}, now: time.Now, pause: pause}
	_, err := g.list(context.Background(), "bots/", 0)
	if err == nil || strings.Contains(err.Error(), "SECRET") || !strings.Contains(err.Error(), "HTTP 403 (forbidden)") {
		t.Fatalf("error: %v", err)
	}
	for _, body := range []string{"not json SECRET", `{"error":{"errors":[{"reason":"two words"}]}}`} {
		if got := reasonOf(strings.NewReader(body)); got != "" {
			t.Fatalf("reason of %q: %q", body, got)
		}
	}
}

// What the server's log says of a Cloud Storage error, in place of its
// text.
func TestAPIErrorDescribed(t *testing.T) {
	e := &apiError{op: "reading blobs/x", status: 503, reason: "backendError"}
	if e.LogCategory() != "storage" || e.HTTPStatus() != 503 || e.StatusCode() != "backendError" {
		t.Errorf("%s %d %s", e.LogCategory(), e.HTTPStatus(), e.StatusCode())
	}
}
