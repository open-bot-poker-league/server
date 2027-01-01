// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package boards

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"github.com/open-bot-poker-league/botpoker/server/serverlog"
)

const cacheLife = time.Minute

// RefreshLimit bounds one shared refresh, including all reads and settlement.
const RefreshLimit = 20 * time.Second

// What a Cache does with its last snapshot when the boards can't be read anew.
const (
	keepLife  = time.Hour        // it is served until it is this old
	patience  = 10 * time.Second // how long a refresh may take before that one is renewed and served: a request waits renewTime more at most, and a page has 20 s for all its reads
	tryAgain  = time.Minute      // from a failed refresh to the next
	keepFresh = 2 * tryAgain     // how long it is served at once after it was renewed: with nobody asking for longer, the next request waits for a refresh
	renewTime = 4 * time.Second  // for the reads that renew it
)

// Cache shares one in-flight refresh and one short-lived snapshot across
// all eight views. Any request can leave without cancelling the current
// refresh. If a refresh fails, or takes longer than a request may wait, the
// last snapshot is served until it is an hour old, with the bots and the
// coaches' names that there are now (Snapshot.renewed), and the refresh is
// tried again once a minute; with no such snapshot the error is served.
type Cache struct {
	mu          sync.Mutex
	loading     *refresh
	snapshot    Snapshot
	from, until time.Time
	renewed     time.Time // when snapshot was last renewed, zero since a refresh succeeded
	again       time.Time // the next refresh after a failed one
}

type refresh struct {
	kept chan struct{} // closed once the last snapshot is to be served instead
	done chan struct{}
	err  error
}

func (c *Cache) Get(ctx context.Context, now func() time.Time, src Source) (Snapshot, error) {
	for {
		if err := ctx.Err(); err != nil {
			return Snapshot{}, err
		}
		c.mu.Lock()
		at := now()
		if !at.Before(c.from) && at.Before(c.until) {
			snap := c.snapshot
			c.mu.Unlock()
			return snap, nil
		}
		keeps := !c.from.IsZero() && !at.Before(c.from) && at.Before(c.from.Add(keepLife))
		atOnce := keeps && at.Before(c.renewed.Add(keepFresh))
		pending := c.loading
		if pending == nil && !(atOnce && at.Before(c.again)) {
			pending = &refresh{kept: make(chan struct{}), done: make(chan struct{})}
			c.loading = pending
			var last *Snapshot
			if keeps {
				snap := c.snapshot
				last = &snap
			}
			go c.load(src, at, pending, last)
		}
		if atOnce {
			snap := c.snapshot
			c.mu.Unlock()
			return snap, nil
		}
		var kept chan struct{} // never ready if there is nothing to serve
		if keeps && !closed(pending.kept) {
			kept = pending.kept
		} // closed: renewed too long ago, so the next refresh has to do it again
		c.mu.Unlock() // not before: keep closes it under the lock
		select {
		case <-ctx.Done():
			return Snapshot{}, ctx.Err()
		case <-kept:
		case <-pending.done:
			if pending.err != nil && !(keeps && closed(pending.kept)) {
				return Snapshot{}, pending.err
			}
			// Check the clock again: a row can age out during the read.
		}
	}
}

func closed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// load is a refresh begun at at. last is the snapshot to renew if it fails or
// takes long, nil for none.
func (c *Cache) load(src Source, at time.Time, pending *refresh, last *Snapshot) {
	began := time.Now()
	now := func() time.Time { return at.Add(time.Since(began)) }
	type result struct {
		snap Snapshot
		err  error
	}
	read := make(chan result, 1)
	go func() {
		var r result
		r.err = guarded("refresh", func() (err error) {
			// The refresh belongs to the instance, not to any one request.
			ctx, cancel := context.WithTimeout(context.Background(), RefreshLimit)
			defer cancel()
			if r.snap, err = Project(ctx, src, at); err == nil {
				err = ctx.Err()
			}
			return err
		})
		read <- r
	}()
	var late <-chan time.Time // never, with nothing to serve instead
	if last != nil {
		t := time.NewTimer(patience)
		defer t.Stop()
		late = t.C
	}
	var r result
	select {
	case r = <-read:
	case <-late:
		c.keep(src, *last, now, pending)
		last, r = nil, <-read
	}
	if r.err != nil {
		// Requests may be served all the same, and then log nothing.
		serverlog.Problem(slog.LevelError, "standings: a refresh failed", r.err)
		if last != nil {
			c.keep(src, *last, now, pending)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if r.err == nil {
		until := at.Add(cacheLife)
		if !r.snap.ValidUntil.IsZero() && r.snap.ValidUntil.Before(until) {
			until = r.snap.ValidUntil
		}
		c.snapshot, c.from, c.until, c.renewed = r.snap, at, until, time.Time{}
	}
	c.again = now().Add(tryAgain)
	c.loading = nil
	pending.err = r.err
	close(pending.done)
}

// keep has last served, renewed as far as that can be done.
func (c *Cache) keep(src Source, last Snapshot, now func() time.Time, pending *refresh) {
	err := guarded("renewal", func() error {
		ctx, cancel := context.WithTimeout(context.Background(), renewTime)
		defer cancel()
		var err error
		last, err = last.renew(ctx, src)
		return err
	})
	if err != nil {
		serverlog.Problem(slog.LevelError, "standings: the last ones are served with some bots or names as they were", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	last.Old = c.from
	c.snapshot, c.renewed = last, now()
	close(pending.kept)
}

// guarded is f's error, or one for its panic, which is logged.
func guarded(what string, f func() error) (err error) {
	defer func() {
		if p := recover(); p != nil {
			slog.Error("standings "+what+" panicked", "panic_type", fmt.Sprintf("%T", p), "stack", string(debug.Stack()))
			err = errors.New("standings " + what + " panicked")
		}
	}()
	return f()
}
