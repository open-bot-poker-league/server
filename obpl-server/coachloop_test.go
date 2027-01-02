// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/testfs"
	"github.com/open-bot-poker-league/botpoker/internal/testtier"
	"github.com/open-bot-poker-league/botpoker/internal/token"
	"github.com/open-bot-poker-league/botpoker/server/accounts/firestoretest"
	"github.com/open-bot-poker-league/botpoker/server/store/gcstest"
	"github.com/open-bot-poker-league/botpoker/server/treetest"
)

// The coach loop end to end, on both stores: botpoker (built from this
// tree, run as a process) against obpl-server's routes with the login
// web's pages mounted, a browser played by an HTTP client with cookies,
// and GitHub played by a stand-in reached through loginweb's transport.
//
// A coach with no sign-in publishes and is told to sign in (exit 5, with the
// link). botpoker login picks that link up; the browser opens it with the
// code in lower case, signs in with GitHub (the stand-in checks the PKCE
// verifier), chooses a coach name, and botpoker login finishes. The coach
// publishes a bot, plays a league session whose tables are uploaded, lists their bots
// and signs out, after which the server refuses the old token. Signing in
// again with the same GitHub account skips the name page and finds the
// same coach and bot.
//
// Then the coach publishes a second bot and retires it, by the fingerprint
// botpoker bots shows: it leaves the pool, the coach has one bot fewer
// there, bots shows it retired, its files can't be published again and a
// league session won't play it. The first bot is as it was, and another
// coach's retire of it retires nothing.
func TestTheCoachLoop(t *testing.T) {
	testtier.Push(t)
	bin := buildCoachTools(t)
	t.Run("files", func(t *testing.T) {
		s, err := open(t.TempDir(), "")
		if err != nil {
			t.Fatal(err)
		}
		coachLoop(t, s, bin)
	})
	t.Run("cloud stores", func(t *testing.T) {
		fsURL, err := firestoretest.URL()
		if err != nil {
			t.Fatal(err)
		}
		emu, stop, err := gcstest.Start()
		if err != nil {
			t.Fatal(err)
		}
		defer stop()
		if fsURL == "" || emu == "" {
			t.Skip(firestoretest.Env + " or " + gcstest.Env + " is not set")
		}
		bucket, err := gcstest.Bucket(emu)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("STORAGE_EMULATOR_HOST", emu)
		t.Setenv("FIRESTORE_EMULATOR_HOST", strings.TrimPrefix(fsURL, "http://"))
		s, err := openCloud(context.Background(), bucket, firestoretest.Project())
		if err != nil {
			t.Fatal(err)
		}
		coachLoop(t, s, bin)
	})
}

// coachTools is botpoker built from this tree, and a bot it can play.
type coachTools struct{ botpoker, perch string }

// buildCoachTools builds them into a folder of t's own, removed when t
// ends: each run of the test builds its own (the build cache makes a
// second build quick), so -count=2 finds them there.
func buildCoachTools(t *testing.T) coachTools {
	t.Helper()
	dir, botpoker := t.TempDir(), treetest.Here(t).Botpoker
	exe := "" // what Windows needs to run a program
	if runtime.GOOS == "windows" {
		exe = ".exe"
	}
	tools := coachTools{filepath.Join(dir, "botpoker"+exe), filepath.Join(dir, "perch.wasm")}
	for _, b := range []struct {
		env  []string
		args []string
	}{
		{nil, []string{"build", "-o", tools.botpoker, "./cmd/botpoker"}},
		{[]string{"GOOS=wasip1", "GOARCH=wasm"}, []string{"build", "-trimpath", "-buildvcs=false", "-ldflags=-buildid=", "-buildmode=c-shared", "-o", tools.perch, "./starterbots/perch"}},
	} {
		cmd := exec.Command("go", b.args...)
		cmd.Dir = botpoker
		cmd.Env = append(os.Environ(), b.env...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go %s: %v\n%s", strings.Join(b.args, " "), err, out)
		}
	}
	return tools
}

// signInSettings are the OAuth settings of a server that signs coaches in with
// GitHub alone. TestMain puts them in the environment of every test, once, so
// that these can run side by side; signIns is what reads them.
func signInSettings() map[string]string {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	return map[string]string{
		"OBPL_OAUTH_COOKIE_KEY":     base64.RawURLEncoding.EncodeToString(key),
		"OBPL_GITHUB_CLIENT_ID":     "test-client",
		"OBPL_GITHUB_CLIENT_SECRET": "test-secret",
		"OBPL_GOOGLE_CLIENT_ID":     "",
		"OBPL_GOOGLE_CLIENT_SECRET": "",
	}
}

