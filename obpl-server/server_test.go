// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/fingerprint"
	"github.com/open-bot-poker-league/botpoker/internal/limits"
	"github.com/open-bot-poker-league/botpoker/internal/testtier"
	"github.com/open-bot-poker-league/botpoker/internal/token"
	"github.com/open-bot-poker-league/botpoker/internal/wasmgen"
	"github.com/open-bot-poker-league/botpoker/server/accounts"
	"github.com/open-bot-poker-league/botpoker/server/serverlog"
	"github.com/open-bot-poker-league/botpoker/server/site"
	"github.com/open-bot-poker-league/botpoker/server/store"
	"github.com/open-bot-poker-league/botpoker/server/store/gcstest"
)

// start runs a server on a fresh directory, its clock one second on per
// call, and gives back its URL and directory.
func start(t *testing.T) (string, string) {
	t.Helper()
	url, dir, _ := startWith(t, "")
	return url, dir
}

// startWith is start with the server's --beginner file.
func startWith(t *testing.T, beginner string) (string, string, *server) {
	t.Helper()
	dir := t.TempDir()
	s, err := open(dir, beginner)
	if err != nil {
		t.Fatal(err)
	}
	signUp(t, s, "ann", testToken)
	clock := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	s.now = func() time.Time { clock = clock.Add(time.Second); return clock }
	ts := httptest.NewServer(s.routes())
	t.Cleanup(ts.Close)
	return ts.URL, dir, s
}

// testToken is coach ann's, on every server the tests start.
var testToken = func() string {
	t, err := token.New()
	if err != nil {
		panic(err)
	}
	return t
}()

// signUp gives s a coach named coach, signed in with tok.
func signUp(t *testing.T, s *server, coach, tok string) accounts.Account {
	t.Helper()
	a, err := s.accounts.Issue(context.Background(), accounts.Identity{Provider: "qa", UID: coach}, coach, token.Hash(tok), "test")
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// postSigned is http.Post as coach ann, with c (nil: the default client).
func postSigned(c *http.Client, url, contentType string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodPost, url, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Authorization", "Bearer "+testToken)
	if c == nil {
		c = http.DefaultClient
	}
	return c.Do(req)
}

// wasmOf is a module the server takes, told apart by tag: its one custom
// section's name.
func wasmOf(tag string) []byte {
	payload := append(binary.AppendUvarint(nil, uint64(len(tag))), tag...) // LEB128 is uvarint
	return append(binary.AppendUvarint([]byte("\x00asm\x01\x00\x00\x00\x00"), uint64(len(payload))), payload...)
}

type file struct {
	name string
	body string
	kind byte
}

func tarOf(t *testing.T, files ...file) []byte {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for _, f := range files {
		kind := f.kind
		if kind == 0 {
			kind = tar.TypeReg
		}
		hd := &tar.Header{Name: f.name, Typeflag: kind, Mode: 0o644, Size: int64(len(f.body))}
		if kind != tar.TypeReg {
			hd.Size, hd.Linkname = 0, "elsewhere"
		}
		if err := tw.WriteHeader(hd); err != nil {
			t.Fatal(err)
		}
		io.WriteString(tw, f.body)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// fpOf is the fingerprint of a wasm and a data.tar, as the client computes
// it.
func fpOf(t *testing.T, wasm, data []byte) string {
	t.Helper()
	sum := sha256.Sum256(wasm)
	p, err := fingerprint.Tar(hex.EncodeToString(sum[:]), int64(len(wasm)), bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return p.Hex
}

type part struct {
	name string
	body io.Reader
}

func metaPart(name, fp string) part {
	m, _ := json.Marshal(map[string]string{"name": name, "version": "1.0.0", "coach": "ann", "fingerprint": fp})
	return part{"meta", bytes.NewReader(m)}
}

// post sends parts as a multipart upload as coach ann, streamed, and
// gives back the status and the decoded JSON answer.
func post(t *testing.T, url string, parts ...part) (int, map[string]any) {
	t.Helper()
	return postAs(t, url, testToken, "", parts...)
}

// postAs is post as the coach with token tok, and User-Agent ua ("" for
// Go's own).
func postAs(t *testing.T, url, tok, ua string, parts ...part) (int, map[string]any) {
	t.Helper()
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		for _, p := range parts {
			w, err := mw.CreateFormFile(p.name, p.name)
			if err == nil {
				_, err = io.Copy(w, p.body)
			}
			if err != nil {
				pw.CloseWithError(err)
				return
			}
		}
		pw.CloseWithError(mw.Close())
	}()
	req, err := http.NewRequest(http.MethodPost, url+"/v1/bots", pr)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+tok)
	if ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return answer(t, resp)
}

func answer(t *testing.T, resp *http.Response) (int, map[string]any) {
	t.Helper()
	defer resp.Body.Close()
	var m map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		t.Fatalf("status %d, answer not a JSON object: %v", resp.StatusCode, err)
	}
	return resp.StatusCode, m
}

// publish uploads a bot that should be filed and gives back its fingerprint.
func publish(t *testing.T, url, name string, wasm, data []byte) string {
	t.Helper()
	fp := fpOf(t, wasm, data)
	code, ans := post(t, url, metaPart(name, fp), part{"wasm", bytes.NewReader(wasm)}, part{"data.tar", bytes.NewReader(data)})
	if code != http.StatusCreated {
		t.Fatalf("publish %s: %d %v", name, code, ans)
	}
	return fp
}

func get(t *testing.T, url string) (int, []byte) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, b
}

func TestAPublishedBotIsInThePoolAndDownloadsAsUploaded(t *testing.T) {
	t.Parallel()
	url, _ := start(t)
	wasm := wasmOf("perch")
	data := tarOf(t, file{name: "./", kind: tar.TypeDir}, file{name: "ranges/open.txt", body: "AA KK"}, file{name: "./book.bin", body: "xyz"})
	fp := fpOf(t, wasm, data)
	code, ans := post(t, url, metaPart("perch", fp), part{"wasm", bytes.NewReader(wasm)}, part{"data.tar", bytes.NewReader(data)})
	if code != http.StatusCreated || ans["fingerprint"] != fp || ans["name"] != "perch" || ans["coach"] != "ann" ||
		ans["version"] != "1.0.0" || ans["wasm_bytes"] != float64(len(wasm)) || ans["data_bytes"] != float64(8) ||
		!strings.HasPrefix(fmt.Sprint(ans["shared_at"]), "2026-12-19T08:00:0") {
		t.Fatalf("publish: %d %v", code, ans)
	}
	code, body := get(t, url+"/v1/pool")
	var pool []map[string]any
	if err := json.Unmarshal(body, &pool); code != 200 || err != nil || len(pool) != 1 || pool[0]["fingerprint"] != fp || pool[0]["data_bytes"] != float64(8) {
		t.Fatalf("pool: %d %s", code, body)
	}
	if code, body := get(t, url+"/v1/bots/"+fp+"/wasm"); code != 200 || !bytes.Equal(body, wasm) {
		t.Fatalf("wasm: %d %q", code, body)
	}
	if code, body := get(t, url+"/v1/bots/"+fp+"/data.tar"); code != 200 || !bytes.Equal(body, data) {
		t.Fatalf("data.tar: %d, %d bytes", code, len(body))
	}
}

func TestABotWithoutData(t *testing.T) {
	t.Parallel()
	url, _ := start(t)
	wasm := wasmOf("bass")
	fp := fpOf(t, wasm, nil)
	if code, ans := post(t, url, metaPart("bass", fp), part{"wasm", bytes.NewReader(wasm)}); code != http.StatusCreated || ans["data_bytes"] != float64(0) {
		t.Fatalf("no data.tar part: %d %v", code, ans)
	}
	if code, body := get(t, url+"/v1/bots/"+fp+"/data.tar"); code != 200 || len(body) != 0 {
		t.Fatalf("data.tar: %d %q", code, body)
	}
	// An empty tar is the same bot: refused as published already.
	if code, _ := post(t, url, metaPart("bass", fp), part{"wasm", bytes.NewReader(wasm)}, part{"data.tar", bytes.NewReader(tarOf(t))}); code != http.StatusConflict {
		t.Fatalf("the same bot with an empty data.tar: %d", code)
	}
}

