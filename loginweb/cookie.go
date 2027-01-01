// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package loginweb

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

var decode = base64.RawURLEncoding.Strict()

// jar is one signed ticket cookie: its name (without the __Host- of an
// HTTPS origin) and the namespace its MAC is made in, so a ticket of one
// jar is never read as the other's, even under the other's name.
type jar struct{ name, namespace string }

var (
	// cliJar holds command-line sign-in tickets, as before web sign-in.
	cliJar = jar{"obpl_login", "obpl browser sign-in v1"}
	// webJar holds the website's own sign-in tickets.
	webJar = jar{"obpl_signin", "obpl browser web sign-in v1"}
	// inviteJar remembers the invite whose link this browser opened. Lax,
	// as every cookie here: sent on the way in from a mail's or a chat's
	// link, and back from the provider.
	inviteJar = jar{"obpl_invite", "obpl browser invite v1"}
)

func (w *Web) cookieName(j jar) string {
	if w.origin.Scheme == "https" {
		return "__Host-" + j.name
	}
	return j.name
}

type ticket struct {
	Stage    string `json:"stage"`
	Mode     string `json:"mode,omitempty"` // "web" in webJar's tickets
	Code     string `json:"code,omitempty"`
	Provider string `json:"provider,omitempty"`
	State    string `json:"state,omitempty"`
	Verifier string `json:"verifier,omitempty"`
	Subject  string `json:"subject,omitempty"`
	Coach    string `json:"coach,omitempty"`
	// Token is the web token the code's completion binds: in web tickets
	// only, HttpOnly, never in a page, a URL or a log.
	Token string `json:"token,omitempty"`
	// Invite is an invite's ID, never its code: in inviteJar's only.
	Invite  string `json:"invite,omitempty"`
	Expires int64  `json:"expires"`
}

func (w *Web) sign(j jar, b string) []byte {
	h := hmac.New(sha256.New, w.key)
	h.Write([]byte(j.namespace + "\x00"))
	h.Write([]byte(b))
	return h.Sum(nil)
}

func (w *Web) cookie(out http.ResponseWriter, j jar, t ticket, d time.Duration) {
	t.Expires = w.now().Add(d).Unix()
	raw, _ := json.Marshal(t)
	b := decode.EncodeToString(raw)
	w.set(out, w.cookieName(j), b+"."+decode.EncodeToString(w.sign(j, b)), int(d/time.Second))
}
func (w *Web) clear(out http.ResponseWriter, j jar) { w.set(out, w.cookieName(j), "", -1) }
func (w *Web) set(out http.ResponseWriter, name, value string, age int) {
	http.SetCookie(out, &http.Cookie{Name: name, Value: value, Path: "/", MaxAge: age, Secure: w.origin.Scheme == "https", HttpOnly: true, SameSite: http.SameSiteLaxMode})
}
func (w *Web) read(r *http.Request, j jar, stage string) (ticket, bool) {
	var t ticket
	c, e := r.Cookie(w.cookieName(j))
	if e != nil || len(c.Value) > 2048 {
		return t, false
	}
	b, sig, ok := strings.Cut(c.Value, ".")
	if !ok {
		return t, false
	}
	mac, e := decode.DecodeString(sig)
	if e != nil || !hmac.Equal(mac, w.sign(j, b)) {
		return t, false
	}
	raw, e := decode.DecodeString(b)
	if e != nil || json.Unmarshal(raw, &t) != nil {
		return t, false
	}
	if (j == webJar) != (t.Mode == "web") {
		return t, false
	}
	return t, t.Stage == stage && w.now().Unix() < t.Expires
}
func same(a, b string) bool { return a != "" && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }
