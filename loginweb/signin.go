// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package loginweb

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/token"
	"github.com/open-bot-poker-league/botpoker/server/accounts"
	"github.com/open-bot-poker-league/botpoker/server/serverlog"
)

// The website's own sign-in. It reuses botpoker's: the server makes a web
// token W and a code of kind web for it, keeps both in a web ticket while
// the provider answers, and the code's completion, the same one write as
// botpoker's, binds W to the account. Only then is W the browser's
// session cookie. A code of one kind never completes on the other's path.

// sessionName is the session cookie's name.
func (w *Web) sessionName() string {
	if w.origin.Scheme == "https" {
		return "__Host-obpl_session"
	}
	return "obpl_session"
}

func (w *Web) setSession(out http.ResponseWriter, value string) {
	w.set(out, w.sessionName(), value, int(accounts.WebLife/time.Second))
}
func (w *Web) clearSession(out http.ResponseWriter) { w.set(out, w.sessionName(), "", -1) }

// session is the request's session cookie, if it has one.
func (w *Web) session(r *http.Request) string {
	c, err := r.Cookie(w.sessionName())
	if err != nil {
		return ""
	}
	return c.Value
}

func (w *Web) webChoose(out http.ResponseWriter, r *http.Request) {
	invited, err := w.invited(r)
	if err != nil {
		webOutcome(out, r, err)
		return
	}
	title := "Sign in to play"
	if invited {
		title = "You're invited"
	}
	// Chrome applies form-action to the provider redirect after the POST.
	out.Header().Set("Content-Security-Policy", w.chooseCSP)
	render(out, http.StatusOK, view{Page: "choose", Web: true, Title: title, InviteOnly: w.inviteOnly, Invited: invited, GitHub: w.providers["github"].id != "", Google: w.providers["google"].id != ""})
}

func (w *Web) webStart(out http.ResponseWriter, r *http.Request) {
	p, ok := w.providers[r.PathValue("provider")]
	if !ok {
		webOutcome(out, r, accounts.ErrNoCode)
		return
	}
	tok, err := token.NewWeb()
	if err != nil {
		webOutcome(out, r, err)
		return
	}
	c, err := w.backend.StartLogin(r.Context(), token.Hash(tok), "web browser", accounts.KindWeb)
	if err != nil {
		webOutcome(out, r, err)
		return
	}
	state, verifier := webState+random(), random()
	w.cookie(out, webJar, ticket{Stage: "oauth", Mode: "web", Code: c.Code, Provider: p.name, State: state, Verifier: verifier, Token: tok}, accounts.CodeLife)
	http.Redirect(out, r, p.authURL(w.redirect(p.name), state, verifier), http.StatusSeeOther)
}

// webState starts every website sign-in's provider state (random()'s
// alphabet has no '.'), so a callback whose ticket is gone, a reload of
// a finished one say, still answers with the website's pages.
const webState = "web."

// webCallback goes on with t, a web ticket whose state is the request's.
func (w *Web) webCallback(out http.ResponseWriter, r *http.Request, t ticket) {
	p, configured := w.providers[r.PathValue("provider")]
	q := r.URL.Query()
	if !configured || t.Provider != p.name || len(q["state"]) != 1 || !token.ValidWeb(t.Token) {
		webOutcome(out, r, accounts.ErrNoCode)
		return
	}
	w.clear(out, webJar)
	if _, err := w.backend.PendingCode(r.Context(), t.Code, accounts.KindWeb); err != nil {
		webOutcome(out, r, err)
		return
	}
	if q.Get("error") != "" || q.Get("code") == "" || len(q["code"]) != 1 {
		webProviderFailure(out, r)
		return
	}
	uid, err := p.identify(r.Context(), w.client, w.redirect(p.name), q.Get("code"), t.Verifier)
	if err != nil {
		webProviderFailure(out, r)
		return
	}
	account, err := w.backend.SignIn(r.Context(), t.Code, accounts.KindWeb, accounts.Identity{Provider: p.name, UID: uid})
	switch {
	case errors.Is(err, accounts.ErrNoAccount):
		if err := w.backend.CheckPass(r.Context(), w.pass(r)); err != nil {
			webOutcome(out, r, err)
			return
		}
		w.cookie(out, webJar, ticket{Stage: "name", Mode: "web", Code: t.Code, Provider: p.name, Subject: uid, Token: t.Token}, accounts.CodeLife)
		http.Redirect(out, r, "/signin/name", http.StatusSeeOther)
	case err == nil:
		serverlog.Event(r, serverlog.WebLogin, serverlog.Account(account.ID), serverlog.Provider(p.name))
		w.webFinish(out, r, t.Token)
	default:
		webOutcome(out, r, err)
	}
}