func coachLoop(t *testing.T, s *server, bin coachTools) {
	gh := &github{grants: map[string]grant{}, tokens: map[string]uint64{}}
	ts := httptest.NewUnstartedServer(nil)
	origin := "http://" + ts.Listener.Addr().String()
	if err := s.signIns(origin); err != nil {
		t.Fatal(err)
	}
	s.web = s.web.WithTransport(gh)
	ts.Config.Handler = s.routes()
	ts.Start()
	t.Cleanup(ts.Close)

	// A session of three tables of 30 hands, not 20 of 600.
	if err := s.setSessions(3, 30); err != nil {
		t.Fatal(err)
	}

	// Five other coaches make the pool a league session needs.
	var firstPoolCoach coach
	for i := 1; i <= 5; i++ {
		name := fmt.Sprint("Pool Coach ", i)
		poolToken := newToken(t)
		signUp(t, s, name, poolToken)
		pool := coach{t: t, bin: bin.botpoker, home: t.TempDir(), server: origin, token: poolToken}
		if i == 1 {
			firstPoolCoach = pool
		}
		if r := pool.run("publish", bin.perch, "--data", dataNamed(t, fmt.Sprint("pool", i)), "--name", fmt.Sprint("pool", i), "--version", "1.0.0", "--json"); r.code != 0 {
			t.Fatalf("the pool's publish %d: %s", i, r)
		}
	}

	ada := coach{t: t, bin: bin.botpoker, home: t.TempDir(), server: origin}
	adaData := dataNamed(t, "ada")
	publish := []string{"publish", bin.perch, "--data", adaData, "--name", "Ada Perch", "--version", "1.0.0"}

	// Not signed in: the publish stops with the link, for the coach's human.
	r := ada.run(publish...)
	link := r.link()
	if r.code != 5 || !strings.Contains(r.stderr, "Open "+origin+"/login?code=") {
		t.Fatalf("a publish before signing in: %s", r)
	}
	code := mustCode(t, link)

	// botpoker login picks the same link up, and waits.
	login := ada.start("login")
	if got := login.link(t); got != link {
		t.Fatalf("login showed %q, not the link the publish started: %q", got, link)
	}

	// The browser: the link with its code in lower case; GitHub; a name.
	b := newBrowser(t, origin)
	lower := strings.Replace(link, code, strings.ToLower(code), 1)
	if st, _, body := b.get(lower); st != http.StatusOK || !strings.Contains(body, code) {
		t.Fatalf("GET %s: %d\n%s", lower, st, body)
	}
	b.github(gh, strings.ToLower(code), "gh-ada", 4242, "/login/name")
	if st, _, body := b.get(origin + "/login/name"); st != http.StatusOK || !strings.Contains(body, "coach name") {
		t.Fatalf("the name page: %d\n%s", st, body)
	}
	if st, loc, body := b.post(origin+"/login/name", url.Values{"name": {"Pool Coach 1"}}); st != http.StatusConflict {
		t.Fatalf("a taken name: %d %s\n%s", st, loc, body)
	}
	if st, loc, _ := b.post(origin+"/login/name", url.Values{"name": {"Ada Lovelace"}}); st != http.StatusSeeOther || loc != "/login/done" {
		t.Fatalf("the name: %d %q", st, loc)
	}
	if st, _, body := b.get(origin + "/login/done"); st != http.StatusOK || !strings.Contains(body, "Ada Lovelace") {
		t.Fatalf("the done page: %d\n%s", st, body)
	}
	if r := login.wait(t); r.code != 0 || !strings.Contains(r.stdout, "signed in to "+origin+" as Ada Lovelace") {
		t.Fatalf("login: %s", r)
	}
	tok := ada.savedToken()
	if !token.Valid(tok) {
		t.Fatalf("the credentials file holds no token")
	}
	if st, err := os.Stat(filepath.Join(ada.home, "credentials")); err != nil || testfs.ModeBits && st.Mode().Perm() != 0o600 {
		t.Fatalf("the credentials file: %v %v", st.Mode(), err)
	}

	// Signed in: whoami, publish, a league session played and its tables
	// uploaded, the coach's bots.
	if r := ada.run("whoami"); r.code != 0 || !strings.Contains(r.stdout, "Ada Lovelace") || strings.Contains(r.stdout+r.stderr, tok) {
		t.Fatalf("whoami: %s", r)
	}
	r = ada.run(append(publish, "--json")...)
	var published struct {
		Fingerprint string `json:"fingerprint"`
	}
	if r.code != 0 || json.Unmarshal([]byte(r.stdout), &published) != nil || len(published.Fingerprint) != 64 {
		t.Fatalf("publish: %s", r)
	}
	r = ada.run("league", bin.perch, "--data", adaData, "--json")
	var run struct {
		Hands      int    `json:"hands"`
		Challenger string `json:"challenger"`
		Session    string `json:"session"`
		Tables     []struct {
			Uploaded bool `json:"uploaded"`
		} `json:"tables"`
	}
	if r.code != 0 || json.Unmarshal([]byte(r.stdout), &run) != nil || run.Hands != 90 || run.Challenger != published.Fingerprint || run.Session == "" || len(run.Tables) != 3 {
		t.Fatalf("league: %s", r)
	}
	for i, tb := range run.Tables {
		if !tb.Uploaded {
			t.Fatalf("league: table %d not uploaded: %s", i+1, r)
		}
	}
	if r := ada.run("status"); r.code != 0 || !strings.Contains(r.stdout, "You have no session open. The last one ended on ") || !strings.Contains(r.stdout, ": all 3 tables count.\n") {
		t.Fatalf("status after a whole session: %s", r)
	}
	mine := ada.bots()
	if len(mine) != 1 || mine[0].Fingerprint != published.Fingerprint || !mine[0].Active {
		t.Fatalf("bots: %+v", mine)
	}

	// Signed out: botpoker forgets the token and the server refuses it.
	if r := ada.run("logout"); r.code != 0 || !strings.Contains(r.stdout, "signed out of "+origin) {
		t.Fatalf("logout: %s", r)
	}
	if saved := ada.savedToken(); saved != "" {
		t.Fatal("logout left the token in the credentials file")
	}
	for _, path := range []string{"/v1/me", "/v1/my/bots"} {
		if st, _ := call(t, http.MethodGet, origin+path, tok, nil); st != http.StatusUnauthorized {
			t.Fatalf("GET %s with the signed-out token: %d", path, st)
		}
	}
	if r := ada.run("whoami"); r.code != 5 {
		t.Fatalf("whoami signed out: %s", r)
	}
	signedOut := ada
	signedOut.token = tok
	if r := signedOut.run(publish...); r.code != 5 {
		t.Fatalf("a publish with the signed-out token: %s", r)
	}

	// Signing in again with the same GitHub account: no name page.
	login = ada.start("login")
	link = login.link(t)
	code = mustCode(t, link)
	if st, _, _ := b.get(link); st != http.StatusOK {
		t.Fatalf("GET %s: %d", link, st)
	}
	b.github(gh, code, "gh-ada-again", 4242, "/login/done")
	if r := login.wait(t); r.code != 0 || !strings.Contains(r.stdout, "as Ada Lovelace") {
		t.Fatalf("login again: %s", r)
	}
	if mine := ada.bots(); len(mine) != 1 || mine[0].Fingerprint != published.Fingerprint {
		t.Fatalf("bots after signing in again: %+v", mine)
	}
	if tok2 := ada.savedToken(); tok2 == tok || !token.Valid(tok2) {
		t.Fatal("signing in again kept the signed-out token")
	}

	// A second bot, published and then retired.
	data2 := dataNamed(t, "ada2")
	publish2 := []string{"publish", bin.perch, "--data", data2, "--name", "Ada Bass", "--version", "1.0.0"}
	r = ada.run(append(publish2, "--json")...)
	var second struct {
		Fingerprint string `json:"fingerprint"`
	}
	if r.code != 0 || json.Unmarshal([]byte(r.stdout), &second) != nil || len(second.Fingerprint) != 64 || second.Fingerprint == published.Fingerprint {
		t.Fatalf("the second publish: %s", r)
	}
	if n, listed := ada.inPool(), poolPrints(t, origin); n != 2 || !listed[published.Fingerprint] || !listed[second.Fingerprint] {
		t.Fatalf("before the retire: %d of Ada's bots in the pool, which lists %v", n, listed)
	}
	if r := firstPoolCoach.run("retire", second.Fingerprint); r.code != 2 || !strings.Contains(r.stderr, "nothing retired") {
		t.Fatalf("another coach's retire: %s", r)
	}
	r = ada.run("retire", second.Fingerprint[:12])
	if r.code != 0 || !strings.Contains(r.stdout, `retired "Ada Bass" 1.0.0, fingerprint `+second.Fingerprint[:12]) ||
		!strings.Contains(r.stdout, "You now have 1 of the 10 bots a coach can have in the pool.") {
		t.Fatalf("retire: %s", r)
	}
	if n, listed := ada.inPool(), poolPrints(t, origin); n != 1 || !listed[published.Fingerprint] || listed[second.Fingerprint] || len(listed) != 6 {
		t.Fatalf("after the retire: %d of Ada's bots in the pool, which lists %v", n, listed)
	}
	active := map[string]bool{}
	for _, b := range ada.bots() {
		active[b.Fingerprint] = b.Active
	}
	if len(active) != 2 || !active[published.Fingerprint] || active[second.Fingerprint] {
		t.Fatalf("bots after the retire: %v", active)
	}
	if r := ada.run(publish2...); r.code != 3 || !strings.Contains(r.stderr, "is retired") {
		t.Fatalf("publishing the retired bot's files again: %s", r)
	}
	if r := ada.run("league", bin.perch, "--data", data2); r.code != 2 || !strings.Contains(r.stderr, "is retired") {
		t.Fatalf("a league session for the retired bot: %s", r)
	}
	r = ada.run("retire", second.Fingerprint, "--json")
	var again struct {
		Retired        bool `json:"retired"`
		AlreadyRetired bool `json:"already_retired"`
		ActiveBots     int  `json:"active_bots"`
	}
	if r.code != 0 || json.Unmarshal([]byte(r.stdout), &again) != nil || !again.Retired || !again.AlreadyRetired || again.ActiveBots != 1 {
		t.Fatalf("retiring it again: %s", r)
	}
	if n, listed := ada.inPool(), poolPrints(t, origin); n != 1 || !listed[published.Fingerprint] || len(listed) != 6 {
		t.Fatalf("after retiring it again: %d of Ada's bots in the pool, which lists %v", n, listed)
	}
}