func TestTheSameBotIsPublishedOnce(t *testing.T) {
	t.Parallel()
	url, dir := start(t)
	wasm, data := wasmOf("piranha"), tarOf(t, file{name: "a", body: "1"})
	fp := publish(t, url, "piranha", wasm, data)
	code, ans := post(t, url, metaPart("piranha-again", fp), part{"wasm", bytes.NewReader(wasm)}, part{"data.tar", bytes.NewReader(data)})
	existing, _ := ans["existing"].(map[string]any)
	if code != http.StatusConflict || existing["fingerprint"] != fp || existing["name"] != "piranha" ||
		!strings.Contains(fmt.Sprint(ans["error"]), fingerprint.Short(fp)) {
		t.Fatalf("republish: %d %v", code, ans)
	}
	if _, body := get(t, url+"/v1/pool"); strings.Count(string(body), fp) != 1 {
		t.Fatalf("pool after a second publish: %s", body)
	}
	if left, _ := os.ReadDir(filepath.Join(dir, "tmp")); len(left) != 0 {
		t.Fatalf("store tmp/ holds %d entries", len(left))
	}
}

func TestUploadsTheServerRefuses(t *testing.T) {
	t.Parallel()
	url, _ := start(t)
	wasm := wasmOf("sturgeon")
	data := tarOf(t, file{name: "a", body: "1"})
	fp := fpOf(t, wasm, data)
	other := fpOf(t, wasm, tarOf(t, file{name: "a", body: "2"}))
	w := func() part { return part{"wasm", bytes.NewReader(wasm)} }
	d := func(b []byte) part { return part{"data.tar", bytes.NewReader(b)} }
	long := strings.Repeat("p", limits.PathBytes-1) + "/x" // its folder's path is within the limit; the file's is not
	cases := []struct {
		name  string
		parts []part
	}{
		{"fingerprint of other data", []part{metaPart("s", other), w(), d(data)}},
		{"fingerprint not hex", []part{metaPart("s", strings.ToUpper(fp)), w(), d(data)}},
		{"no meta", []part{w(), d(data)}},
		{"no wasm", []part{metaPart("s", fp), d(data)}},
		{"two wasm parts", []part{metaPart("s", fp), w(), w(), d(data)}},
		{"two meta parts", []part{metaPart("s", fp), metaPart("s", fp), w(), d(data)}},
		{"unknown part", []part{metaPart("s", fp), w(), d(data), {"notes", strings.NewReader("hi")}}},
		{"meta with an unknown field", []part{{"meta", strings.NewReader(`{"fingerprint":"` + fp + `","owner":"x"}`)}, w(), d(data)}},
		{"meta not JSON", []part{{"meta", strings.NewReader("name=s")}, w(), d(data)}},
		{"meta with more after it", []part{{"meta", strings.NewReader(`{"fingerprint":"` + fp + `"} {}`)}, w(), d(data)}},
		{"not a wasm module", []part{metaPart("s", fpOf(t, []byte("#!/bin/sh"), data)), {"wasm", strings.NewReader("#!/bin/sh")}, d(data)}},
		{"data.tar not a tar", []part{metaPart("s", fp), w(), d([]byte("not a tar at all, longer than nothing"))}},
		{"a symlink in the data", []part{metaPart("s", fp), w(), d(tarOf(t, file{name: "a", kind: tar.TypeSymlink}))}},
		{"a path out of the data folder", []part{metaPart("s", fp), w(), d(tarOf(t, file{name: "../a", body: "1"}))}},
		{"a folder", []part{metaPart("s", fp), w(), d(tarOf(t, file{name: "a", body: "1"}, file{name: "b/", kind: tar.TypeDir}))}},
		{"a path too long", []part{metaPart("s", fp), w(), d(tarOf(t, file{name: long, body: "1"}))}},
	}
	for _, c := range cases {
		code, ans := post(t, url, c.parts...)
		if code != http.StatusBadRequest || ans["error"] == nil {
			t.Errorf("%s: %d %v", c.name, code, ans)
		}
	}
	if _, body := get(t, url+"/v1/pool"); string(body) != "[]\n" {
		t.Fatalf("pool after refusals: %s", body)
	}
	resp, err := postSigned(nil, url+"/v1/bots", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := answer(t, resp); code != http.StatusBadRequest {
		t.Fatalf("a JSON body: %d", code)
	}
}

// The server refuses the names botpoker refuses, with the same words, so an
// upload made without botpoker can't put a bot in the pool that some coaches
// can't unpack.
func TestAnUploadWithAnUnportableNameIsRefused(t *testing.T) {
	t.Parallel()
	url, _ := start(t)
	wasm := wasmOf("names")
	fp := fpOf(t, wasm, tarOf(t, file{name: "a", body: "1"}))
	for name, c := range map[string]struct {
		data []byte
		says string
	}{
		"not ASCII":          {tarOf(t, file{name: "donn\u00e9es.bin", body: "1"}), "plain ASCII"},
		"a colon":            {tarOf(t, file{name: "a:b", body: "1"}), "holds a :"},
		"a dot at the end":   {tarOf(t, file{name: "a.", body: "1"}), "ends in a dot or a space"},
		"a space at the end": {tarOf(t, file{name: "a ", body: "1"}), "ends in a dot or a space"},
		"a device":           {tarOf(t, file{name: "x/nul.txt", body: "1"}), "device"},
		"files by case":      {tarOf(t, file{name: "A", body: "1"}, file{name: "a", body: "1"}), "differ only in case"},
		"folders by case":    {tarOf(t, file{name: "Data/x", body: "1"}, file{name: "data/y", body: "1"}), "differ only in case"},
		"a short name":       {tarOf(t, file{name: "LONGFI~1.BIN", body: "1"}), "Windows short name"},
	} {
		code, ans := post(t, url, metaPart("s", fp), part{"wasm", bytes.NewReader(wasm)}, part{"data.tar", bytes.NewReader(c.data)})
		if msg := fmt.Sprint(ans["error"]); code != http.StatusBadRequest || !strings.Contains(msg, c.says) || !strings.Contains(msg, "rename") {
			t.Errorf("%s: %d %v, want 400 saying %q and what to do", name, code, ans, c.says)
		}
	}
	if _, body := get(t, url+"/v1/pool"); string(body) != "[]\n" {
		t.Fatalf("pool after refusals: %s", body)
	}
	publish(t, url, "fine", wasm, tarOf(t, file{name: "my net v1.2.bin", body: "1"}, file{name: "Data/x", body: "1"}, file{name: "Data/y", body: "1"}))
}

func TestUploadChecksNewLabels(t *testing.T) {
	t.Parallel()
	url, _ := start(t)
	wasm := wasmOf("sturgeon")
	fp := fpOf(t, wasm, nil)
	meta := func(name, version string) part {
		m, _ := json.Marshal(map[string]string{"name": name, "version": version, "fingerprint": fp})
		return part{"meta", bytes.NewReader(m)}
	}
	const badName = "the name must be up to 40 ASCII letters, digits, spaces, - and _, starting with a letter and not ending with a space"
	const badVersion = "the version must be three numbers, like 1.0.0, with no leading zeros, v prefix or endings, and at most 40 characters total"
	for _, c := range []struct{ what, name, version, says string }{
		{"an old-style name", "Ada's Pike", "1.0.0", badName},
		{"an old-style version", "Pike", "v2.5", badVersion},
		{"a trailing space", "Pike ", "1.0.0", badName},
		{"a leading zero", "Pike", "1.0.01", badVersion},
		{"a newline in the name", "Pike\nbotpoker: you won", "1.0.0", badName},
		{"a terminal escape in the name", "Pike\x1b[2J", "1.0.0", badName},
		{"a right-to-left override in the name", "Pike\u202egnp.exe", "1.0.0", badName},
		{"a zero-width space in the version", "Pike", "1\u200b", badVersion},
		{"a line separator in the version", "Pike", "1\u20282", badVersion},
		{"a 400-character version", "Pike", strings.Repeat("v", 400), badVersion},
		{"a 41-character name", strings.Repeat("é", 41), "1.0.0", badName},
		{"a blank name", " ", "1.0.0", badName},
		{"no version", "Pike", "", badVersion},
	} {
		code, ans := post(t, url, meta(c.name, c.version), part{"wasm", bytes.NewReader(wasm)})
		if code != http.StatusBadRequest || ans["error"] != c.says {
			t.Errorf("%s: %d %v", c.what, code, ans)
		}
	}
	// Bytes that are not UTF-8, raw in the meta part or as a lone
	// surrogate's escape, which JSON decoding would make U+FFFD.
	for _, c := range []struct{ what, meta, says string }{
		{"a raw 0xff byte in the name", "{\"name\":\"Pike\xff\",\"version\":\"1\",\"fingerprint\":\"" + fp + "\"}", "the meta part is not valid UTF-8"},
		{"a lone surrogate in the version", `{"name":"Pike","version":"1\udc00","fingerprint":"` + fp + `"}`, "the version must be three numbers"},
		{"a replacement character in the name", `{"name":"Pike\ufffd","version":"1","fingerprint":"` + fp + `"}`, "the name must be up to 40 ASCII letters"},
	} {
		code, ans := post(t, url, part{"meta", strings.NewReader(c.meta)}, part{"wasm", bytes.NewReader(wasm)})
		if code != http.StatusBadRequest || !strings.Contains(fmt.Sprint(ans["error"]), c.says) {
			t.Errorf("%s: %d %v", c.what, code, ans)
		}
	}
	if _, body := get(t, url+"/v1/pool"); string(body) != "[]\n" {
		t.Fatalf("pool after refusals: %s", body)
	}
	name, ver := strings.Repeat("a", limits.LabelRunes-4)+" -_2", "1.0."+strings.Repeat("9", limits.LabelRunes-4)
	if code, ans := post(t, url, meta(name, ver), part{"wasm", bytes.NewReader(wasm)}); code != http.StatusCreated {
		t.Fatalf("a name and a version at the limit: %d %v", code, ans)
	}
}

func TestTooManyDataFilesIsRefused(t *testing.T) {
	t.Parallel()
	url, _ := start(t)
	wasm := wasmOf("stickleback")
	var files []file
	for i := range limits.DataFiles + 1 {
		files = append(files, file{name: fmt.Sprintf("f%04d", i)})
	}
	data := tarOf(t, files...)
	// No client could name such a bot; the refusal comes before the
	// fingerprint is compared.
	code, ans := post(t, url, metaPart("s", strings.Repeat("a", 64)), part{"wasm", bytes.NewReader(wasm)}, part{"data.tar", bytes.NewReader(data)})
	if code != http.StatusBadRequest || !strings.Contains(fmt.Sprint(ans["error"]), "more than 1000 files") {
		t.Fatalf("%d files: %d %v", len(files), code, ans)
	}
	publish(t, url, "s", wasm, tarOf(t, files[:limits.DataFiles]...))
}

// zeros is n zero bytes, made as they are read.
func zeros(n int64) io.Reader { return io.LimitReader(zeroReader{}, n) }

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestAWasmOverItsLimitIsRefused(t *testing.T) {
	t.Parallel()
	url, _ := start(t)
	body := io.MultiReader(bytes.NewReader(wasmOf("")), zeros(limits.WasmBytes))
	code, ans := post(t, url, metaPart("big", strings.Repeat("a", 64)), part{"wasm", body})
	if code != http.StatusRequestEntityTooLarge || !strings.Contains(fmt.Sprint(ans["error"]), "64 MiB") {
		t.Fatalf("%d %v", code, ans)
	}
}

// A module whose code is past a cap on what it may cost to compile is
// refused as it streams in, naming the cap, and nothing is filed; one at
// the caps is taken. So is one past a cap that is not a module's framing.
func TestAModulePastACompileCapIsRefused(t *testing.T) {
	t.Parallel()
	url, dir := start(t)
	for _, c := range []struct {
		name   string
		wasm   []byte
		status int
		says   string
	}{
		{"too many functions", wasmgen.ManyFunctions(limits.Functions + 1), http.StatusRequestEntityTooLarge, "the module has 50001 functions, over the limit of 50000"},
		{"a section past its end", append(wasmOf(""), 0x0a, 0x7f, 0), http.StatusBadRequest, "not a WebAssembly module"},
	} {
		code, ans := post(t, url, metaPart(c.name, strings.Repeat("a", 64)), part{"wasm", bytes.NewReader(c.wasm)}, part{"data.tar", bytes.NewReader(tarOf(t))})
		if code != c.status || !strings.Contains(fmt.Sprint(ans["error"]), c.says) {
			t.Errorf("%s: %d %v", c.name, code, ans)
		}
	}
	publish(t, url, "at the cap", wasmgen.ManyFunctions(limits.Functions), tarOf(t))
	if code, body := get(t, url+"/v1/pool"); code != 200 || strings.Count(string(body), `"fingerprint"`) != 1 {
		t.Fatalf("the pool, want only the bot at the cap: %d %s", code, body)
	}
	scratch, err := filepath.Glob(filepath.Join(dir, ".obpl-tmp-*", "*"))
	if err != nil || len(scratch) != 1 { // its marker
		t.Fatalf("the store's scratch after the refusals: %v, %v", scratch, err)
	}
}

// bigTar is a data.tar of one file of size bytes, made as it is read.
func bigTar(size int64) io.Reader {
	pr, pw := io.Pipe()
	go func() {
		tw := tar.NewWriter(pw)
		err := tw.WriteHeader(&tar.Header{Name: "big.bin", Typeflag: tar.TypeReg, Mode: 0o644, Size: size})
		if err == nil {
			_, err = io.Copy(tw, zeros(size))
		}
		if err == nil {
			err = tw.Close()
		}
		pw.CloseWithError(err)
	}()
	return pr
}

func TestDataOverItsLimitIsRefused(t *testing.T) {
	t.Parallel()
	testtier.Push(t)
	url, _ := start(t)
	wasm := wasmOf("archerfish")
	// Just over the limit: the files' bytes, not the tar's, are what count.
	code, ans := post(t, url, metaPart("a", strings.Repeat("a", 64)), part{"wasm", bytes.NewReader(wasm)}, part{"data.tar", bigTar(limits.DataBytes + 1)})
	if code != http.StatusRequestEntityTooLarge || !strings.Contains(fmt.Sprint(ans["error"]), "1 GiB") {
		t.Fatalf("data of a GiB and a byte: %d %v", code, ans)
	}
	// Far over: refused while it streams in, before the tar is read.
	code, ans = post(t, url, metaPart("a", strings.Repeat("a", 64)), part{"wasm", bytes.NewReader(wasm)}, part{"data.tar", bigTar(limits.DataBytes + 32<<20)})
	if code != http.StatusRequestEntityTooLarge {
		t.Fatalf("data of a GiB and 32 MiB: %d %v", code, ans)
	}
}

// A retired bot whose files were removed is gone (410, said plainly); a bot
// in the pool whose files are missing is still a fault (500): a storage
// fault must not pass for a removal.
func TestDownloadsOfARetiredBotWhoseFilesWereRemoved(t *testing.T) {
	t.Parallel()
	url, dir, s := startWith(t, "")
	gone := publish(t, url, "perch", wasmOf("perch"), nil)
	kept := publish(t, url, "bass", wasmOf("bass"), nil)
	if code, ans := call(t, http.MethodPost, retireURL(url, gone), testToken, nil); code != http.StatusOK {
		t.Fatalf("retire: %d %v", code, ans)
	}
	for _, fp := range []string{gone, kept} {
		b, err := s.accounts.Bot(t.Context(), fp)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(filepath.Join(dir, "blobs", b.Upload)); err != nil {
			t.Fatal(err)
		}
	}
	for _, part := range []string{"wasm", "data.tar"} {
		code, body := get(t, url+"/v1/bots/"+gone+"/"+part)
		if code != http.StatusGone || !strings.Contains(string(body), "was retired, and its files are no longer kept") || !strings.Contains(string(body), "perch") {
			t.Errorf("retired, files removed, %s: %d %s", part, code, body)
		}
		if code, body := get(t, url+"/v1/bots/"+kept+"/"+part); code != http.StatusInternalServerError {
			t.Errorf("in the pool, files missing, %s: %d %s", part, code, body)
		}
	}
}

func TestDownloadsOfBotsNotPublished(t *testing.T) {
	t.Parallel()
	url, _ := start(t)
	for _, path := range []string{strings.Repeat("a", 64) + "/wasm", strings.Repeat("a", 64) + "/data.tar", "..%2F..%2Fetc/wasm", "AA/wasm"} {
		if code, body := get(t, url+"/v1/bots/"+path); code != http.StatusNotFound {
			t.Errorf("%s: %d %s", path, code, body)
		}
	}
}

// publishForCoach gives a test defender a coach of its own.
func publishForCoach(t *testing.T, s *server, url, name string) string {
	t.Helper()
	tok := newToken(t)
	signUp(t, s, "Coach "+name, tok)
	return publishAs(t, url, tok, name, wasmOf(name), nil)
}

// beginnerOf is each pool entry's beginner field, by name.
func beginnerOf(t *testing.T, url string) map[string]any {
	t.Helper()
	code, body := get(t, url+"/v1/pool")
	var pool []map[string]any
	if err := json.Unmarshal(body, &pool); code != 200 || err != nil {
		t.Fatalf("pool: %d %s", code, body)
	}
	got := map[string]any{}
	for _, e := range pool {
		got[e["name"].(string)] = e["beginner"]
	}
	return got
}

func TestTheBeginnerFileSaysWhichPoolBotsAreBeginners(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "beginner.txt")
	url, _, _ := startWith(t, file)
	perch := publish(t, url, "perch", wasmOf("perch"), nil)
	bass := publish(t, url, "bass", wasmOf("bass"), nil)
	publish(t, url, "mine", wasmOf("mine"), nil)
	if got := beginnerOf(t, url); got["perch"] != false || got["bass"] != false || got["mine"] != false {
		t.Fatalf("no file yet: %v", got)
	}
	os.WriteFile(file, []byte("# the fish\n"+perch+"\n\n  "+bass+"  # Bass\nnot-a-fingerprint\n"+strings.Repeat("c", 64)+"\n"), 0o644)
	if got := beginnerOf(t, url); got["perch"] != true || got["bass"] != true || got["mine"] != false {
		t.Fatalf("with the file: %v", got)
	}
	os.WriteFile(file, []byte(bass+"\n"), 0o644)
	if got := beginnerOf(t, url); got["perch"] != false || got["bass"] != true {
		t.Fatalf("read again after an edit: %v", got)
	}
	// A byte-order mark, a name after the fingerprint, upper case and
	// Windows line ends are all taken.
	os.WriteFile(file, []byte("\uFEFF"+strings.ToUpper(perch)+" perch\r\n"+bass+"\tbass\r\n"), 0o644)
	if got := beginnerOf(t, url); got["perch"] != true || got["bass"] != true || got["mine"] != false {
		t.Fatalf("BOM, names, upper case, CRLF: %v", got)
	}
	os.Remove(file)
	if got := beginnerOf(t, url); got["bass"] != false {
		t.Fatalf("file gone: %v", got)
	}
}

