// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

// Command obpl-server serves the obpl API: coaches publish bots to the pool,
// download the pool's bots, play league sessions and send
// feedback.
//
//	obpl-server --dir D [--addr :8790] [--beginner FILE] [--site TREE]
//	obpl-server --bucket B --firestore P [--addr :8790] [--site TREE]
//
// It keeps everything under D (the coaches' accounts in D/accounts.json),
// or the bots' files, league tables and feedback in the Cloud Storage bucket B
// and the accounts in project P's Firestore database. The
// starter list names the pool bots starter tables draw from, one full
// fingerprint per line ('#' starts a comment): FILE, or config/beginner.txt
// in B (the flag and the file keep the bots' first name). It is read
// again for every pool listing, so it can be changed while the server
// runs.
//
// With OAuth configured (OBPL_OAUTH_ORIGIN, OBPL_OAUTH_COOKIE_KEY and a
// provider's client id and secret: see server/loginweb), it signs
// coaches in: the browser pages under /login and the routes botpoker
// polls. Without, it signs no one in; a half-configured OAuth stops it at
// start.
//
// With --site, it also serves web pages from TREE, a copy of obpl's source
// tree: what obpl is, and the SDK's docs. It reads TREE once, when it
// starts.
//
// A coach plays the league in sessions: the server draws a session's five
// defenders and deals its tables, 20 of 600 hands (--league-tables and
// --league-hands make them smaller, for tests and the gate), and botpoker
// returns each table as it ends.
//
// Every /v1 answer names the botpoker version the server calls current
// (header Botpoker-Current; OBPL_BOTPOKER_CURRENT, the botpoker it was
// built with when unset) and, if it has one, the oldest it takes
// publishes and league tables from (Botpoker-Minimum; OBPL_BOTPOKER_MINIMUM,
// none when unset). A publish, or a league session's issue, return or
// abandon, from a botpoker older than the minimum is refused with 426 and how to update; everything else still
// works for it.
//
// With OBPL_ALLOWED_ADDRESSES, a list of addresses and ranges, it answers
// nobody else: any other request, whatever its path, is refused with 403.
//
// With OBPL_SIGNUP=invite, a coach makes a new account only with an invite,
// a link the operators make; "open", or unset, lets anybody sign up.
//
// It serves HTTP/1.1 and HTTP/2 without TLS (h2c) on the one port: the
// port PORT names if it is set (as Cloud Run sets it), else --addr.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/limits"
	"github.com/open-bot-poker-league/botpoker/server/serverlog"
	"github.com/open-bot-poker-league/botpoker/server/site"
)

