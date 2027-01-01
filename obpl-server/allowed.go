// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"fmt"
	"html"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"unicode"
)

// allowedEnv names the setting that keeps the server to a list of addresses.
const allowedEnv = "OBPL_ALLOWED_ADDRESSES"

// setAllowed keeps s to the senders in list: addresses and ranges
// ("203.0.113.7", "2001:db8:1:2::/64"), with commas or white space between
// them. Without set, s is open to all. A list that names nobody, or has an
// entry that no sender could match, is an error, so a slip never opens the
// server or shuts it.
func (s *server) setAllowed(list string, set bool) error {
	if !set {
		s.allowed = nil
		return nil
	}
	var allowed []netip.Prefix
	for _, e := range strings.FieldsFunc(list, func(c rune) bool { return c == ',' || unicode.IsSpace(c) }) {
		p, err := netip.ParsePrefix(e)
		if a, notOne := netip.ParseAddr(e); notOne == nil && a.Zone() == "" {
			a = a.Unmap()
			p, err = netip.PrefixFrom(a, a.BitLen()), nil
		}
		switch {
		case err != nil:
			return fmt.Errorf("%s: %q is not an address or a range (such as 203.0.113.7 or 2001:db8:1:2::/64)", allowedEnv, e)
		case p != p.Masked():
			return fmt.Errorf("%s: %q is a range with an address inside it: write the address alone, or the whole range as %s", allowedEnv, e, p.Masked())
		case p.Addr().Is4In6(): // address gives such a sender as IPv4
			return fmt.Errorf("%s: %q is a range of IPv4 addresses in IPv6 form: write it as IPv4", allowedEnv, e)
		}
		allowed = append(allowed, p)
	}
	if len(allowed) == 0 {
		return fmt.Errorf("%s is set, but names no address: unset it to open the server to all", allowedEnv)
	}
	s.allowed = allowed
	return nil
}

// onlyAllowed is h for the senders s is kept to (setAllowed). Anybody else, and
// a request whose sender can't be read, gets a refusal and never reaches h,
// whatever the path. It tells the sender the address s has for them, which is
// what the list would need. It has no mark, so to no botpoker does it say
// anything about a session, a bot or a sign-in.
func (s *server) onlyAllowed(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.allowed == nil {
			h.ServeHTTP(w, r)
			return
		}
		a, ok := s.address(r)
		if ok && slices.ContainsFunc(s.allowed, func(p netip.Prefix) bool { return p.Contains(a) }) {
			h.ServeHTTP(w, r)
			return
		}
		no := &refusal{status: http.StatusForbidden, msg: "this server is not open to everybody, and it cannot tell your address", reason: "a sender whose address can't be read"}
		if ok {
			no.msg = "this server is not open to everybody, and your address, " + a.String() + ", is not on its list"
			no.reason = "a sender who is not on the list of addresses"
		}
		w.Header().Set("Cache-Control", "no-store")
		if strings.HasPrefix(r.URL.Path, "/v1/") {
			fail(w, r, no)
			return
		}
		logRefusal(r, no)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(no.status)
		fmt.Fprintf(w, notOpenPage, html.EscapeString(strings.ToUpper(no.msg[:1])+no.msg[1:]))
	})
}

// notOpenPage uses no other file: those are refused too.
const notOpenPage = `<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>Not open</title></head>
<body><h1>Not open</h1><p>%s.</p></body>
</html>
`
