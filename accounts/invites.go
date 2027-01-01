// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package accounts

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Invites: when sign-up is by invitation, each new account uses up one
// invite, a link the operators made beforehand. The link holds a random
// code; the store keeps only the code's sha256, which is the invite's ID.

var (
	// ErrNeedsInvite: a new account, asked for without an invite where one
	// is needed.
	ErrNeedsInvite = errors.New("a new account needs an invite")
	// ErrInviteGone: an invite that makes no account (any more): used,
	// cancelled, or never made.
	ErrInviteGone = errors.New("this invite is used, cancelled or unknown")
	// ErrInviteUsed: cancelling an invite that has made its account.
	ErrInviteUsed = errors.New("this invite has been used")
)

// MaxInvites is the most invites one MakeInvites makes: they are one write.
const MaxInvites = 200

// Invite is one invite as the store keeps it. It is good, able to make an
// account, until it is used or cancelled.
type Invite struct {
	ID        string    `json:"-"` // its code's sha256, 64 hex digits
	Made      time.Time `json:"made_at"`
	Note      string    `json:"note"`
	UsedBy    string    `json:"used_by,omitempty"` // the account it made
	Used      time.Time `json:"used_at,omitzero"`
	Cancelled time.Time `json:"cancelled_at,omitzero"`
}

// Good says whether i can still make an account.
func (i Invite) Good() bool { return i.UsedBy == "" && i.Cancelled.IsZero() }

// Pass is what a sign-up may make a new account with: OpenPass where
// anybody may, or an invite's. The zero Pass makes none (ErrNeedsInvite), so
// a caller that has nothing to show lets nobody in.
type Pass struct {
	open   bool
	invite string
}

// OpenPass is the pass of a server where sign-up is open.
func OpenPass() Pass { return Pass{open: true} }

// InvitePass is the pass of the invite with ID id.
func InvitePass(id string) Pass { return Pass{invite: id} }

// NewInvite is a new invite's code, for its link, and its ID, for the
// store. The code is 128 random bits in hex: letters and digits only, so no
// mail or chat program cuts the link short.
func NewInvite() (code, id string, err error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", "", err
	}
	code = hex.EncodeToString(b[:])
	return code, inviteID(code), nil
}

func inviteID(code string) string {
	h := sha256.Sum256([]byte(code))
	return hex.EncodeToString(h[:])
}

// ParseInvite is the ID of the invite with code code, if code has a code's
// shape (not whether there is such an invite).
func ParseInvite(code string) (id string, ok bool) {
	if !lowerHex(code, 32) {
		return "", false
	}
	return inviteID(code), true
}

func lowerHex(s string, n int) bool {
	return len(s) == n && strings.Trim(s, "0123456789abcdef") == ""
}

// checkInvites is an error unless ids and note can be filed.
func checkInvites(ids []string, note string) error {
	if len(ids) == 0 || len(ids) > MaxInvites {
		return fmt.Errorf("accounts: make 1 to %d invites at once", MaxInvites)
	}
	for i, id := range ids {
		if !lowerHex(id, 64) || slices.Contains(ids[:i], id) {
			return errors.New("accounts: an invite's ID is its code's sha256, and each code is its own")
		}
	}
	if note == "" || len(note) > 100 || strings.ContainsFunc(note, func(r rune) bool { return r < ' ' || r > '~' }) {
		return errors.New("accounts: an invite's note is 1 to 100 printable ASCII characters")
	}
	return nil
}

func oldestInvite(a, b Invite) int {
	if c := a.Made.Compare(b.Made); c != 0 {
		return c
	}
	return strings.Compare(a.ID, b.ID)
}

// invited is the invite pass needs for a new account in d, "" if none, or
// why there can be no account.
func invited(d *fileData, pass Pass) (string, error) {
	switch {
	case pass.open:
		return "", nil
	case pass.invite == "":
		return "", ErrNeedsInvite
	case !d.Invites[pass.invite].Good() || d.Invites[pass.invite].Made.IsZero():
		return "", ErrInviteGone
	}
	return pass.invite, nil
}

func (f *File) CheckPass(ctx context.Context, pass Pass) error {
	return f.read(func(d *fileData) error {
		_, err := invited(d, pass)
		return err
	})
}