func main() {
	dir := flag.String("dir", "", "the directory the server keeps its bots and league tables in (one server per directory)")
	bucket := flag.String("bucket", "", "the Cloud Storage bucket the server keeps its bots, league tables and starter list in, instead of --dir")
	addr := flag.String("addr", ":8790", "the address to listen on (PORT, when set, overrides it: port PORT on every address)")
	beginner := flag.String("beginner", "", "with --dir: the file naming the Starter Bots, one fingerprint per line")
	project := flag.String("firestore", "", "with --bucket: the Google Cloud project whose Firestore database keeps the coaches' accounts")
	tree := flag.String("site", "", "a copy of obpl's source tree, to serve its docs as web pages")
	tables := flag.Int("league-tables", limits.SessionTables, "the tables of a league session (fewer only for tests)")
	hands := flag.Int("league-hands", limits.SessionHands, "the hands of each table of a league session (fewer only for tests)")
	flag.Usage = func() {
		fmt.Fprintln(flag.CommandLine.Output(), "usage: obpl-server --dir D [--addr :8790] [--beginner FILE] [--site TREE]\n       obpl-server --bucket B --firestore P [--addr :8790] [--site TREE]")
		flag.PrintDefaults()
	}
	flag.Parse()
	// Every line on standard error is one JSON object Cloud Logging reads;
	// the request lines join project's traces.
	logger := serverlog.New(os.Stderr, *project)
	logger.SetDefault()
	if (*dir == "") == (*bucket == "") || (*bucket == "") != (*project == "") || (*bucket != "" && *beginner != "") || flag.NArg() > 0 {
		flag.Usage()
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var s *server
	var err error
	where := *dir
	if *bucket != "" {
		s, err = openCloud(ctx, *bucket, *project)
		where = "gs://" + *bucket + " and project " + *project + "'s Firestore"
	} else {
		s, err = open(*dir, *beginner)
	}
	if err != nil {
		fatal(err)
	}
	// Cloud Run sets K_SERVICE; its front end names each request's sender
	// in X-Forwarded-For, for the rate limits and the list of addresses.
	_, s.proxied = os.LookupEnv("K_SERVICE")
	if err := s.setAllowed(os.LookupEnv(allowedEnv)); err != nil {
		fatal(err)
	}
	if s.allowed == nil {
		slog.Info(fmt.Sprintf("open to every sender (%s is not set)", allowedEnv))
	} else {
		slog.Info(fmt.Sprintf("open only to the senders in %s (entries: %d)", allowedEnv, len(s.allowed)))
	}
	if err := s.setSessions(*tables, *hands); err != nil {
		fatal(err)
	}
	signup, set := os.LookupEnv(signupEnv)
	if err := s.setSignup(signup, set); err != nil {
		fatal(err)
	}
	switch {
	case s.inviteOnly:
		slog.Info(fmt.Sprintf("sign-up by invitation: a new account needs an invite (%s is invite)", signupEnv))
	case set:
		slog.Info(fmt.Sprintf("sign-up is open to everybody (%s is open)", signupEnv))
	default:
		slog.Info(fmt.Sprintf("sign-up is open to everybody (%s is not set)", signupEnv))
	}
	origin := os.Getenv("OBPL_OAUTH_ORIGIN")
	if err := s.signIns(origin); err != nil {
		fatal(err)
	}
	// The botpoker version the server calls current (unset: the one it was
	// built with) and the oldest it takes publishes and league tables from
	// (unset: none).
	if err := s.setVersions(os.Getenv("OBPL_BOTPOKER_CURRENT"), os.Getenv("OBPL_BOTPOKER_MINIMUM")); err != nil {
		fatal(err)
	}
	go s.feedbackLimit.sweepEvery(ctx, time.Minute)
	go s.nameLimit.sweepEvery(ctx, time.Minute)
	if *tree != "" {
		st, err := site.NewWithOrigin(*tree, origin)
		if err != nil {
			fatal(err)
		}
		s.site = st
		slog.Info(fmt.Sprintf("site %s: %v", *tree, st))
	}
	*addr = listenAddr(*addr)
	hs := httpServer(*addr, s.routes())
	hs.ErrorLog = logger.ErrorLog()
	// Shutdown waits for requests in progress, their clean-up included;
	// the process ends only once it has.
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		shut, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := hs.Shutdown(shut); err != nil {
			serverlog.Problem(slog.LevelWarn, "stopping", err)
		}
	}()
	slog.Info(fmt.Sprintf("serving %s on %s", where, *addr))
	if err := hs.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		fatal(err)
	}
	<-stopped
	slog.Info("stopped")
}

// fatal logs err at ERROR and ends the process.
func fatal(err error) {
	slog.Error(err.Error())
	os.Exit(1)
}

// httpServer serves h on addr in HTTP/1.1 and in HTTP/2 without TLS (h2c)
// on the same port. Cloud Run caps an HTTP/1 request at 32 MiB, and a
// published bot can be far bigger; a service set to end-to-end HTTP/2 passes
// h2c requests through with no cap.
//
// h gets every request, "OPTIONS *" too: net/http would answer that one itself,
// before the list of addresses. A sender who may ask it gets the mux's 400.
func httpServer(addr string, h http.Handler) *http.Server {
	var p http.Protocols
	p.SetHTTP1(true)
	p.SetUnencryptedHTTP2(true)
	return &http.Server{Addr: addr, Handler: h, Protocols: &p, ReadHeaderTimeout: 10 * time.Second, DisableGeneralOptionsHandler: true}
}

// listenAddr is the address to listen on: port PORT on every address if
// PORT is set (Cloud Run sets it), else addr.
func listenAddr(addr string) string {
	if port := os.Getenv("PORT"); port != "" {
		return ":" + port
	}
	return addr
}
