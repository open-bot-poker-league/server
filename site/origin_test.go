// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package site

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/open-bot-poker-league/botpoker/internal/config"
)

func TestSiteOrigin(t *testing.T) {
	dir := publicTree(t)
	base, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	const preview = "https://preview.example"
	for _, origin := range []string{"", config.DefaultServer, "https://OPENBOTPOKERLEAGUE.ORG", config.DefaultServer + ":443", config.DefaultServer + ":0443", config.DefaultServer + ":", config.DefaultServer + ".", "https://OPENBOTPOKERLEAGUE.ORG.:0443", preview} {
		t.Run(origin, func(t *testing.T) {
			s, err := NewWithOrigin(dir, origin)
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range []struct {
				path  string
				count int
				link  string
			}{
				{"/", 1, "/docs/"},
				{"/overview", 1, "/boards/"},
				{"/how-to-play/", 3, "/docs/SDK.md#signing-in"},
				{"/docs/faq.md", 0, "/docs/"},
				{"/docs/all.md", 0, "/how-to-play/"},
				{"/docs/SDK.md", 0, ""},
			} {
				get := func(s *Site, host string) string {
					t.Helper()
					r := httptest.NewRequest("GET", "https://"+host+c.path, nil)
					r.Header.Set("X-Forwarded-Host", "ignored.example")
					w := httptest.NewRecorder()
					s.ServeHTTP(w, r)
					if w.Code != 200 {
						t.Fatalf("%s: %d", c.path, w.Code)
					}
					return w.Body.String()
				}
				got := get(s, "first.example")
				if got != get(s, "second.example") {
					t.Errorf("%s changed with Host", c.path)
				}
				if origin != preview || c.path == "/docs/SDK.md" {
					if got != get(base, "first.example") {
						t.Errorf("%s changed for %q", c.path, origin)
					}
					continue
				}
				if strings.Count(got, `botpoker config set server</span> "`+preview+`"`) != c.count || !strings.Contains(got, preview+c.link) {
					t.Errorf("%s: wrong prompt count or missing %s", c.path, preview+c.link)
				}
				if c.path == "/how-to-play/" && !strings.Contains(got, `If it shows another server, stop. Follow <a href="`+preview+`/docs/go.md#start-from-a-starter-bot"`) {
					t.Error("missing server selection before using the league")
				}
				if c.count > 0 && !strings.Contains(got, "If it shows another server, stop.") {
					t.Errorf("%s: missing endpoint check", c.path)
				}
				if c.path != "/docs/all.md" && strings.Contains(got, config.DefaultServer) {
					t.Errorf("%s points back to the default", c.path)
				}
			}
		})
	}
}