func (f *File) MakeInvites(ctx context.Context, ids []string, note string) error {
	if err := checkInvites(ids, note); err != nil {
		return err
	}
	return f.change(func(d *fileData) error {
		now := f.now().UTC().Truncate(time.Microsecond)
		for _, id := range ids {
			if _, ok := d.Invites[id]; ok {
				return errors.New("accounts: there is such an invite already")
			}
			d.Invites[id] = Invite{Made: now, Note: note}
		}
		return nil
	})
}

func (f *File) Invites(ctx context.Context) ([]Invite, error) {
	var out []Invite
	err := f.read(func(d *fileData) error {
		for id, i := range d.Invites {
			i.ID = id
			out = append(out, i)
		}
		return nil
	})
	slices.SortFunc(out, oldestInvite)
	return out, err
}

func (f *File) CancelInvite(ctx context.Context, id string) (Invite, error) {
	var i Invite
	err := f.change(func(d *fileData) error {
		var ok bool
		if i, ok = d.Invites[id]; !ok {
			return ErrInviteGone
		}
		i.ID = id
		switch {
		case i.UsedBy != "":
			return ErrInviteUsed
		case !i.Cancelled.IsZero():
			return errUnchanged
		}
		i.Cancelled = f.now().UTC().Truncate(time.Microsecond)
		d.Invites[id] = i
		return nil
	})
	return i, err
}

func inviteOf(d *doc) Invite {
	return Invite{ID: d.Name[strings.LastIndex(d.Name, "/")+1:], Made: d.time("made_at"), Note: d.str("note"),
		UsedBy: d.str("used_by"), Used: d.time("used_at"), Cancelled: d.time("cancelled_at")}
}

// invited is the invite pass needs for a new account, as read now, nil if
// none, or why there can be no account.
func (f *Firestore) invited(ctx context.Context, pass Pass) (*doc, error) {
	switch {
	case pass.open:
		return nil, nil
	case pass.invite == "":
		return nil, ErrNeedsInvite
	case !lowerHex(pass.invite, 64):
		return nil, ErrInviteGone
	}
	d, err := f.get(ctx, "invites/"+pass.invite)
	if err == nil && (d == nil || !inviteOf(d).Good()) {
		err = ErrInviteGone
	}
	return d, err
}

func (f *Firestore) CheckPass(ctx context.Context, pass Pass) error {
	_, err := f.invited(ctx, pass)
	return err
}

func (f *Firestore) MakeInvites(ctx context.Context, ids []string, note string) error {
	if err := checkInvites(ids, note); err != nil {
		return err
	}
	at := f.now().UTC().Truncate(time.Microsecond)
	var writes []write
	for _, id := range ids {
		writes = append(writes, f.create("invites/"+id, map[string]value{"made_at": timestamp(at), "note": str(note)}))
	}
	return f.race(ctx, func() (bool, error) {
		d, err := f.get(ctx, "invites/"+ids[0])
		if err != nil {
			return true, err
		}
		if d != nil {
			if i := inviteOf(d); i.Made.Equal(at) && i.Note == note {
				return true, nil // an earlier try of this call's committed
			}
			return true, errors.New("accounts: there is such an invite already")
		}
		return false, f.commit(ctx, "making invites", writes...)
	})
}

func (f *Firestore) Invites(ctx context.Context) ([]Invite, error) {
	docs, err := f.query(ctx, "reading the invites", "", map[string]any{"from": []any{map[string]any{"collectionId": "invites"}}})
	if err != nil {
		return nil, err
	}
	var out []Invite
	for _, d := range docs {
		out = append(out, inviteOf(d))
	}
	slices.SortFunc(out, oldestInvite)
	return out, nil
}

func (f *Firestore) CancelInvite(ctx context.Context, id string) (Invite, error) {
	var i Invite
	if !lowerHex(id, 64) {
		return i, ErrInviteGone
	}
	at := f.now().UTC().Truncate(time.Microsecond)
	err := f.race(ctx, func() (bool, error) {
		d, err := f.get(ctx, "invites/"+id)
		if err != nil {
			return true, err
		}
		if d == nil {
			return true, ErrInviteGone
		}
		switch i = inviteOf(d); {
		case i.UsedBy != "":
			return true, ErrInviteUsed
		case !i.Cancelled.IsZero():
			return true, nil // before, or by a try whose answer was lost
		}
		i.Cancelled = at
		return false, f.commit(ctx, "cancelling an invite", f.update(d, map[string]value{"cancelled_at": timestamp(at)}))
	})
	return i, err
}
