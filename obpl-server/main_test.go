// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/testtier"
	"github.com/open-bot-poker-league/botpoker/internal/token"
	"github.com/open-bot-poker-league/botpoker/server/accounts"
	"github.com/open-bot-poker-league/botpoker/server/accounts/firestoretest"
	"github.com/open-bot-poker-league/botpoker/server/store"
	"github.com/open-bot-poker-league/botpoker/server/treetest"
)

// The test binary runs main itself when OBPL_TEST_MAIN holds its
// arguments, so a test can start the server as a process and signal it.
func TestMain(m *testing.M) {
	args, server := os.LookupEnv("OBPL_TEST_MAIN")
	for k, v := range signInSettings() {
		if !server {
			os.Setenv(k, v) // over what the shell may have set
		} else if os.Getenv(k) == v {
			os.Unsetenv(k) // the tests' own; one that a test gave the server stays
		}
	}
	if server {
		os.Args = append([]string{"obpl-server"}, strings.Fields(args)...)
		main()
		os.Exit(0)
	}
	code := testtier.Main(m)
	firestoretest.Stop()
	os.Exit(code)
}

// freePort is a port nobody has at host ("" for every address), for a server
// that is told its port. One that the system gave out as free could be given
// to another test before the server has it; these it never gives out.
func freePort(t *testing.T, host string) int {
	t.Helper()
	for range 100 {
		port := 20000 + rand.IntN(10000)
		if ln, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port))); err == nil {
			ln.Close()
			return port
		}
	}
	t.Fatal("no free port")
	return 0
}