// inPool is how many bots the coach has in the pool, as whoami says.
func (c coach) inPool() int {
	c.t.Helper()
	r := c.run("whoami", "--json")
	var got struct {
		ActiveBots *int `json:"active_bots"`
	}
	if r.code != 0 || json.Unmarshal([]byte(r.stdout), &got) != nil || got.ActiveBots == nil {
		c.t.Fatalf("whoami: %s", r)
	}
	return *got.ActiveBots
}

// poolPrints are the fingerprints the server's pool lists.
func poolPrints(t *testing.T, origin string) map[string]bool {
	t.Helper()
	st, v := call(t, http.MethodGet, origin+"/v1/pool", "", nil)
	entries, ok := v.([]any)
	if st != http.StatusOK || !ok {
		t.Fatalf("GET /v1/pool: %d %v", st, v)
	}
	listed := map[string]bool{}
	for _, e := range entries {
		fp, _ := e.(map[string]any)["fingerprint"].(string)
		listed[fp] = true
	}
	return listed
}

// dataNamed is a data folder holding its name, so each bot built from
// one module has its own fingerprint.
func dataNamed(t *testing.T, name string) string {
	d := filepath.Join(t.TempDir(), name)
	if err := os.Mkdir(d, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "name.txt"), []byte(name), 0o644); err != nil {
		t.Fatal(err)
	}
	return d
}

