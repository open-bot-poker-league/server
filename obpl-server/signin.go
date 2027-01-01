// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/fingerprint"
	"github.com/open-bot-poker-league/botpoker/internal/token"
	"github.com/open-bot-poker-league/botpoker/server/accounts"
	"github.com/open-bot-poker-league/botpoker/server/serverlog"
)

// needsSignIn is the answer to a request that needs a signed-in coach and
// has none: no token, or one that is no account's (never was, or logged
// out). A botpoker from before sign-in reads only the error.
var needsSignIn = &refusal{
	status: http.StatusUnauthorized,
	reason: "not signed in",
	msg:    "sign in first: this needs a signed-in botpoker; run `botpoker login` (a botpoker from before sign-in needs updating first)",
	login:  true,
}

// bearer is the token r carries in its Authorization header, if it has a
// token's shape.
func bearer(r *http.Request) (string, bool) {
	t, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return t, ok && token.Valid(t)
}

// signedIn is the account of r's token, or needsSignIn.
func (s *server) signedIn(r *http.Request) (accounts.Account, error) {
	t, ok := bearer(r)
	if !ok {
		return accounts.Account{}, needsSignIn
	}
	a, err := s.accounts.Account(r.Context(), token.Hash(t))
	if errors.Is(err, accounts.ErrNoToken) {
		return accounts.Account{}, needsSignIn
	}
	return a, err
}

// me answers who is signed in: GET /v1/me. The account's id stays when the
// coach is renamed.
func (s *server) me(w http.ResponseWriter, r *http.Request) {
	a, err := s.signedIn(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"account": a.ID, "coach": a.Coach, "active_bots": a.ActiveBots, "max_active_bots": accounts.MaxActiveBots})
}

// myBot is one of a coach's bots as GET /v1/my/bots lists it.
type myBot struct {
	Fingerprint string    `json:"fingerprint"`
	Name        string    `json:"name"`
	Version     string    `json:"version"`
	PublishedAt time.Time `json:"shared_at"`
	Active      bool      `json:"active"`
}

// myBots lists the signed-in coach's bots, newest first: GET /v1/my/bots.
func (s *server) myBots(w http.ResponseWriter, r *http.Request) {
	a, err := s.signedIn(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	bots, err := s.accounts.Bots(r.Context(), a.ID)
	if err != nil {
		fail(w, r, err)
		return
	}
	mine := make([]myBot, len(bots))
	for i, b := range bots {
		mine[i] = myBot{b.Fingerprint, b.Name, b.Version, b.PublishedAt, b.Active}
	}
	writeJSON(w, http.StatusOK, mine)
}

// retired is the answer to a retire: the bot, out of the pool, and how
// many of the coach's bots are in it now.
type retired struct {
	Fingerprint   string `json:"fingerprint"`
	Name          string `json:"name"`
	Version       string `json:"version"`
	Active        bool   `json:"active"`
	ActiveBots    int    `json:"active_bots"`
	MaxActiveBots int    `json:"max_active_bots"`
}

// retire takes one of the signed-in coach's bots out of the pool, for
// good: POST /v1/my/bots/{fp}/retire, fp the bot's whole fingerprint. No
// session draws it after, and the coach has room for one more. The bot
// stays what it was to sessions that drew it already: its files still
// download, and their tables that seat it are still taken; the same files can't be published
// again. Retiring a bot retired already changes nothing and answers 200
// again, with the coach's count as it is then, so a retry is safe. A
// fingerprint that is not one of the coach's bots answers 404
// in the same words whether it is another coach's or no one's.
func (s *server) retire(w http.ResponseWriter, r *http.Request) {
	a, err := s.signedIn(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	fp := r.PathValue("fp")
	if !fingerprint.Valid(fp) {
		fail(w, r, refuse(http.StatusBadRequest, "%q is not a fingerprint: 64 lowercase hex digits", fp))
		return
	}
	b, a, err := s.accounts.Retire(r.Context(), a.ID, fp)
	if errors.Is(err, accounts.ErrNotFound) {
		err = refuse(http.StatusNotFound, "you have no bot %s: `botpoker bots` lists the bots you have published", fingerprint.Short(fp))
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	serverlog.Event(r, serverlog.Retire, serverlog.Account(a.ID), serverlog.Fingerprint(b.Fingerprint))
	writeJSON(w, http.StatusOK, retired{b.Fingerprint, b.Name, b.Version, b.Active, a.ActiveBots, accounts.MaxActiveBots})
}

// logout ends the request's token: DELETE /v1/tokens/current. A token
// that is no account's already needs no ending: 401, as for any route.
func (s *server) logout(w http.ResponseWriter, r *http.Request) {
	a, err := s.signedIn(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	t, _ := bearer(r)
	if err := s.accounts.Logout(r.Context(), token.Hash(t)); err != nil {
		fail(w, r, err)
		return
	}
	serverlog.Event(r, serverlog.Logout, serverlog.Account(a.ID))
	w.WriteHeader(http.StatusNoContent)
}