func webProviderFailure(out http.ResponseWriter, r *http.Request) {
	serverlog.Refused(r, http.StatusBadGateway, "provider sign-in did not finish")
	render(out, http.StatusBadGateway, view{Page: "error", Web: true, Title: "Provider sign-in did not finish", Message: "Start again from the sign-in page."})
}

func (w *Web) webName(out http.ResponseWriter, r *http.Request) {
	t, ok := w.read(r, webJar, "name")
	if !ok {
		webOutcome(out, r, accounts.ErrNoCode)
		return
	}
	if _, err := w.backend.PendingCode(r.Context(), t.Code, accounts.KindWeb); err != nil {
		webOutcome(out, r, err)
		return
	}
	render(out, http.StatusOK, view{Page: "name", Web: true, Title: "Choose a coach name"})
}

func (w *Web) webClaim(out http.ResponseWriter, r *http.Request) {
	t, ok := w.read(r, webJar, "name")
	if !ok || !token.ValidWeb(t.Token) {
		webOutcome(out, r, accounts.ErrNoCode)
		return
	}
	name := r.PostForm.Get("name")
	account, err := w.signUp(out, r, t.Code, accounts.KindWeb, accounts.Identity{Provider: t.Provider, UID: t.Subject}, name)
	var badName *accounts.NameError
	switch {
	case err == nil:
		serverlog.Event(r, serverlog.SignUp, serverlog.Account(account.ID), serverlog.Provider(t.Provider))
		w.webFinish(out, r, t.Token)
	case errors.As(err, &badName):
		status, message := nameMessage(badName)
		serverlog.Refused(r, status, "coach name not available")
		render(out, status, view{Page: "name", Web: true, Title: "Choose a coach name", Name: name, Message: message})
	default:
		webOutcome(out, r, err)
	}
}

// webFinish runs after the completion that bound tok committed: tok is
// the browser's session from now, and the session it had before, if any,
// is ended, best effort (it ages out otherwise). Home is the only place
// a finish goes.
func (w *Web) webFinish(out http.ResponseWriter, r *http.Request, tok string) {
	old := w.session(r)
	w.setSession(out, tok)
	w.clear(out, webJar)
	if old != tok && token.ValidWeb(old) {
		if err := w.backend.LogoutWeb(r.Context(), token.Hash(old)); err != nil {
			serverlog.Failed(r, err) // best effort: it ages out
		}
	}
	http.Redirect(out, r, w.origin.String()+"/", http.StatusSeeOther)
}

// signOut ends this browser's session: POST /signout, from the site only
// (handle checks Origin). botpoker's tokens are not touched.
func (w *Web) signOut(out http.ResponseWriter, r *http.Request) {
	if old := w.session(r); token.ValidWeb(old) {
		if err := w.backend.LogoutWeb(r.Context(), token.Hash(old)); err != nil {
			serverlog.Failed(r, err)
			render(out, http.StatusServiceUnavailable, view{Page: "error", Title: "Sign-out did not finish", Message: "You are still signed in. Please try again in a moment."})
			return
		}
		serverlog.Event(r, serverlog.WebLogout)
	}
	w.clearSession(out)
	http.Redirect(out, r, w.origin.String()+"/", http.StatusSeeOther)
}

