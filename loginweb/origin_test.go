// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package loginweb

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestParseOrigin(t *testing.T) {
	for _, raw := range []string{"https://poker.example", "https://poker.example:8443", "http://localhost:1234", "http://127.0.0.1:1234", "http://[::1]:1234"} {
		if origin, err := ParseOrigin(raw); err != nil || origin.String() != raw {
			t.Errorf("ParseOrigin(%q) = %q, %v", raw, origin.String(), err)
		}
	}
	for _, raw := range []string{"", "http://poker.example", "//poker.example", "https://", "https://user@poker.example", "https://poker.example/", "https://poker.example?", "https://poker.example#part", "https://preview;example", "https://preview$(example)", "https://preview%25example"} {
		if origin, err := ParseOrigin(raw); err == nil || origin.String() != "" {
			t.Errorf("ParseOrigin(%q) = %q, %v; want error and unset origin", raw, origin.String(), err)
		}
	}
}

func TestEnvironmentRequiresExplicitOrigin(t *testing.T) {
	for _, key := range []string{"OBPL_OAUTH_COOKIE_KEY", "OBPL_GITHUB_CLIENT_ID", "OBPL_GITHUB_CLIENT_SECRET", "OBPL_GOOGLE_CLIENT_ID", "OBPL_GOOGLE_CLIENT_SECRET"} {
		t.Setenv(key, "")
	}
	if w, err := Environment(nil, Origin{}, false); w != nil || err != nil {
		t.Fatalf("unconfigured: Web = %v, err = %v", w != nil, err)
	}
	t.Setenv("OBPL_OAUTH_COOKIE_KEY", base64.RawURLEncoding.EncodeToString(make([]byte, 32)))
	t.Setenv("OBPL_GITHUB_CLIENT_ID", "test-client")
	t.Setenv("OBPL_GITHUB_CLIENT_SECRET", "test-secret")
	if w, err := Environment(&fakeAccounts{}, Origin{}, false); w != nil || err == nil || !strings.Contains(err.Error(), "OBPL_OAUTH_ORIGIN") {
		t.Fatalf("unset origin: Web = %v, err = %v", w != nil, err)
	}
	origin, err := ParseOrigin("https://poker.example")
	if err != nil {
		t.Fatal(err)
	}
	for _, inviteOnly := range []bool{false, true} {
		w, err := Environment(&fakeAccounts{}, origin, inviteOnly)
		if err != nil || w == nil || w.origin.String() != origin.String() || w.inviteOnly != inviteOnly {
			t.Fatalf("configured, invite only %v: %+v, err = %v", inviteOnly, w, err)
		}
	}
}