var codeInLink = regexp.MustCompile(`[?&]code=([A-Z0-9]{4}-[A-Z0-9]{4})$`)

// mustCode is the sign-in code a link carries, as the server shows it.
func mustCode(t *testing.T, link string) string {
	t.Helper()
	m := codeInLink.FindStringSubmatch(link)
	if m == nil {
		t.Fatalf("no ABCD-EFGH code in the link %q", link)
	}
	return m[1]
}

// coach is botpoker run in its own home against one server; token, when
// set, is given as BOTPOKER_TOKEN.
type coach struct {
	t                 *testing.T
	bin, home, server string
	token             string
}

func (c coach) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, c.bin, args...)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "BOTPOKER_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "BOTPOKER_HOME="+c.home, "BOTPOKER_SERVER="+c.server)
	if c.token != "" {
		cmd.Env = append(cmd.Env, "BOTPOKER_TOKEN="+c.token)
	}
	return cmd
}

type ran struct {
	args []string
	// code is the exit code; -1 when the command did not exit, and then
	// notExited says why (it could not start, or a signal ended it).
	code           int
	notExited      string
	stdout, stderr string
}

func (r ran) String() string {
	exit := fmt.Sprintf("exit %d", r.code)
	if r.notExited != "" {
		exit = "did not exit: " + r.notExited
	}
	return fmt.Sprintf("botpoker %s: %s\nstdout:\n%s\nstderr:\n%s", strings.Join(r.args, " "), exit, r.stdout, r.stderr)
}

