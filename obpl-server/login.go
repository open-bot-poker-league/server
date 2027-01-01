// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/limits"
	"github.com/open-bot-poker-league/botpoker/internal/token"
	"github.com/open-bot-poker-league/botpoker/server/accounts"
	"github.com/open-bot-poker-league/botpoker/server/formbody"
	"github.com/open-bot-poker-league/botpoker/server/loginweb"
	"github.com/open-bot-poker-league/botpoker/server/serverlog"
)

// The sign-in routes botpoker calls (the web pages that complete a code
// are the login web's): mounted only when the server signs coaches in,
// s.origin set.
//
//	POST /v1/login                 {token_hash, label} -> 201 {code, url, expires_at}
//	GET  /v1/login/{code}          Bearer <the code's token> -> {status, coach?}
//	GET  /v1/coach-names/{name}    -> {available, reason?}

// signIns sets s up to sign coaches in from the OAuth settings in the
// environment, origin being OBPL_OAUTH_ORIGIN as set ("" for unset): with
// none, s signs no one in; with some but not all, or a bad origin, it is
// an error. The origin is parsed once, here, and both the browser pages
// and POST /v1/login's url come from it.
func (s *server) signIns(origin string) error {
	var o loginweb.Origin
	if origin != "" {
		var err error
		if o, err = loginweb.ParseOrigin(origin); err != nil {
			return err
		}
	}
	web, err := loginweb.Environment(s.accounts, o, s.inviteOnly)
	if err != nil || web == nil {
		return err
	}
	s.web, s.origin = web, o.String()
	return nil
}

// slowForm answers a form that didn't arrive in time.
var slowForm = refuse(http.StatusRequestTimeout, "the request took longer than %d seconds to arrive; send it again", int(formbody.Time.Seconds()))

// loginBytes bounds POST /v1/login's body; labelBytes, the label in it.
const (
	loginBytes = 4 << 10
	labelBytes = 100
)

// startLogin makes a sign-in code for the token whose sha256 the body
// names: POST /v1/login. The answer's url is where the coach completes it.
func (s *server) startLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TokenHash string `json:"token_hash"`
		Label     string `json:"label"`
	}
	if err := formbody.Read(w, r); err != nil {
		fail(w, r, slowForm)
		return
	}
	if err := decodeOne(http.MaxBytesReader(w, r.Body, loginBytes), &req); err != nil {
		var big *http.MaxBytesError
		if !errors.As(err, &big) {
			err = refuse(http.StatusBadRequest, "send one JSON object {token_hash, label}: %v", err)
		}
		fail(w, r, err)
		return
	}
	h, err := hex.DecodeString(req.TokenHash)
	if err != nil || len(h) != 32 || hex.EncodeToString(h) != req.TokenHash {
		fail(w, r, refuse(http.StatusBadRequest, "token_hash is the token's sha256: 64 lowercase hex digits"))
		return
	}
	if len(req.Label) > labelBytes || !printable(req.Label) {
		fail(w, r, refuse(http.StatusBadRequest, "label is at most %d printable ASCII characters", labelBytes))
		return
	}
	c, err := s.accounts.StartLogin(r.Context(), [32]byte(h), req.Label, accounts.KindCLI)
	if err != nil {
		fail(w, r, err)
		return
	}
	serverlog.Event(r, serverlog.LoginStart)
	shown := accounts.Show(c.Code)
	writeJSON(w, http.StatusCreated, map[string]any{
		"code": shown, "url": s.origin + "/login?code=" + shown, "expires_at": c.ExpiresAt.Format(time.RFC3339),
	})
}

func printable(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// pollLogin says whether a sign-in code is done: GET /v1/login/{code},
// asked with the code's own token. An unknown code, or any other token
// (none included), is 404: a code alone tells nothing.
func (s *server) pollLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	// No token, or one that isn't a token's shape, is answered here, the
	// same as a guessed code, without a read of the store: a request
	// with no credential costs nothing. Any other token not the code's
	// is the store's ErrNoCode.
	t, ok := bearer(r)
	if !ok {
		fail(w, r, noCode)
		return
	}
	done, coach, err := s.accounts.Poll(r.Context(), r.PathValue("code"), token.Hash(t))
	switch {
	case errors.Is(err, accounts.ErrNoCode):
		fail(w, r, noCode)
	case errors.Is(err, accounts.ErrCodeExpired):
		writeJSON(w, http.StatusOK, map[string]string{"status": "expired"})
	case err != nil:
		fail(w, r, err)
	case done:
		writeJSON(w, http.StatusOK, map[string]string{"status": "done", "coach": coach})
	default:
		writeJSON(w, http.StatusOK, map[string]string{"status": "pending"})
	}
}

func newNameLimit(now func() time.Time) *rateLimit {
	return &rateLimit{n: limits.CoachNameChecks, window: limits.CoachNameMinutes * time.Minute, max: 100_000, now: now, by: map[string]rateWindow{}}
}

var noCode = refuse(http.StatusNotFound, "no such sign-in code for this token: run `botpoker login` again")

// coachName says whether a coach name can be had now: GET
// /v1/coach-names/{name}, for the sign-up page as the coach types. It is
// a hint: the sign-up itself decides. A sender past
// limits.CoachNameChecks in limits.CoachNameMinutes is refused, 429,
// before the store is read; the page then says it could not check, and
// the coach can still sign up.
func (s *server) coachName(w http.ResponseWriter, r *http.Request) {
	if _, wait, busy := s.nameLimit.allow(s.sender(r)); wait > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		minutes := int(wait.Minutes()) + 1
		if busy {
			fail(w, r, refuse(http.StatusTooManyRequests, "the server is checking coach names for too many addresses at once; try again in %d minutes (signing up checks the name either way)", minutes))
		} else {
			fail(w, r, refuse(http.StatusTooManyRequests, "this address has checked %d coach names in the last %d minutes, the most the server answers; try again in %d minutes (signing up checks the name either way)",
				limits.CoachNameChecks, limits.CoachNameMinutes, minutes))
		}
		return
	}
	err := s.accounts.NameAvailable(r.Context(), r.PathValue("name"))
	var ne *accounts.NameError
	switch {
	case errors.As(err, &ne):
		writeJSON(w, http.StatusOK, map[string]any{"available": false, "reason": ne.Reason})
	case err != nil:
		fail(w, r, err)
	default:
		writeJSON(w, http.StatusOK, map[string]any{"available": true})
	}
}
