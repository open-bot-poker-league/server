// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import "fmt"

// signupEnv names the setting that says who may make an account.
const signupEnv = "OBPL_SIGNUP"

// setSignup says who may make a new account from now: anybody ("open", or
// unset), or only somebody with an invite ("invite"; the operators make
// them). Any other value is an error, so a slip never opens sign-up. Call it
// before signIns.
func (s *server) setSignup(v string, set bool) error {
	switch {
	case !set || v == "open":
		s.inviteOnly = false
	case v == "invite":
		s.inviteOnly = true
	default:
		return fmt.Errorf("%s is %q: set it to invite or open, or unset it, which is open", signupEnv, v)
	}
	return nil
}
