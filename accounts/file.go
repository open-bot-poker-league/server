// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package accounts

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// File keeps a Store in one JSON file, rewritten whole (to a temporary
// file, then renamed over it) on every change, under one lock: every
// operation is atomic, and a change is on disk before it is answered. It
// is for one server on one machine (obpl-server --dir) and for tests.
type File struct {
	path string
	now  func() time.Time

	mu sync.Mutex
	d  fileData
}

var _ Store = (*File)(nil)

// fileData is what the file holds; maps keyed as Firestore's documents
// are (see Firestore).
type fileData struct {
	Accounts   map[string]Account   `json:"accounts"`
	Identities map[string]string    `json:"identities"`  // Identity.key() -> account
	Names      map[string]string    `json:"coach_names"` // Normalize -> account
	Bots       map[string]fileBot   `json:"bots"`        // fingerprint
	Tokens     map[string]fileToken `json:"tokens"`      // hex sha256
	Codes      map[string]fileCode  `json:"device_codes"`
	Sessions   map[string]Session   `json:"sessions"`
	Open       map[string]string    `json:"open_sessions"` // account -> its open session
	Cooldowns  map[string]time.Time `json:"cooldowns"`     // account -> when its cooldown ends
	Stats      map[string]Stats     `json:"bot_stats"`     // fingerprint
	Rests      map[string]Rest      `json:"bot_rests"`     // Rest.id
	Invites    map[string]Invite    `json:"invites"`       // Invite.ID
}

type fileBot struct {
	Bot
	Upload  string `json:"share"`
	Account string `json:"account"`
}

type fileToken struct {
	Account  string    `json:"account_id"`
	Created  time.Time `json:"created_at"`
	LastUsed time.Time `json:"last_used_at"`
	Label    string    `json:"label"`
	Kind     string    `json:"kind,omitempty"` // "" (before kinds) is cli
	// Expires is a web token's last use plus WebLife, moved with each
	// noted use; botpoker tokens have none.
	Expires time.Time `json:"expires_at,omitzero"`
}

type fileCode struct {
	Status    string    `json:"status"` // "pending" or "done"
	TokenHash string    `json:"token_hash"`
	Label     string    `json:"label"`
	Kind      string    `json:"kind,omitempty"` // "" (before kinds) is cli
	ExpiresAt time.Time `json:"expires_at"`
	Account   string    `json:"account_id,omitempty"`
	Coach     string    `json:"coach,omitempty"`
}

// SetClock makes now the store's clock (time.Now until then); call it
// before the store is used. A server keeps its stores on one clock.
func (f *File) SetClock(now func() time.Time) { f.now = now }

// NewFile opens the store in file path, which is made if it is not there.
func NewFile(path string) (*File, error) {
	f := &File{path: path, now: time.Now}
	raw, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("accounts: %w", err)
	default:
		if err := json.Unmarshal(raw, &f.d); err != nil {
			return nil, fmt.Errorf("accounts: %s: %w", path, err)
		}
	}
	d := &f.d
	for _, m := range []*map[string]string{&d.Identities, &d.Names} {
		if *m == nil {
			*m = map[string]string{}
		}
	}
	if d.Accounts == nil {
		d.Accounts = map[string]Account{}
	}
	if d.Bots == nil {
		d.Bots = map[string]fileBot{}
	}
	if d.Tokens == nil {
		d.Tokens = map[string]fileToken{}
	}
	if d.Codes == nil {
		d.Codes = map[string]fileCode{}
	}
	if d.Sessions == nil {
		d.Sessions = map[string]Session{}
	}
	if d.Open == nil {
		d.Open = map[string]string{}
	}
	if d.Cooldowns == nil {
		d.Cooldowns = map[string]time.Time{}
	}
	if d.Stats == nil {
		d.Stats = map[string]Stats{}
	}
	if d.Rests == nil {
		d.Rests = map[string]Rest{}
	}
	if d.Invites == nil {
		d.Invites = map[string]Invite{}
	}
	return f, nil
}

