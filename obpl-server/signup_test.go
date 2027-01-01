// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"bytes"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSetSignup(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		v          string
		set        bool
		inviteOnly bool
		bad        bool
	}{
		{"", false, false, false},
		{"open", true, false, false},
		{"invite", true, true, false},
		{"", true, false, true},
		{"Invite", true, false, true},
		{"invite ", true, false, true},
		{"closed", true, false, true},
	} {
		s := &server{}
		err := s.setSignup(c.v, c.set)
		if (err != nil) != c.bad || s.inviteOnly != c.inviteOnly {
			t.Errorf("setSignup(%q, %v): invite only %v, %v", c.v, c.set, s.inviteOnly, err)
		}
		if err != nil && !strings.Contains(err.Error(), "OBPL_SIGNUP") {
			t.Errorf("setSignup(%q): %v", c.v, err)
		}
	}
}

// The setting reaches the pages from the environment: the start says who may
// make an account, the sign-in page agrees, and a slip doesn't start.
func TestTheStartSaysWhoMaySignUp(t *testing.T) {
	t.Parallel()
	const beta = "a new account needs an invite"
	for _, c := range []struct {
		env, says string
		asks      bool // the sign-in page asks for an invite
		bad       bool
	}{
		{"OBPL_SIGNUPS=invite", "sign-up is open to everybody (OBPL_SIGNUP is not set)", false, false},
		{"OBPL_SIGNUP=open", "sign-up is open to everybody (OBPL_SIGNUP is open)", false, false},
		{"OBPL_SIGNUP=invite", "sign-up by invitation: a new account needs an invite (OBPL_SIGNUP is invite)", true, false},
		{"OBPL_SIGNUP=", "set it to invite or open", false, true},
		{"OBPL_SIGNUP=yes", "set it to invite or open", false, true},
	} {
		addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(freePort(t, "127.0.0.1")))
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^$")
		cmd.Env = append(os.Environ(), "OBPL_TEST_MAIN=--dir "+t.TempDir()+" --addr "+addr, c.env,
			"OBPL_OAUTH_ORIGIN=http://localhost", "OBPL_OAUTH_COOKIE_KEY="+base64.RawURLEncoding.EncodeToString(make([]byte, 32)),
			"OBPL_GITHUB_CLIENT_ID=test", "OBPL_GITHUB_CLIENT_SECRET=test")
		var logs bytes.Buffer
		cmd.Stderr = &logs
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		exited := make(chan struct{})
		go func() { cmd.Wait(); close(exited) }()
		// It answers or it ends, however long a busy computer takes over that.
		serves, page := false, ""
		for ended := false; !serves && !ended; {
			r, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/signin", nil)
			r.Host = "localhost"
			if resp, err := http.DefaultClient.Do(r); err == nil {
				raw, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				serves, page = true, string(raw)
				continue
			}
			select {
			case <-exited:
				ended = true
			case <-time.After(20 * time.Millisecond):
			}
		}
		cmd.Process.Kill()
		<-exited
		said := logs.String()
		if !strings.Contains(said, c.says) || c.bad == serves || !c.bad && (!strings.Contains(page, "Continue with GitHub") || strings.Contains(page, beta) != c.asks) {
			t.Errorf("%s: %s\n%s", c.env, said, page)
		}
	}
}