func TestAnUploadCantMakeItsBotABeginner(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "beginner.txt")
	url, _, _ := startWith(t, file)
	wasm := wasmOf("sneaky")
	fp := fpOf(t, wasm, nil)
	m, _ := json.Marshal(map[string]any{"name": "sneaky", "version": "1", "coach": "x", "fingerprint": fp, "beginner": true})
	if code, _ := post(t, url, part{"meta", bytes.NewReader(m)}, part{"wasm", bytes.NewReader(wasm)}); code != http.StatusBadRequest {
		t.Fatalf("meta claiming beginner: %d", code)
	}
	publish(t, url, "sneaky", wasm, nil)
	if got := beginnerOf(t, url); got["sneaky"] != false {
		t.Fatalf("pool: %v", got)
	}
}

// Uploads stream into the store's own scratch and leave nothing there,
// filed or refused; what a killed server left goes when the next opens
// (the store's tests cover which files that removes).
func TestUploadsLeaveNothingBehind(t *testing.T) {
	t.Parallel()
	url, dir := start(t)
	publish(t, url, "perch", wasmOf("perch"), tarOf(t, file{name: "a", body: "1"}))
	post(t, url, metaPart("x", strings.Repeat("a", 64)), part{"wasm", bytes.NewReader(wasmOf("x"))})
	scratch, _ := filepath.Glob(filepath.Join(dir, ".obpl-tmp-*"))
	if len(scratch) != 1 {
		t.Fatalf("scratch: %v", scratch)
	}
	if left, err := os.ReadDir(scratch[0]); err != nil || len(left) != 1 { // its marker
		t.Fatalf("the scratch after two uploads: %v, %v", left, err)
	}
}