// errUnchanged is what a change's do gives back when it found nothing to
// change: nothing is saved, and the change has not failed.
var errUnchanged = errors.New("unchanged")

// change runs do on the data under the lock and saves it if do succeeds;
// if do or the save fails, the data is as it was. A do that gives back
// errUnchanged succeeds with nothing saved: the file is not written.
func (f *File) change(do func(d *fileData) error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, err := json.Marshal(f.d)
	if err != nil {
		return err
	}
	var d fileData
	json.Unmarshal(raw, &d)
	if err := do(&d); err == errUnchanged {
		return nil
	} else if err != nil {
		return err
	}
	if err := f.save(&d); err != nil {
		return fmt.Errorf("accounts: saving %s: %w", f.path, err)
	}
	f.d = d
	return nil
}

func (f *File) save(d *fileData) error {
	raw, err := json.MarshalIndent(d, "", "\t")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(f.path), ".accounts-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), f.path)
}

// read runs do on the data under the lock, changing nothing.
func (f *File) read(do func(d *fileData) error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return do(&f.d)
}

func (f *File) StartLogin(ctx context.Context, tokenHash [32]byte, label string, kind Kind) (Code, error) {
	if !kind.valid() {
		return Code{}, fmt.Errorf("accounts: no sign-in code of kind %q", kind)
	}
	var c Code
	err := f.change(func(d *fileData) error {
		for {
			code, err := newCode()
			if err != nil {
				return err
			}
			if _, taken := d.Codes[code]; taken {
				continue
			}
			c = Code{code, f.now().Add(CodeLife).UTC().Truncate(time.Microsecond)}
			d.Codes[code] = fileCode{Status: "pending", TokenHash: hex.EncodeToString(tokenHash[:]), Label: label, Kind: string(kind), ExpiresAt: c.ExpiresAt}
			return nil
		}
	})
	return c, err
}

func (f *File) Poll(ctx context.Context, code string, tokenHash [32]byte) (bool, string, error) {
	var done bool
	var coach string
	err := f.read(func(d *fileData) error {
		_, c, err := codeOf(d, code)
		if err != nil || c.TokenHash != hex.EncodeToString(tokenHash[:]) {
			return ErrNoCode
		}
		done, coach = c.Status == "done", c.Coach
		return pollState(c.Status, c.ExpiresAt, f.now())
	})
	return done, coach, err
}

func (f *File) PendingCode(ctx context.Context, code string, kind Kind) (Code, error) {
	var c Code
	err := f.read(func(d *fileData) error {
		key, fc, err := pendingCode(d, code, kind, f.now())
		if errors.Is(err, ErrNoCode) {
			return err
		}
		c = Code{key, fc.ExpiresAt}
		return err
	})
	return c, err
}

// complete marks code done for account a and makes its token a's, in d.
func (f *File) complete(d *fileData, typed string, kind Kind, a Account) error {
	now := f.now()
	code, c, err := pendingCode(d, typed, kind, now)
	if err != nil {
		return err
	}
	if _, taken := d.Tokens[c.TokenHash]; taken {
		return ErrTokenTaken
	}
	c.Status, c.Account, c.Coach = "done", a.ID, a.Coach
	d.Codes[code] = c
	t := fileToken{Account: a.ID, Created: now.UTC(), LastUsed: now.UTC(), Label: c.Label, Kind: string(kind)}
	if kind == KindWeb {
		t.Expires = now.Add(WebLife).UTC()
	}
	d.Tokens[c.TokenHash] = t
	return nil
}

func (f *File) SignIn(ctx context.Context, code string, kind Kind, id Identity) (Account, error) {
	if err := id.check(); err != nil {
		return Account{}, err
	}
	var a Account
	err := f.change(func(d *fileData) error {
		if _, _, err := pendingCode(d, code, kind, f.now()); err != nil {
			return err
		}
		acc, ok := d.Identities[id.key()]
		if !ok {
			return ErrNoAccount
		}
		a = d.Accounts[acc]
		return f.complete(d, code, kind, a)
	})
	return a, err
}

