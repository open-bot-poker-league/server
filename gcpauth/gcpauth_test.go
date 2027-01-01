// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package gcpauth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// metadata is a stand-in metadata server whose tokens last expiresIn
// seconds; it counts the tokens it hands out.
func metadata(t *testing.T, expiresIn int) *atomic.Int64 {
	var asked atomic.Int64
	md := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Metadata-Flavor") != "Google" || r.URL.Path != "/computeMetadata/v1/instance/service-accounts/default/token" {
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		asked.Add(1)
		json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "expires_in": expiresIn})
	}))
	t.Cleanup(md.Close)
	t.Setenv("GCE_METADATA_HOST", strings.TrimPrefix(md.URL, "http://"))
	return &asked
}

func TestTokenIsKeptUntilAMinuteBeforeItExpires(t *testing.T) {
	for _, c := range []struct {
		expiresIn int
		asked     int64
	}{{3600, 1}, {59, 3}} {
		asked := metadata(t, c.expiresIn)
		tok := Token(&http.Client{})
		for range 3 {
			if got, err := tok(context.Background()); err != nil || got != "tok" {
				t.Fatalf("token %q, %v", got, err)
			}
		}
		if asked.Load() != c.asked {
			t.Errorf("a token lasting %d s: fetched %d times for 3 calls, want %d", c.expiresIn, asked.Load(), c.asked)
		}
	}
}

func TestTokenRefusesAnAnswerWithoutOne(t *testing.T) {
	md := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{}`)) }))
	defer md.Close()
	t.Setenv("GCE_METADATA_HOST", strings.TrimPrefix(md.URL, "http://"))
	if _, err := Token(&http.Client{})(context.Background()); err == nil {
		t.Fatal("an answer with no access_token gave a token")
	}
}
