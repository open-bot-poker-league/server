// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package boards

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/ranking"
	"github.com/open-bot-poker-league/botpoker/server/accounts"
	"github.com/open-bot-poker-league/botpoker/server/serverlog"
)

type source struct {
	sessions []accounts.Session
	scans    int
	err      error
}

func (s *source) BoardSessions(context.Context) ([]accounts.Session, error) {
	s.scans++
	return s.sessions, s.err
}
func (*source) Pool(context.Context) ([]accounts.Bot, error) { return nil, nil }
func (*source) AccountByID(_ context.Context, id string) (accounts.Account, error) {
	return accounts.Account{Coach: id}, nil
}

func TestCacheHorizonAndRefreshFailure(t *testing.T) {
	now := time.Now().UTC()
	close := now.Add(-Week + 10*time.Second)
	src := &source{sessions: []accounts.Session{played("a", close, close, 600, [6]int64{})}}
	var c Cache
	get := func() (Snapshot, error) { return c.Get(context.Background(), func() time.Time { return now }, src) }
	weekly := ranking.View{Weekly: true}
	snap, err := get()
	if err != nil || len(snap.Rows(weekly)) == 0 {
		t.Fatalf("first scan: %v", err)
	}
	now = now.Add(9 * time.Second)
	if snap, err := get(); err != nil || len(snap.Rows(weekly)) == 0 || src.scans != 1 {
		t.Fatalf("cache hit: %v scans %d", err, src.scans)
	}
	now = now.Add(time.Second)
	if snap, err := get(); err != nil || len(snap.Rows(weekly)) != 0 || len(snap.Rows(ranking.View{})) == 0 || src.scans != 2 {
		t.Fatalf("expiry: %v scans %d", err, src.scans)
	}
	now = now.Add(time.Minute)
	src.err = errors.New("store failure")
	if snap, err := get(); err != nil || !snap.Old.Equal(now.Add(-time.Minute)) || len(snap.Rows(ranking.View{})) != 5 {
		t.Fatalf("the last ones: %v, from %v", err, snap.Old)
	}
	now = now.Add(time.Hour - time.Minute)
	if snap, err := get(); !errors.Is(err, src.err) || len(snap.Rows(ranking.View{})) != 0 {
		t.Fatalf("an hour old and served: %v", err)
	}
	src.err = nil
	if snap, err := get(); err != nil || !snap.Old.IsZero() || src.scans != 5 {
		t.Fatalf("recovery: %v scans %d", err, src.scans)
	}
}

// A caller can leave mid-refresh without killing the scan that serves the
// other callers. The source only finishes when the test releases it.
func TestCacheLoaderLeaves(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	first, leave := context.WithCancel(ctx)
	defer leave()
	now := time.Now()
	var cache Cache
	src := &heldSource{
		source:  source{sessions: []accounts.Session{played("one", now, now, 600, [6]int64{})}},
		started: make(chan time.Time, 1), release: make(chan struct{}, 1),
	}
	done := make(chan error, 1)
	go func() {
		_, err := cache.Get(first, func() time.Time { return now }, src)
		done <- err
	}()
	select {
	case deadline := <-src.started:
		if d := time.Until(deadline); d < RefreshLimit-5*time.Second || d > RefreshLimit {
			t.Errorf("shared deadline in %v, want independent %v budget", d, RefreshLimit)
		}
	case <-ctx.Done():
		t.Fatal("refresh did not start")
	}
	defer close(src.release)
	leave()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("leaving caller got %v", err)
		}
	case <-ctx.Done():
		t.Fatal("leaving caller waited for the refresh")
	}
	// A distinct live caller gets the same still-running refresh. The
	// source reports an error if that refresh was discarded and restarted.
	src.release <- struct{}{}
	snap, err := cache.Get(ctx, func() time.Time { return now }, src)
	if err != nil || len(snap.Rows(ranking.View{})) != 5 || src.calls.Load() != 1 {
		t.Fatalf("live caller: rows %d, scans %d, error %v", len(snap.Rows(ranking.View{})), src.calls.Load(), err)
	}
}

type heldSource struct {
	source
	started chan time.Time
	release chan struct{}
	calls   atomic.Int32
}

