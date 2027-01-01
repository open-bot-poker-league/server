// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

// Package formbody takes in the body of a small form (a sign-in, a feedback
// message), which has Time to arrive: one that comes a byte now and then
// would hold one of the server's few places for a request as long as its
// sender likes. Anybody may send these, without a sign-in.
package formbody

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/limits"
)

// Time is how long a form's body may take to arrive.
const Time = 30 * time.Second

// ErrSlow is a body that didn't arrive within Time.
var ErrSlow = errors.New("the form took too long to arrive")

// Read reads r's body into memory, for the handler to read from there, or is
// ErrSlow. Call it before anything that may answer r: over HTTP/1, Go reads
// what is left of a short body before it sends an answer. A body that is
// broken or over the limit reads as it did: the handler refuses it, by its own
// limit.
func Read(w http.ResponseWriter, r *http.Request) error {
	return ReadLimit(w, r, limits.FeedbackBytes)
}

// ReadLimit is Read with the handler's own encoded body limit.
func ReadLimit(w http.ResponseWriter, r *http.Request, most int64) error {
	c := http.NewResponseController(w)
	// The server's own writers take a deadline; one that doesn't, a test's
	// recorder, has no slow body either.
	c.SetReadDeadline(time.Now().Add(Time))
	raw, err := io.ReadAll(io.LimitReader(r.Body, most+1))
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return ErrSlow // the deadline stands: nothing more is waited for
	}
	var rest io.Reader = r.Body
	if err != nil {
		rest = broken{err}
	} else if int64(len(raw)) <= most {
		// All of it is here. The deadline would end the request itself, over
		// HTTP/1, if its handler took longer.
		c.SetReadDeadline(time.Time{})
	}
	r.Body = body{io.MultiReader(bytes.NewReader(raw), rest), r.Body}
	return nil
}

type body struct {
	io.Reader
	io.Closer
}

// broken is a body that ends with an error.
type broken struct{ err error }

func (b broken) Read([]byte) (int, error) { return 0, b.err }
