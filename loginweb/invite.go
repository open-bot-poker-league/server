// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package loginweb

import (
	"errors"
	"net/http"
	"time"

	"github.com/open-bot-poker-league/botpoker/server/accounts"
)

// Where sign-up is by invitation, a new account needs an invite: opening
// its link (GET /invite/{code}) only makes the browser remember it, and
// both sign-ins, the website's and botpoker's, show it to the store when
// they find that the coach has no account. An account made earlier signs in
// as ever, invite or not.

// inviteLife is how long a browser remembers the invite it opened.
const inviteLife = 7 * 24 * time.Hour

// openInvite remembers a good invite and goes on to the sign-in page. It
// uses nothing up: mail and chat programs open links by themselves.
func (w *Web) openInvite(out http.ResponseWriter, r *http.Request) {
	if w.inviteOnly {
		id, ok := accounts.ParseInvite(r.PathValue("code"))
		err := error(accounts.ErrInviteGone)
		if ok {
			err = w.backend.CheckPass(r.Context(), accounts.InvitePass(id))
		}
		if err != nil {
			webOutcome(out, r, err)
			return
		}
		w.cookie(out, inviteJar, ticket{Stage: "invite", Invite: id}, inviteLife)
	}
	http.Redirect(out, r, w.origin.String()+"/signin", http.StatusSeeOther)
}

// pass is what r's browser has to make a new account with: the zero Pass,
// which makes none, if it needs an invite and has opened none.
func (w *Web) pass(r *http.Request) accounts.Pass {
	if !w.inviteOnly {
		return accounts.OpenPass()
	}
	t, ok := w.read(r, inviteJar, "invite")
	if !ok {
		return accounts.Pass{}
	}
	return accounts.InvitePass(t.Invite)
}

// invited says whether r's browser has an invite that is good now, for the
// sign-in pages to say so.
func (w *Web) invited(r *http.Request) (bool, error) {
	if !w.inviteOnly {
		return false, nil
	}
	err := w.backend.CheckPass(r.Context(), w.pass(r))
	if errors.Is(err, accounts.ErrNeedsInvite) || errors.Is(err, accounts.ErrInviteGone) {
		return false, nil
	}
	return err == nil, err
}

// signUp makes the account of either sign-in, with what r's browser has to
// make one with, which is spent then.
func (w *Web) signUp(out http.ResponseWriter, r *http.Request, code string, kind accounts.Kind, id accounts.Identity, name string) (accounts.Account, error) {
	a, err := w.backend.SignUp(r.Context(), code, kind, id, name, w.pass(r))
	if err == nil && w.inviteOnly {
		w.clear(out, inviteJar)
	}
	return a, err
}

// refusedPage is the page, and its status, for a sign-in that ends for want
// of an invite; ok is false for any other err.
func refusedPage(err error, web bool) (code int, v view, ok bool) {
	switch {
	case errors.Is(err, accounts.ErrNeedsInvite):
		return http.StatusForbidden, view{Page: "uninvited", Web: web, Title: "New accounts need an invite"}, true
	case errors.Is(err, accounts.ErrInviteGone):
		return http.StatusGone, view{Page: "invite-gone", Web: web, Title: "This invite link doesn't work any more"}, true
	}
	return 0, view{}, false
}
