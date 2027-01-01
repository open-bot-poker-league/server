// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package accounts

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

// Firestore's error message, as an error keeps it: one line, nothing a
// terminal acts on, bounded, cut at a rune.
func TestErrorMessage(t *testing.T) {
	for in, want := range map[string]string{
		"The query requires an index.":      "The query requires an index.",
		"two\nlines\r\x1b]52;c;eA==\x07end": "two lines  ]52;c;eA== end",
		"bidi\u202eevil":                    "bidi evil",
		"bad \xff utf8":                     "bad ? utf8",
		"  padded \t":                       "padded",
	} {
		if got := errorMessage(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	long := strings.Repeat("é", messageBytes) // two bytes each
	got := errorMessage(long)
	if !strings.HasSuffix(got, "...") || len(got) > messageBytes+3 || !utf8.ValidString(got) {
		t.Errorf("long message: %d bytes, valid %v", len(got), utf8.ValidString(got))
	}
}

// An error, which the server logs, never names a sign-in code, a token's
// hash or a provider's id for someone: not in what it was reading, and
// not in Firestore's message.
func TestErrorsNameNoPrivateID(t *testing.T) {
	const code, uid = "ABCDEFGH", "github:31337"
	var hash [32]byte
	hash[0] = 0xab
	hexed := hex.EncodeToString(hash[:])
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(w, `{"error":{"code":500,"status":"INTERNAL","message":"failed on projects/p/databases/(default)/documents/device_codes/%s and documents/tokens/%s and identities/%s"}}`, code, hexed, uid)
	}))
	t.Cleanup(srv.Close)
	root := "projects/p/databases/(default)/documents"
	f := &Firestore{root: root, docs: srv.URL + "/v1/" + root, client: srv.Client(), now: time.Now,
		pause: func(int) time.Duration { return time.Millisecond }}
	_, err1 := f.PendingCode(context.Background(), code, KindCLI)
	_, err2 := f.Account(context.Background(), hash)
	for _, err := range []error{err1, err2} {
		if err == nil {
			t.Fatal("no error")
		}
		s := err.Error()
		if strings.Contains(s, code) || strings.Contains(s, hexed) || strings.Contains(s, "31337") || !strings.Contains(s, "device_codes/(id)") {
			t.Errorf("error %q", s)
		}
	}
	if !strings.Contains(err1.Error(), "reading device_codes/(id)") || !strings.Contains(err2.Error(), "reading tokens/(id)") {
		t.Errorf("errors %q, %q", err1, err2)
	}
}

// What the server's log says of a store error, in place of its text.
func TestAPIErrorCategory(t *testing.T) {
	for _, c := range []struct {
		e    apiError
		want string
	}{
		{apiError{status: 400, word: "FAILED_PRECONDITION"}, "missing_index"},
		{apiError{status: 400, word: "FAILED_PRECONDITION", commit: true}, "store_conflict"},
		{apiError{status: 409, word: "ABORTED"}, "store_conflict"},
		{apiError{status: 409, word: "ALREADY_EXISTS"}, "store_conflict"},
		{apiError{status: 429, word: "RESOURCE_EXHAUSTED"}, "store_unavailable"},
		{apiError{status: 503, word: "UNAVAILABLE"}, "store_unavailable"},
		{apiError{status: 403, word: "PERMISSION_DENIED"}, "store_error"},
	} {
		if got := c.e.LogCategory(); got != c.want || c.e.HTTPStatus() != c.e.status || c.e.StatusCode() != c.e.word {
			t.Errorf("%+v: %s, want %s", c.e, got, c.want)
		}
	}
}

// fakeFirestore answers every request with Firestore's error for a query
// whose index is missing, and counts them by kind.
func fakeFirestore(t *testing.T) (*Firestore, *atomic.Int64, *atomic.Int64) {
	t.Helper()
	var queries, commits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, ":runQuery"):
			queries.Add(1)
		case strings.HasSuffix(r.URL.Path, ":commit"):
			commits.Add(1)
		}
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"error":{"code":400,"status":"FAILED_PRECONDITION","message":"The query requires an index.\nYou can create it here: https://console.firebase.google.com/v1/r/project/p/firestore/indexes?create_exemption=abc"}}`)
	}))
	t.Cleanup(srv.Close)
	root := "projects/p/databases/(default)/documents"
	return &Firestore{root: root, docs: srv.URL + "/v1/" + root, client: srv.Client(), now: time.Now,
		pause: func(int) time.Duration { return time.Millisecond }}, &queries, &commits
}

// A query whose index is missing fails at once, with Firestore's message
// and link in the error (for the server's log), and is not tried again:
// it is no lost race. A commit's FAILED_PRECONDITION still is one.
func TestAMissingIndexIsReportedNotRetried(t *testing.T) {
	f, queries, commits := fakeFirestore(t)
	_, err := f.Pool(context.Background())
	var ae *apiError
	if !errors.As(err, &ae) || ae.word != "FAILED_PRECONDITION" || queries.Load() != 1 ||
		!strings.Contains(err.Error(), "FAILED_PRECONDITION: The query requires an index. You can create it here: https://console.firebase.google.com/") {
		t.Fatalf("%d queries: %v", queries.Load(), err)
	}
	err = f.retried(context.Background(), func() error {
		return f.commit(context.Background(), "a commit", write{Delete: f.name("tokens/x")})
	})
	if !errors.As(err, &ae) || commits.Load() != tries {
		t.Fatalf("%d commits, want %d: %v", commits.Load(), tries, err)
	}
}
