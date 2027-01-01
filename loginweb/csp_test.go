// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package loginweb

import (
	"net/http"
	"strings"
	"testing"
)

func TestChooseFormAction(t *testing.T) {
	github := provider{name: "github", id: "test-id", secret: "test-secret", authorize: "http://localhost:8443/oauth/authorize", token: "https://token.example/exchange", identity: "https://api.example/user"}
	google := provider{name: "google", id: "test-id", secret: "test-secret", authorize: "https://accounts.example/o/oauth2/auth"}
	for _, tc := range []struct {
		name      string
		providers []provider
		want      string
	}{
		{"both providers", []provider{github, google}, "form-action 'self' http://localhost:8443 https://accounts.example"},
		{"GitHub only", []provider{github, {name: "google", authorize: google.authorize}}, "form-action 'self' http://localhost:8443"},
		{"shared origin", []provider{github, {name: "google", id: "test-id", secret: "test-secret", authorize: "http://localhost:8443/google/authorize"}}, "form-action 'self' http://localhost:8443"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, origin, client := loopback(t, &fakeAccounts{}, tc.providers)
			check := func(method, path string, status int, want string) {
				t.Helper()
				gotStatus, _, headers := send(t, client, method, origin+path, "", nil)
				if gotStatus != status {
					t.Fatalf("%s %s: status %d, want %d", method, path, gotStatus, status)
				}
				for _, directive := range strings.Split(headers.Get("Content-Security-Policy"), ";") {
					if got := strings.TrimSpace(directive); strings.HasPrefix(got, "form-action ") {
						if got != want {
							t.Errorf("%s %s: %q, want %q", method, path, got, want)
						}
						return
					}
				}
				t.Errorf("%s %s: missing form-action", method, path)
			}
			check(http.MethodGet, "/login?code="+sampleCode, http.StatusOK, tc.want)
			check(http.MethodGet, "/login?code=invalid", http.StatusBadRequest, "form-action 'self'")
			// A valid GET to the name form is tested separately in the provider flow.
			check(http.MethodGet, "/login/name", http.StatusBadRequest, "form-action 'self'")
		})
	}
}