func (s *heldSource) BoardSessions(ctx context.Context) ([]accounts.Session, error) {
	if s.calls.Add(1) != 1 {
		return nil, errors.New("shared refresh restarted")
	}
	deadline, _ := ctx.Deadline()
	s.started <- deadline
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.release:
		return s.sessions, nil
	}
}

func TestCacheRefreshPanicLetsNextRequestRetry(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	now := time.Now()
	clock := func() time.Time { return now }
	var cache Cache
	src := &panicOnceSource{
		source:  source{sessions: []accounts.Session{played("one", now, now, 600, [6]int64{})}},
		started: make(chan struct{}), release: make(chan struct{}),
	}
	defer func() {
		select {
		case <-src.release:
		default:
			close(src.release)
		}
	}()
	get := func(now func() time.Time, done chan<- error) {
		snap, err := cache.Get(ctx, now, src)
		if len(snap.Rows(ranking.View{})) != 0 {
			t.Error("failed refresh returned rows")
		}
		done <- err
	}
	first, second := make(chan error, 1), make(chan error, 1)
	go get(clock, first)
	select {
	case <-src.started:
	case <-ctx.Done():
		t.Fatal("refresh did not start")
	}
	joined := make(chan struct{})
	signalJoined := sync.OnceFunc(func() { close(joined) })
	go get(func() time.Time { signalJoined(); return now }, second)
	select {
	case <-joined:
	case <-ctx.Done():
		t.Fatal("second request did not join")
	}
	close(src.release)
	for i, done := range []chan error{first, second} {
		select {
		case err := <-done:
			if err == nil || err.Error() != "standings refresh panicked" {
				t.Fatalf("request %d: %v", i, err)
			}
		case <-ctx.Done():
			t.Fatalf("request %d stayed blocked", i)
		}
	}
	snap, err := cache.Get(ctx, clock, src)
	if err != nil || len(snap.Rows(ranking.View{})) != 5 || src.scans != 2 {
		t.Fatalf("retry: rows %d, scans %d, error %v", len(snap.Rows(ranking.View{})), src.scans, err)
	}
}

type panicOnceSource struct {
	source
	started, release chan struct{}
}

