// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package accounts

import (
	"fmt"
	"testing"
	"time"
)

func TestBoardSessions(t *testing.T) {
	stores(t, func(t *testing.T, e *env) {
		a, _ := signUp(t, e, gh, "Big Fish")
		now := e.clock.now()
		issue := func(id string, n int) Session {
			t.Helper()
			got, err := e.IssueSession(ctx, newSession(id, a.ID, n, e.clock.now()))
			if err != nil {
				t.Fatal(err)
			}
			return got
		}
		post := func(s Session) {
			t.Helper()
			r := returned(s.Tables[0].Seats, "aa", e.clock.now())
			if o, err := e.ReturnTable(ctx, a.ID, s.ID, 1, r); err != nil || o != Accepted {
				t.Fatalf("post: %v, %v", o, err)
			}
			if o, err := e.ReturnTable(ctx, a.ID, s.ID, 1, r); err != nil || o != Repeated {
				t.Fatalf("repeat: %v, %v", o, err)
			}
		}
		post(issue("done", 1))
		empty := issue("empty", 1)
		if _, err := e.AbandonSession(ctx, a.ID, empty.ID); err != nil {
			t.Fatal(err)
		}
		partial := issue("partial", 2)
		post(partial)
		got, err := e.BoardSessions(ctx)
		if err != nil || len(got) != 2 {
			t.Fatalf("before expiry: %v %v", got, err)
		}
		before := map[string]int{}
		for _, s := range got {
			before[s.ID] = s.Returned
		}
		if before["done"] != 1 {
			t.Fatalf("completed result absent: %v", before)
		}
		if count, ok := before["empty"]; !ok || count != 0 {
			t.Fatalf("empty close absent: %v", before)
		}
		e.clock.add(SessionLife + time.Hour)
		// Put enough other session records between the two scoring rows
		// to require a Firestore page boundary, with no synthetic results.
		fillers := make([]Session, 33)
		for i := range fillers {
			fillers[i] = newSession(fmt.Sprintf("empty-%02d", i), a.ID, 1, now)
			fillers[i].State = SessionAbandoned
		}
		switch f := e.Store.(type) {
		case *File:
			if err := f.change(func(d *fileData) error {
				for _, s := range fillers {
					d.Sessions[s.ID] = s
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		case *Firestore:
			var writes []write
			for _, s := range fillers {
				fields, err := sessionFields(s)
				if err != nil {
					t.Fatal(err)
				}
				writes = append(writes, f.create("sessions/"+s.ID, fields))
			}
			if err := f.commit(ctx, "adding test sessions", writes...); err != nil {
				t.Fatal(err)
			}
		}
		for i := 0; i < 2; i++ {
			got, err = e.BoardSessions(ctx)
			if err != nil || len(got) != 36 {
				t.Fatalf("after expiry: %v %v", got, err)
			}
			for _, s := range got {
				if s.ID != partial.ID {
					continue
				}
				if s.State != SessionExpired || s.Returned != 1 || s.Tables[0].Return.Rows[5].Chips != 1800 || !s.Tables[1].MissingAt.Equal(partial.ExpiresAt) {
					t.Fatalf("settled: %+v", s)
				}
			}
		}
		st, err := e.BotStats(ctx, partial.Challenger)
		if err != nil || st.Rows != 2 || st.Missing != 2 {
			t.Fatalf("stats: %+v %v", st, err)
		}
	})
}
