// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

// Package accounts keeps the league's coaches: their accounts, the
// sign-in codes that make them, the tokens botpoker signs in with, and
// the bots each one has published.
//
// Store is the interface. Firestore keeps it in a Firestore database (on
// Cloud Run), File in one file (obpl-server --dir, and tests). Each
// operation that changes more than one record changes all of them or
// none.
//
// A sign-in starts on the coach's computer: botpoker mints a token,
// keeps it, and sends only its hash (StartLogin), getting back a short
// code. The coach opens the code's link and signs in with GitHub or
// Google; the web pages complete the code for that identity (SignIn, or
// SignUp the first time, which also takes the coach name). botpoker polls
// with the same token (Poll) until the code is done; from then on the
// token is the coach's, until Logout. The store never sees a token, only
// its sha256 (package token).
package accounts

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/open-bot-poker-league/botpoker/internal/limits"
)

const (
	// CodeLife is how long a sign-in code can be completed.
	CodeLife = 15 * time.Minute
	// MaxActiveBots is how many active bots an account can have.
	MaxActiveBots = 10
	// tokenUse is how stale a token's last_used_at may get before a use
	// writes it again.
	tokenUse = 24 * time.Hour
	// WebLife is how long a browser's session lasts unused: a web token
	// whose last use is older than this at a lookup is ended, not used.
	WebLife = 30 * 24 * time.Hour
)

// Kind is what a token is for, set by the server when it makes the sign-in
// code and carried by the code to the token: KindCLI for botpoker's bearer,
// KindWeb for a browser's session. A record from before kinds has none,
// which is KindCLI. A label is only words for people; the kind decides.
type Kind string

const (
	KindCLI Kind = "cli"
	KindWeb Kind = "web"
)

// kindOf is the kind a record's kind field says: "" (a record from before
// kinds) is KindCLI. Any other unknown text is no kind at all, so it is
// neither path's.
func kindOf(s string) Kind {
	if s == "" {
		return KindCLI
	}
	return Kind(s)
}

// valid says whether k is a kind a code can be made for.
func (k Kind) valid() bool { return k == KindCLI || k == KindWeb }

var (
	// ErrNoCode: no such sign-in code; for Poll, also a token that is not
	// the code's, so a guessed code tells nothing.
	ErrNoCode = errors.New("no such sign-in code")
	// ErrCodeExpired: the code was not completed within CodeLife.
	ErrCodeExpired = errors.New("this sign-in code has expired")
	// ErrCodeUsed: the code was completed already.
	ErrCodeUsed = errors.New("this sign-in code was used already")
	// ErrNoAccount: SignIn for an identity that has no account yet.
	ErrNoAccount = errors.New("no account for this sign-in")
	// ErrAccountNotFound: no account with this stored ID.
	ErrAccountNotFound = errors.New("no such account")
	// ErrTeamName: the team account's name is not renamed: the draw
	// knows the team's bots by it.
	ErrTeamName = errors.New("the team account keeps its name")
	// ErrNotIssued: an account that signs in with GitHub or Google gets its
	// tokens only by signing in, not from an operator.
	ErrNotIssued = errors.New("not an operator-issued account")
	// ErrNoToken: a token that is not (or no longer) an account's.
	ErrNoToken = errors.New("not signed in")
	// ErrTokenTaken: completing a code whose token is an account's
	// already (botpoker mints a new token for every sign-in).
	ErrTokenTaken = errors.New("this sign-in's token is in use already")
	// ErrAtCap: publishing a bot from an account with MaxActiveBots active.
	ErrAtCap = fmt.Errorf("an account can have %d bots active", MaxActiveBots)
	// ErrNotFound: no bot with that fingerprint; for Retire, also a bot
	// that is another account's.
	ErrNotFound = errors.New("no such bot")
)

// errBadPeak: SetMemoryPeak with no peak to file.
var errBadPeak = errors.New("accounts: a memory peak is more than 0 bytes")

// NameError is a coach name that can't be had. Reason says why, in words
// a sign-up page can show: "taken", "reserved", or the rule it breaks.
type NameError struct{ Reason string }

func (e *NameError) Error() string { return "coach name: " + e.Reason }

// ExistsError: a bot with that fingerprint is published already. Existing is
// its entry.
type ExistsError struct{ Existing Bot }

func (e *ExistsError) Error() string {
	return "bot " + e.Existing.Fingerprint + " is published already"
}

// Identity is who a coach is at a sign-in provider: "github" or "google"
// and that provider's id for them, or "qa" or "team" for the accounts the
// operators issue. One identity has at most one account.
type Identity struct{ Provider, UID string }