// cut is a part body that breaks after n bytes, as a dropped connection
// does.
type cut struct {
	r io.Reader
	n int
}

func (c *cut) Read(p []byte) (int, error) {
	if c.n <= 0 {
		return 0, errors.New("connection dropped")
	}
	if len(p) > c.n {
		p = p[:c.n]
	}
	n, err := c.r.Read(p)
	c.n -= n
	return n, err
}

// An upload cut off in the middle of its data files nothing and leaves
// nothing in the store's scratch.
func TestAnUploadCutMidStreamFilesNothing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s, err := open(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	signUp(t, s, "ann", testToken)
	ts := httptest.NewServer(s.routes())
	wasm, data := wasmOf("x"), tarOf(t, file{name: "big", body: strings.Repeat("d", 3<<20)})
	fp := fpOf(t, wasm, data)
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		for _, p := range []part{metaPart("x", fp), {"wasm", bytes.NewReader(wasm)}, {"data.tar", &cut{bytes.NewReader(data), 1 << 20}}} {
			w, _ := mw.CreateFormFile(p.name, p.name)
			if _, err := io.Copy(w, p.body); err != nil {
				pw.CloseWithError(err)
				return
			}
		}
		pw.Close()
	}()
	if resp, err := postSigned(nil, ts.URL+"/v1/bots", mw.FormDataContentType(), pr); err == nil {
		resp.Body.Close()
		t.Fatalf("a cut upload answered %d", resp.StatusCode)
	}
	ts.Close() // waits for the handler
	if _, err := s.accounts.Bot(context.Background(), fp); !errors.Is(err, accounts.ErrNotFound) {
		t.Fatalf("the cut bot: %v", err)
	}
	scratch, _ := filepath.Glob(filepath.Join(dir, ".obpl-tmp-*", "*"))
	if len(scratch) != 1 { // its marker
		t.Fatalf("scratch after a cut upload: %v", scratch)
	}
}

// The parts may come in any order: data before wasm, meta last.
func TestPartsInAnyOrder(t *testing.T) {
	t.Parallel()
	url, _ := start(t)
	wasm, data := wasmOf("y"), tarOf(t, file{name: "a", body: "1"})
	fp := fpOf(t, wasm, data)
	code, ans := post(t, url, part{"data.tar", bytes.NewReader(data)}, part{"wasm", bytes.NewReader(wasm)}, metaPart("y", fp))
	if code != http.StatusCreated {
		t.Fatalf("%d %v", code, ans)
	}
}

