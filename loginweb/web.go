// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

// Package loginweb serves the browser half of command-line sign-in.
package loginweb

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/open-bot-poker-league/botpoker/server/accounts"
	"github.com/open-bot-poker-league/botpoker/server/formbody"
	"github.com/open-bot-poker-league/botpoker/server/serverlog"
)

// Backend is the browser subset of the account store. The store alone
// validates and claims coach names and completes pending codes.
type Backend interface {
	PendingCode(context.Context, string, accounts.Kind) (accounts.Code, error)
	SignIn(context.Context, string, accounts.Kind, accounts.Identity) (accounts.Account, error)
	SignUp(context.Context, string, accounts.Kind, accounts.Identity, string, accounts.Pass) (accounts.Account, error)
	CheckPass(context.Context, accounts.Pass) error
	// The website's own sign-in also starts codes, reads and ends its
	// sessions' tokens.
	StartLogin(context.Context, [32]byte, string, accounts.Kind) (accounts.Code, error)
	AccountForWeb(context.Context, [32]byte) (accounts.Account, bool, error)
	LogoutWeb(context.Context, [32]byte) error
}

type Web struct {
	backend   Backend
	origin    *url.URL
	key       []byte
	providers map[string]provider
	client    *http.Client
	now       func() time.Time
	chooseCSP string
	// inviteOnly: a new account needs an invite (invite.go).
	inviteOnly bool
}

// Origin is the validated public origin shared by browser and CLI sign-in.
// Its zero value represents an unset origin, not a production default.
type Origin struct{ u *url.URL }

func (o Origin) String() string {
	if o.u == nil {
		return ""
	}
	return o.u.String()
}

// Only DNS names, IP literals and ports are needed; the authority also
// appears in a quoted argument in the site's copyable CLI instructions.
var originAuthority = regexp.MustCompile(`^[A-Za-z0-9.:[\]-]+$`)

// ParseOrigin validates an explicit public origin. HTTP is allowed only for
// loopback development. The caller reads OBPL_OAUTH_ORIGIN once at startup.
func ParseOrigin(raw string) (Origin, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.String() != raw ||
		(u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1"))) {
		return Origin{}, errors.New("set OBPL_OAUTH_ORIGIN to an HTTPS origin without a path (HTTP is for loopback only)")
	}
	if !originAuthority.MatchString(u.Host) {
		return Origin{}, errors.New("OBPL_OAUTH_ORIGIN host and port may only use ASCII letters, digits, dots, hyphens, colons and brackets")
	}
	return Origin{u: u}, nil
}

// Environment configures real providers; when no OAuth setting is
// present it returns nil, leaving browser sign-in unconfigured. With
// inviteOnly, a new account needs an invite.
func Environment(backend Backend, origin Origin, inviteOnly bool) (*Web, error) {
	secret := os.Getenv("OBPL_OAUTH_COOKIE_KEY")
	ps := []provider{
		{"github", os.Getenv("OBPL_GITHUB_CLIENT_ID"), os.Getenv("OBPL_GITHUB_CLIENT_SECRET"), "https://github.com/login/oauth/authorize", "https://github.com/login/oauth/access_token", "https://api.github.com/user"},
		{"google", os.Getenv("OBPL_GOOGLE_CLIENT_ID"), os.Getenv("OBPL_GOOGLE_CLIENT_SECRET"), "https://accounts.google.com/o/oauth2/v2/auth", "https://oauth2.googleapis.com/token", "https://openidconnect.googleapis.com/v1/userinfo"},
	}
	allEmpty := origin.u == nil && secret == ""
	for _, p := range ps {
		allEmpty = allEmpty && p.id == "" && p.secret == ""
	}
	if allEmpty {
		return nil, nil
	}
	w, err := newWeb(backend, origin, secret, ps)
	if err != nil {
		return nil, err
	}
	w.inviteOnly = inviteOnly
	return w, nil
}