func (s *panicOnceSource) BoardSessions(ctx context.Context) ([]accounts.Session, error) {
	rows, err := s.source.BoardSessions(ctx)
	if s.scans == 1 {
		close(s.started)
		select {
		case <-s.release:
			panic("injected source panic")
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return rows, err
}

// league is a source whose bots, names, speed and failures a test sets.
type league struct {
	mu       sync.Mutex
	sessions []accounts.Session
	bots     []accounts.Bot
	names    map[string]string
	took     time.Duration // a read of the sessions
	err      error         // from it
	small    error         // from the other reads
	each     time.Duration // one of the other reads
	bad      string        // an account that can't be read
	deaf     bool          // the read of the sessions doesn't heed its context
	scans    int
}

func (l *league) set(f func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	f()
}

func (l *league) BoardSessions(ctx context.Context) ([]accounts.Session, error) {
	l.mu.Lock()
	l.scans++
	took, err, deaf := l.took, l.err, l.deaf
	l.mu.Unlock()
	if deaf {
		time.Sleep(took)
	}
	select {
	case <-time.After(took):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return l.sessions, err
}

// other is a read that isn't of the sessions.
func (l *league) other(ctx context.Context) error {
	l.mu.Lock()
	each := l.each
	l.mu.Unlock()
	select {
	case <-time.After(each):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *league) Pool(ctx context.Context) ([]accounts.Bot, error) {
	if err := l.other(ctx); err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.bots, l.small
}

func (l *league) AccountByID(ctx context.Context, id string) (accounts.Account, error) {
	if err := l.other(ctx); err != nil {
		return accounts.Account{}, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.small != nil {
		return accounts.Account{}, l.small
	}
	if id == l.bad {
		return accounts.Account{}, errors.New("unreadable")
	}
	if n, ok := l.names[id]; ok {
		return accounts.Account{ID: id, Coach: n}, nil
	}
	return accounts.Account{}, accounts.ErrAccountNotFound
}

func newLeague() *league {
	now := time.Now()
	return &league{
		sessions: []accounts.Session{played("one", now, now, 600, [6]int64{500, 400, 300, -300, -400, -500})}, // chairs a d c b f e
		bots: []accounts.Bot{{Fingerprint: "a", Name: "A", Coach: "Alice", Account: "Alice"}, {Fingerprint: "d", Name: "D", Coach: "Team", Account: "Team"},
			{Fingerprint: "c", Name: "C", Coach: "Carol", Account: "Carol"}, {Fingerprint: "b", Name: "B", Coach: "Team", Account: "Team"}},
		names: map[string]string{"Alice": "Alice", "Team": "Team", "Carol": "Carol", "Eve": "Eve", "Fred": "Fred"},
	}
}

// names is a view's rows, in their order, with their ranks.
func names(s Snapshot, bots bool) (out string) {
	for _, r := range s.Rows(ranking.View{Bots: bots}) {
		if bots {
			out += fmt.Sprint(r.Rank, r.Bot, " by ")
		} else {
			out += fmt.Sprint(r.Rank)
		}
		out += r.Coach + " "
	}
	return out
}

// While refreshes fail, the last snapshot is served, at once and with one
// refresh a minute however many ask, until it is an hour old.
// Each refresh that fails is logged once.
func TestTheLastSnapshotIsServed(t *testing.T) {
	var log bytes.Buffer
	was := slog.Default()
	serverlog.New(&log, "").SetDefault()
	t.Cleanup(func() { serverlog.New(os.Stderr, "").SetDefault(); slog.SetDefault(was) })
	synctest.Test(t, func(t *testing.T) {
		l, down := newLeague(), errors.New("down")
		var c Cache
		get := func() (Snapshot, error, time.Duration) {
			began := time.Now()
			s, err := c.Get(t.Context(), time.Now, l)
			return s, err, time.Since(began)
		}
		l.set(func() { l.err = down })
		if _, err, _ := get(); !errors.Is(err, down) {
			t.Fatalf("with nothing to serve: %v", err)
		}
		l.set(func() { l.err = nil })
		made := time.Now()
		if s, err, _ := get(); err != nil || !s.Old.IsZero() || l.scans != 2 {
			t.Fatalf("the first: %v, old %v, %d reads", err, s.Old, l.scans)
		}
		l.set(func() { l.err, l.took, l.scans = down, 3*time.Second, 0 })
		time.Sleep(time.Minute)
		for range 58 * 12 { // each 5 s
			s, err, took := get()
			if err != nil || !s.Old.Equal(made) || len(s.Rows(ranking.View{})) != 5 {
				t.Fatalf("after %v: %v, from %v", time.Since(made), err, s.Old)
			}
			if took > 0 && time.Since(made) > 2*time.Minute {
				t.Fatalf("after %v it waits %v", time.Since(made), took)
			}
			synctest.Wait()
			time.Sleep(5 * time.Second)
		}
		if l.scans < 50 || l.scans > 59 {
			t.Errorf("%d refreshes in 58 minutes", l.scans)
		}
		if n := strings.Count(log.String(), "standings: a refresh failed"); n != l.scans+1 { // and the very first
			t.Errorf("%d failures logged, of %d", n, l.scans+1)
		}
		time.Sleep(time.Hour - time.Since(made))
		if s, err, _ := get(); !errors.Is(err, down) || s.Rows(ranking.View{}) != nil {
			t.Errorf("an hour old: %v", err)
		}
		l.set(func() { l.err = nil })
		if s, err, _ := get(); err != nil || !s.Old.IsZero() {
			t.Errorf("up again: %v, old %v", err, s.Old)
		}
	})
}

// After a while without requests, one waits for a refresh before it gets the
// last snapshot.
func TestAQuietSiteTriesFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLeague()
		var c Cache
		get := func() Snapshot {
			t.Helper()
			s, err := c.Get(t.Context(), time.Now, l)
			if err != nil {
				t.Fatal(err)
			}
			return s
		}
		get()
		time.Sleep(time.Minute)
		l.set(func() { l.err = errors.New("down") })
		if get().Old.IsZero() {
			t.Error("as if it were new")
		}
		l.set(func() { l.err, l.took = nil, time.Second })
		time.Sleep(keepFresh)
		if s := get(); !s.Old.IsZero() {
			t.Error("the old one, with the boards up again")
		}
	})
}

// A refresh that takes long holds a request up for patience, no longer, and
// takes the last snapshot's place when it ends.
func TestASlowRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLeague()
		var c Cache
		get := func() (Snapshot, error) { return c.Get(t.Context(), time.Now, l) }
		if _, err := get(); err != nil {
			t.Fatal(err)
		}
		for _, took := range []time.Duration{15 * time.Second, time.Hour} { // the second is cut off at RefreshLimit
			time.Sleep(time.Minute)
			l.set(func() { l.took, l.scans = took, 0 })
			began := time.Now()
			s, err := get()
			if err != nil || s.Old.IsZero() || time.Since(began) != patience {
				t.Fatalf("%v: %v after %v, old %v", took, err, time.Since(began), s.Old)
			}
			if s, err := get(); err != nil || s.Old.IsZero() || time.Since(began) != patience {
				t.Fatalf("%v: the next, %v after %v", took, err, time.Since(began))
			}
			time.Sleep(RefreshLimit)
			if s, err := get(); err != nil || s.Old.IsZero() != (took < RefreshLimit) || l.scans != 1 {
				t.Errorf("%v: once it has ended, %v, old %v, %d reads", took, err, s.Old, l.scans)
			}
		}
		synctest.Wait()
		time.Sleep(time.Minute) // the last one's end
	})
}

