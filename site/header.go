// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package site

import (
	"net/http"

	"github.com/open-bot-poker-league/botpoker/server/boards"
)

// HeaderFunc supplies per-request presentation data and may renew or clear a cookie.
type HeaderFunc func(http.ResponseWriter, *http.Request) Header

// Header contains presentation data only. SignIn is empty when
// web sign-in is disabled. Unavailable means identity could not be resolved.
type Header struct {
	SignIn, CoachHref string
	Coach             string
	Unavailable       bool
	Latest            HeaderWidget
}

// HeaderWidget is the newest closed session that one of the coach's bots
// played in; no Session if there is none.
type HeaderWidget struct {
	Unavailable bool
	Session     string
	Chair       int // the bot's
	Bot         string
	Fingerprint string
	Score       *boards.Score // nil if no table of it came in
}

func (w HeaderWidget) Href() string { return SessionPath(w.Session, w.Chair) }