func newWeb(backend Backend, origin Origin, secret string, ps []provider) (*Web, error) {
	if backend == nil {
		return nil, errors.New("OAuth requires an account store")
	}
	if origin.u == nil {
		return nil, errors.New("set OBPL_OAUTH_ORIGIN when OAuth is configured")
	}
	key, err := decode.DecodeString(secret)
	if err != nil || len(key) != 32 {
		return nil, errors.New("OBPL_OAUTH_COOKIE_KEY must be 32 bytes in unpadded base64url")
	}
	w := &Web{backend: backend, origin: origin.u, key: key, providers: map[string]provider{}, now: time.Now,
		client: &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	var authorizeOrigins []string
	for _, p := range ps {
		if p.id == "" && p.secret == "" {
			continue
		}
		if p.id == "" || p.secret == "" {
			return nil, fmt.Errorf("set both OAuth client credentials for %s", p.name)
		}
		// Only the trusted authorization URL is a navigation destination.
		u, err := url.Parse(p.authorize)
		if err != nil || u.User != nil || strings.ContainsAny(u.Host, ";*") {
			return nil, fmt.Errorf("invalid authorization URL for %s", p.name)
		}
		authorizeOrigin, err := ParseOrigin(u.Scheme + "://" + u.Host)
		if err != nil {
			return nil, fmt.Errorf("invalid authorization origin for %s", p.name)
		}
		authorizeOrigins = append(authorizeOrigins, authorizeOrigin.String())
		w.providers[p.name] = p
	}
	if len(w.providers) == 0 {
		return nil, errors.New("configure at least one OAuth provider")
	}
	slices.Sort(authorizeOrigins)
	w.chooseCSP = loginCSP(" " + strings.Join(slices.Compact(authorizeOrigins), " "))
	return w, nil
}

// WithTransport returns a copy that uses transport for provider requests.
// Local end-to-end tests can supply a stand-in without changing provider URLs.
func (w *Web) WithTransport(transport http.RoundTripper) *Web {
	copy := *w
	client := *w.client
	client.Transport = transport
	copy.client = &client
	return &copy
}

// Register adds browser routes. The surrounding site serves /style.css
// and /o13.svg. The name-check API is supplied by the account handler.
func (w *Web) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /login", w.handle(w.choose))
	mux.HandleFunc("POST /login/{provider}", w.handle(w.start))
	mux.HandleFunc("GET /login/{provider}/callback", w.handle(w.callback))
	mux.HandleFunc("GET /login/name", w.handle(w.name))
	mux.HandleFunc("POST /login/name", w.handle(w.claim))
	mux.HandleFunc("GET /login/done", w.handle(w.done))
	mux.HandleFunc("GET /signin", w.handle(w.webChoose))
	mux.HandleFunc("POST /signin/{provider}", w.handle(w.webStart))
	mux.HandleFunc("GET /signin/name", w.handle(w.webName))
	mux.HandleFunc("POST /signin/name", w.handle(w.webClaim))
	mux.HandleFunc("GET /invite/{code}", w.handle(w.openInvite))
	mux.HandleFunc("POST /signout", w.handle(w.signOut))
	// The site's GET catch-all would otherwise serve these; they never
	// sign anyone out.
	mux.HandleFunc("GET /signout", signOutMethod)
	mux.HandleFunc("GET /login/form.css", asset("form.css", "text/css; charset=utf-8"))
	mux.HandleFunc("GET /login/name.js", asset("name.js", "text/javascript; charset=utf-8"))
}

func loginCSP(formActionSuffix string) string {
	return "default-src 'none'; style-src 'self'; img-src 'self'; script-src 'self'; connect-src 'self'; form-action 'self'" + formActionSuffix + "; base-uri 'none'; frame-ancestors 'none'"
}