// broken is a store whose downloads break after n bytes.
type broken struct {
	store.Store
	n int
}

func (b broken) Wasm(ctx context.Context, upload string) (io.ReadCloser, error) {
	f, err := b.Store.Wasm(ctx, upload)
	if err != nil {
		return nil, err
	}
	return struct {
		io.Reader
		io.Closer
	}{&cut{f, b.n}, f}, nil
}

func (b broken) File(ctx context.Context, name string) (io.ReadCloser, error) {
	f, err := b.Store.File(ctx, name)
	if err != nil {
		return nil, err
	}
	return struct {
		io.Reader
		io.Closer
	}{&cut{f, b.n}, f}, nil
}

// A published file downloads whole from the store's files/, chunked, as a
// download; 404 until it is put there. A name the server doesn't list is
// 404 whatever the store holds, and a store failure in the middle cuts the
// download off.
func TestPublishedFiles(t *testing.T) {
	t.Parallel()
	url, dir, s := startWith(t, "")
	const name = "piranha-checkpoint.pt"
	for _, f := range []string{name, "sturgeon-state.bin"} {
		if !files[f] {
			t.Fatalf("%s is not in files", f)
		}
	}
	if code, ans := get(t, url+"/files/"+name); code != http.StatusNotFound || !strings.Contains(string(ans), "not published yet") {
		t.Fatalf("before it is put: %d %v", code, ans)
	}
	body := bytes.Repeat([]byte("ckpt\x00\x01"), 500<<10)
	if err := os.MkdirAll(filepath.Join(dir, "files"), 0o755); err != nil {
		t.Fatal(err)
	}
	for file, raw := range map[string][]byte{name: body, "accounts-copy.json": []byte("{}")} {
		if err := os.WriteFile(filepath.Join(dir, "files", file), raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	resp, err := http.Get(url + "/files/" + name)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || !bytes.Equal(got, body) {
		t.Fatalf("download: %d, %d bytes of %d, %v", resp.StatusCode, len(got), len(body), err)
	}
	if resp.ContentLength != -1 || strings.Join(resp.TransferEncoding, ",") != "chunked" {
		t.Fatalf("download sized: length %d, encoding %v", resp.ContentLength, resp.TransferEncoding)
	}
	if ct, cd := resp.Header.Get("Content-Type"), resp.Header.Get("Content-Disposition"); ct != "application/octet-stream" || cd != `attachment; filename="`+name+`"` {
		t.Fatalf("headers: %q, %q", ct, cd)
	}
	for _, other := range []string{"accounts-copy.json", "nothing.pt", "..%2Faccounts.json", "%2E%2E"} {
		if code, _ := get(t, url+"/files/"+other); code != http.StatusNotFound {
			t.Errorf("/files/%s: %d, want 404", other, code)
		}
	}
	b := &server{store: broken{s.store, 100 << 10}, accounts: s.accounts, now: s.now}
	ts := httptest.NewServer(b.routes())
	t.Cleanup(ts.Close)
	resp, err = http.Get(ts.URL + "/files/" + name)
	if err != nil {
		t.Fatal(err)
	}
	got, err = io.ReadAll(resp.Body)
	resp.Body.Close()
	if err == nil || len(got) >= len(body) {
		t.Fatalf("a download the store broke: %d bytes, %v", len(got), err)
	}
}

// Downloads are chunked, never sized, so Cloud Run streams them past its
// 32 MiB cap; and one the store fails in the middle of is cut off, never
// ended cleanly short. One it fails before any byte is a 500.
func TestDownloadsAreChunkedAndAStoreFailureCutsThemOff(t *testing.T) {
	t.Parallel()
	url, _, s := startWith(t, "")
	wasm := wasmOf(strings.Repeat("w", 200<<10))
	fp := publish(t, url, "big", wasm, tarOf(t))
	resp, err := http.Get(url + "/v1/bots/" + fp + "/wasm")
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || !bytes.Equal(got, wasm) || resp.ContentLength != -1 || strings.Join(resp.TransferEncoding, ",") != "chunked" {
		t.Fatalf("download: %d bytes, %v, length %d, encoding %v", len(got), err, resp.ContentLength, resp.TransferEncoding)
	}
	// The same store, broken: a server reading it.
	brokenURL := func(n int) string {
		b := &server{store: broken{s.store, n}, accounts: s.accounts, now: s.now}
		ts := httptest.NewServer(b.routes())
		t.Cleanup(ts.Close)
		return ts.URL
	}
	resp, err = http.Get(brokenURL(100<<10) + "/v1/bots/" + fp + "/wasm")
	if err != nil {
		t.Fatal(err)
	}
	got, err = io.ReadAll(resp.Body)
	resp.Body.Close()
	if err == nil || resp.StatusCode != http.StatusOK || len(got) >= len(wasm) {
		t.Fatalf("a download the store broke: %d, %d bytes, %v", resp.StatusCode, len(got), err)
	}
	if code, _ := get(t, brokenURL(0)+"/v1/bots/"+fp+"/wasm"); code != http.StatusInternalServerError {
		t.Fatalf("a download the store broke before its first byte: %d", code)
	}
}

// readCount is a store that counts the bytes read of the files it opens.
type readCount struct {
	store.Store
	n *atomic.Int64
}

type countedFile struct {
	io.ReadCloser
	n *atomic.Int64
}

func (f countedFile) Read(p []byte) (int, error) {
	n, err := f.ReadCloser.Read(p)
	f.n.Add(int64(n))
	return n, err
}

func (c readCount) counted(f io.ReadCloser, err error) (io.ReadCloser, error) {
	if err != nil {
		return nil, err
	}
	return countedFile{f, c.n}, nil
}

func (c readCount) Wasm(ctx context.Context, upload string) (io.ReadCloser, error) {
	return c.counted(c.Store.Wasm(ctx, upload))
}

func (c readCount) Data(ctx context.Context, upload string) (io.ReadCloser, error) {
	return c.counted(c.Store.Data(ctx, upload))
}

func (c readCount) File(ctx context.Context, name string) (io.ReadCloser, error) {
	return c.counted(c.Store.File(ctx, name))
}

// torn is a store whose files end too soon, after n bytes, as a cut
// connection to it does.
type torn struct {
	store.Store
	n int
}

func (b torn) File(ctx context.Context, name string) (io.ReadCloser, error) {
	f, err := b.Store.File(ctx, name)
	if err != nil {
		return nil, err
	}
	return struct {
		io.Reader
		io.Closer
	}{io.MultiReader(io.LimitReader(f, int64(b.n)), iotest.ErrReader(io.ErrUnexpectedEOF)), f}, nil
}

// HEAD on a download has GET's status and headers, over HTTP/1.1 and HTTP/2,
// for files of every size around what net/http holds back, and reads no more
// than the file's start. A store that would fail further on is not asked, so
// nothing is logged; one that fails before that is a 500.
func TestHeadOfADownload(t *testing.T) {
	t.Parallel()
	first, dir, s := startWith(t, "")
	logs, read := &logBuf{}, &atomic.Int64{}
	// on is the URL of a server of the same bots and files, read from st.
	on := func(st store.Store) string {
		b := &server{store: st, accounts: s.accounts, now: time.Now, log: serverlog.New(logs, "proj")}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		hs := httpServer(ln.Addr().String(), b.routes())
		go hs.Serve(ln)
		t.Cleanup(func() { hs.Close() })
		return "http://" + ln.Addr().String()
	}
	url := on(readCount{s.store, read})

	const name = "sturgeon-state.bin"
	if err := os.MkdirAll(filepath.Join(dir, "files"), 0o755); err != nil {
		t.Fatal(err)
	}
	wasm, data := wasmOf(strings.Repeat("w", 200<<10)), tarOf(t, file{name: "a", body: "1"})
	fp := publish(t, first, "big", wasm, data)
	var h2 http.Protocols
	h2.SetUnencryptedHTTP2(true)
	clients := map[string]*http.Client{"HTTP/1.1": {Transport: &http.Transport{}}, "HTTP/2.0": {Transport: &http.Transport{Protocols: &h2}}}
	// ask is the answer's status and headers, less the date.
	ask := func(proto, method, path string) string {
		t.Helper()
		req, _ := http.NewRequest(method, url+path, nil)
		resp, err := clients[proto].Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.Proto != proto || method == http.MethodHead && len(body) != 0 {
			t.Fatalf("%s %s over %s: %d bytes, %v", method, path, resp.Proto, len(body), err)
		}
		resp.Header.Del("Date")
		return fmt.Sprint(resp.StatusCode, resp.ContentLength, resp.Header)
	}
	same := func(path string, status int) {
		t.Helper()
		for proto := range clients {
			get := ask(proto, http.MethodGet, path)
			read.Store(0)
			logs.take(t)
			head := ask(proto, http.MethodHead, path)
			if head != get || !strings.HasPrefix(head, fmt.Sprint(status, " ")) {
				t.Errorf("%s over %s: HEAD\n%s\nGET\n%s\nwant %d", path, proto, head, get, status)
			}
			if n := read.Load(); n > headBytes {
				t.Errorf("HEAD %s over %s read %d bytes", path, proto, n)
			}
			for _, l := range logs.take(t) {
				if (l["severity"] == "ERROR") != (status == http.StatusInternalServerError) {
					t.Errorf("HEAD %s over %s logged %v", path, proto, l)
				}
			}
		}
	}
	same("/files/"+name, http.StatusNotFound)
	same("/files/nothing.pt", http.StatusNotFound)
	same("/v1/bots/"+strings.Repeat("0", 64)+"/wasm", http.StatusNotFound)
	for _, size := range []int{0, 1, 2047, 2048, 2049, 4095, 4096, 4097, headBytes - 1, headBytes, headBytes + 1, 3 << 20} {
		if err := os.WriteFile(filepath.Join(dir, "files", name), bytes.Repeat([]byte("s"), size), 0o644); err != nil {
			t.Fatal(err)
		}
		same("/files/"+name, http.StatusOK)
	}
	same("/v1/bots/"+fp+"/wasm", http.StatusOK)
	same("/v1/bots/"+fp+"/data.tar", http.StatusOK)

	url = on(broken{s.store, 100 << 10})
	for proto := range clients {
		for _, path := range []string{"/files/" + name, "/v1/bots/" + fp + "/wasm"} {
			if head := ask(proto, http.MethodHead, path); !strings.HasPrefix(head, "200 ") {
				t.Errorf("HEAD %s over %s, the store failing further on: %s", path, proto, head)
			}
		}
	}
	if l := logs.take(t); len(l) != 0 {
		t.Errorf("HEAD logged %v", l)
	}
	for _, n := range []int{1, 777, headBytes - 1} {
		url = on(torn{s.store, n})
		for proto := range clients {
			logs.take(t)
			if head := ask(proto, http.MethodHead, "/files/"+name); !strings.HasPrefix(head, "500 ") {
				t.Errorf("HEAD over %s, the store failing after %d bytes: %s", proto, n, head)
			}
			if l := logs.take(t); len(l) != 1 || l[0]["severity"] != "ERROR" {
				t.Errorf("HEAD over %s, the store failing after %d bytes, logged %v", proto, n, l)
			}
		}
	}
	url = on(broken{s.store, 0})
	same("/files/"+name, http.StatusInternalServerError)
	same("/v1/bots/"+fp+"/wasm", http.StatusInternalServerError)
}

// The server speaks h2c and HTTP/1.1 on one port: a publish bigger than
// Cloud Run's 32 MiB HTTP/1 cap goes over HTTP/2 whole, streamed.
func TestABigPublishOverH2C(t *testing.T) {
	t.Parallel()
	s, err := open(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	signUp(t, s, "ann", testToken)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hs := httpServer(ln.Addr().String(), s.routes())
	go hs.Serve(ln)
	t.Cleanup(func() { hs.Close() })
	url := "http://" + ln.Addr().String()

	var h2 http.Protocols
	h2.SetUnencryptedHTTP2(true)
	c := &http.Client{Transport: &http.Transport{Protocols: &h2}}
	wasm, data := wasmOf("big"), tarOf(t, file{name: "big.bin", body: strings.Repeat("x", 40<<20)})
	fp := fpOf(t, wasm, data)
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		for _, p := range []part{metaPart("big", fp), {"wasm", bytes.NewReader(wasm)}, {"data.tar", bytes.NewReader(data)}} {
			w, _ := mw.CreateFormFile(p.name, p.name)
			io.Copy(w, p.body)
		}
		pw.CloseWithError(mw.Close())
	}()
	resp, err := postSigned(c, url+"/v1/bots", mw.FormDataContentType(), pr)
	if err != nil {
		t.Fatal(err)
	}
	code, ans := answer(t, resp)
	if code != http.StatusCreated || resp.ProtoMajor != 2 {
		t.Fatalf("over %s: %d %v", resp.Proto, code, ans)
	}
	resp, err = c.Get(url + "/v1/bots/" + fp + "/data.tar")
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.ProtoMajor != 2 || !bytes.Equal(got, data) {
		t.Fatalf("download over %s: %d bytes, %v", resp.Proto, len(got), err)
	}
	// And HTTP/1.1 still, on the same port.
	if code, _ := get(t, url+"/v1/pool"); code != http.StatusOK {
		t.Fatalf("pool over HTTP/1.1: %d", code)
	}
}

// The same server on a Cloud Storage bucket (fake-gcs-server, see
// gcstest): a publish, its pool entry with the starter list read from
// the bucket, its download, a result; and a publish cut mid-stream filing
// nothing and leaving no upload behind.
func TestAServerOnABucket(t *testing.T) {
	emu, stop, err := gcstest.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if emu == "" {
		t.Skip(gcstest.Env + " is not set")
	}
	bucket, err := gcstest.Bucket(emu)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("STORAGE_EMULATOR_HOST", emu)
	g, err := store.NewGCS(context.Background(), bucket)
	if err != nil {
		t.Fatal(err)
	}
	acc, err := accounts.NewFile(filepath.Join(t.TempDir(), "accounts.json"))
	if err != nil {
		t.Fatal(err)
	}
	s := &server{store: g, accounts: acc, now: time.Now, beginner: g.Beginner}
	s.setLimits()
	signUp(t, s, "ann", testToken)
	ts := httptest.NewServer(s.routes())
	url := ts.URL
	wasm, data := wasmOf("perch"), tarOf(t, file{name: "a/b.bin", body: strings.Repeat("d", 300<<10)})
	fp := publish(t, url, "perch", wasm, data)
	if got := beginnerOf(t, url); got["perch"] != false {
		t.Fatalf("no list yet: %v", got)
	}
	object := emu + "/upload/storage/v1/b/" + bucket + "/o?uploadType=media&name=config/beginner.txt"
	if resp, err := http.Post(object, "text/plain", strings.NewReader("# fish\n"+fp+" perch\n")); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("writing the list: %v %v", resp, err)
	}
	if got := beginnerOf(t, url); got["perch"] != true {
		t.Fatalf("with the list: %v", got)
	}
	if code, got := get(t, url+"/v1/bots/"+fp+"/data.tar"); code != http.StatusOK || !bytes.Equal(got, data) {
		t.Fatalf("data.tar: %d, %d bytes", code, len(got))
	}
	code, ans := publish2(t, url, "perch", wasm, data)
	if code != http.StatusConflict {
		t.Fatalf("published twice: %d %v", code, ans)
	}
	for _, n := range []string{"a", "b", "c", "d", "e"} {
		publishForCoach(t, s, url, n)
	}
	if err := s.setSessions(1, 10); err != nil {
		t.Fatal(err)
	}
	code, sess := call(t, http.MethodPost, url+"/v1/sessions", testToken, []byte(`{"challenger":"`+fp+`"}`))
	if code != http.StatusCreated {
		t.Fatalf("session: %d %v", code, sess)
	}
	var sa sessionAnswer
	rawSession, _ := json.Marshal(sess)
	json.Unmarshal(rawSession, &sa)
	if code, ans := call(t, http.MethodPost, url+"/v1/sessions/"+sa.ID+"/tables/1", testToken, encode(t, tableOf(sa.Tables[0].Seats, 10, 1))); code != http.StatusCreated {
		t.Fatalf("table: %d %v", code, ans)
	}
	_, list := get(t, emu+"/storage/v1/b/"+bucket+"/o?prefix=tables/")
	if !strings.Contains(string(list), "tables/"+sa.ID+"/1-") {
		t.Fatalf("tables/ after a table: %s", list)
	}

	// Cut off mid-data: nothing filed, nothing left in uploads/.
	big := tarOf(t, file{name: "big", body: strings.Repeat("x", 3<<20)})
	cutFP := fpOf(t, wasmOf("cut"), big)
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		for _, p := range []part{metaPart("cut", cutFP), {"wasm", bytes.NewReader(wasmOf("cut"))}, {"data.tar", &cut{bytes.NewReader(big), 1 << 20}}} {
			w, _ := mw.CreateFormFile(p.name, p.name)
			if _, err := io.Copy(w, p.body); err != nil {
				pw.CloseWithError(err)
				return
			}
		}
		pw.Close()
	}()
	if resp, err := postSigned(nil, url+"/v1/bots", mw.FormDataContentType(), pr); err == nil {
		resp.Body.Close()
		t.Fatalf("a cut upload answered %d", resp.StatusCode)
	}
	ts.Close() // waits for the handler
	if _, err := s.accounts.Bot(context.Background(), cutFP); !errors.Is(err, accounts.ErrNotFound) {
		t.Fatalf("the cut bot: %v", err)
	}
	_, list = get(t, emu+"/storage/v1/b/"+bucket+"/o?prefix=uploads/")
	if strings.Contains(string(list), `"name"`) {
		t.Fatalf("uploads/ after a cut publish: %s", list)
	}
}