// The last snapshot has the bots and names there are now, not those it was
// made with, unless they can't be read either.
func TestTheLastSnapshotIsRenewed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLeague()
		var c Cache
		get := func() Snapshot {
			t.Helper()
			s, err := c.Get(t.Context(), time.Now, l)
			if err != nil {
				t.Fatal(err)
			}
			return s
		}
		was := get()
		if b, k := names(was, true), names(was, false); b != "1A by Alice 2D by Team 3C by Carol 4B by Team " || k != "1Alice 2Carol 3Team 4Fred 5Eve " {
			t.Fatalf("%q, %q", b, k)
		}
		if !was.Public("one", "a") {
			t.Fatal("the first bot's session isn't public")
		}
		// a is retired, d is another version by a coach with a new name, Fred's
		// new name is his account's alone, and Eve's account is gone.
		l.set(func() {
			l.err = errors.New("down")
			l.bots = []accounts.Bot{{Fingerprint: "d", Name: "D2", Coach: "New Team", Account: "Team"}, {Fingerprint: "c", Name: "C", Coach: "Carol", Account: "Carol"}, {Fingerprint: "z", Name: "Z", Coach: "Carol", Account: "Carol"}}
			l.names = map[string]string{"Alice": "Alice", "Fred": "Freddy"}
		})
		time.Sleep(time.Minute)
		s := get()
		if b, k := names(s, true), names(s, false); b != "1D2 by New Team 2C by Carol " || k != "1Alice 2Carol 3New Team 4Freddy " {
			t.Errorf("%q, %q", b, k)
		}
		if _, ok := s.Playing("a"); ok || s.Public("one", "a") || !s.Public("one", "d") || s.Rank("d") != 1 {
			t.Error("a retired bot is still there")
		}
		if names(was, true) != "1A by Alice 2D by Team 3C by Carol 4B by Team " {
			t.Error("a snapshot that a request may hold was changed")
		}
		l.set(func() { l.bots, l.small = nil, errors.New("down too") })
		time.Sleep(keepFresh)
		if s := get(); names(s, true) != "1D2 by New Team 2C by Carol " || s.Old.IsZero() {
			t.Errorf("with nothing to be read: %q", names(s, true))
		}
	})
}