// key is the identity's document id: the provider and its user ID,
// separated by a colon (for example, "github:1001"). A ':' in a document's URL path is misread (the emulator takes it for
// a custom method), so the Firestore store reads every document by
// batchGet, which names it in the body (Firestore.get): keep it that way
// rather than "simplify" reads to a GET on the document's URL.
func (id Identity) key() string { return id.Provider + ":" + id.UID }

func (id Identity) check() error {
	switch id.Provider {
	case "github", "google", "qa", "team":
	default:
		return fmt.Errorf("accounts: unknown provider %q", id.Provider)
	}
	if id.UID == "" || strings.ContainsAny(id.UID, "/") || len(id.UID) > 200 {
		return fmt.Errorf("accounts: bad %s id", id.Provider)
	}
	return nil
}

// Account is a coach's account.
type Account struct {
	ID         string // random, 16 hex digits
	Provider   string
	Coach      string // the coach name, as it was typed
	CreatedAt  time.Time
	ActiveBots int
}

// Code is a sign-in code waiting to be completed.
type Code struct {
	Code      string // 8 characters, CodeChars; shown as ABCD-EFGH (Show)
	ExpiresAt time.Time
}

// Bot is a published bot as the league lists it.
type Bot struct {
	Fingerprint string    `json:"fingerprint"`
	Name        string    `json:"name"`
	Version     string    `json:"version"`
	Coach       string    `json:"coach"`
	PublishedAt time.Time `json:"shared_at"`
	WasmBytes   int64     `json:"wasm_bytes"`
	DataBytes   int64     `json:"data_bytes"`
	// MemoryPeak is the most wasm memory the bot held when it was measured,
	// in bytes: 0 if it never was, as for every bot published before peaks
	// were kept. limits.MemoryBudget is what it is allowed at a table.
	MemoryPeak int64 `json:"memory_peak,omitempty"`
	Active     bool  `json:"active"`
	// SDK is the botpoker that published it ("botpoker/1.2.0"), as it said.
	SDK string `json:"sdk_version,omitempty"`
	// Upload names the bot's files in the server's file store. Every upload
	// has an id of its own, never reused: a Publish call that finds its
	// bot filed under the same upload id takes it for its own retry whose
	// answer was lost.
	Upload string `json:"-"`
	// Account is the id of the account that published it.
	Account string `json:"-"`
}

// SignIns counts an account's sign-ins, by what they are for.
type SignIns struct{ Botpoker, Website int }

func (s *SignIns) add(k Kind) {
	if k == KindWeb {
		s.Website++
	} else {
		s.Botpoker++
	}
}