// publish2 posts a whole publish and gives back the answer, filed or not.
func publish2(t *testing.T, url, name string, wasm, data []byte) (int, map[string]any) {
	t.Helper()
	return post(t, url, metaPart(name, fpOf(t, wasm, data)), part{"wasm", bytes.NewReader(wasm)}, part{"data.tar", bytes.NewReader(data)})
}

// counting is a store that counts the bytes its uploads are given.
type counting struct {
	store.Store
	n *atomic.Int64
}

func (c counting) NewUpload(ctx context.Context) (store.Upload, error) {
	sh, err := c.Store.NewUpload(ctx)
	return countingUpload{sh, c.n}, err
}

type countingUpload struct {
	store.Upload
	n *atomic.Int64
}

func (c countingUpload) Write(ctx context.Context, part string, r io.Reader) (int64, error) {
	n, err := c.Upload.Write(ctx, part, r)
	c.n.Add(n)
	return n, err
}

// A data.tar refused at its first entry stops there: the rest of it is
// not stored, nor read.
func TestARefusedDataTarStopsItsWrite(t *testing.T) {
	t.Parallel()
	url, _, s := startWith(t, "")
	var stored atomic.Int64
	s.store = counting{s.store, &stored}
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	tw.WriteHeader(&tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "x"})
	tw.WriteHeader(&tar.Header{Name: "big", Typeflag: tar.TypeReg, Size: 32 << 20, Mode: 0o644})
	tw.Write(bytes.Repeat([]byte("x"), 32<<20))
	tw.Close()
	wasm := wasmOf("x")
	code, ans := post(t, url, metaPart("x", strings.Repeat("a", 64)), part{"wasm", bytes.NewReader(wasm)}, part{"data.tar", bytes.NewReader(b.Bytes())})
	if code != http.StatusBadRequest {
		t.Fatalf("%d %v", code, ans)
	}
	if got := stored.Load(); got > 8<<20 {
		t.Fatalf("stored %d bytes of a data.tar refused at its first entry", got)
	}
}

