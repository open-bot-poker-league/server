// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/open-bot-poker-league/botpoker/internal/fingerprint"
	"github.com/open-bot-poker-league/botpoker/internal/limits"
	"github.com/open-bot-poker-league/botpoker/internal/scores"
	"github.com/open-bot-poker-league/botpoker/server/formbody"
	"github.com/open-bot-poker-league/botpoker/server/serverlog"
)

// sentNote is what a sender says in a feedback message: what POST
// /v1/feedback takes. A field it doesn't know, at any depth, is dropped.
// What the coach writes in Text is kept as written.
type sentNote struct {
	Text       string         `json:"text"`
	SDKVersion string         `json:"sdk_version"`
	OS         string         `json:"os"`
	Arch       string         `json:"arch"`
	Coach      string         `json:"coach,omitempty"` // as the sender gives it: not checked
	Run        *scores.Scores `json:"run,omitempty"`   // a run's scores, as results.json's "scores"
}

// note is a feedback message as the store keeps it: what was sent, plus
// what the server knows: the page it came from (Via, "web" for the
// site's Feedback page, else empty), the account the sender was signed in
// to, if any, and when it arrived. These fields only, written by the
// server: nothing else about the request is kept, not the sender's
// address, not a header.
type note struct {
	sentNote
	Contact    string       `json:"contact,omitempty"` // supplied only by the web form
	Via        string       `json:"via,omitempty"`
	Account    *noteAccount `json:"account,omitempty"`
	ReceivedAt time.Time    `json:"received_at"`
}

// noteAccount is the account a feedback message's sender was signed in
// to: its id and its coach name when the message arrived.
type noteAccount struct {
	ID    string `json:"id"`
	Coach string `json:"coach"`
}

// feedback files a feedback message: POST /v1/feedback. The answer is its
// id. A sender past limits.FeedbackPerHour in an hour is refused, whatever
// the message holds. Fields it doesn't know are ignored, so that feedback
// from a newer botpoker still arrives. It needs no sign-in; a request
// signed in as a coach files the account with it (see senderAccount).
func (s *server) feedback(w http.ResponseWriter, r *http.Request) {
	if err := formbody.Read(w, r); err != nil {
		fail(w, r, slowForm)
		return
	}
	at, err := s.feedbackAllowed(w, r)
	if err != nil {
		fail(w, r, err)
		return
	}
	var n note
	if err := one(json.NewDecoder(http.MaxBytesReader(w, r.Body, limits.FeedbackBytes)), &n.sentNote); err != nil {
		var big *http.MaxBytesError
		if !errors.As(err, &big) {
			err = refuse(http.StatusBadRequest, "the feedback is not one JSON object {text, sdk_version, os, arch, coach, run}: %v", err)
		}
		fail(w, r, err)
		return
	}
	n.Account = s.senderAccount(r)
	id, err := s.fileNote(r, n, at)
	if err != nil {
		fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"id": id})
}

// feedbackAllowed counts r against the feedback rate limit, one count for
// every sender's messages however they come (botpoker or the site's
// page): the time it was counted at, or a refusal (429) when the sender
// is past limits.FeedbackPerHour in the hour, or the server holds as many
// senders as it can, with Retry-After set on w.
func (s *server) feedbackAllowed(w http.ResponseWriter, r *http.Request) (time.Time, error) {
	at, wait, busy := s.feedbackLimit.allow(s.sender(r))
	if wait <= 0 {
		return at, nil
	}
	w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
	minutes := int(wait.Minutes()) + 1
	if busy {
		return at, refuse(http.StatusTooManyRequests, "the server is taking feedback from too many addresses at once; try again in %d minutes", minutes)
	}
	return at, refuse(http.StatusTooManyRequests, "this address has sent %d feedback messages in the last hour, the most the server takes; try again in %d minutes", limits.FeedbackPerHour, minutes)
}

// senderAccount is the account r is signed in to with a botpoker token,
// or nil: when it carries none, or one that is no one's, or the account
// store failed. Feedback needs no sign-in, so none of these refuses it:
// the message is filed without an account.
func (s *server) senderAccount(r *http.Request) *noteAccount {
	a, err := s.signedIn(r)
	switch {
	case errors.Is(err, needsSignIn):
		return nil
	case err != nil:
		serverlog.Failed(r, err)
		return nil
	}
	return &noteAccount{ID: a.ID, Coach: a.Coach}
}

// fileNote checks n and files it, received at at: its id, or why not.
func (s *server) fileNote(r *http.Request, n note, at time.Time) (string, error) {
	if err := checkNote(&n.sentNote); err != nil {
		return "", err
	}
	if err := checkNoteField("contact", n.Contact); err != nil {
		return "", err
	}
	n.ReceivedAt = at.UTC()
	raw, err := json.Marshal(n)
	if err != nil {
		return "", err
	}
	id, err := s.store.PutFeedback(r.Context(), raw)
	if err != nil {
		return "", err
	}
	fields := []serverlog.Field{serverlog.Bytes(int64(len(n.Text)))}
	if n.Account != nil {
		fields = append(fields, serverlog.Account(n.Account.ID))
	}
	event := serverlog.Feedback
	if n.Via == viaWeb {
		event = serverlog.WebFeedback
	}
	serverlog.Event(r, event, fields...)
	return id, nil
}

// checkNote refuses a message with no text, text over its limit, a short
// field over its limit or holding a control character, or a run naming
// an opponent by anything but a fingerprint (its one string field).
func checkNote(n *sentNote) error {
	if strings.TrimSpace(n.Text) == "" {
		return refuse(http.StatusBadRequest, "the feedback has no text")
	}
	if len(n.Text) > limits.FeedbackTextBytes {
		return refuse(http.StatusRequestEntityTooLarge, "the feedback's text is %d bytes, over the limit of %d", len(n.Text), limits.FeedbackTextBytes)
	}
	for _, f := range []struct{ name, value string }{{"sdk_version", n.SDKVersion}, {"os", n.OS}, {"arch", n.Arch}, {"coach", n.Coach}} {
		if err := checkNoteField(f.name, f.value); err != nil {
			return err
		}
	}
	if n.Run != nil {
		for _, o := range n.Run.Opponents {
			if !fingerprint.Valid(o.Fingerprint) {
				return refuse(http.StatusBadRequest, "the feedback's run names an opponent %q, not a fingerprint (64 lowercase hex digits)", o.Fingerprint)
			}
		}
	}
	return nil
}

func checkNoteField(name, value string) error {
	if len(value) > limits.FeedbackFieldBytes {
		return refuse(http.StatusBadRequest, "the feedback's %s is %d bytes, over the limit of %d", name, len(value), limits.FeedbackFieldBytes)
	}
	if strings.ContainsFunc(value, unicode.IsControl) {
		return refuse(http.StatusBadRequest, "the feedback's %s holds a control character", name)
	}
	return nil
}

// viaWeb is a note's Via when it came from the site's Feedback page.
const viaWeb = "web"

func newFeedbackLimit(now func() time.Time) *rateLimit {
	return &rateLimit{n: limits.FeedbackPerHour, window: time.Hour, max: 100_000, now: now, by: map[string]rateWindow{}}
}