// Store is where the accounts are kept. Its clock is its own.
type Store interface {
	// StartLogin makes a sign-in code of kind kind for the token whose
	// sha256 is tokenHash; label names the token ("botpoker on
	// linux/amd64"). The token, once the code is completed, is of that kind.
	StartLogin(ctx context.Context, tokenHash [32]byte, label string, kind Kind) (Code, error)
	// Poll says whether the code is done, and for which coach, asked with
	// the code's own token: ErrNoCode for an unknown code or another
	// token, ErrCodeExpired for one not done in time.
	Poll(ctx context.Context, code string, tokenHash [32]byte) (done bool, coach string, err error)

	// PendingCode is code if it can still be completed on the path for
	// kind; else ErrNoCode (a code of another kind is no code there),
	// ErrCodeExpired or ErrCodeUsed.
	PendingCode(ctx context.Context, code string, kind Kind) (Code, error)
	// SignIn completes code for id's account: the code is done and its
	// token the account's, together. ErrNoAccount if id has none yet. kind
	// is the path's: a code of another kind is ErrNoCode and completes
	// nothing.
	SignIn(ctx context.Context, code string, kind Kind, id Identity) (Account, error)
	// SignUp makes id's account with coach name coach and completes code
	// for it, all together; a name that can't be had is a *NameError. If
	// id has an account already (another sign-up won), it completes code
	// for that account instead and gives it back. kind as for SignIn.
	//
	// pass is what the new account is made with: an invite is used up in
	// the same write, so by one account at most, and by no sign-up that
	// fails. ErrNeedsInvite or ErrInviteGone, before a word on the name,
	// if pass makes no account. An account that id has already needs no
	// pass and uses none up.
	SignUp(ctx context.Context, code string, kind Kind, id Identity, coach string, pass Pass) (Account, error)
	// CheckPass is nil if pass could make a new account now, else
	// ErrNeedsInvite or ErrInviteGone. It uses nothing up; SignUp decides.
	CheckPass(ctx context.Context, pass Pass) error
	// NameAvailable is nil if coach could be had now, else a *NameError.
	// SignUp decides; this is a hint for the page.
	NameAvailable(ctx context.Context, coach string) error

	// Account is the account whose botpoker token has sha256 tokenHash, or
	// ErrNoToken; a web token is ErrNoToken here.
	Account(ctx context.Context, tokenHash [32]byte) (Account, error)
	// AccountForWeb is the account whose web token has sha256 tokenHash,
	// or ErrNoToken (a botpoker token too). It checks before it notes the
	// use: a token last used more than WebLife ago is ended, untouched,
	// and is ErrNoToken. renewed says the use was noted (and the token's
	// expires_at moved), by a write that can't bring back a token ended
	// meanwhile; a lookup that notes nothing, or fails to, is not renewed.
	AccountForWeb(ctx context.Context, tokenHash [32]byte) (a Account, renewed bool, err error)
	// AccountByID reads a server-owned account ID without touching a token.
	// ErrAccountNotFound if the account is missing.
	AccountByID(ctx context.Context, id string) (Account, error)
	// Logout ends the token: it is no account's after. Ending a token
	// that is no account's is not an error.
	Logout(ctx context.Context, tokenHash [32]byte) error
	// LogoutWeb ends the token only if it is a web token, checked on the
	// version it deletes: a botpoker token is left as it is, and, as for
	// Logout, a token that is no account's is not an error.
	LogoutWeb(ctx context.Context, tokenHash [32]byte) error
	// EndSignIns ends every token of the account with ID id, botpoker's and
	// the website's: each is no account's after, and a request that is
	// under way with one can't bring it back. It gives back how many it
	// ended, with an error too: some may have ended before it failed. A
	// sign-in completed while it runs may stay: calling it again ends that
	// one. The account, its bots and its sessions are left as they are.
	// ErrAccountNotFound if there is no such account.
	EndSignIns(ctx context.Context, id string) (SignIns, error)
	// Issue makes an account for an operator-issued identity ("qa" or
	// "team") with token tokenHash; reserved names are allowed, taken
	// ones not. The reserved Team name is only for team identities.
	Issue(ctx context.Context, id Identity, coach string, tokenHash [32]byte, label string) (Account, error)
	// IssueToken gives the operator-issued ("qa" or "team") account with
	// ID id one more botpoker token, tokenHash, labelled label, as Issue
	// gives a new account its first. The account's other tokens, its bots
	// and its name are left as they are. ErrAccountNotFound if there is no
	// such account, ErrNotIssued for an account of any other provider,
	// ErrTokenTaken if tokenHash is a token already.
	IssueToken(ctx context.Context, id string, tokenHash [32]byte, label string) (Account, error)

	// Publish files bot b for the account: its fingerprint claimed for good,
	// b active, and every active bot of the account's with b's name
	// (SameName) retired, together, in one write. It gives back b as filed
	// and the bots it retired, as they are after. *ExistsError if the
	// fingerprint is claimed; ErrAtCap if the account would have more than
	// MaxActiveBots active after (a bot that replaces one of the same name
	// never does). b's Coach, PublishedAt, Active and Account are the store's
	// to set. A Publish that finds b filed by an earlier try of its own
	// (its upload id) gives b back with no retired bots: what that try
	// retired is not known then.
	Publish(ctx context.Context, account string, b Bot) (Bot, []Bot, error)
	// Bot is the bot published under fingerprint, or ErrNotFound.
	Bot(ctx context.Context, fingerprint string) (Bot, error)
	// SetMemoryPeak files peak, more than 0, as the bot's MemoryPeak if it
	// has none, and gives back the bot as it is after: one that has a peak
	// keeps it, and nothing is written. ErrNotFound as for Bot.
	SetMemoryPeak(ctx context.Context, fingerprint string, peak int64) (Bot, error)
	// Pool lists the active bots, newest first.
	Pool(ctx context.Context) ([]Bot, error)
	// Bots lists an account's bots, newest first.
	Bots(ctx context.Context, account string) ([]Bot, error)
	// ActiveBots lists an account's active bots, newest first, without
	// reading the retired ones.
	ActiveBots(ctx context.Context, account string) ([]Bot, error)
	// Retire takes the account's bot out of the pool, for good: the bot
	// active no more and one fewer of the account's bots active, together.
	// It gives back the bot and the account as they are after. Retiring a
	// bot retired already writes nothing and gives back the bot, retired,
	// and the account as it is then: a retry after a lost answer is safe.
	// ErrNotFound if the fingerprint is not one of the account's bots,
	// published by another or by no one. The fingerprint stays claimed: Bot
	// still finds the bot, and its files can't be published again.
	Retire(ctx context.Context, account, fingerprint string) (Bot, Account, error)
	// Rename gives the account with ID id the coach name coach: the
	// account's name, the name's key (taken for it, the old one freed) and
	// the coach name on every bot of the account's, together, in one
	// write. A name a sign-up could not take (Normalize, reserved, another
	// account's) is a *NameError; another spelling of the account's own
	// name only changes the spelling. ErrAccountNotFound if there is no
	// such account; the team account keeps its name (ErrTeamName). A
	// league session keeps the name it was issued under.
	Rename(ctx context.Context, id, coach string) (Account, error)

	// MakeInvites files new invites (NewInvite's ids), all or none, with
	// the operators' note.
	MakeInvites(ctx context.Context, ids []string, note string) error
	// Invites lists every invite, oldest first: the good, the used and the
	// cancelled.
	Invites(ctx context.Context) ([]Invite, error)
	// CancelInvite makes the invite good for nothing and gives it back;
	// cancelling it again changes nothing. ErrInviteUsed if it has made its
	// account, ErrInviteGone if there is none.
	CancelInvite(ctx context.Context, id string) (Invite, error)

	// Sessions: the league sessions (sessions.go).
	Sessions
}