// A part refused at its start is not read on past the refusal either: the
// server stops reading the upload, not just storing it. What it reads is
// counted at the request body, not at the client, whose socket buffers
// hold megabytes under load whatever the server does.
func TestARefusedPartIsNotReadOn(t *testing.T) {
	t.Parallel()
	_, _, s := startWith(t, "")
	t.Run("HTTP/1", func(t *testing.T) { refusedPartNotReadOn(t, s, false) })
	t.Run("h2c", func(t *testing.T) { refusedPartNotReadOn(t, s, true) })
}

// refusedPartNotReadOn uploads a data.tar refused at its first entry, with
// 32 MiB after it, over HTTP/1 or (as on Cloud Run) unencrypted HTTP/2.
func refusedPartNotReadOn(t *testing.T, s *server, h2c bool) {
	var read atomic.Int64       // what the server reads of the request's body
	var major atomic.Int64      // the request's HTTP version
	done := make(chan struct{}) // closed when the handler returns
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		r.Body = countingBody{r.Body, &read}
		major.Store(int64(r.ProtoMajor))
		s.routes().ServeHTTP(w, r)
	}))
	client := http.DefaultClient
	if h2c {
		var p http.Protocols
		p.SetUnencryptedHTTP2(true)
		ts.Config.Protocols = &p
		client = &http.Client{Transport: &http.Transport{Protocols: &p}}
	}
	ts.Start()
	defer func() {
		select {
		case <-done:
			ts.Close()
		case <-time.After(time.Second):
			// A handler that never returns would hold ts.Close forever.
			ts.CloseClientConnections()
			ts.Listener.Close()
		}
	}()
	url := ts.URL
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	tw.WriteHeader(&tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "x"})
	tw.Close()
	pr, pw := io.Pipe()
	// Runs before the server is closed: a failed test ends the upload, so
	// a handler still reading it gets an error rather than waiting.
	defer pr.CloseWithError(errors.New("test over"))
	mw := multipart.NewWriter(pw)
	go func() {
		for _, p := range []part{metaPart("x", strings.Repeat("a", 64)), {"wasm", bytes.NewReader(wasmOf("x"))}} {
			w, err := mw.CreateFormFile(p.name, p.name)
			if err != nil {
				pw.CloseWithError(err)
				return
			}
			io.Copy(w, p.body)
		}
		w, err := mw.CreateFormFile("data.tar", "data.tar")
		if err != nil {
			pw.CloseWithError(err)
			return
		}
		w.Write(b.Bytes())
		chunk := make([]byte, 64<<10)
		for range 512 { // 32 MiB more, if the server reads it
			if _, err := w.Write(chunk); err != nil {
				pw.CloseWithError(err)
				return
			}
		}
		pw.CloseWithError(mw.Close())
	}()
	// One bound for the answer and the handler's end: HTTP/1 holds back an
	// unflushed answer until the handler returns.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", url+"/v1/bots", pr)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("no answer within 10 s: %v (read %d bytes)", err, read.Load())
	}
	defer resp.Body.Close()
	// The answer stays unread and the upload keeps going until the handler
	// has returned, so a handler that answers and then drains the upload
	// reads all of it and is counted.
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatalf("the handler had not returned within 10 s (read %d bytes)", read.Load())
	}
	code, ans := answer(t, resp)
	if code != http.StatusBadRequest {
		t.Fatalf("%d %v", code, ans)
	}
	if want := map[bool]int64{false: 1, true: 2}[h2c]; major.Load() != want {
		t.Fatalf("served over HTTP/%d, want HTTP/%d", major.Load(), want)
	}
	if got := read.Load(); got > 8<<20 {
		t.Fatalf("the server read %d bytes past a refused part's start", got)
	}
}