// codeOf is the sign-in code typed (see ParseCode) in d, and its key
// there, or ErrNoCode.
func codeOf(d *fileData, typed string) (string, fileCode, error) {
	code, ok := ParseCode(typed)
	if !ok {
		return "", fileCode{}, ErrNoCode
	}
	c, ok := d.Codes[code]
	if !ok {
		return "", c, ErrNoCode
	}
	return code, c, nil
}

// pendingCode is codeOf for a code that can be completed at now on the
// path for kind: a code of another kind is no code there (ErrNoCode),
// whatever its state.
func pendingCode(d *fileData, typed string, kind Kind, now time.Time) (string, fileCode, error) {
	code, c, err := codeOf(d, typed)
	if err != nil {
		return "", c, err
	}
	if kindOf(c.Kind) != kind {
		return "", fileCode{}, ErrNoCode
	}
	return code, c, pendingState(c.Status, c.ExpiresAt, now)
}

func (f *File) SignUp(ctx context.Context, code string, kind Kind, id Identity, coach string, pass Pass) (Account, error) {
	if err := id.check(); err != nil {
		return Account{}, err
	}
	key, err := signupName(coach)
	if err != nil {
		return Account{}, err
	}
	var a Account
	err = f.change(func(d *fileData) error {
		if _, _, err := pendingCode(d, code, kind, f.now()); err != nil {
			return err
		}
		if existing, ok := d.Identities[id.key()]; ok {
			// Another sign-up for this identity won: complete for its account.
			a = d.Accounts[existing]
			return f.complete(d, code, kind, a)
		}
		invite, err := invited(d, pass)
		if err != nil {
			return err
		}
		if a, err = f.newAccount(d, id, coach, key); err != nil {
			return err
		}
		if invite != "" {
			i := d.Invites[invite]
			i.UsedBy, i.Used = a.ID, a.CreatedAt
			d.Invites[invite] = i
		}
		return f.complete(d, code, kind, a)
	})
	return a, err
}

func (f *File) Issue(ctx context.Context, id Identity, coach string, tokenHash [32]byte, label string) (Account, error) {
	if id.Provider != "qa" && id.Provider != "team" {
		return Account{}, fmt.Errorf("accounts: only qa and team accounts are issued, not %s", id.Provider)
	}
	if err := id.check(); err != nil {
		return Account{}, err
	}
	key, err := issueName(id, coach)
	if err != nil {
		return Account{}, err
	}
	var a Account
	err = f.change(func(d *fileData) error {
		if _, ok := d.Identities[id.key()]; ok {
			return fmt.Errorf("accounts: %s has an account already", id.key())
		}
		h := hex.EncodeToString(tokenHash[:])
		if _, taken := d.Tokens[h]; taken {
			return ErrTokenTaken
		}
		if a, err = f.newAccount(d, id, coach, key); err != nil {
			return err
		}
		now := f.now().UTC()
		d.Tokens[h] = fileToken{Account: a.ID, Created: now, LastUsed: now, Label: label, Kind: string(KindCLI)}
		return nil
	})
	return a, err
}

func (f *File) IssueToken(ctx context.Context, id string, tokenHash [32]byte, label string) (Account, error) {
	var a Account
	err := f.change(func(d *fileData) error {
		var ok bool
		if a, ok = d.Accounts[id]; !ok {
			return fmt.Errorf("accounts: %w: %s", ErrAccountNotFound, id)
		}
		if a.Provider != "qa" && a.Provider != "team" {
			return fmt.Errorf("accounts: %w: %s is a %s account", ErrNotIssued, id, a.Provider)
		}
		h := hex.EncodeToString(tokenHash[:])
		if _, taken := d.Tokens[h]; taken {
			return ErrTokenTaken
		}
		now := f.now().UTC()
		d.Tokens[h] = fileToken{Account: id, Created: now, LastUsed: now, Label: label, Kind: string(KindCLI)}
		return nil
	})
	if err != nil {
		return Account{}, err
	}
	return a, nil
}

