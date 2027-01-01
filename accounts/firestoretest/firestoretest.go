// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

// Package firestoretest runs the Firestore emulator for tests:
// OBPL_FIRESTORE_EMULATOR names its jar (the one firebase-tools keeps,
// cloud-firestore-emulator-v*.jar), run with JAVA_HOME's java or else the
// java on PATH. Tests that need it skip when it is not set.
package firestoretest

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/testchild"
)

// Env names the emulator's jar.
const Env = "OBPL_FIRESTORE_EMULATOR"

var (
	once sync.Once
	url  string
	stop func()
	err  error
)

// URL starts the emulator the first time it is called, in memory on a
// free port of 127.0.0.1, and gives back its URL: "" and no error if Env
// is unset. Stop ends it.
func URL() (string, error) {
	once.Do(func() { url, err = start() })
	return url, err
}

func start() (string, error) {
	jar := os.Getenv(Env)
	if jar == "" {
		return "", nil
	}
	java := "java"
	if home := os.Getenv("JAVA_HOME"); home != "" {
		java = filepath.Join(home, "bin", "java")
	}
	u, end, err := testchild.Start("API endpoint: ", func(port int) *exec.Cmd {
		return exec.Command(java, "-jar", jar, "--host", "127.0.0.1", "--port", fmt.Sprint(port))
	}, 15*time.Second)
	if err != nil {
		return "", fmt.Errorf("the Firestore emulator: %w", err)
	}
	stop = end
	return u, nil
}

// Stop ends the emulator, if URL started it.
func Stop() {
	if stop != nil {
		stop()
	}
}

var projects atomic.Int64

// Project is a new project id: the emulator keeps each project's data
// apart, so each test that takes one starts with an empty database.
func Project() string {
	return fmt.Sprintf("demo-obpl-test-%d-%d", os.Getpid(), projects.Add(1))
}
