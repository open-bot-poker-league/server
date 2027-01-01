// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

// Package gcstest runs fake-gcs-server, a Cloud Storage emulator, for
// tests: OBPL_GCS_EMULATOR names its binary, and tests that need it skip
// when it is not set.
package gcstest

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/testchild"
)

// Env names the emulator's binary.
const Env = "OBPL_GCS_EMULATOR"

// Start runs the emulator, in memory, on a free port of 127.0.0.1, and
// gives back its URL and how to stop it; "" and no error if Env is unset.
func Start() (string, func(), error) {
	bin := os.Getenv(Env)
	if bin == "" {
		return "", func() {}, nil
	}
	url, stop, err := testchild.Start("server started at ", func(port int) *exec.Cmd {
		// At level info it prints its URL; at error it would not.
		return exec.Command(bin, "-backend", "memory", "-scheme", "http", "-host", "127.0.0.1", "-port", fmt.Sprint(port), "-log-level", "info")
	}, 5*time.Second)
	if err != nil {
		return "", nil, fmt.Errorf("fake-gcs-server: %w", err)
	}
	return url, stop, nil
}

var buckets atomic.Int64

// Bucket makes a new, empty bucket on the emulator at url and names it.
func Bucket(url string) (string, error) {
	name := fmt.Sprintf("obpl-test-%d-%d", os.Getpid(), buckets.Add(1))
	resp, err := http.Post(url+"/storage/v1/b", "application/json", strings.NewReader(`{"name":"`+name+`"}`))
	if err != nil {
		return "", err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("making bucket %s: HTTP %d", name, resp.StatusCode)
	}
	return name, nil
}