// newAccount makes id's account named coach (key its Normalize) in d.
func (f *File) newAccount(d *fileData, id Identity, coach, key string) (Account, error) {
	if _, taken := d.Names[key]; taken {
		return Account{}, &NameError{"taken"}
	}
	accID, err := newAccountID()
	if err != nil {
		return Account{}, err
	}
	a := Account{ID: accID, Provider: id.Provider, Coach: coach, CreatedAt: f.now().UTC().Truncate(time.Microsecond)}
	d.Accounts[accID] = a
	d.Identities[id.key()] = accID
	d.Names[key] = accID
	return a, nil
}

func (f *File) NameAvailable(ctx context.Context, coach string) error {
	key, err := signupName(coach)
	if err != nil {
		return err
	}
	return f.read(func(d *fileData) error {
		if _, taken := d.Names[key]; taken {
			return &NameError{"taken"}
		}
		return nil
	})
}

func (f *File) Account(ctx context.Context, tokenHash [32]byte) (Account, error) {
	h := hex.EncodeToString(tokenHash[:])
	var a Account
	var stale bool
	err := f.read(func(d *fileData) error {
		t, ok := d.Tokens[h]
		if !ok || kindOf(t.Kind) != KindCLI {
			return ErrNoToken
		}
		a, stale = d.Accounts[t.Account], f.now().Sub(t.LastUsed) >= tokenUse
		return nil
	})
	if err == nil && stale {
		// Best effort, as on Firestore: a use that can't be noted still counts.
		f.change(func(d *fileData) error {
			if t, ok := d.Tokens[h]; ok {
				t.LastUsed = f.now().UTC()
				d.Tokens[h] = t
			}
			return nil
		})
	}
	return a, err
}

func (f *File) AccountForWeb(ctx context.Context, tokenHash [32]byte) (Account, bool, error) {
	h := hex.EncodeToString(tokenHash[:])
	var a Account
	var found, expired, renewed bool
	// One change under the store's lock: the check, the ending and the
	// note of the use see one version, so nothing ended meanwhile comes
	// back and nothing is noted before it is checked.
	err := f.change(func(d *fileData) error {
		t, ok := d.Tokens[h]
		if !ok || kindOf(t.Kind) != KindWeb {
			return errUnchanged
		}
		now := f.now()
		switch {
		case now.Sub(t.LastUsed) > WebLife:
			expired = true
			delete(d.Tokens, h)
			return nil
		case now.Sub(t.LastUsed) < tokenUse:
			a, found = d.Accounts[t.Account], true
			return errUnchanged
		}
		a, found, renewed = d.Accounts[t.Account], true, true
		t.LastUsed, t.Expires = now.UTC(), now.Add(WebLife).UTC()
		d.Tokens[h] = t
		return nil
	})
	switch {
	case expired || !found:
		// An ending that can't be saved leaves a token that is still past
		// WebLife at its next lookup.
		return Account{}, false, ErrNoToken
	case err != nil:
		// A use that can't be noted still counts; it is only not renewed.
		return a, false, nil
	}
	return a, renewed, nil
}

func (f *File) LogoutWeb(ctx context.Context, tokenHash [32]byte) error {
	return f.change(func(d *fileData) error {
		h := hex.EncodeToString(tokenHash[:])
		if t, ok := d.Tokens[h]; !ok || kindOf(t.Kind) != KindWeb {
			return errUnchanged
		}
		delete(d.Tokens, h)
		return nil
	})
}

func (f *File) AccountByID(ctx context.Context, id string) (Account, error) {
	var a Account
	err := f.read(func(d *fileData) error {
		var ok bool
		a, ok = d.Accounts[id]
		if !ok {
			return fmt.Errorf("accounts: %w: %s", ErrAccountNotFound, id)
		}
		return nil
	})
	return a, err
}

func (f *File) Logout(ctx context.Context, tokenHash [32]byte) error {
	return f.change(func(d *fileData) error {
		delete(d.Tokens, hex.EncodeToString(tokenHash[:]))
		return nil
	})
}

