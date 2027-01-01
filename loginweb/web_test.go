// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package loginweb

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-bot-poker-league/botpoker/server/accounts"
)

const sampleCode = "ABCD-EFGH"

type fakeAccounts struct {
	coach, provider, subject string
	err                      error
	kind                     accounts.Kind // the code's; "" is cli
}

func (f *fakeAccounts) PendingCode(_ context.Context, code string, kind accounts.Kind) (accounts.Code, error) {
	if code != "ABCDEFGH" || kind != cmp.Or(f.kind, accounts.KindCLI) {
		return accounts.Code{}, accounts.ErrNoCode
	}
	return accounts.Code{Code: "ABCDEFGH"}, f.err
}

func (f *fakeAccounts) SignIn(ctx context.Context, code string, kind accounts.Kind, id accounts.Identity) (accounts.Account, error) {
	if _, err := f.PendingCode(ctx, code, kind); err != nil {
		return accounts.Account{}, err
	}
	f.provider, f.subject = id.Provider, id.UID
	if f.coach == "" {
		return accounts.Account{}, accounts.ErrNoAccount
	}
	f.err = accounts.ErrCodeUsed
	return accounts.Account{Coach: f.coach}, nil
}

func (f *fakeAccounts) SignUp(ctx context.Context, code string, kind accounts.Kind, id accounts.Identity, name string, _ accounts.Pass) (accounts.Account, error) {
	if _, err := f.PendingCode(ctx, code, kind); err != nil {
		return accounts.Account{}, err
	}
	if f.coach == "" {
		if name == "Test Name" {
			return accounts.Account{}, &accounts.NameError{Reason: "taken"}
		}
		if _, err := accounts.Normalize(name); err != nil {
			return accounts.Account{}, err
		}
		f.coach = name
	}
	return f.SignIn(ctx, code, kind, id)
}

func (f *fakeAccounts) StartLogin(context.Context, [32]byte, string, accounts.Kind) (accounts.Code, error) {
	return accounts.Code{Code: "ABCDEFGH"}, f.err
}
func (f *fakeAccounts) AccountForWeb(context.Context, [32]byte) (accounts.Account, bool, error) {
	return accounts.Account{}, false, accounts.ErrNoToken
}
func (f *fakeAccounts) LogoutWeb(context.Context, [32]byte) error      { return nil }
func (f *fakeAccounts) CheckPass(context.Context, accounts.Pass) error { return nil }