// signOutMethod answers GET and HEAD /signout: never a sign-out.
func signOutMethod(out http.ResponseWriter, r *http.Request) {
	out.Header().Set("Cache-Control", "no-store")
	out.Header().Set("Allow", http.MethodPost)
	http.Error(out, "sign out with the button on the site", http.StatusMethodNotAllowed)
}

func webOutcome(out http.ResponseWriter, r *http.Request, err error) {
	v := view{Page: "error", Web: true, Title: "Sign-in did not finish", Message: "Start again from the sign-in page."}
	code := http.StatusBadRequest
	if c, refused, ok := refusedPage(err, true); ok {
		logOutcome(r, c, err)
		render(out, c, refused)
		return
	}
	switch {
	case errors.Is(err, accounts.ErrNoCode):
	case errors.Is(err, accounts.ErrCodeExpired):
		code, v.Title = http.StatusGone, "This sign-in took too long"
	case errors.Is(err, accounts.ErrCodeUsed):
		code, v.Title = http.StatusConflict, "This sign-in has already finished"
	default:
		code, v.Title, v.Message = http.StatusServiceUnavailable, "Sign-in unavailable", "Please try again in a moment."
	}
	logOutcome(r, code, err)
	render(out, code, v)
}

// VisitorState is who a page's visitor is, as far as the server knows.
type VisitorState int

const (
	// SignedOut: no session, or one that is no one's (any more).
	SignedOut VisitorState = iota
	// SignedIn: Account is the visitor's.
	SignedIn
	// Unavailable: the account store failed or was too slow to say. The
	// visitor's session, if any, is kept.
	Unavailable
)

// Visitor is a page request's visitor.
type Visitor struct {
	State   VisitorState
	Account accounts.Account // when SignedIn
	cookie  func(http.ResponseWriter)
}

// WriteCookie sets what the visitor's answer must carry: a renewed
// session cookie (its use was noted), a cleared one (it is no one's), or
// nothing. Call it before the answer's header is written.
func (v Visitor) WriteCookie(out http.ResponseWriter) {
	if v.cookie != nil {
		v.cookie(out)
	}
}

// Enabled says whether the website's sign-in is configured (w is nil when
// it is not): only then does a page offer Sign in.
func (w *Web) Enabled() bool { return w != nil }

// Visitor is r's visitor, known by deadline: a store that hasn't answered
// by then makes the visitor Unavailable. A request to any host but the
// configured origin's is SignedOut, and its session cookie is neither
// read nor set nor cleared.
func (w *Web) Visitor(r *http.Request, deadline time.Time) Visitor {
	if w == nil || !strings.EqualFold(r.Host, w.origin.Host) {
		return Visitor{}
	}
	tok := w.session(r)
	if tok == "" {
		return Visitor{}
	}
	if !token.ValidWeb(tok) {
		return Visitor{cookie: w.clearSession}
	}
	ctx, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()
	type answer struct {
		a       accounts.Account
		renewed bool
		err     error
	}
	got := make(chan answer, 1)
	go func() {
		a, renewed, err := w.backend.AccountForWeb(ctx, token.Hash(tok))
		got <- answer{a, renewed, err}
	}()
	var ans answer
	select {
	case ans = <-got:
	case <-ctx.Done():
		return Visitor{State: Unavailable}
	}
	switch {
	case errors.Is(ans.err, accounts.ErrNoToken):
		return Visitor{cookie: w.clearSession}
	case ans.err != nil:
		return Visitor{State: Unavailable}
	}
	v := Visitor{State: SignedIn, Account: ans.a}
	if ans.renewed {
		v.cookie = func(out http.ResponseWriter) { w.setSession(out, tok) }
	}
	return v
}