func (f *File) EndSignIns(ctx context.Context, id string) (SignIns, error) {
	var ended SignIns
	err := f.change(func(d *fileData) error {
		if _, ok := d.Accounts[id]; !ok {
			return fmt.Errorf("accounts: %w: %s", ErrAccountNotFound, id)
		}
		for h, t := range d.Tokens {
			if t.Account == id {
				delete(d.Tokens, h)
				ended.add(kindOf(t.Kind))
			}
		}
		if ended == (SignIns{}) {
			return errUnchanged
		}
		return nil
	})
	if err != nil {
		return SignIns{}, err // not saved, so none ended
	}
	return ended, nil
}

func (f *File) Publish(ctx context.Context, account string, b Bot) (Bot, []Bot, error) {
	if err := checkFingerprint(b.Fingerprint); err != nil {
		return Bot{}, nil, err
	}
	var retired []Bot
	err := f.change(func(d *fileData) error {
		retired = nil
		a, ok := d.Accounts[account]
		if !ok {
			return fmt.Errorf("accounts: %w: %s", ErrAccountNotFound, account)
		}
		if old, ok := d.Bots[b.Fingerprint]; ok {
			return &ExistsError{old.bot()}
		}
		var named []string // the account's active bots of b's name
		for fp, fb := range d.Bots {
			if fb.Account == account && fb.Active && SameName(fb.Name, b.Name) {
				named = append(named, fp)
			}
		}
		if a.ActiveBots-len(named) >= MaxActiveBots {
			return ErrAtCap
		}
		if a.ActiveBots < len(named) {
			return fmt.Errorf("accounts: account %s has %d bots named %q active and active_bots %d", account, len(named), b.Name, a.ActiveBots)
		}
		for _, fp := range named {
			fb := d.Bots[fp]
			fb.Active = false
			d.Bots[fp] = fb
			retired = append(retired, fb.bot())
		}
		b.Coach, b.PublishedAt, b.Active, b.Account = a.Coach, f.now().UTC().Truncate(time.Microsecond), true, account
		d.Bots[b.Fingerprint] = fileBot{Bot: b, Upload: b.Upload, Account: account}
		a.ActiveBots += 1 - len(named)
		d.Accounts[account] = a
		return nil
	})
	if err != nil {
		return Bot{}, nil, err
	}
	newestFirst(retired)
	return b, retired, nil
}

func (f *File) Retire(ctx context.Context, account, fingerprint string) (Bot, Account, error) {
	var b Bot
	var a Account
	err := f.change(func(d *fileData) error {
		fb, ok := d.Bots[fingerprint]
		if !ok || fb.Account != account {
			return ErrNotFound
		}
		if a, ok = d.Accounts[account]; !ok {
			return fmt.Errorf("accounts: %w: %s", ErrAccountNotFound, account)
		}
		if b = fb.bot(); !fb.Active {
			return errUnchanged // retired already
		}
		if a.ActiveBots < 1 {
			return fmt.Errorf("accounts: account %s has bot %s active and active_bots %d", account, fingerprint, a.ActiveBots)
		}
		fb.Active = false
		d.Bots[fingerprint] = fb
		a.ActiveBots--
		d.Accounts[account] = a
		b = fb.bot()
		return nil
	})
	if err != nil {
		return Bot{}, Account{}, err
	}
	return b, a, nil
}

func (fb fileBot) bot() Bot {
	b := fb.Bot
	b.Upload, b.Account = fb.Upload, fb.Account
	return b
}