func loopback(t *testing.T, f Backend, ps []provider) (*Web, string, *http.Client) {
	t.Helper()
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	origin, err := ParseOrigin(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	w, err := newWeb(f, origin, base64.RawURLEncoding.EncodeToString(make([]byte, 32)), ps)
	if err != nil {
		t.Fatal(err)
	}
	w.Register(mux)
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return w, srv.URL, client
}
func send(t *testing.T, c *http.Client, method, uri, origin string, form url.Values) (int, string, http.Header) {
	t.Helper()
	r, err := http.NewRequest(method, uri, strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	if method == http.MethodPost {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	resp, err := c.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body), resp.Header
}

func TestProviderSignIn(t *testing.T) {
	for _, name := range []string{"github", "google"} {
		t.Run(name, func(t *testing.T) {
			var callback, challenge string
			providerCalls := 0
			providerSrv := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
				providerCalls++
				switch r.URL.Path {
				case "/token":
					if err := r.ParseForm(); err != nil {
						t.Error(err)
						out.WriteHeader(400)
						return
					}
					sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
					if r.Method != http.MethodPost || r.Form.Get("code") != "test-code" || r.Form.Get("redirect_uri") != callback || r.Form.Get("client_secret") != "test-secret" || base64.RawURLEncoding.EncodeToString(sum[:]) != challenge {
						t.Error("wrong token exchange")
						out.WriteHeader(400)
						return
					}
					fmt.Fprint(out, `{"access_token":"test-access","token_type":"Bearer","refresh_token":"not-needed","id_token":"unused"}`)
				case "/identity":
					if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer test-access" {
						t.Error("wrong authenticated identity request")
						out.WriteHeader(400)
						return
					}
					fmt.Fprint(out, `{"id":9007199254740993,"sub":"google-subject","email":"ignored@example.test"}`)
				default:
					t.Errorf("unexpected provider path %s", r.URL.Path)
					out.WriteHeader(404)
				}
			}))
			defer providerSrv.Close()
			p := provider{name, "test-id", "test-secret", providerSrv.URL + "/authorize", providerSrv.URL + "/token", providerSrv.URL + "/identity"}
			f := &fakeAccounts{}
			if name == "github" {
				f.coach = "Fish & Chips"
			}
			_, origin, client := loopback(t, f, []provider{p})
			code, body, h := send(t, client, "GET", origin+"/login?code=ABCDEFGH", "", nil)
			if code != 200 || !strings.Contains(body, sampleCode) || h.Get("Cache-Control") != "no-store" || h.Get("Referrer-Policy") != "same-origin" {
				t.Fatalf("choice: %d %s", code, body)
			}
			form := url.Values{"code": {sampleCode}}
			if code, _, _ := send(t, client, "POST", origin+"/login/"+name, "https://elsewhere.test", form); code != 403 {
				t.Fatalf("foreign origin: %d", code)
			}
			code, _, h = send(t, client, "POST", origin+"/login/"+name, origin, form)
			providerURL, err := url.Parse(h.Get("Location"))
			if code != 303 || err != nil || providerURL.Host == "" || h.Get("Referrer-Policy") != "no-referrer" {
				t.Fatalf("provider redirect %d %v", code, err)
			}
			q := providerURL.Query()
			callback, challenge = q.Get("redirect_uri"), q.Get("code_challenge")
			if callback != origin+"/login/"+name+"/callback" || len(challenge) != 43 || q.Get("code_challenge_method") != "S256" || q.Get("state") == "" {
				t.Fatalf("authorization query: %v", q)
			}
			if (name == "google" && q.Get("scope") != "openid") || (name == "github" && q.Has("scope")) {
				t.Fatalf("unexpected scope: %v", q)
			}
			for _, state := range []string{"wrong", ""} {
				if code, _, _ := send(t, client, "GET", callback+"?code=test-code&state="+state, "", nil); code != 400 {
					t.Fatalf("bad callback status %d", code)
				}
			}
			if code, _, _ := send(t, &http.Client{Timeout: time.Second}, "GET", callback+"?code=test-code&state="+q.Get("state"), "", nil); code != 400 {
				t.Fatalf("no cookie status %d", code)
			}
			if code, _, _ := send(t, client, "HEAD", callback+"?code=test-code&state="+q.Get("state"), "", nil); code != 405 {
				t.Fatalf("HEAD callback %d", code)
			}
			if providerCalls != 0 {
				t.Fatalf("provider already called %d times", providerCalls)
			}
			code, _, h = send(t, client, "GET", callback+"?code=test-code&state="+q.Get("state"), "", nil)
			if code != 303 || providerCalls != 2 {
				t.Fatalf("callback %d, %d provider calls", code, providerCalls)
			}
			if name == "google" {
				if h.Get("Location") != "/login/name" {
					t.Fatal(h)
				}
				code, body, h = send(t, client, "GET", origin+"/login/name", "", nil)
				if code != 200 || !strings.Contains(body, "/login/name.js") || h.Get("Content-Security-Policy") != loginCSP("") {
					t.Fatal(code, body)
				}
				for _, c := range []struct {
					name   string
					status int
				}{{"1bad", 400}, {"Ada ", 400}, {"Ada--", 400}, {"Test Name", 409}, {"Coach A", 303}} {
					code, body, h = send(t, client, "POST", origin+"/login/name", origin, url.Values{"name": {c.name}})
					if code != c.status {
						t.Fatalf("claim %q: %d", c.name, code)
					}
					if c.status == 400 {
						_, err := accounts.Normalize(c.name)
						var nameErr *accounts.NameError
						if !errors.As(err, &nameErr) || !strings.Contains(body, html.EscapeString(nameErr.Reason)) {
							t.Fatalf("claim %q did not show store reason: %s", c.name, body)
						}
					}
					if c.status == 409 && !strings.Contains(body, "already taken") {
						t.Fatalf("missing taken feedback: %s", body)
					}
				}
			}
			if h.Get("Location") != "/login/done" {
				t.Fatal(h)
			}
			code, body, _ = send(t, client, "GET", origin+"/login/done", "", nil)
			if code != 200 || !strings.Contains(body, "botpoker is signed in. You can close this tab.") || strings.Contains(body, "ignored@example.test") || strings.Contains(body, "test-access") {
				t.Fatal(code, body)
			}
			if name == "github" && (f.subject != "9007199254740993" || !strings.Contains(body, "Fish &amp; Chips")) {
				t.Fatal("wrong GitHub id or name", f.subject, body)
			}
			if name == "google" && (f.subject != "google-subject" || !strings.Contains(body, "<h1>You're in, Coach A</h1>")) {
				t.Fatal("wrong Google subject or name", f.subject, body)
			}
			if code, _, _ := send(t, client, "GET", origin+"/login?code="+sampleCode, "", nil); code != 409 {
				t.Fatal(code)
			}
		})
	}
}

