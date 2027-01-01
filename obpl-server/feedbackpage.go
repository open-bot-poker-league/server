// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/open-bot-poker-league/botpoker/server/formbody"
	"github.com/open-bot-poker-league/botpoker/server/loginweb"
	"github.com/open-bot-poker-league/botpoker/server/serverlog"
	"github.com/open-bot-poker-league/botpoker/server/site"
)

// The site's Feedback page: GET shows a form, POST files what it sends as
// a feedback message, as POST /v1/feedback does for botpoker: the same
// checks, the same store and the same rate limit, one count per sender
// for both. A signed-in visitor's account goes with the message; a
// visitor needn't be signed in.

// feedbackPage shows the form: GET /feedback; ?sent=1 thanks the visitor
// for the message it was sent back from. On a host other than the
// sign-in origin's it sends the browser there.
func (s *server) feedbackPage(w http.ResponseWriter, r *http.Request) {
	if s.origin != "" && !strings.EqualFold(r.Host, s.originHost()) {
		// Its form must be sent from the sign-in origin (feedbackForm).
		http.Redirect(w, r, s.origin+site.FeedbackPath, http.StatusSeeOther)
		return
	}
	deadline := time.Now().Add(headerBudget)
	visitor := s.web.Visitor(r, deadline)
	visitor.WriteCookie(w)
	s.serveFeedback(w, r, http.StatusOK, site.Feedback{Sent: r.URL.Query().Get("sent") == "1"}, visitor, deadline)
}

// A browser counts UTF-16 units, not bytes. Each may take up to three
// UTF-8 bytes, each encoded as %XX. This also covers CRLF and field names.
const feedbackFormBytes = 40 << 10

const unreadableForm = "The form could not be read. Open the Feedback page and try again."

// feedbackForm files the form's message: POST /feedback. It answers a
// message filed by sending the browser back to the page (?sent=1), so a
// reload doesn't send it again; a message refused, with the page again,
// holding the text, and why.
func (s *server) feedbackForm(w http.ResponseWriter, r *http.Request) {
	site.PrivatePage(w.Header())
	slow := formbody.ReadLimit(w, r, feedbackFormBytes) != nil
	deadline := time.Now().Add(headerBudget)
	if slow {
		serverlog.Refused(r, http.StatusRequestTimeout, "feedback form too slow")
		s.serveFeedback(w, r, http.StatusRequestTimeout, site.Feedback{Error: unreadableForm}, loginweb.Visitor{}, deadline)
		return
	}
	if r.Header.Get("Origin") != s.siteOrigin(r) {
		serverlog.Refused(r, http.StatusForbidden, "feedback form from another origin")
		s.serveFeedback(w, r, http.StatusForbidden, site.Feedback{Error: "This form must be sent from the league's site. Open the Feedback page and try again."}, loginweb.Visitor{}, deadline)
		return
	}
	// The form is read before the rate limit is counted, so that a refused
	// message is still in the form; the encoded form is bounded separately.
	r.Body = http.MaxBytesReader(w, r.Body, feedbackFormBytes)
	if err := r.ParseForm(); err != nil {
		var big *http.MaxBytesError
		status, msg := http.StatusBadRequest, unreadableForm
		if errors.As(err, &big) {
			status, msg = http.StatusRequestEntityTooLarge, "The message is too long: shorten it and send it again."
		}
		serverlog.Refused(r, status, "feedback form not readable")
		s.serveFeedback(w, r, status, site.Feedback{Error: msg}, loginweb.Visitor{}, deadline)
		return
	}
	// Browsers send a textarea's line breaks as CRLF.
	text := strings.ReplaceAll(r.PostForm.Get("text"), "\r\n", "\n")
	contact := r.PostForm.Get("contact")
	visitor := s.web.Visitor(r, deadline)
	visitor.WriteCookie(w)
	refused := func(status int, msg string) {
		s.serveFeedback(w, r, status, site.Feedback{Text: text, Contact: contact, Error: msg}, visitor, deadline)
	}
	at, err := s.feedbackAllowed(w, r)
	if err != nil {
		logAndShow(r, err, refused)
		return
	}
	n := note{sentNote: sentNote{Text: text}, Contact: strings.Trim(contact, " \t"), Via: viaWeb}
	switch visitor.State {
	case loginweb.SignedIn:
		n.Account = &noteAccount{ID: visitor.Account.ID, Coach: visitor.Account.Coach}
	case loginweb.Unavailable:
		// Filed without the account, it would read as a signed-out
		// visitor's: ask for it again instead.
		serverlog.Refused(r, http.StatusServiceUnavailable, "feedback form: the visitor's sign-in could not be read")
		refused(http.StatusServiceUnavailable, "Your sign-in could not be checked just now, so the message was not sent. Please send it again in a moment.")
		return
	}
	if _, err := s.fileNote(r, n, at); err != nil {
		logAndShow(r, err, refused)
		return
	}
	http.Redirect(w, r, site.FeedbackPath+"?sent=1", http.StatusSeeOther)
}

// logAndShow logs err, as fail would, and shows it with show: a refusal
// with its sentence, anything else as the server having failed.
func logAndShow(r *http.Request, err error, show func(status int, msg string)) {
	var ref *refusal
	if errors.As(err, &ref) {
		logRefusal(r, ref)
		show(ref.status, sentence(ref.msg))
		return
	}
	serverlog.Failed(r, err)
	show(http.StatusServiceUnavailable, "The message could not be saved just now. Please send it again in a moment.")
}

// sentence is msg, a refusal's text, as a sentence on a page: its first
// letter capitalized, a full stop at its end.
func sentence(msg string) string {
	if msg == "" {
		return msg
	}
	msg = strings.ToUpper(msg[:1]) + msg[1:]
	if !strings.HasSuffix(msg, ".") {
		msg += "."
	}
	return msg
}

// serveFeedback answers the Feedback page with status, for visitor (whose
// cookie the caller has written).
func (s *server) serveFeedback(w http.ResponseWriter, r *http.Request, status int, f site.Feedback, visitor loginweb.Visitor, deadline time.Time) {
	if visitor.State == loginweb.SignedIn {
		f.Coach = visitor.Account.Coach
	} else if s.web.Enabled() {
		f.SignIn = s.origin + "/signin"
	}
	h := s.headerFor(r, visitor, deadline)
	s.site.ServeFeedback(w, r, status, f, func(http.ResponseWriter, *http.Request) site.Header { return h })
}

// originHost is the host of the sign-in origin.
func (s *server) originHost() string {
	_, host, _ := strings.Cut(s.origin, "://")
	return host
}

// siteOrigin is the origin the site's own forms are sent from: the
// sign-in origin when the server has one, else this server's own
// address as r reached it.
func (s *server) siteOrigin(r *http.Request) string {
	if s.origin != "" {
		return s.origin
	}
	scheme := "http"
	if r.TLS != nil || s.proxied && r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}