// SIGTERM in the middle of a publish: the publish is still filed and
// answered, and the process ends only after.
func TestASignalWaitsForThePublishInProgress(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows can't send another process SIGTERM")
	}
	port := freePort(t, "")
	dir := t.TempDir()
	acc, err := accounts.NewFile(filepath.Join(dir, "accounts.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := acc.Issue(context.Background(), accounts.Identity{Provider: "qa", UID: "ann"}, "ann", token.Hash(testToken), "test"); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), "OBPL_TEST_MAIN=--dir "+dir, fmt.Sprintf("PORT=%d", port))
	var logs bytes.Buffer
	cmd.Stderr = &logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited, answered := make(chan error, 1), make(chan int, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() { cmd.Process.Kill() })
	// until waits for what the server does next, with no time limit of its
	// own, as a busy computer can take long over each step: only the server's
	// end or an answer to the publish comes too early. One limit is the
	// server's: it ends 30 s after the signal, whatever is in progress.
	until := func(what string, done func() bool) {
		t.Helper()
		for {
			select {
			case err := <-exited:
				t.Fatalf("exited before %s: %v\n%s", what, err, logs.String())
			case code := <-answered:
				cmd.Process.Kill()
				<-exited
				t.Fatalf("the publish was answered %d before %s\n%s", code, what, logs.String())
			default:
			}
			if done() {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	host := fmt.Sprintf("127.0.0.1:%d", port)
	until("it answered", func() bool {
		resp, err := http.Get("http://" + host + "/v1/pool")
		if err == nil {
			resp.Body.Close()
		}
		return err == nil
	})

	wasm, data := wasmOf("term"), tarOf(t, file{name: "a", body: strings.Repeat("d", 1<<20)})
	fp := fpOf(t, wasm, data)
	pr, pw := io.Pipe()
	t.Cleanup(func() { pw.Close() })
	mw := multipart.NewWriter(pw)
	go func() {
		resp, err := postSigned(nil, "http://"+host+"/v1/bots", mw.FormDataContentType(), pr)
		if err != nil {
			answered <- 0
			return
		}
		resp.Body.Close()
		answered <- resp.StatusCode
	}()
	for _, p := range []part{metaPart("term", fp), {"wasm", bytes.NewReader(wasm)}} {
		if w, err := mw.CreateFormFile(p.name, p.name); err == nil {
			io.Copy(w, p.body)
		}
	}
	w, err := mw.CreateFormFile("data.tar", "data.tar")
	if err == nil { // else the server has ended or answered, as until finds
		w.Write(data[:len(data)/2])
	}
	// What was sent may still wait in the connection. The publish is in
	// progress once the server has opened the scratch file for the data.
	until("the publish began", func() bool {
		files, _ := filepath.Glob(filepath.Join(dir, "*", "share-*", store.PartData))
		return len(files) == 1
	})
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	// The server has taken the signal once it lets nobody else in.
	until("it closed its port", func() bool {
		c, err := net.Dial("tcp", host)
		if err == nil {
			c.Close()
		}
		return errors.Is(err, syscall.ECONNREFUSED)
	})
	// Only now does the upload go on. The pause gives a server that doesn't
	// wait the time to end or to answer; one that waits passes, unless its
	// 30 s run out first.
	pause := time.Now().Add(200 * time.Millisecond)
	until("the rest was sent", func() bool { return time.Now().After(pause) })
	_, werr := w.Write(data[len(data)/2:])
	cerr := mw.Close()
	pw.Close()
	code := <-answered
	if err := errors.Join(werr, cerr, <-exited); code != http.StatusCreated || err != nil || !strings.Contains(logs.String(), "stopped") {
		t.Fatalf("the publish in progress: %d, sending the rest and the exit: %v\n%s", code, err, logs.String())
	}
	// Every line the process wrote is one JSON object Cloud Logging reads,
	// the publish among them.
	var published, stopped int
	for _, line := range strings.Split(strings.TrimSuffix(logs.String(), "\n"), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil || m["severity"] == nil || m["message"] == nil {
			t.Fatalf("a log line that isn't one JSON object with a severity and a message: %q", line)
		}
		if m["event"] == "publish" && m["account"] != nil {
			published++
		}
		if m["message"] == "stopped" && m["severity"] == "INFO" {
			stopped++
		}
	}
	if published != 1 || stopped != 1 {
		t.Errorf("%d publish lines, %d stopped:\n%s", published, stopped, logs.String())
	}
}

// A --site tree holding a folder named private stops the server before
// it listens, so an image built with one never serves it.
func TestASiteWithAWithheldFolderDoesNotStart(t *testing.T) {
	t.Parallel()
	tree := t.TempDir()
	os.MkdirAll(filepath.Join(tree, "docs"), 0o755)
	os.WriteFile(filepath.Join(tree, "docs", "overview.md"), []byte("# x\n"), 0o644)
	os.Mkdir(filepath.Join(tree, "private"), 0o755)
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), "OBPL_TEST_MAIN=--dir "+t.TempDir()+" --addr 127.0.0.1:0 --site "+tree)
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "folder named private") || !strings.Contains(string(out), `"severity":"ERROR"`) || strings.Contains(string(out), "serving") {
		t.Fatalf("%v: %s", err, out)
	}
}

// The image serves the build's tree as its site, and the build leaves out
// the repository's history and its private folder.
func TestTheImageServesItsTree(t *testing.T) {
	t.Parallel()
	ignore, err := os.ReadFile(treetest.Here(t).Path(".dockerignore"))
	if err != nil {
		t.Fatal(err)
	}
	left := map[string]bool{}
	for _, l := range strings.Split(string(ignore), "\n") {
		left[strings.TrimSpace(l)] = true
	}
	for _, p := range []string{".git", "private"} {
		if !left[p] {
			t.Errorf(".dockerignore does not leave out %s", p)
		}
	}
	df, err := os.ReadFile("Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"COPY . /site", `ENTRYPOINT ["/obpl-server", "--site", "/site"]`} {
		if !strings.Contains(string(df), "\n"+line+"\n") {
			t.Errorf("Dockerfile has no %q", line)
		}
	}
}

// The image's build stage copies only some of the tree: every package of
// this module the server is built from must be copied to its own path
// under the stage's WORKDIR, or the image does not build (the tests, run
// on the whole tree, would not notice).
func TestTheBuildStageCopiesEveryPackageTheServerNeeds(t *testing.T) {
	t.Parallel()
	df, err := os.ReadFile("Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	copied, err := buildStageCopies(treetest.Here(t), string(df))
	if err != nil {
		t.Fatal(err)
	}
	if missing := notCopied(copied, packages(t, ".")); len(missing) > 0 {
		t.Errorf("the server needs %v, which the Dockerfile's build stage does not copy to the same path (it copies %v)", missing, copied)
	}
}

// The server opens no database file, so it is built without SQLite, which
// botpoker needs.
func TestTheServerIsBuiltWithoutSQLite(t *testing.T) {
	t.Parallel()
	sqlite := func(of string) (out []string) {
		for _, p := range packages(t, of) {
			if !strings.HasPrefix(p, "github.com/open-bot-poker-league/botpoker/") && strings.Contains(p, "sqlite") {
				out = append(out, p)
			}
		}
		return out
	}
	if got := sqlite("."); len(got) > 0 {
		t.Errorf("the server is built with %v", got)
	}
	if got := sqlite("github.com/open-bot-poker-league/botpoker/cmd/botpoker"); len(got) == 0 {
		t.Error("botpoker has none either: this test no longer knows SQLite when it sees it")
	}
}

// packages are what the program of is built from, but for the
// standard library's.
func packages(t *testing.T, of string) []string {
	t.Helper()
	cmd := exec.Command("go", "list", "-deps", "-f", "{{if not .Standard}}{{.ImportPath}}{{end}}", of)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(out))
}

// buildStageCopies reads the folders and files the Dockerfile's build
// stage ("FROM ... AS build") copies from the build context, tree, to the same
// path under its WORKDIR, as Docker copies: a folder's contents into DEST.
// It reads "COPY SRC... DEST" with local sources;
// a COPY with a flag (--from, --chown) copies nothing from the context
// here, and a source that lands anywhere else is left out, so a package
// it holds counts as not copied.
func buildStageCopies(tree treetest.Tree, df string) ([]string, error) {
	var copied []string
	workdir, inBuild := "", false
	for _, line := range strings.Split(df, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || strings.HasPrefix(f[0], "#") {
			continue
		}
		switch {
		case f[0] == "FROM":
			if inBuild {
				return copied, nil
			}
			inBuild = len(f) == 4 && strings.EqualFold(f[2], "AS") && f[3] == "build"
		case !inBuild:
		case f[0] == "WORKDIR" && len(f) == 2:
			workdir = path.Clean(f[1])
		case f[0] == "COPY" && len(f) >= 3 && !strings.HasPrefix(f[1], "--"):
			if workdir == "" || !path.IsAbs(workdir) {
				return nil, fmt.Errorf("%q comes before an absolute WORKDIR", line)
			}
			srcs, dest := f[1:len(f)-1], f[len(f)-1]
			if !path.IsAbs(dest) {
				dest = path.Join(workdir, dest) + map[bool]string{true: "/"}[strings.HasSuffix(dest, "/")]
			}
			for _, s := range srcs {
				s = path.Clean(s)
				// A folder's contents land in DEST, however many sources;
				// a file lands in DEST by its own name when DEST is a folder
				// (ends in "/", or there are several sources), else as DEST.
				land := path.Clean(dest)
				if !isDir(tree.Path(s)) && (len(srcs) > 1 || strings.HasSuffix(dest, "/")) {
					land = path.Join(dest, path.Base(s))
				}
				if land == path.Join(workdir, s) {
					copied = append(copied, s)
				}
			}
		}
	}
	if !inBuild {
		return nil, fmt.Errorf("no build stage (FROM ... AS build)")
	}
	return copied, nil
}

// isDir says whether p is a folder.
func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

// notCopied are the packages of this module, of those listed, not under
// a folder copied.
func notCopied(copied, packages []string) []string {
	const mod = "github.com/open-bot-poker-league/botpoker/"
	var missing []string
	for _, p := range packages {
		dir, ok := strings.CutPrefix(p, mod)
		if !ok {
			continue // another module's: go.mod and go.sum bring it
		}
		in := false
		for _, c := range copied {
			in = in || dir == c || strings.HasPrefix(dir, c+"/")
		}
		if !in {
			missing = append(missing, dir)
		}
	}
	return missing
}

func TestBuildStageCopies(t *testing.T) {
	t.Parallel()
	tree := treetest.Here(t)
	const head = "# a comment\nFROM golang AS build\nWORKDIR /src\nCOPY go.mod go.sum ./\n"
	const tail = "RUN go build ./server/obpl-server\n\nFROM distroless\nCOPY --from=build /obpl-server /obpl-server\nCOPY . /site\n"
	need := []string{"github.com/open-bot-poker-league/botpoker/sdk", "github.com/open-bot-poker-league/botpoker/engine", "golang.org/x/other"}
	for _, c := range []struct {
		name, copies string
		missing      []string
	}{
		{"both, as the Dockerfile does", "COPY sdk ./sdk\nCOPY engine ./engine\n", nil},
		{"other spellings of the same paths", "COPY ./sdk/ sdk/\nCOPY engine /src/engine\n", nil},
		{"a file and a folder, the folder in place", "COPY sdk/README.md engine ./engine/\n", []string{"sdk"}},
		{"two folders flattened into one", "COPY sdk engine ./\n", []string{"sdk", "engine"}},
		{"one missing", "COPY sdk ./sdk\n", []string{"engine"}},
		{"one moved", "COPY sdk ./elsewhere\nCOPY engine ./engine\n", []string{"sdk"}},
		{"one moved under its own name", "COPY sdk ./elsewhere/\nCOPY engine ./engine\n", []string{"sdk"}},
		{"one flattened into the root", "COPY sdk ./\nCOPY engine ./engine\n", []string{"sdk"}},
		{"one copied from another stage", "COPY --from=x sdk ./sdk\nCOPY engine ./engine\n", []string{"sdk"}},
		{"one copied only in the final stage", "COPY engine ./engine\n" + tail + "COPY sdk ./sdk\n", []string{"sdk"}},
	} {
		copied, err := buildStageCopies(tree, head+c.copies+tail)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := notCopied(copied, need); strings.Join(got, ",") != strings.Join(c.missing, ",") {
			t.Errorf("%s: missing %v, want %v (copied %v)", c.name, got, c.missing, copied)
		}
	}
	if _, err := buildStageCopies(tree, "FROM golang AS build\nCOPY sdk ./sdk\n"); err == nil {
		t.Error("a COPY before WORKDIR was read")
	}
	if _, err := buildStageCopies(tree, "FROM golang\nWORKDIR /src\n"); err == nil {
		t.Error("a Dockerfile with no build stage was read")
	}
}