func (f *File) Rename(ctx context.Context, id, coach string) (Account, error) {
	key, err := signupName(coach)
	if err != nil {
		return Account{}, err
	}
	var a Account
	err = f.change(func(d *fileData) error {
		var ok bool
		if a, ok = d.Accounts[id]; !ok {
			return fmt.Errorf("accounts: %w: %s", ErrAccountNotFound, id)
		}
		if a.Provider == "team" {
			return ErrTeamName
		}
		if owner, taken := d.Names[key]; taken && owner != id {
			return &NameError{"taken"}
		}
		if old, err := Normalize(a.Coach); err == nil && old != key && d.Names[old] == id {
			delete(d.Names, old)
		}
		d.Names[key] = id
		a.Coach = coach
		d.Accounts[id] = a
		for fp, b := range d.Bots {
			if b.Account == id {
				b.Coach = coach
				d.Bots[fp] = b
			}
		}
		return nil
	})
	if err != nil {
		return Account{}, err
	}
	return a, nil
}

func (f *File) Bot(ctx context.Context, fingerprint string) (Bot, error) {
	var b Bot
	err := f.read(func(d *fileData) error {
		fb, ok := d.Bots[fingerprint]
		if !ok {
			return ErrNotFound
		}
		b = fb.bot()
		return nil
	})
	return b, err
}

func (f *File) SetMemoryPeak(ctx context.Context, fingerprint string, peak int64) (Bot, error) {
	if peak <= 0 {
		return Bot{}, errBadPeak
	}
	var b Bot
	err := f.change(func(d *fileData) error {
		fb, ok := d.Bots[fingerprint]
		if !ok {
			return ErrNotFound
		}
		if b = fb.bot(); b.MemoryPeak != 0 {
			return errUnchanged
		}
		fb.MemoryPeak = peak
		d.Bots[fingerprint] = fb
		b = fb.bot()
		return nil
	})
	if err != nil {
		return Bot{}, err
	}
	return b, nil
}

func (f *File) Pool(ctx context.Context) ([]Bot, error) {
	return f.bots(func(b Bot) bool { return b.Active })
}

func (f *File) Bots(ctx context.Context, account string) ([]Bot, error) {
	return f.bots(func(b Bot) bool { return b.Account == account })
}

func (f *File) ActiveBots(ctx context.Context, account string) ([]Bot, error) {
	return f.bots(func(b Bot) bool { return b.Account == account && b.Active })
}

func (f *File) bots(keep func(Bot) bool) ([]Bot, error) {
	var bots []Bot
	f.read(func(d *fileData) error {
		for _, fb := range d.Bots {
			if b := fb.bot(); keep(b) {
				bots = append(bots, b)
			}
		}
		return nil
	})
	newestFirst(bots)
	return bots, nil
}

// newestFirst sorts bots newest first, fingerprint order among equals.
func newestFirst(bots []Bot) {
	sort.SliceStable(bots, func(i, j int) bool {
		if !bots[i].PublishedAt.Equal(bots[j].PublishedAt) {
			return bots[i].PublishedAt.After(bots[j].PublishedAt)
		}
		return bots[i].Fingerprint < bots[j].Fingerprint
	})
}

// pendingState is nil for a code that can be completed at now, else why
// not.
func pendingState(status string, expires, now time.Time) error {
	switch {
	case status == "done":
		return ErrCodeUsed
	case !now.Before(expires):
		return ErrCodeExpired
	}
	return nil
}

// pollState is what Poll answers for a code in status: a done code is
// done even once it has expired, so a botpoker that polls late still
// finishes.
func pollState(status string, expires, now time.Time) error {
	if status != "done" && !now.Before(expires) {
		return ErrCodeExpired
	}
	return nil
}