func TestCodeErrorsAndCookieProperties(t *testing.T) {
	f := &fakeAccounts{err: accounts.ErrCodeExpired}
	p := provider{name: "github", id: "id", secret: "secret", authorize: "https://github.example/authorize"}
	w, origin, client := loopback(t, f, []provider{p})
	code, body, _ := send(t, client, "GET", origin+"/login?code="+sampleCode, "", nil)
	if code != 410 || !strings.Contains(body, "code expired") {
		t.Fatal(code, body)
	}
	f.err = errors.New("internal store detail")
	code, body, _ = send(t, client, "GET", origin+"/login?code="+sampleCode, "", nil)
	if code != 503 || strings.Contains(body, "internal store detail") {
		t.Fatal(code, body)
	}
	w.origin, _ = url.Parse("https://example.test")
	now := time.Now()
	w.now = func() time.Time { return now }
	rec := httptest.NewRecorder()
	w.cookie(rec, cliJar, ticket{Stage: "done", Coach: "Ada"}, time.Minute)
	c := rec.Result().Cookies()[0]
	if !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Domain != "" || c.Path != "/" || c.Name != "__Host-obpl_login" {
		t.Fatal("bad cookie flags")
	}
	r := httptest.NewRequest("GET", "https://example.test/login/done", nil)
	r.AddCookie(c)
	if _, ok := w.read(r, cliJar, "name"); ok {
		t.Fatal("wrong ticket stage accepted")
	}
	if _, ok := w.read(r, cliJar, "done"); !ok {
		t.Fatal("valid ticket refused")
	}
	r2 := httptest.NewRequest("GET", "https://example.test/login/done", nil)
	c.Value = "x" + c.Value
	r2.AddCookie(c)
	if _, ok := w.read(r2, cliJar, "done"); ok {
		t.Fatal("tampered ticket accepted")
	}
	now = now.Add(time.Minute)
	if _, ok := w.read(r, cliJar, "done"); ok {
		t.Fatal("expired ticket accepted")
	}
	rec = httptest.NewRecorder()
	w.handle(w.choose)(rec, httptest.NewRequest("GET", "https://alias.test/login?code="+sampleCode, nil))
	if rec.Code != 303 || rec.Header().Get("Location") != "https://example.test/login?code="+sampleCode {
		t.Fatal(rec.Code, rec.Header())
	}
	rec = httptest.NewRecorder()
	w.handle(w.callback)(rec, httptest.NewRequest("GET", "https://alias.test/login/github/callback?code=private", nil))
	if rec.Code != 400 || rec.Header().Get("Location") != "" {
		t.Fatal(rec.Code, rec.Header())
	}
}

func TestDisplayedCodeWithFileStore(t *testing.T) {
	store, err := accounts.NewFile(filepath.Join(t.TempDir(), "accounts.json"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	hash := sha256.Sum256([]byte("test login"))
	pending, err := store.StartLogin(ctx, hash, "test", accounts.KindCLI)
	if err != nil {
		t.Fatal(err)
	}
	providerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			fmt.Fprint(w, `{"access_token":"fake-access","token_type":"Bearer"}`)
		case "/identity":
			fmt.Fprint(w, `{"sub":"new-coach"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(providerServer.Close)
	p := provider{"google", "test-id", "test-secret", providerServer.URL + "/authorize", providerServer.URL + "/token", providerServer.URL + "/identity"}
	_, origin, client := loopback(t, store, []provider{p})
	shown := accounts.Show(pending.Code)
	if status, body, _ := send(t, client, "GET", origin+"/login?code="+pending.Code, "", nil); status != 200 || !strings.Contains(body, `value="`+shown+`"`) {
		t.Fatalf("canonical link: %d %s", status, body)
	}
	status, _, h := send(t, client, "POST", origin+"/login/google", origin, url.Values{"code": {shown}})
	if status != 303 {
		t.Fatalf("dashed form submission: %d", status)
	}
	if status, body, _ := send(t, client, "GET", origin+"/login?code="+shown, "", nil); status != 200 || !strings.Contains(body, `value="`+shown+`"`) {
		t.Fatalf("dashed link: %d %s", status, body)
	}
	auth, err := url.Parse(h.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	status, _, h = send(t, client, "GET", origin+"/login/google/callback?"+url.Values{"state": {auth.Query().Get("state")}, "code": {"fake-code"}}.Encode(), "", nil)
	if status != 303 || h.Get("Location") != "/login/name" {
		t.Fatalf("callback: %d %s", status, h.Get("Location"))
	}
	status, _, h = send(t, client, "POST", origin+"/login/name", origin, url.Values{"name": {"Ada Bot"}})
	if status != 303 || h.Get("Location") != "/login/done" {
		t.Fatalf("signup: %d %s", status, h.Get("Location"))
	}
	if done, coach, err := store.Poll(ctx, pending.Code, hash); err != nil || !done || coach != "Ada Bot" {
		t.Fatalf("poll: %v %q %v", done, coach, err)
	}
}