// SameName says whether two bot names are one name, as a new bot of a
// name retires the coach's bot of that name: equal but for upper and
// lower case. Spaces and punctuation count as typed.
func SameName(a, b string) bool { return strings.EqualFold(a, b) }

// reserved are the names no sign-up can take, by key.
var reserved = map[string]bool{"obpl-team": true, "obpl": true, "admin": true, "operator": true}

// Normalize is coach name's key, which two names that are the same name
// share, or a *NameError if the name breaks a rule. A name is 3 to 24
// characters: ASCII letters, digits, spaces, - and _, starting with a
// letter and not ending with a space, - or _. Its key is lower case, with
// each run of spaces, - and _ made one -: "Big Fish", "big_fish" and
// "BIG--fish" are one name.
func Normalize(name string) (string, error) {
	if n := len(name); n < 3 || n > 24 {
		return "", &NameError{"3 to 24 characters"}
	}
	var key []byte
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case 'a' <= c && c <= 'z', '0' <= c && c <= '9':
			key = append(key, c)
		case 'A' <= c && c <= 'Z':
			key = append(key, c+'a'-'A')
		case c == ' ' || c == '-' || c == '_':
			if len(key) > 0 && key[len(key)-1] != '-' {
				key = append(key, '-')
			}
		default:
			return "", &NameError{"letters, digits, spaces, - and _ only"}
		}
	}
	first, last := name[0], name[len(name)-1]
	if !('a' <= first && first <= 'z' || 'A' <= first && first <= 'Z') {
		return "", &NameError{"starts with a letter"}
	}
	if last == ' ' || last == '-' || last == '_' {
		return "", &NameError{"ends with a letter or digit"}
	}
	return string(key), nil
}

// signupName is coach's key if a sign-up may take it (not reserved).
func signupName(coach string) (string, error) {
	key, err := Normalize(coach)
	if err == nil && reserved[key] {
		return "", &NameError{"reserved"}
	}
	return key, err
}

// issueName keeps the Team name reserved even for operator-issued accounts.
// The draw uses the exact public name; don't issue a variant that would
// reserve the name without qualifying for the exception.
func issueName(id Identity, coach string) (string, error) {
	key, err := Normalize(coach)
	if err == nil && key == "obpl-team" && (id.Provider != "team" || coach != limits.TeamCoach) {
		return "", &NameError{"reserved for the team account as " + limits.TeamCoach}
	}
	return key, err
}

// CodeChars are the characters of a sign-in code: no 0/O, 1/I/L look-alikes.
const CodeChars = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"

// newCode is a new random sign-in code: 8 of CodeChars, about 40 bits.
func newCode() (string, error) {
	var b [8]byte
	code := make([]byte, 0, len(b))
	for len(code) < len(b) {
		if _, err := rand.Read(b[:]); err != nil {
			return "", err
		}
		for _, c := range b {
			// 248 = 8 * 31: below it, c % 31 is uniform.
			if c < 248 && len(code) < len(b) {
				code = append(code, CodeChars[c%31])
			}
		}
	}
	return string(code), nil
}

// ParseCode is the code typed or linked as s: ABCD-EFGH or ABCDEFGH, any
// case. ok is false if it can't be one.
func ParseCode(s string) (code string, ok bool) {
	s = strings.ToUpper(strings.Replace(s, "-", "", 1))
	if len(s) != 8 {
		return "", false
	}
	for i := 0; i < len(s); i++ {
		if strings.IndexByte(CodeChars, s[i]) < 0 {
			return "", false
		}
	}
	return s, true
}

// Show is code as people see it: ABCD-EFGH.
func Show(code string) string {
	if len(code) != 8 {
		return code
	}
	return code[:4] + "-" + code[4:]
}

// newAccountID is a new account id: 16 random hex digits.
func newAccountID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// checkFingerprint keeps a fingerprint from being a path; the server
// checks fingerprints before they get here.
func checkFingerprint(fp string) error {
	if fp == "" || len(fp) > 128 || strings.ContainsAny(fp, `/\.`) {
		return fmt.Errorf("accounts: bad fingerprint %q", fp)
	}
	return nil
}