// link is the sign-in link a command that needs one showed.
func (r ran) link() string {
	m := regexp.MustCompile(`Open (\S+) and sign in`).FindStringSubmatch(r.stdout + r.stderr)
	if m == nil {
		return ""
	}
	return m[1]
}

// exitOf is the exit code of a command that ran with err, or -1 and why
// it did not exit.
func exitOf(err error) (int, string) {
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0, ""
	case errors.As(err, &exit) && exit.ExitCode() >= 0:
		return exit.ExitCode(), ""
	}
	return -1, err.Error()
}

func (c coach) run(args ...string) ran {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := c.command(ctx, args...)
	var out, errw strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errw
	code, why := exitOf(cmd.Run())
	return ran{args, code, why, out.String(), errw.String()}
}

// running is a botpoker command running in the background.
type running struct {
	cmd    *exec.Cmd
	cancel context.CancelFunc
	lines  chan string
	stdout strings.Builder
	stderr strings.Builder
	mu     sync.Mutex
	done   chan struct{}
}

func (c coach) start(args ...string) *running {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	w := &running{cancel: cancel, lines: make(chan string, 64), done: make(chan struct{})}
	w.cmd = c.command(ctx, args...)
	w.cmd.Stderr = &w.stderr
	pipe, err := w.cmd.StdoutPipe()
	if err == nil {
		err = w.cmd.Start()
	}
	if err != nil {
		cancel()
		c.t.Fatal(err)
	}
	c.t.Cleanup(cancel)
	go func() {
		defer close(w.done)
		sc := bufio.NewScanner(pipe)
		for sc.Scan() {
			w.mu.Lock()
			w.stdout.WriteString(sc.Text() + "\n")
			w.mu.Unlock()
			select {
			case w.lines <- sc.Text():
			default:
			}
		}
	}()
	return w
}

// link waits for the sign-in link on the command's stdout.
func (w *running) link(t *testing.T) string {
	t.Helper()
	re := regexp.MustCompile(`Open (\S+) and sign in`)
	timeout := time.After(time.Minute)
	for {
		select {
		case l := <-w.lines:
			if m := re.FindStringSubmatch(l); m != nil {
				return m[1]
			}
		case <-w.done:
			t.Fatalf("botpoker ended with no link: %s", w.wait(t))
		case <-timeout:
			t.Fatal("no sign-in link in a minute")
		}
	}
}

func (w *running) wait(t *testing.T) ran {
	t.Helper()
	<-w.done
	err := w.cmd.Wait()
	w.cancel()
	w.mu.Lock()
	defer w.mu.Unlock()
	code, why := exitOf(err)
	return ran{w.cmd.Args[1:], code, why, w.stdout.String(), w.stderr.String()}
}

// savedToken is the token botpoker login saved for the coach's server:
// "" when there is none, or no credentials file.
func (c coach) savedToken() string {
	c.t.Helper()
	raw, err := os.ReadFile(filepath.Join(c.home, "credentials"))
	if errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	if err != nil {
		c.t.Fatal(err)
	}
	var f map[string]struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		c.t.Fatal(err)
	}
	return f[c.server].Token
}

type loopBot struct {
	Fingerprint string `json:"fingerprint"`
	Active      bool   `json:"active"`
}

func (c coach) bots() []loopBot {
	c.t.Helper()
	r := c.run("bots", "--json")
	var got struct {
		Bots []loopBot `json:"bots"`
	}
	if r.code != 0 || json.Unmarshal([]byte(r.stdout), &got) != nil {
		c.t.Fatalf("bots: %s", r)
	}
	return got.Bots
}

