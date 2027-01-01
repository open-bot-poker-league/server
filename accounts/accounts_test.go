// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package accounts

import (
	"errors"
	"strings"
	"testing"
)

func TestNormalize(t *testing.T) {
	for _, c := range []struct{ name, key, reason string }{
		{"Big Fish", "big-fish", ""},
		{"big_fish", "big-fish", ""},
		{"BIG--fish", "big-fish", ""},
		{"big - _ fish", "big-fish", ""},
		{"bigfish", "bigfish", ""},
		{"R2 D2", "r2-d2", ""},
		{"abc", "abc", ""},
		{strings.Repeat("a", 24), strings.Repeat("a", 24), ""},
		{"ab", "", "3 to 24 characters"},
		{strings.Repeat("a", 25), "", "3 to 24 characters"},
		{"9lives", "", "starts with a letter"},
		{" fish", "", "starts with a letter"},
		{"_fish", "", "starts with a letter"},
		{"fish ", "", "ends with a letter or digit"},
		{"fish_", "", "ends with a letter or digit"},
		{"fish-", "", "ends with a letter or digit"},
		{"fish.bot", "", "letters, digits, spaces, - and _ only"},
		{"fïsh", "", "letters, digits, spaces, - and _ only"},
		{"fish\tbot", "", "letters, digits, spaces, - and _ only"},
	} {
		key, err := Normalize(c.name)
		var ne *NameError
		switch {
		case c.reason == "" && (err != nil || key != c.key):
			t.Errorf("Normalize(%q) = %q, %v; want %q", c.name, key, err, c.key)
		case c.reason != "" && (!errors.As(err, &ne) || ne.Reason != c.reason):
			t.Errorf("Normalize(%q) = %q, %v; want the rule %q", c.name, key, err, c.reason)
		}
	}
}

func TestSignupsCantTakeAReservedName(t *testing.T) {
	for _, name := range []string{"OBPL Team", "obpl_team", "OBPL", "Admin", "operator"} {
		var ne *NameError
		if _, err := signupName(name); !errors.As(err, &ne) || ne.Reason != "reserved" {
			t.Errorf("%q: %v, want reserved", name, err)
		}
	}
	if key, err := signupName("obpl teams"); err != nil || key != "obpl-teams" {
		t.Errorf("obpl teams: %q, %v", key, err)
	}
}

func TestCodes(t *testing.T) {
	seen := map[byte]int{}
	const codes = 64000
	for range codes {
		code, err := newCode()
		if err != nil {
			t.Fatal(err)
		}
		if got, ok := ParseCode(code); !ok || got != code {
			t.Fatalf("new code %q doesn't parse back: %q %v", code, got, ok)
		}
		for i := 0; i < len(code); i++ {
			seen[code[i]]++
		}
	}
	// 512,000 characters over 31: each about 16,516 times, give or take
	// 127; a skew as small as one byte value in 256 (+12%) is 2,000 off.
	if len(seen) != len(CodeChars) {
		t.Errorf("codes used %d characters of %d", len(seen), len(CodeChars))
	}
	mean := float64(codes*8) / float64(len(CodeChars))
	for c, n := range seen {
		if off := float64(n)/mean - 1; off < -0.04 || off > 0.04 {
			t.Errorf("%c came %d times, want about %.0f", c, n, mean)
		}
	}
	for s, want := range map[string]string{
		"ABCD-EFGH": "ABCDEFGH", "abcd-efgh": "ABCDEFGH", "ABCDEFGH": "ABCDEFGH",
		"ABCD-EFG": "", "ABCD-EFGI": "", "ABCD-EFG0": "", "AB-CD-EFGH": "", "ABCD EFGH": "", "": "",
	} {
		if got, ok := ParseCode(s); got != want || ok != (want != "") {
			t.Errorf("ParseCode(%q) = %q, %v; want %q", s, got, ok, want)
		}
	}
	if Show("ABCDEFGH") != "ABCD-EFGH" {
		t.Error(Show("ABCDEFGH"))
	}
}