// session runs op on a txn of d's records: the account's open session,
// and the session id names (its open session's if id is ""); then puts
// back what op changed.
func (f *File) session(d *fileData, account, id string, op func(t *sessionTxn) error) error {
	t := &sessionTxn{now: f.now(), account: account, open: d.Open[account], cooldown: d.Cooldowns[account]}
	t.filed = func(id string) (*Session, error) {
		if s, ok := d.Sessions[id]; ok {
			return &s, nil
		}
		return nil, nil
	}
	if id == "" {
		id = t.open
	}
	if s, ok := d.Sessions[id]; ok && id != "" {
		t.session = &s
	}
	if err := op(t); err != nil {
		return err
	}
	if t.created != nil {
		d.Sessions[t.created.ID] = *t.created
	}
	if t.sessionSet {
		d.Sessions[t.session.ID] = *t.session
	}
	for fp, st := range t.added {
		d.Stats[fp] = d.Stats[fp].plus(*st)
	}
	for _, r := range t.rests {
		d.Rests[r.id()] = r
	}
	switch {
	case t.openSet && t.open == "":
		delete(d.Open, account)
	case t.openSet:
		d.Open[account] = t.open
	}
	if t.cooldownSet {
		d.Cooldowns[account] = t.cooldown
	}
	if t.created == nil && !t.sessionSet && len(t.added) == 0 && !t.openSet && !t.cooldownSet {
		return errUnchanged
	}
	return nil
}

func (f *File) IssueSession(ctx context.Context, s Session) (Session, error) {
	if err := checkSessionID(s.ID); err != nil {
		return Session{}, fmt.Errorf("accounts: bad session id %q", s.ID)
	}
	var got Session
	var refused error
	err := f.change(func(d *fileData) error {
		if _, ok := d.Accounts[s.Account]; !ok {
			return fmt.Errorf("accounts: %w: %s", ErrAccountNotFound, s.Account)
		}
		return f.session(d, s.Account, "", func(t *sessionTxn) error {
			got, refused = t.issue(s)
			return nil
		})
	})
	if err == nil {
		err = refused
	}
	return got, err
}

func (f *File) Session(ctx context.Context, id string) (Session, error) {
	var s Session
	err := f.read(func(d *fileData) error {
		var ok bool
		if s, ok = d.Sessions[id]; !ok {
			return ErrNoSession
		}
		return nil
	})
	return s, err
}

func (f *File) CurrentSession(ctx context.Context, account string) (Session, error) {
	var s Session
	found := false
	err := f.change(func(d *fileData) error {
		return f.session(d, account, "", func(t *sessionTxn) (err error) {
			var ok bool
			s, ok, err = t.current()
			found = ok
			return err
		})
	})
	if err == nil && !found {
		return Session{}, ErrNoSession
	}
	return s, err
}

func (f *File) ReturnTable(ctx context.Context, account, id string, n int, r Return) (Outcome, error) {
	if checkSessionID(id) != nil {
		return 0, ErrNoSession
	}
	var o Outcome
	err := f.change(func(d *fileData) error {
		return f.session(d, account, id, func(t *sessionTxn) (err error) {
			o, err = t.returnTable(n, r)
			return err
		})
	})
	return o, err
}

func (f *File) AbandonSession(ctx context.Context, account, id string) (Abandoned, error) {
	if checkSessionID(id) != nil {
		return Abandoned{}, ErrNoSession
	}
	var k Abandoned
	err := f.change(func(d *fileData) error {
		return f.session(d, account, id, func(t *sessionTxn) (err error) {
			k, err = t.abandon()
			return err
		})
	})
	return k, err
}

func (f *File) Rests(ctx context.Context, after time.Time) ([]Rest, error) {
	var out []Rest
	f.read(func(d *fileData) error {
		for _, r := range d.Rests {
			if r.Until.After(after) {
				out = append(out, r)
			}
		}
		return nil
	})
	oldestFirst(out)
	return out, nil
}

func (f *File) LiftRests(ctx context.Context, match func(Rest) bool) ([]Rest, error) {
	var out []Rest
	err := f.change(func(d *fileData) error {
		now := f.now()
		for id, r := range d.Rests {
			if r.InForce(now) && match(r) {
				r.Lifted = now.UTC().Truncate(time.Microsecond)
				d.Rests[id] = r
				out = append(out, r)
			}
		}
		if len(out) == 0 {
			return errUnchanged
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	oldestFirst(out)
	return out, nil
}

func (f *File) BotStats(ctx context.Context, fingerprint string) (Stats, error) {
	var st Stats
	f.read(func(d *fileData) error {
		st = d.Stats[fingerprint]
		return nil
	})
	return st, nil
}