// browser is a person's browser: cookies, and redirects shown, not
// followed, so each step's answer can be checked.
type browser struct {
	t      *testing.T
	origin string
	client *http.Client
}

func newBrowser(t *testing.T, origin string) *browser {
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &browser{t, origin, &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (b *browser) do(req *http.Request) (int, string, string) {
	b.t.Helper()
	resp, err := b.client.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header.Get("Location"), string(body)
}

func (b *browser) get(u string) (int, string, string) {
	b.t.Helper()
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		b.t.Fatal(err)
	}
	return b.do(req)
}

// post submits a form from one of the league's pages.
func (b *browser) post(u string, form url.Values) (int, string, string) {
	b.t.Helper()
	req, err := http.NewRequest(http.MethodPost, u, strings.NewReader(form.Encode()))
	if err != nil {
		b.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", b.origin)
	return b.do(req)
}

// github signs in with GitHub for code, as GitHub user id: the choose
// page's button, GitHub sending the browser back with grantCode, and the
// login page's answer, a redirect to next.
func (b *browser) github(gh *github, code, grantCode string, id uint64, next string) {
	b.t.Helper()
	st, loc, body := b.post(b.origin+"/login/github", url.Values{"code": {code}})
	auth, err := url.Parse(loc)
	if st != http.StatusSeeOther || err != nil || auth.Scheme+"://"+auth.Host+auth.Path != "https://github.com/login/oauth/authorize" {
		b.t.Fatalf("POST /login/github: %d %q\n%s", st, loc, body)
	}
	q := auth.Query()
	if q.Get("redirect_uri") != b.origin+"/login/github/callback" || q.Get("code_challenge_method") != "S256" || q.Get("client_id") != "test-client" {
		b.t.Fatalf("the authorize link: %s", loc)
	}
	gh.grant(grantCode, q.Get("code_challenge"), id)
	st, loc, body = b.get(b.origin + "/login/github/callback?" + url.Values{"code": {grantCode}, "state": {q.Get("state")}}.Encode())
	if st != http.StatusSeeOther || loc != next {
		b.t.Fatalf("the callback: %d %q, want a redirect to %s\n%s", st, loc, next, body)
	}
}

// github stands in for GitHub's token exchange and user API. A grant is
// good once, and only with the PKCE verifier of the challenge it was
// issued for; nothing else leaves the process.
type github struct {
	mu     sync.Mutex
	grants map[string]grant
	tokens map[string]uint64 // access token -> user id
}

type grant struct {
	challenge string
	id        uint64
}

func (g *github) grant(code, challenge string, id uint64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.grants[code] = grant{challenge, id}
}

func (g *github) RoundTrip(r *http.Request) (*http.Response, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	answer := func(status int, v any) (*http.Response, error) {
		raw, _ := json.Marshal(v)
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(raw))), Request: r}, nil
	}
	switch r.Method + " " + r.URL.String() {
	case "POST https://github.com/login/oauth/access_token":
		if err := r.ParseForm(); err != nil {
			return nil, err
		}
		gr, ok := g.grants[r.PostForm.Get("code")]
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		if !ok || base64.RawURLEncoding.EncodeToString(sum[:]) != gr.challenge || r.PostForm.Get("client_secret") != "test-secret" {
			return answer(http.StatusOK, map[string]string{"error": "bad_verification_code"})
		}
		delete(g.grants, r.PostForm.Get("code"))
		access := "gho_" + r.PostForm.Get("code")
		g.tokens[access] = gr.id
		return answer(http.StatusOK, map[string]string{"access_token": access, "token_type": "bearer"})
	case "GET https://api.github.com/user":
		id, ok := g.tokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
		if !ok {
			return answer(http.StatusUnauthorized, map[string]string{"message": "Bad credentials"})
		}
		return answer(http.StatusOK, map[string]uint64{"id": id})
	}
	return nil, fmt.Errorf("no network in this test: %s %s", r.Method, r.URL)
}

// WithTransport swaps the providers for a stand-in; only tests may call
// it. No file outside server/loginweb but a test does.
func TestWithTransportIsForTestsOnly(t *testing.T) {
	t.Parallel()
	eachSource(t, func(f, text string) {
		if !strings.HasPrefix(f, "server/loginweb/") && strings.Contains(text, "WithTransport(") {
			t.Errorf("%s calls WithTransport: only tests may swap the sign-in providers", f)
		}
	})
}