// A bot retired since is gone even if a coach's name can't be read, or there
// are more coaches than can be read in renewTime. Those keep the name they had.
func TestARetiredBotIsGoneWhateverTheNames(t *testing.T) {
	const more = 200
	for _, c := range []struct {
		name string
		set  func(*league)
		news func(int) bool // of the coaches' new names
	}{
		{"one can't be read", func(l *league) { l.bad = "Fred" }, func(n int) bool { return n == more+1 }}, // and Eve's
		{"too many", func(l *league) { l.each = 100 * time.Millisecond }, func(n int) bool { return n > 20 && n < 40 }},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := newLeague()
				now := time.Now()
				for i := range more {
					s := played(fmt.Sprint("s", i), now, now, 600, [6]int64{})
					s.Account, s.Challenger = fmt.Sprint("x", i), fmt.Sprint("fp", i)
					s.Tables[0].Seats[0], s.Tables[0].Return.Rows[0].Fingerprint = s.Challenger, s.Challenger
					l.sessions, l.names[s.Account] = append(l.sessions, s), "Coach "+s.Account
				}
				var cache Cache
				get := func() Snapshot {
					t.Helper()
					s, err := cache.Get(t.Context(), time.Now, l)
					if err != nil {
						t.Fatal(err)
					}
					return s
				}
				if s := get(); !s.Public("one", "a") || len(s.Rows(ranking.View{})) != more+5 {
					t.Fatalf("%d coaches", len(s.Rows(ranking.View{})))
				}
				l.set(func() {
					l.err = errors.New("down")
					l.bots = l.bots[1:] // a is retired
					for id := range l.names {
						l.names[id] = "New " + id
					}
					l.names["Alice"] = "Alice" // the retired bot's coach
					c.set(l)
				})
				time.Sleep(time.Minute)
				s := get()
				if _, ok := s.Playing("a"); ok || s.Public("one", "a") || s.Rank("a") != 0 {
					t.Error("the retired bot is still there")
				}
				fresh, rows := map[string]bool{}, s.Rows(ranking.View{})
				for _, r := range rows {
					if strings.HasPrefix(r.Coach, "New ") {
						fresh[r.CoachID] = true
					} else if r.Coach == "" {
						t.Errorf("%s has no name", r.CoachID)
					}
				}
				if len(rows) != more+5 || !c.news(len(fresh)) {
					t.Errorf("%d rows, %d with new names", len(rows), len(fresh))
				}
				for v, list := range s.views {
					for _, r := range list {
						if !v.Bots && strings.HasPrefix(r.Coach, "New ") != fresh[r.CoachID] {
							t.Errorf("%s has two names", r.CoachID)
						}
					}
				}
			})
		})
	}
}

// The renewal has renewTime of its own after patience, and no more.
func TestASlowRenewal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLeague()
		var c Cache
		if _, err := c.Get(t.Context(), time.Now, l); err != nil {
			t.Fatal(err)
		}
		for _, x := range []struct{ each, waits time.Duration }{{3 * time.Second, patience + renewTime}, {time.Second, patience + 3*time.Second}, {time.Hour, patience + renewTime}} {
			time.Sleep(keepFresh + RefreshLimit)
			l.set(func() { l.took, l.each = time.Hour, x.each }) // the pool, then Eve's name and Fred's
			began := time.Now()
			s, err := c.Get(t.Context(), time.Now, l)
			if err != nil || s.Old.IsZero() || time.Since(began) != x.waits {
				t.Errorf("%v a read: %v after %v, want %v", x.each, err, time.Since(began), x.waits)
			}
		}
		time.Sleep(RefreshLimit)
	})
}

// If a refresh doesn't end when it should, the snapshot renewed for it is
// served for keepFresh. After that requests wait for its end, without asking
// again and again, and the next refresh renews the snapshot anew.
func TestARefreshThatOutlivesItsLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLeague()
		var c Cache
		asked := 0
		get := func(limit time.Duration) (Snapshot, error) {
			ctx, cancel := context.WithTimeout(t.Context(), limit)
			defer cancel()
			asked = 0
			return c.Get(ctx, func() time.Time {
				if asked++; asked > 100 {
					return time.Now().Add(24 * time.Hour) // out of the loop
				}
				return time.Now()
			}, l)
		}
		if _, err := get(time.Minute); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		l.set(func() { l.deaf, l.took = true, 10*time.Minute })
		if s, err := get(RefreshLimit); err != nil || s.Old.IsZero() {
			t.Fatalf("the first: %v", err)
		}
		time.Sleep(keepFresh)
		if _, err := get(RefreshLimit); !errors.Is(err, context.DeadlineExceeded) || asked > 3 {
			t.Errorf("while it hangs: %v, asked %d times", err, asked)
		}
		l.set(func() { l.deaf, l.took, l.err, l.bots = false, 0, errors.New("down"), l.bots[1:] })
		s, err := get(time.Hour)
		if err != nil || s.Old.IsZero() || asked > 5 || l.scans != 3 {
			t.Fatalf("when it ends: %v, asked %d times, %d reads", err, asked, l.scans)
		}
		if _, ok := s.Playing("a"); ok {
			t.Error("a bot retired meanwhile is there")
		}
	})
}
