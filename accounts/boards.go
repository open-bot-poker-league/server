// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package accounts

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// BoardSessions takes an in-memory snapshot. File replaces its entire data
// tree on a successful write, so existing session slices stay immutable.
func (f *File) BoardSessions(ctx context.Context) ([]Session, error) {
	now := f.now()
	var all []Session
	f.read(func(d *fileData) error {
		for _, s := range d.Sessions {
			all = append(all, s)
		}
		return nil
	})
	return boardSessions(ctx, now, nil, all, func(ctx context.Context, s Session) (Session, error) {
		err := f.change(func(d *fileData) error {
			return f.session(d, s.Account, s.ID, settleForBoard(&s))
		})
		return s, err
	})
}

// BoardSessions reads one bounded page at a time by document name. No
// result-body reads, new indexes, or writes other than normal expiry
// settlement for sessions found due. Concurrent closes may appear on the
// next refresh; this is not a multi-page Firestore transaction.
func (f *Firestore) BoardSessions(ctx context.Context) ([]Session, error) {
	now := f.now()
	var out []Session
	for token := ""; ; {
		var page struct {
			Documents     []*doc `json:"documents"`
			NextPageToken string `json:"nextPageToken"`
		}
		u := f.docs + "/sessions?pageSize=32&mask.fieldPaths=record"
		if token != "" {
			u += "&pageToken=" + url.QueryEscape(token)
		}
		if err := f.retried(ctx, func() error {
			page.Documents, page.NextPageToken = nil, ""
			return f.do(ctx, "listing sessions for standings", http.MethodGet, u, nil, &page)
		}); err != nil {
			return nil, err
		}
		batch := make([]Session, 0, len(page.Documents))
		for _, d := range page.Documents {
			s, err := sessionOf(d)
			if err != nil {
				return nil, err
			}
			batch = append(batch, s)
		}
		var err error
		out, err = boardSessions(ctx, now, out, batch, func(ctx context.Context, s Session) (Session, error) {
			err := f.session(ctx, s.Account, s.ID, settleForBoard(&s))
			return s, err
		})
		if err != nil {
			return nil, err
		}
		if token = page.NextPageToken; token == "" {
			return out, nil
		}
	}
}

func boardSessions(ctx context.Context, now time.Time, out, batch []Session, settle func(context.Context, Session) (Session, error)) ([]Session, error) {
	for _, s := range batch {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if s.State == SessionOpen && !s.ExpiresAt.After(now) {
			var err error
			id := s.ID
			s, err = settle(ctx, s)
			if err != nil {
				return nil, fmt.Errorf("accounts: settling session %s for standings: %w", id, err)
			}
		}
		// Keep pre-penalty zero-return closes for the latest-session widget.
		if s.State != SessionOpen {
			out = append(out, s)
		}
	}
	return out, ctx.Err()
}

func settleForBoard(s *Session) func(*sessionTxn) error {
	return func(t *sessionTxn) error {
		if t.session == nil {
			return ErrNoSession
		}
		t.settle()
		*s = *t.session
		return nil
	}
}