func (w *Web) handle(next http.HandlerFunc) http.HandlerFunc {
	return func(out http.ResponseWriter, r *http.Request) {
		out.Header().Set("Cache-Control", "no-store")
		out.Header().Set("Referrer-Policy", "no-referrer")
		out.Header().Set("X-Content-Type-Options", "nosniff")
		out.Header().Set("Content-Security-Policy", loginCSP(""))
		if r.Method == http.MethodHead {
			serverlog.Refused(r, http.StatusMethodNotAllowed, "HEAD on a sign-in page")
			out.Header().Set("Allow", "GET")
			out.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.Method == http.MethodPost && formbody.Read(out, r) != nil {
			unreadable(out, r, http.StatusRequestTimeout, "sign-in form too slow")
			return
		}
		if !strings.EqualFold(r.Host, w.origin.Host) {
			if r.Method == http.MethodGet && r.URL.Path == "/signin" {
				http.Redirect(out, r, w.origin.String()+"/signin", http.StatusSeeOther)
			} else if r.Method == http.MethodGet && r.URL.Path == "/login" {
				path := "/login"
				if code, ok := accounts.ParseCode(r.URL.Query().Get("code")); ok {
					path += "?code=" + url.QueryEscape(accounts.Show(code))
				}
				http.Redirect(out, r, w.origin.String()+path, http.StatusSeeOther)
			} else if _, ok := accounts.ParseInvite(r.PathValue("code")); ok && r.Method == http.MethodGet {
				http.Redirect(out, r, w.origin.String()+"/invite/"+r.PathValue("code"), http.StatusSeeOther)
			} else {
				serverlog.Refused(r, http.StatusBadRequest, "sign-in on another host")
				render(out, http.StatusBadRequest, view{Page: "error", Title: "Open the sign-in link again", Message: "Sign-in must finish on the same site where it started."})
			}
			return
		}
		if r.Method == http.MethodPost {
			web := websites(r)
			if r.Header.Get("Origin") != w.origin.String() {
				v := view{Page: "error", Title: "Open the sign-in link again", Message: "This form must be submitted from the league site."}
				switch {
				case r.URL.Path == "/signout":
					v.Title, v.Message = "Sign-out did not finish", "Sign out with the button on the league site."
				case web:
					v.Title, v.Web = "Sign in again", true
				}
				serverlog.Refused(r, http.StatusForbidden, "sign-in form from another origin")
				render(out, http.StatusForbidden, v)
				return
			}
			r.Body = http.MaxBytesReader(out, r.Body, 2048)
			if err := r.ParseForm(); err != nil {
				unreadable(out, r, http.StatusBadRequest, "sign-in form not readable")
				return
			}
		}
		next(out, r)
	}
}

// websites says whether r is a form of the website's own sign-in, not of
// botpoker's.
func websites(r *http.Request) bool {
	return strings.HasPrefix(r.URL.Path, "/signin/") || r.URL.Path == "/signout"
}

// unreadable answers a form that couldn't be read, and logs why.
func unreadable(out http.ResponseWriter, r *http.Request, status int, why string) {
	v := view{Page: "error", Title: "Invalid sign-in form", Message: "Open the sign-in link to try again."}
	if websites(r) {
		v.Message, v.Web = "Start again from the sign-in page.", true
	}
	serverlog.Refused(r, status, why)
	render(out, status, v)
}

func (w *Web) pending(out http.ResponseWriter, r *http.Request, code string) bool {
	_, err := w.backend.PendingCode(r.Context(), code, accounts.KindCLI)
	if err == nil {
		return true
	}
	outcome(out, r, err)
	return false
}

func (w *Web) choose(out http.ResponseWriter, r *http.Request) {
	code, ok := accounts.ParseCode(r.URL.Query().Get("code"))
	if !ok {
		outcome(out, r, accounts.ErrNoCode)
		return
	}
	if !w.pending(out, r, code) {
		return
	}
	invited, err := w.invited(r)
	if err != nil {
		outcome(out, r, err)
		return
	}
	// Chrome applies form-action to the provider redirect after the POST.
	out.Header().Set("Content-Security-Policy", w.chooseCSP)
	render(out, http.StatusOK, view{Page: "choose", Title: "Sign in to play", InviteOnly: w.inviteOnly, Invited: invited, Code: accounts.Show(code), GitHub: w.providers["github"].id != "", Google: w.providers["google"].id != ""})
}

func (w *Web) start(out http.ResponseWriter, r *http.Request) {
	p, ok := w.providers[r.PathValue("provider")]
	if !ok {
		outcome(out, r, accounts.ErrNoCode)
		return
	}
	code, valid := accounts.ParseCode(r.PostForm.Get("code"))
	if !valid {
		outcome(out, r, accounts.ErrNoCode)
		return
	}
	if !w.pending(out, r, code) {
		return
	}
	state, verifier := random(), random()
	w.cookie(out, cliJar, ticket{Stage: "oauth", Code: code, Provider: p.name, State: state, Verifier: verifier}, 15*time.Minute)
	http.Redirect(out, r, p.authURL(w.redirect(p.name), state, verifier), http.StatusSeeOther)
}

func (w *Web) redirect(name string) string { return w.origin.String() + "/login/" + name + "/callback" }

// callback is the providers' one redirect URL, for both sign-ins: the
// ticket whose state is the request's takes it. With none, the sign-in
// was overtaken by a newer start or has finished (its ticket cleared),
// and only the state's prefix picks which sign-in's page says so: a
// leftover ticket of either kind is no one's answer here.
func (w *Web) callback(out http.ResponseWriter, r *http.Request) {
	state := r.URL.Query().Get("state")
	if t, ok := w.read(r, webJar, "oauth"); ok && same(t.State, state) {
		w.webCallback(out, r, t)
		return
	}
	if t, ok := w.read(r, cliJar, "oauth"); ok && same(t.State, state) {
		w.cliCallback(out, r)
		return
	}
	if strings.HasPrefix(state, webState) {
		webOutcome(out, r, accounts.ErrNoCode)
		return
	}
	outcome(out, r, accounts.ErrNoCode)
}

func (w *Web) cliCallback(out http.ResponseWriter, r *http.Request) {
	t, ok := w.read(r, cliJar, "oauth")
	p, configured := w.providers[r.PathValue("provider")]
	q := r.URL.Query()
	if !ok || !configured || t.Provider != p.name || !same(t.State, q.Get("state")) || len(q["state"]) != 1 {
		outcome(out, r, accounts.ErrNoCode)
		return
	}
	w.clear(out, cliJar)
	if !w.pending(out, r, t.Code) {
		return
	}
	if q.Get("error") != "" || q.Get("code") == "" || len(q["code"]) != 1 {
		providerFailure(out, r, t.Code)
		return
	}
	uid, err := p.identify(r.Context(), w.client, w.redirect(p.name), q.Get("code"), t.Verifier)
	if err != nil {
		providerFailure(out, r, t.Code)
		return
	}
	account, err := w.backend.SignIn(r.Context(), t.Code, accounts.KindCLI, accounts.Identity{Provider: p.name, UID: uid})
	switch {
	case errors.Is(err, accounts.ErrNoAccount):
		if err := w.backend.CheckPass(r.Context(), w.pass(r)); err != nil {
			outcome(out, r, err)
			return
		}
		w.cookie(out, cliJar, ticket{Stage: "name", Code: t.Code, Provider: p.name, Subject: uid}, 15*time.Minute)
		http.Redirect(out, r, "/login/name", http.StatusSeeOther)
	case err == nil:
		serverlog.Event(r, serverlog.Login, serverlog.Account(account.ID), serverlog.Provider(p.name))
		w.finish(out, r, account.Coach)
	default:
		outcome(out, r, err)
	}
}

func providerFailure(out http.ResponseWriter, r *http.Request, code string) {
	serverlog.Refused(r, http.StatusBadGateway, "provider sign-in did not finish")
	render(out, http.StatusBadGateway, view{Page: "error", Title: "Provider sign-in did not finish", Message: "Try signing in with the provider again.", Code: accounts.Show(code)})
}

func (w *Web) name(out http.ResponseWriter, r *http.Request) {
	t, ok := w.read(r, cliJar, "name")
	if !ok {
		outcome(out, r, accounts.ErrNoCode)
		return
	}
	if w.pending(out, r, t.Code) {
		nameForm(out, http.StatusOK, "", "")
	}
}

func (w *Web) claim(out http.ResponseWriter, r *http.Request) {
	t, ok := w.read(r, cliJar, "name")
	if !ok {
		outcome(out, r, accounts.ErrNoCode)
		return
	}
	if !w.pending(out, r, t.Code) {
		return
	}
	name := r.PostForm.Get("name")
	account, err := w.signUp(out, r, t.Code, accounts.KindCLI, accounts.Identity{Provider: t.Provider, UID: t.Subject}, name)
	var badName *accounts.NameError
	switch {
	case err == nil:
		serverlog.Event(r, serverlog.SignUp, serverlog.Account(account.ID), serverlog.Provider(t.Provider))
		w.finish(out, r, account.Coach)
	case errors.As(err, &badName):
		status, message := nameMessage(badName)
		serverlog.Refused(r, status, "coach name not available")
		nameForm(out, status, name, message)
	default:
		outcome(out, r, err)
	}
}

// nameMessage is the answer to a name that can't be had.
func nameMessage(e *accounts.NameError) (int, string) {
	switch e.Reason {
	case "taken":
		return http.StatusConflict, "That name is already taken. Try another."
	case "reserved":
		return http.StatusConflict, "That name is reserved. Try another."
	}
	return http.StatusBadRequest, e.Reason
}

func nameForm(out http.ResponseWriter, status int, name, message string) {
	render(out, status, view{Page: "name", Title: "Choose a coach name", Name: name, Message: message})
}
func (w *Web) finish(out http.ResponseWriter, r *http.Request, coach string) {
	w.cookie(out, cliJar, ticket{Stage: "done", Coach: coach}, 2*time.Minute)
	http.Redirect(out, r, "/login/done", http.StatusSeeOther)
}
func (w *Web) done(out http.ResponseWriter, r *http.Request) {
	t, ok := w.read(r, cliJar, "done")
	if !ok {
		outcome(out, r, accounts.ErrNoCode)
		return
	}
	render(out, http.StatusOK, view{Page: "done", Title: "Sign-in complete", Name: t.Coach})
}

func outcome(out http.ResponseWriter, r *http.Request, err error) {
	v := view{Page: "error", Title: "This link doesn't work", Message: "Run botpoker login again and open the new link it prints."}
	code := http.StatusBadRequest
	if c, refused, ok := refusedPage(err, false); ok {
		logOutcome(r, c, err)
		render(out, c, refused)
		return
	}
	switch {
	case errors.Is(err, accounts.ErrNoCode):
	case errors.Is(err, accounts.ErrCodeExpired):
		code, v.Title = http.StatusGone, "This sign-in code expired"
	case errors.Is(err, accounts.ErrCodeUsed):
		code, v.Title, v.Message = http.StatusConflict, "This sign-in code was already used", "Return to your terminal. To sign in again, run botpoker login."
	default:
		code, v.Title, v.Message = http.StatusServiceUnavailable, "Sign-in unavailable", "Please try again in a moment."
	}
	logOutcome(r, code, err)
	render(out, code, v)
}

// logOutcome logs a sign-in that ended at an error page: a refusal by its
// kind, a store failure by its error.
func logOutcome(r *http.Request, code int, err error) {
	switch {
	case errors.Is(err, accounts.ErrNeedsInvite):
		serverlog.Refused(r, code, "new account without an invite")
		return
	case errors.Is(err, accounts.ErrInviteGone):
		serverlog.Refused(r, code, "no such invite, or not any more")
		return
	}
	switch code {
	case http.StatusBadRequest:
		serverlog.Refused(r, code, "no such sign-in")
	case http.StatusGone:
		serverlog.Refused(r, code, "sign-in code expired")
	case http.StatusConflict:
		serverlog.Refused(r, code, "sign-in code used")
	default:
		serverlog.Failed(r, err)
	}
}

//go:embed page.html form.css name.js
var files embed.FS
var page = template.Must(template.ParseFS(files, "page.html"))

type view struct {
	Page, Title, Code, Name, Message string
	GitHub, Google                   bool
	// Web is the website's own sign-in: no code, no terminal, and every
	// error page offers "Sign in again".
	Web bool
	// InviteOnly: a new account needs an invite; Invited: this browser has
	// opened a good one.
	InviteOnly, Invited bool
}

func render(out http.ResponseWriter, status int, v view) {
	// With no-referrer Chromium emits Origin: null on form POSTs.
	// Keep same-origin referrers on form pages, never on provider redirects.
	if v.Page == "choose" || v.Page == "name" {
		out.Header().Set("Referrer-Policy", "same-origin")
	}
	out.Header().Set("Content-Type", "text/html; charset=utf-8")
	out.WriteHeader(status)
	_ = page.Execute(out, v)
}
func asset(name, kind string) http.HandlerFunc {
	data, err := files.ReadFile(name)
	if err != nil {
		panic(err)
	}
	return func(out http.ResponseWriter, r *http.Request) {
		out.Header().Set("Content-Type", kind)
		out.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = out.Write(data)
	}
}
