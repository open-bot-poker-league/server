// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// The rate limits each count requests per sender, in this process's memory:
// feedback messages (newFeedbackLimit) and coach-name checks (newNameLimit).

// sender is who sent r, for the rate limits, as a canonical address:
// an IPv4 address, or an IPv6 address's /64 (one machine is commonly
// given a whole /64). It comes from address; without one, the sender is
// unknownSender: every such request shares one count. It is held in
// memory for a limit's window, never stored or logged.
func (s *server) sender(r *http.Request) string {
	a, ok := s.address(r)
	if !ok {
		unknownOnce.Do(func() {
			slog.Warn("rate limits: a request's sender is not an address (X-Forwarded-For's last entry when proxied, else the connection's); such requests share one count")
		})
		return unknownSender
	}
	if a.Is6() {
		return netip.PrefixFrom(a, 64).Masked().String()
	}
	return a.String()
}

// address is the address r was sent from, an IPv4 one never in its IPv6
// form, and whether there is one. Behind Cloud Run's front end (proxied) it is
// the last address in X-Forwarded-For, which the front end appends (the ones
// before it are the client's to write); else the connection's.
func (s *server) address(r *http.Request) (a netip.Addr, ok bool) {
	raw := ""
	if s.proxied {
		if xff := r.Header.Values("X-Forwarded-For"); len(xff) > 0 {
			raw = xff[len(xff)-1]
			if i := strings.LastIndexByte(raw, ','); i >= 0 {
				raw = raw[i+1:]
			}
		}
	} else if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		raw = host
	}
	a, err := netip.ParseAddr(strings.TrimSpace(raw))
	if err != nil {
		return netip.Addr{}, false
	}
	return a.Unmap().WithZone(""), true
}

// unknownSender is the sender of every request whose address can't be
// read; unknownOnce logs the first.
const unknownSender = "unknown"

var unknownOnce sync.Once

// rateLimit lets each sender make n requests in a window, counted from
// its first; then refuses it until the window ends. A sender is
// forgotten when its window ends: at its next request or anyone's, or at
// the next sweep (sweepEvery). It holds at most max senders: past that a
// new sender is refused, as the server being busy, until the oldest
// window ends, so its memory stays bounded. It is this process's alone:
// each server instance counts on its own.
type rateLimit struct {
	n      int
	window time.Duration
	max    int
	// now is the clock, read only with mu held: so windows enter order in
	// the order they start, which sweepLocked relies on.
	now   func() time.Time
	mu    sync.Mutex
	by    map[string]rateWindow
	order []opened // each window in by, oldest first
}

type rateWindow struct {
	start time.Time
	count int
}

// opened is a window: whose, and when it started.
type opened struct {
	sender string
	start  time.Time
}

// allow counts a request from sender, at the time it returns: wait is 0
// if it may be made, else how long until it may, and busy says that is
// because of the senders held, not this one's count.
func (l *rateLimit) allow(sender string) (at time.Time, wait time.Duration, busy bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.sweepLocked(now)
	w, ok := l.by[sender]
	if !ok {
		if len(l.by) >= l.max {
			return now, l.order[0].start.Add(l.window).Sub(now), true
		}
		w = rateWindow{start: now}
		l.order = append(l.order, opened{sender, now})
	}
	if w.count >= l.n {
		return now, w.start.Add(l.window).Sub(now), false
	}
	w.count++
	l.by[sender] = w
	return now, 0, false
}

// sweep forgets every sender whose window has ended.
func (l *rateLimit) sweep() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sweepLocked(l.now())
}

// sweepLocked forgets every sender whose window has ended by now: those
// at the front of order. A window leaves order with its slot cleared, so
// the array under order keeps no sender's address.
func (l *rateLimit) sweepLocked(now time.Time) {
	for len(l.order) > 0 && !now.Before(l.order[0].start.Add(l.window)) {
		// allow sweeps before it looks a sender up, so a sender's window
		// is always this, its oldest, one.
		delete(l.by, l.order[0].sender)
		l.order[0] = opened{}
		l.order = l.order[1:]
	}
	if len(l.order) == 0 {
		l.order = nil
	}
}

// sweepEvery sweeps every d until ctx ends: so a sender is forgotten at
// most d after its window ends, requests or none.
func (l *rateLimit) sweepEvery(ctx context.Context, d time.Duration) {
	tick := time.NewTicker(d)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			l.sweep()
		}
	}
}
