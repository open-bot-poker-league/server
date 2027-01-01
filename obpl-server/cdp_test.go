// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// chrome is a headless Chrome driven over the DevTools protocol on a pipe
// (--remote-debugging-pipe: Chrome reads commands on its fd 3 and writes
// answers and events on its fd 4, each message JSON ended by a NUL), so
// the test needs no port and no package beyond the standard library.
type chrome struct {
	t      *testing.T
	cmd    *exec.Cmd
	in     io.WriteCloser
	mu     sync.Mutex
	nextID int
	calls  map[int]chan cdpAnswer
	events chan cdpEvent
	done   chan struct{}
	stderr *lockedBuffer
}

type cdpAnswer struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Message string `json:"message"`
	} `json:"error"`
}

type cdpEvent struct {
	Method    string          `json:"method"`
	Params    json.RawMessage `json:"params"`
	SessionID string          `json:"sessionId"`
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.buf) < 64<<10 {
		b.buf = append(b.buf, p...)
	}
	return len(p), nil
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

// startChrome starts the binary at path with args besides its own: a
// profile of t's own, nothing that reaches the network unasked, and the
// pipe. Chrome is ended when t ends.
func startChrome(t *testing.T, path string, args ...string) *chrome {
	t.Helper()
	cmdR, cmdW, err := os.Pipe() // our commands: Chrome reads fd 3
	if err != nil {
		t.Fatal(err)
	}
	evR, evW, err := os.Pipe() // its answers: Chrome writes fd 4
	if err != nil {
		t.Fatal(err)
	}
	all := append([]string{
		"--headless=new", "--remote-debugging-pipe", "--user-data-dir=" + t.TempDir(),
		"--disable-crash-reporter", "--disable-breakpad",
		"--no-first-run", "--no-default-browser-check", "--disable-background-networking",
		"--disable-component-update", "--disable-sync", "--disable-default-apps",
		"--disable-extensions", "--metrics-recording-only", "--no-sandbox", "--disable-gpu",
		"about:blank",
	}, args...)
	c := &chrome{t: t, in: cmdW, calls: map[int]chan cdpAnswer{}, events: make(chan cdpEvent, 4096), done: make(chan struct{}), stderr: &lockedBuffer{}}
	c.cmd = exec.Command(path, all...)
	c.cmd.ExtraFiles = []*os.File{cmdR, evW}
	// Chrome writes outside its profile too (its crash reporter's
	// settings under ~/.config, caches): a home of t's own keeps the
	// runner's home as it was.
	home := t.TempDir()
	c.cmd.Env = append(os.Environ(), "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"),
		"XDG_CACHE_HOME="+filepath.Join(home, ".cache"), "XDG_DATA_HOME="+filepath.Join(home, ".local", "share"))
	c.cmd.Stderr = c.stderr
	if err := c.cmd.Start(); err != nil {
		t.Fatalf("starting Chrome: %v", err)
	}
	cmdR.Close()
	evW.Close()
	go c.read(evR)
	t.Cleanup(func() {
		c.in.Close() // Chrome ends, and removes what it has in the temporary folder: killed, it couldn't
		stuck := time.AfterFunc(30*time.Second, func() { c.cmd.Process.Kill() })
		c.cmd.Wait()
		stuck.Stop()
		<-c.done
	})
	return c
}

func (c *chrome) read(r io.ReadCloser) {
	defer close(c.done)
	defer r.Close()
	br := bufio.NewReader(r)
	for {
		raw, err := br.ReadBytes(0)
		if err != nil {
			c.mu.Lock()
			for id, ch := range c.calls {
				close(ch)
				delete(c.calls, id)
			}
			c.mu.Unlock()
			close(c.events)
			return
		}
		var m struct {
			ID int `json:"id"`
			cdpAnswer
			cdpEvent
		}
		if json.Unmarshal(raw[:len(raw)-1], &m) != nil {
			continue
		}
		if m.ID != 0 {
			c.mu.Lock()
			ch := c.calls[m.ID]
			delete(c.calls, m.ID)
			c.mu.Unlock()
			if ch != nil {
				ch <- m.cdpAnswer
			}
			continue
		}
		select {
		case c.events <- m.cdpEvent:
		default: // a test that reads none of them can't stall Chrome
		}
	}
}

// call sends method to the session (the browser itself for "") and
// decodes its result into result, if not nil.
func (c *chrome) call(session, method string, params, result any) error {
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	ch := make(chan cdpAnswer, 1)
	c.calls[id] = ch
	c.mu.Unlock()
	msg := map[string]any{"id": id, "method": method}
	if params != nil {
		msg["params"] = params
	}
	if session != "" {
		msg["sessionId"] = session
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	if _, err := c.in.Write(append(raw, 0)); err != nil {
		return fmt.Errorf("%s: %v (Chrome: %s)", method, err, c.stderr)
	}
	select {
	case a, ok := <-ch:
		if !ok {
			return fmt.Errorf("%s: Chrome closed its pipe (Chrome: %s)", method, c.stderr)
		}
		if a.Error != nil {
			return fmt.Errorf("%s: %s", method, a.Error.Message)
		}
		if result != nil {
			return json.Unmarshal(a.Result, result)
		}
		return nil
	case <-time.After(30 * time.Second):
		return errors.New(method + ": no answer in 30 s")
	}
}

func (c *chrome) must(session, method string, params, result any) {
	c.t.Helper()
	if err := c.call(session, method, params, result); err != nil {
		c.t.Fatal(err)
	}
}