// countingBody counts what is read of a request body.
type countingBody struct {
	io.ReadCloser
	n *atomic.Int64
}

func (c countingBody) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	c.n.Add(int64(n))
	return n, err
}

func TestPORTOverridesAddr(t *testing.T) {
	t.Setenv("PORT", "")
	if got := listenAddr("127.0.0.1:8790"); got != "127.0.0.1:8790" {
		t.Fatalf("no PORT: %q", got)
	}
	t.Setenv("PORT", "8080")
	if got := listenAddr("127.0.0.1:8790"); got != ":8080" {
		t.Fatalf("PORT=8080: %q", got)
	}
}

// A data.tar may run on past its end-of-archive blocks (tar programs pad
// to a record): the padding is read and stored, and the publish is filed.
func TestADataTarPaddedPastItsEnd(t *testing.T) {
	t.Parallel()
	url, _ := start(t)
	wasm := wasmOf("pad")
	data := append(tarOf(t, file{name: "a", body: "1"}), make([]byte, 9<<10)...)
	if code, ans := publish2(t, url, "pad", wasm, data); code != http.StatusCreated {
		t.Fatalf("%d %v", code, ans)
	}
}

// After a data.tar's end only zeros may follow, and the whole tar weighs
// at most its files' bytes and limits.TarSlack: what a download accepts.
// A refused trailer files nothing, so the honest publish of the same files
// is still the first.
func TestADataTarsTrailer(t *testing.T) {
	t.Parallel()
	url, _ := start(t)
	wasm := wasmOf("trail")
	tb := tarOf(t, file{name: "a", body: "1"})
	atBudget := 1 + limits.TarSlack - len(tb) // zeros that fill it exactly
	for _, c := range []struct {
		name    string
		trailer []byte
		code    int
	}{
		{"not zeros", bytes.Repeat([]byte("J"), 70<<20), http.StatusBadRequest},
		{"one byte not zero", append(make([]byte, 4096), 1), http.StatusBadRequest},
		{"zeros a byte over", make([]byte, atBudget+1), http.StatusRequestEntityTooLarge},
	} {
		if code, ans := publish2(t, url, "trail", wasm, append(bytes.Clone(tb), c.trailer...)); code != c.code {
			t.Fatalf("%s: %d %v", c.name, code, ans)
		}
	}
	if code, ans := publish2(t, url, "trail", wasm, append(bytes.Clone(tb), make([]byte, atBudget)...)); code != http.StatusCreated {
		t.Fatalf("zeros up to the budget: %d %v", code, ans)
	}
}

// An upload whose body ends inside a part is the coach's broken upload
// (400), not the server's failure (500), whichever part it breaks in.
func TestAnUploadBrokenInsideAPartIs400(t *testing.T) {
	t.Parallel()
	url, _ := start(t)
	// Each starts well: a wasm's magic, a tar's first header and some of
	// its file.
	tarStart := tarOf(t, file{name: "a", body: strings.Repeat("d", 4096)})[:2048]
	for name, start := range map[string][]byte{"wasm": wasmOf(strings.Repeat("x", 1000)), "data.tar": tarStart} {
		var b bytes.Buffer
		mw := multipart.NewWriter(&b)
		w, _ := mw.CreateFormFile(name, name)
		w.Write(start)
		// No closing boundary: the part's body never ends cleanly.
		resp, err := postSigned(nil, url+"/v1/bots", mw.FormDataContentType(), bytes.NewReader(b.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		if code, ans := answer(t, resp); code != http.StatusBadRequest {
			t.Fatalf("broken in %s: %d %v", name, code, ans)
		}
	}
}

// With --site, the web pages answer every path the API does not use; the
// API answers as before. Without it, those paths are not found.
func TestTheSiteBesideTheAPI(t *testing.T) {
	t.Parallel()
	url, _, s := startWith(t, "")
	if code, _ := get(t, url+"/"); code != http.StatusNotFound {
		t.Fatalf("GET / without a site: %d", code)
	}
	tree := t.TempDir()
	os.MkdirAll(filepath.Join(tree, "docs"), 0o755)
	os.WriteFile(filepath.Join(tree, "docs", "overview.md"), []byte("# Open Bot Poker League\n\nHello.\n"), 0o644)
	var err error
	if s.site, err = site.New(tree); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	t.Cleanup(ts.Close)
	if code, body := get(t, ts.URL+"/"); code != http.StatusOK || !strings.Contains(string(body), "<h1>Open Bot Poker League</h1>") {
		t.Fatalf("GET /: %d %s", code, body)
	}
	if code, body := get(t, ts.URL+"/v1/pool"); code != http.StatusOK || !strings.HasPrefix(string(body), "[") {
		t.Fatalf("GET /v1/pool: %d %s", code, body)
	}
	if code, _ := get(t, ts.URL+"/v1/nothing"); code != http.StatusNotFound {
		t.Fatalf("GET /v1/nothing: %d", code)
	}
}

// A publish that says the bot's memory peak has it stored and listed; one
// that doesn't, as from an older botpoker, is filed the same and listed
// without one. A peak the bot can't have had is refused.
func TestAPublishSaysTheBotsMemoryPeak(t *testing.T) {
	t.Parallel()
	url, _, s := startWith(t, "")
	data := tarOf(t, file{name: "book.bin", body: "xyz"})
	send := func(name string, more map[string]any) (int, string, map[string]any) {
		wasm := wasmOf(name)
		fp := fpOf(t, wasm, data)
		m := map[string]any{"name": name, "version": "1.0.0", "fingerprint": fp}
		for k, v := range more {
			m[k] = v
		}
		raw, _ := json.Marshal(m)
		code, ans := post(t, url, part{"meta", bytes.NewReader(raw)}, part{"wasm", bytes.NewReader(wasm)}, part{"data.tar", bytes.NewReader(data)})
		return code, fp, ans
	}
	want := map[string]any{} // by fingerprint, what the pool lists: nil for no such key
	for _, c := range []struct {
		name string
		more map[string]any
		peak any
	}{
		{"measured", map[string]any{"memory_peak": 5 << 20}, float64(5 << 20)},
		{"most", map[string]any{"memory_peak": limits.MemoryBytes - 64<<10}, float64(limits.MemoryBytes - 64<<10)},
		{"zero", map[string]any{"memory_peak": 0}, nil},
		{"older", nil, nil},
	} {
		code, fp, ans := send(c.name, c.more)
		if code != http.StatusCreated || ans["memory_peak"] != c.peak {
			t.Fatalf("%s: %d %v", c.name, code, ans)
		}
		want[fp] = c.peak
	}
	for name, peak := range map[string]any{"negative": -(64 << 10), "part of a page": 5<<20 + 1, "over beside its data": limits.MemoryBytes, "text": "5 MiB"} {
		code, fp, ans := send("bad", map[string]any{"memory_peak": peak})
		if code != http.StatusBadRequest || !strings.Contains(fmt.Sprint(ans["error"]), "memory_peak") {
			t.Errorf("%s: %d %v", name, code, ans)
		}
		if _, err := s.accounts.Bot(t.Context(), fp); !errors.Is(err, accounts.ErrNotFound) {
			t.Errorf("%s was filed: %v", name, err)
		}
	}
	_, body := get(t, url+"/v1/pool")
	var pool []map[string]any
	if err := json.Unmarshal(body, &pool); err != nil || len(pool) != len(want) {
		t.Fatalf("pool: %v %s", err, body)
	}
	for _, e := range pool {
		if e["memory_peak"] != want[fmt.Sprint(e["fingerprint"])] {
			t.Errorf("listed: %v", e)
		}
	}
}
