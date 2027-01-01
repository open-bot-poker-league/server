// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package site

import (
	"net/http"

	"github.com/open-bot-poker-league/botpoker/internal/limits"
)

// FeedbackPath is the site's Feedback page: GET shows the form, POST
// sends it (the server's handler, not the site's).
const FeedbackPath = "/feedback"

// Feedback is what the Feedback page shows: the form, holding Text and Contact, and
// above it Error (why the last send was refused) or, when Sent, a thank
// you. Coach is the signed-in visitor's coach name, if any, and SignIn
// where to sign in (empty when sign-in is not configured).
type Feedback struct {
	Text, Contact, Error string
	Sent                 bool
	Coach, SignIn        string
}

type feedbackData struct {
	Feedback
	MaxChars, MaxContactChars int
}

// ServeFeedback answers the Feedback page with status, in the site's page
// shell. Its policy lets the form post to this site, and only here.
func (s *Site) ServeFeedback(w http.ResponseWriter, r *http.Request, status int, f Feedback, header HeaderFunc) {
	s.servePage(w, r, pageData{Title: "Feedback", Here: FeedbackPath, Layout: "feedback-page", Nav: s.nav, status: status,
		Feedback: &feedbackData{Feedback: f, MaxChars: limits.FeedbackTextBytes, MaxContactChars: limits.FeedbackFieldBytes}}, header)
}
