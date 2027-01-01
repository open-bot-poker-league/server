// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package accounts

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/open-bot-poker-league/botpoker/server/gcpauth"
	"github.com/open-bot-poker-league/botpoker/server/serverlog"
)

// Firestore keeps a Store in a Firestore database (Native mode), one
// document per record:
//
//	accounts/{id}                    provider, provider_uid, coach_name, created_at, active_bots
//	accounts/{id}/bots/{fingerprint} name, version, coach_name, shared_at, active, share, wasm_bytes, data_bytes, memory_peak
//	identities/{provider:uid}        account_id: one account per identity
//	coach_names/{Normalize(name)}    account_id: one account per name
//	fingerprints/{fingerprint}       account_id: a bot is published once, by one account
//	tokens/{hex sha256 of token}     account_id, created_at, last_used_at, label
//	device_codes/{code}              status, token_hash, label, expires_at, account_id, coach
//	sessions/{id}                    account, challenger, state, expires_at, record (the Session as JSON)
//	bot_stats/{fingerprint}          rows, sum, sumsq, challenger_rows, issued, missing
//	bot_rests/{session-table-chair}  bot, reporter, session, table, chair, kind, hand, at, until, lifted_at (a Rest)
//	invites/{hex sha256 of code}     made_at, note, used_by (an account's id), used_at, cancelled_at (an Invite)
//
// An account's document also holds open_session, the id of its open
// league session ("" or absent for none).
//
// Every change of more than one document is one commit: its writes all
// happen or none does. A commit that depends on what it read carries the
// read's version (currentDocument.updateTime), and a document that must
// be new is created only if absent (currentDocument.exists=false); a
// commit that loses a race fails whole, and the operation reads again and
// decides afresh. A commit whose answer was lost is checked the same way:
// the read after it shows whether it happened. bot_stats are never read
// to be changed: a session's commit adds to them by field increments,
// with no precondition, beside the session's own write on its read
// version, which is what makes a retry add nothing twice. A session's
// commit makes its bot_rests the same way. device_codes carry
// expires_at for a TTL policy; expiry is checked on every read all the
// same, since a TTL deletes late.
//
// It speaks Firestore's REST API: on Cloud Run with the service account's
// token from the metadata server; with FIRESTORE_EMULATOR_HOST set, to
// that emulator with no token (refused on Cloud Run).
type Firestore struct {
	root   string // "projects/P/databases/(default)/documents": documents' names start with it
	docs   string // the REST API's URL of root
	client *http.Client
	token  func(context.Context) (string, error) // nil: no Authorization
	now    func() time.Time
	pause  func(n int) time.Duration // before try n+1 of a lost race or a transient failure
}

var _ Store = (*Firestore)(nil)

// NewFirestore opens the store in project's default database, and checks
// it can read it.
func NewFirestore(ctx context.Context, project string) (*Firestore, error) {
	if project == "" || strings.ContainsAny(project, "/?#") {
		return nil, fmt.Errorf("accounts: bad project %q", project)
	}
	client := &http.Client{Timeout: 30 * time.Second}
	host := os.Getenv("FIRESTORE_EMULATOR_HOST")
	if host == "" {
		return open(ctx, "https://firestore.googleapis.com", project, client, gcpauth.Token(client))
	}
	// Cloud Run sets K_SERVICE: there a leftover emulator setting would
	// send the accounts to that host.
	if _, onRun := os.LookupEnv("K_SERVICE"); onRun {
		return nil, errors.New("accounts: FIRESTORE_EMULATOR_HOST is set on Cloud Run (K_SERVICE is set): refusing to send the accounts to an emulator")
	}
	return open(ctx, "http://"+strings.TrimPrefix(strings.TrimSuffix(host, "/"), "http://"), project, client, nil)
}

// open is the store in project's default database at the REST API api,
// once it has read from it.
func open(ctx context.Context, api, project string, client *http.Client, token func(context.Context) (string, error)) (*Firestore, error) {
	root := "projects/" + project + "/databases/(default)/documents"
	f := &Firestore{root: root, docs: api + "/v1/" + root, client: client, token: token, now: time.Now, pause: pause}
	if _, err := f.get(ctx, "identities/-"); err != nil {
		return nil, fmt.Errorf("accounts: project %s: %w", project, err)
	}
	return f, nil
}

// tries is how many times an operation reads and commits before a lost
// race or a transient failure stands: enough for a dozen publishes from one
// account at once, each losing to the others in turn.
const tries = 30

// pause is the wait before try n+1 (n from 1): 20 ms doubling to at most
// 1 s, each between half and one and a half times that.
func pause(n int) time.Duration {
	d := 20 * time.Millisecond << min(n-1, 6)
	d = min(d, time.Second)
	return d/2 + time.Duration(rand.Int64N(int64(d)))
}

// apiError is a Firestore error answer: its HTTP status, its status word
// (ALREADY_EXISTS, FAILED_PRECONDITION, ...) and its message (as
// errorMessage keeps it), and whether it answered a commit. Its text goes
// to the server's log, never into an answer: fail answers a 500 with
// words of its own.
type apiError struct {
	op      string
	status  int
	word    string
	message string
	commit  bool
}

func (e *apiError) Error() string {
	s := fmt.Sprintf("accounts: %s: HTTP %d %s", e.op, e.status, e.word)
	if e.message != "" {
		s += ": " + e.message
	}
	return s
}

// LogCategory, HTTPStatus and StatusCode are what the server's log says
// of e (serverlog.Describe), in place of its text.
func (e *apiError) LogCategory() string {
	switch {
	case e.word == "FAILED_PRECONDITION" && !e.commit:
		return serverlog.MissingIndex
	case e.status == http.StatusConflict || e.word == "FAILED_PRECONDITION" || e.word == "ABORTED":
		return serverlog.StoreConflict
	case e.status == http.StatusTooManyRequests || e.status >= 500:
		return serverlog.StoreUnavailable
	}
	return serverlog.StoreError
}

func (e *apiError) HTTPStatus() int    { return e.status }
func (e *apiError) StatusCode() string { return e.word }

// messageBytes bounds the part of Firestore's error message an error keeps:
// enough for a missing index's message and the link to create it.
const messageBytes = 600

// errorMessage is Firestore's error message as an error keeps it: without
// a private document's id, at most messageBytes of it (cut at a rune),
// with every control or format
// character (a newline, an escape) as a space, so one log line stays one
// line and carries nothing a terminal acts on.
func errorMessage(m string) string {
	m = withoutPrivateIDs(strings.ToValidUTF8(m, "?"))
	m = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, m)
	m = strings.TrimSpace(m)
	if len(m) > messageBytes {
		cut := messageBytes
		for cut > 0 && !utf8.RuneStart(m[cut]) {
			cut--
		}
		m = m[:cut] + "..."
	}
	return m
}

// privateDoc matches a document whose id is a credential or names a
// person: a sign-in code, a token's or an invite's hash, a provider's id
// for someone.
var privateDoc = regexp.MustCompile(`\b(device_codes|tokens|identities|invites)/[^/\s"'\\]+`)

// withoutPrivateIDs is s, an error's text (which the server logs), with
// each private document's id replaced: device_codes/(id).
func withoutPrivateIDs(s string) string { return privateDoc.ReplaceAllString(s, "$1/(id)") }

// transient says whether err is worth another try: a lost race (409; a
// commit's FAILED_PRECONDITION, its precondition no longer holding), a
// 429 or 5xx, or no answer at all, unless the caller gave up. A read's
// FAILED_PRECONDITION is no race (a query whose index is missing or still
// building answers it) and is not tried again.
func transient(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	var ae *apiError
	if !errors.As(err, &ae) {
		return true
	}
	return ae.status == http.StatusConflict || (ae.word == "FAILED_PRECONDITION" && ae.commit) || ae.word == "ABORTED" ||
		ae.status == http.StatusTooManyRequests || ae.status >= 500
}

// SetClock makes now the store's clock (time.Now until then); call it
// before the store is used.
func (f *Firestore) SetClock(now func() time.Time) { f.now = now }

// do sends one request (body nil or JSON) and decodes a 200 answer into
// out (nil: drop it); another status is an *apiError.
func (f *Firestore) do(ctx context.Context, op, method, u string, body any, out any) error {
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, r)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if f.token != nil {
		tok, err := f.token(ctx)
		if err != nil {
			return fmt.Errorf("accounts: %s: %w", op, err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return fmt.Errorf("accounts: %s: %w", op, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error struct {
				Status  string `json:"status"`
				Message string `json:"message"`
			} `json:"error"`
		}
		json.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(&e)
		word := e.Error.Status
		if len(word) > 40 || strings.Trim(word, "ABCDEFGHIJKLMNOPQRSTUVWXYZ_") != "" {
			word = ""
		}
		return &apiError{op, resp.StatusCode, word, errorMessage(e.Error.Message), strings.HasSuffix(u, ":commit")}
	}
	if out == nil {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(out); err != nil {
		return fmt.Errorf("accounts: %s: %w", op, err)
	}
	return nil
}

// doc is a Firestore document as read: its fields and its version.
type doc struct {
	Name       string           `json:"name,omitempty"`
	Fields     map[string]value `json:"fields"`
	UpdateTime string           `json:"updateTime,omitempty"`
}

// value is one field's value, of the four kinds kept here.
type value struct {
	String    *string  `json:"stringValue,omitempty"`
	Integer   *string  `json:"integerValue,omitempty"`
	Boolean   *bool    `json:"booleanValue,omitempty"`
	Timestamp *string  `json:"timestampValue,omitempty"`
	Double    *float64 `json:"doubleValue,omitempty"`
}

func str(s string) value { return value{String: &s} }
func integer(n int64) value {
	s := strconv.FormatInt(n, 10)
	return value{Integer: &s}
}
func boolean(b bool) value   { return value{Boolean: &b} }
func double(x float64) value { return value{Double: &x} }
func timestamp(t time.Time) value {
	s := t.UTC().Format(time.RFC3339Nano)
	return value{Timestamp: &s}
}

func (d *doc) str(k string) string {
	if v := d.Fields[k].String; v != nil {
		return *v
	}
	return ""
}

func (d *doc) int(k string) int64 {
	if v := d.Fields[k].Integer; v != nil {
		n, _ := strconv.ParseInt(*v, 10, 64)
		return n
	}
	return 0
}

func (d *doc) double(k string) float64 {
	if v := d.Fields[k].Double; v != nil {
		return *v
	}
	if v := d.Fields[k].Integer; v != nil { // a whole number written as an integer
		n, _ := strconv.ParseInt(*v, 10, 64)
		return float64(n)
	}
	return 0
}

func (d *doc) bool(k string) bool {
	v := d.Fields[k].Boolean
	return v != nil && *v
}

func (d *doc) time(k string) time.Time {
	if v := d.Fields[k].Timestamp; v != nil {
		t, _ := time.Parse(time.RFC3339Nano, *v)
		return t.UTC()
	}
	return time.Time{}
}

// get reads the document at path (from the documents root), or nil if it
// is not there; a transient failure is tried again. It reads by batchGet,
// which names the document in its body: an id from outside (a provider's,
// a coach name's) never becomes part of a URL.
func (f *Firestore) get(ctx context.Context, path string) (*doc, error) {
	var d *doc
	err := f.retried(ctx, func() error {
		var rows []struct {
			Found   *doc   `json:"found"`
			Missing string `json:"missing"`
		}
		if err := f.do(ctx, "reading "+withoutPrivateIDs(path), http.MethodPost, f.docs+":batchGet", map[string]any{"documents": []string{f.name(path)}}, &rows); err != nil {
			return err
		}
		for _, r := range rows {
			switch {
			case r.Found != nil && r.Found.Name == f.name(path):
				d = r.Found
				return nil
			case r.Missing == f.name(path):
				d = nil
				return nil
			}
		}
		return fmt.Errorf("accounts: reading %s: no answer for it", withoutPrivateIDs(path))
	})
	return d, err
}

// retried runs try again while it fails transiently, up to tries times.
func (f *Firestore) retried(ctx context.Context, try func() error) error {
	var err error
	for n := 0; n < tries; n++ {
		if n > 0 {
			select {
			case <-time.After(f.pause(n)):
			case <-ctx.Done():
				return err
			}
		}
		if err = try(); err == nil || !transient(ctx, err) {
			return err
		}
	}
	return err
}

// write is one write of a commit.
type write struct {
	Update     *doc          `json:"update,omitempty"`
	Delete     string        `json:"delete,omitempty"`
	UpdateMask *mask         `json:"updateMask,omitempty"`
	Transforms []transform   `json:"updateTransforms,omitempty"`
	Current    *precondition `json:"currentDocument,omitempty"`
}

// transform is a change Firestore makes to a field from its value at the
// commit, without a read: increment adds to it (a missing field counts as
// 0).
type transform struct {
	FieldPath string `json:"fieldPath"`
	Increment value  `json:"increment"`
}

type mask struct {
	FieldPaths []string `json:"fieldPaths"`
}

type precondition struct {
	Exists     *bool  `json:"exists,omitempty"`
	UpdateTime string `json:"updateTime,omitempty"`
}

var absent, present = false, true

func (f *Firestore) name(path string) string { return f.root + "/" + path }

// create writes a new document at path, only if none is there.
func (f *Firestore) create(path string, fields map[string]value) write {
	return write{Update: &doc{Name: f.name(path), Fields: fields}, Current: &precondition{Exists: &absent}}
}

// update sets fields of the document read as d, only if it is unchanged
// since.
func (f *Firestore) update(d *doc, fields map[string]value) write {
	m := &mask{}
	for k := range fields {
		m.FieldPaths = append(m.FieldPaths, k)
	}
	return write{Update: &doc{Name: d.Name, Fields: fields}, UpdateMask: m, Current: &precondition{UpdateTime: d.UpdateTime}}
}

// increment adds to fields of the document at path, making it if it isn't
// there: no read, and no precondition, so writers who share the document
// never void each other's commits.
func (f *Firestore) increment(path string, fields map[string]value) write {
	w := write{Update: &doc{Name: f.name(path), Fields: map[string]value{}}, UpdateMask: &mask{FieldPaths: []string{}}}
	for k, v := range fields {
		w.Transforms = append(w.Transforms, transform{FieldPath: k, Increment: v})
	}
	sort.Slice(w.Transforms, func(i, j int) bool { return w.Transforms[i].FieldPath < w.Transforms[j].FieldPath })
	return w
}

// commit makes writes, all or none: one request, not tried again here
// (the caller reads to see whether a failed one happened).
func (f *Firestore) commit(ctx context.Context, op string, writes ...write) error {
	return f.do(ctx, op, http.MethodPost, f.docs+":commit", map[string]any{"writes": writes}, nil)
}

// race runs try (read, decide, commit) until it is done: try gives back
// done=true and its error when the operation's outcome is known, or
// done=false and its commit's error: nil, a commit that happened, is done
// too. A commit that failed (lost a race or got no answer) runs try again
// after a pause, and its reads show what happened, up to tries times.
func (f *Firestore) race(ctx context.Context, try func() (bool, error)) error {
	var err error
	for n := 0; n < tries; n++ {
		if n > 0 {
			select {
			case <-time.After(f.pause(n)):
			case <-ctx.Done():
				return err
			}
		}
		var done bool
		if done, err = try(); done || err == nil || !transient(ctx, err) {
			return err
		}
	}
	return err
}

// errChanged ends a try of race whose reads did not fit together, because
// a record changed between them: the operation reads again.
var errChanged = errors.New("accounts: a record changed while it was being read")

func hexHash(h [32]byte) string { return hex.EncodeToString(h[:]) }

func (f *Firestore) StartLogin(ctx context.Context, tokenHash [32]byte, label string, kind Kind) (Code, error) {
	if !kind.valid() {
		return Code{}, fmt.Errorf("accounts: no sign-in code of kind %q", kind)
	}
	var c Code
	err := f.race(ctx, func() (bool, error) {
		if c.Code != "" {
			// The last try's commit failed: if its answer was only lost,
			// its code is there, this token's, and is the one.
			d, err := f.get(ctx, "device_codes/"+c.Code)
			if err != nil {
				return true, err
			}
			if d != nil && d.str("token_hash") == hexHash(tokenHash) {
				return true, nil
			}
		}
		code, err := newCode()
		if err != nil {
			return true, err
		}
		c = Code{code, f.now().Add(CodeLife).UTC().Truncate(time.Microsecond)}
		return false, f.commit(ctx, "making a sign-in code", f.create("device_codes/"+code, map[string]value{
			"status": str("pending"), "token_hash": str(hexHash(tokenHash)), "label": str(label), "kind": str(string(kind)), "expires_at": timestamp(c.ExpiresAt),
		}))
	})
	if err != nil {
		return Code{}, err
	}
	return c, nil
}

// code reads the sign-in code as typed (see ParseCode), or ErrNoCode.
func (f *Firestore) code(ctx context.Context, typed string) (*doc, error) {
	code, ok := ParseCode(typed)
	if !ok {
		return nil, ErrNoCode
	}
	d, err := f.get(ctx, "device_codes/"+code)
	if err == nil && d == nil {
		err = ErrNoCode
	}
	return d, err
}

func (f *Firestore) Poll(ctx context.Context, code string, tokenHash [32]byte) (bool, string, error) {
	d, err := f.code(ctx, code)
	if err != nil {
		return false, "", err
	}
	if d.str("token_hash") != hexHash(tokenHash) {
		return false, "", ErrNoCode
	}
	if err := pollState(d.str("status"), d.time("expires_at"), f.now()); err != nil {
		return false, "", err
	}
	return d.str("status") == "done", d.str("coach"), nil
}

func (f *Firestore) PendingCode(ctx context.Context, code string, kind Kind) (Code, error) {
	d, err := f.code(ctx, code)
	if err == nil && kindOf(d.str("kind")) != kind {
		err = ErrNoCode // a code of another kind is no code on this path
	}
	if err != nil {
		return Code{}, err
	}
	canonical, _ := ParseCode(code)
	return Code{canonical, d.time("expires_at")}, pendingState(d.str("status"), d.time("expires_at"), f.now())
}

// pending reads code and checks it can be completed now on the path for
// kind: a code of another kind is ErrNoCode, whatever its state.
func (f *Firestore) pending(ctx context.Context, code string, kind Kind) (*doc, error) {
	d, err := f.code(ctx, code)
	if err == nil && kindOf(d.str("kind")) != kind {
		return nil, ErrNoCode
	}
	if err == nil {
		err = pendingState(d.str("status"), d.time("expires_at"), f.now())
	}
	return d, err
}

// completed says whether code is done for account a: a commit that
// completed it happened.
func (f *Firestore) completed(ctx context.Context, code, account string) bool {
	d, err := f.code(ctx, code)
	return err == nil && d.str("status") == "done" && d.str("account_id") == account
}

// completion is the writes that complete code c for account a: the code
// done, and a token record for its token_hash.
// The token's kind is the code's (pending checked it is the path's).
func (f *Firestore) completion(c *doc, a Account) []write {
	at := f.now()
	kind := kindOf(c.str("kind"))
	token := map[string]value{
		"account_id": str(a.ID), "created_at": timestamp(at), "last_used_at": timestamp(at), "label": str(c.str("label")), "kind": str(string(kind)),
	}
	if kind == KindWeb {
		token["expires_at"] = timestamp(at.Add(WebLife))
	}
	return []write{
		f.update(c, map[string]value{"status": str("done"), "account_id": str(a.ID), "coach": str(a.Coach)}),
		f.create("tokens/"+c.str("token_hash"), token),
	}
}

// tokenTaken says whether a completion failed because c's token is an
// account's already.
func (f *Firestore) tokenTaken(ctx context.Context, c *doc) bool {
	t, err := f.get(ctx, "tokens/"+c.str("token_hash"))
	return err == nil && t != nil
}

func (f *Firestore) account(ctx context.Context, id string) (Account, *doc, error) {
	d, err := f.get(ctx, "accounts/"+id)
	if err != nil {
		return Account{}, nil, err
	}
	if d == nil {
		return Account{}, nil, fmt.Errorf("accounts: %w: %s", ErrAccountNotFound, id)
	}
	return Account{ID: id, Provider: d.str("provider"), Coach: d.str("coach_name"), CreatedAt: d.time("created_at"), ActiveBots: int(d.int("active_bots"))}, d, nil
}

func (f *Firestore) SignIn(ctx context.Context, code string, kind Kind, id Identity) (Account, error) {
	if err := id.check(); err != nil {
		return Account{}, err
	}
	var a Account
	err := f.race(ctx, func() (bool, error) {
		c, err := f.pending(ctx, code, kind)
		if err != nil {
			return true, err
		}
		ident, err := f.get(ctx, "identities/"+id.key())
		if err != nil {
			return true, err
		}
		if ident == nil {
			return true, ErrNoAccount
		}
		if a, _, err = f.account(ctx, ident.str("account_id")); err != nil {
			return true, err
		}
		return f.complete(ctx, code, c, a, f.completion(c, a))
	})
	return a, err
}

// complete commits writes, which complete code c for account a: done if
// they did (or a commit before, whose answer was lost, did), and an error
// that says so if c's token is someone's already.
func (f *Firestore) complete(ctx context.Context, code string, c *doc, a Account, writes []write) (bool, error) {
	err := f.commit(ctx, "completing a sign-in", writes...)
	if err == nil || f.completed(ctx, code, a.ID) {
		return true, nil
	}
	if f.tokenTaken(ctx, c) {
		if _, perr := f.pending(ctx, code, kindOf(c.str("kind"))); perr == nil {
			return true, ErrTokenTaken
		}
	}
	return false, err
}

func (f *Firestore) SignUp(ctx context.Context, code string, kind Kind, id Identity, coach string, pass Pass) (Account, error) {
	if err := id.check(); err != nil {
		return Account{}, err
	}
	key, err := signupName(coach)
	if err != nil {
		return Account{}, err
	}
	accID, err := newAccountID()
	if err != nil {
		return Account{}, err
	}
	var a Account
	err = f.race(ctx, func() (bool, error) {
		c, err := f.pending(ctx, code, kind)
		if err != nil {
			return true, err
		}
		ident, err := f.get(ctx, "identities/"+id.key())
		if err != nil {
			return true, err
		}
		if ident != nil {
			// Another sign-up for this identity won: complete for its account.
			if a, _, err = f.account(ctx, ident.str("account_id")); err != nil {
				return true, err
			}
			return f.complete(ctx, code, c, a, f.completion(c, a))
		}
		invite, err := f.invited(ctx, pass)
		if err != nil {
			return true, err
		}
		if taken, err := f.get(ctx, "coach_names/"+key); err != nil || taken != nil {
			if err == nil {
				err = &NameError{"taken"}
			}
			return true, err
		}
		a = Account{ID: accID, Provider: id.Provider, Coach: coach, CreatedAt: f.now().UTC().Truncate(time.Microsecond)}
		writes := append(f.newAccount(a, id, key), f.completion(c, a)...)
		if invite != nil {
			// Used by this account only if it is as it was read: not used
			// by another sign-up, nor cancelled, since.
			writes = append(writes, f.update(invite, map[string]value{"used_by": str(a.ID), "used_at": timestamp(a.CreatedAt)}))
		}
		return f.complete(ctx, code, c, a, writes)
	})
	return a, err
}

// newAccount is the writes that make account a for identity id with name
// key: all three created only if absent.
func (f *Firestore) newAccount(a Account, id Identity, key string) []write {
	return []write{
		f.create("identities/"+id.key(), map[string]value{"account_id": str(a.ID)}),
		f.create("coach_names/"+key, map[string]value{"account_id": str(a.ID)}),
		f.create("accounts/"+a.ID, map[string]value{
			"provider": str(id.Provider), "provider_uid": str(id.UID), "coach_name": str(a.Coach),
			"created_at": timestamp(a.CreatedAt), "active_bots": integer(0),
		}),
	}
}

func (f *Firestore) Issue(ctx context.Context, id Identity, coach string, tokenHash [32]byte, label string) (Account, error) {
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
	accID, err := newAccountID()
	if err != nil {
		return Account{}, err
	}
	a := Account{ID: accID, Provider: id.Provider, Coach: coach, CreatedAt: f.now().UTC().Truncate(time.Microsecond)}
	now := timestamp(f.now())
	err = f.race(ctx, func() (bool, error) {
		if mine, err := f.get(ctx, "accounts/"+accID); err != nil || mine != nil {
			return true, err
		}
		if ident, err := f.get(ctx, "identities/"+id.key()); err != nil || ident != nil {
			if err == nil {
				err = fmt.Errorf("accounts: %s has an account already", id.key())
			}
			return true, err
		}
		if taken, err := f.get(ctx, "coach_names/"+key); err != nil || taken != nil {
			if err == nil {
				err = &NameError{"taken"}
			}
			return true, err
		}
		if t, err := f.get(ctx, "tokens/"+hexHash(tokenHash)); err != nil || t != nil {
			if err == nil {
				err = ErrTokenTaken
			}
			return true, err
		}
		return false, f.commit(ctx, "issuing an account", append(f.newAccount(a, id, key),
			f.create("tokens/"+hexHash(tokenHash), map[string]value{"account_id": str(a.ID), "created_at": now, "last_used_at": now, "label": str(label)}))...)
	})
	return a, err
}

func (f *Firestore) IssueToken(ctx context.Context, id string, tokenHash [32]byte, label string) (Account, error) {
	if id == "" || strings.Contains(id, "/") {
		return Account{}, fmt.Errorf("accounts: %w: %q", ErrAccountNotFound, id)
	}
	var a Account
	at := f.now().UTC().Truncate(time.Microsecond)
	now := timestamp(at)
	err := f.race(ctx, func() (bool, error) {
		var err error
		if a, _, err = f.account(ctx, id); err != nil {
			return true, err
		}
		if a.Provider != "qa" && a.Provider != "team" {
			return true, fmt.Errorf("accounts: %w: %s is a %s account", ErrNotIssued, id, a.Provider)
		}
		if t, err := f.get(ctx, "tokens/"+hexHash(tokenHash)); err != nil || t != nil {
			if err == nil {
				if t.str("account_id") == id && t.str("label") == label && t.time("created_at").Equal(at) {
					return true, nil // an earlier try of this call's committed
				}
				err = ErrTokenTaken
			}
			return true, err
		}
		// Accounts are never deleted, so the account read stands: the
		// token is the one write, created only if no token has its hash.
		return false, f.commit(ctx, "issuing a token", f.create("tokens/"+hexHash(tokenHash), map[string]value{"account_id": str(id), "created_at": now, "last_used_at": now, "label": str(label)}))
	})
	if err != nil {
		return Account{}, err
	}
	return a, nil
}

func (f *Firestore) NameAvailable(ctx context.Context, coach string) error {
	key, err := signupName(coach)
	if err != nil {
		return err
	}
	d, err := f.get(ctx, "coach_names/"+key)
	if err == nil && d != nil {
		err = &NameError{"taken"}
	}
	return err
}

func (f *Firestore) Account(ctx context.Context, tokenHash [32]byte) (Account, error) {
	t, err := f.get(ctx, "tokens/"+hexHash(tokenHash))
	if err != nil {
		return Account{}, err
	}
	if t == nil || kindOf(t.str("kind")) != KindCLI {
		return Account{}, ErrNoToken
	}
	a, _, err := f.account(ctx, t.str("account_id"))
	if err != nil {
		return Account{}, err
	}
	if now := f.now(); now.Sub(t.time("last_used_at")) >= tokenUse {
		// Best effort, and only while the token is still there: a use
		// that can't be noted still counts, and a token logged out
		// meanwhile must not come back.
		f.commit(ctx, "noting a token's use", write{
			Update:     &doc{Name: t.Name, Fields: map[string]value{"last_used_at": timestamp(now)}},
			UpdateMask: &mask{[]string{"last_used_at"}},
			Current:    &precondition{Exists: &present},
		})
	}
	return a, nil
}

func (f *Firestore) AccountForWeb(ctx context.Context, tokenHash [32]byte) (Account, bool, error) {
	t, err := f.get(ctx, "tokens/"+hexHash(tokenHash))
	if err != nil {
		return Account{}, false, err
	}
	if t == nil || kindOf(t.str("kind")) != KindWeb {
		return Account{}, false, ErrNoToken
	}
	now := f.now()
	if now.Sub(t.time("last_used_at")) > WebLife {
		// Ended without a use noted first, on the version read: a token
		// changed meanwhile is left for its next lookup. Best effort: it
		// is past WebLife whether or not the ending is saved.
		f.commit(ctx, "ending an unused web token", write{Delete: t.Name, Current: &precondition{UpdateTime: t.UpdateTime}})
		return Account{}, false, ErrNoToken
	}
	a, _, err := f.account(ctx, t.str("account_id"))
	if err != nil {
		return Account{}, false, err
	}
	if now.Sub(t.time("last_used_at")) < tokenUse {
		return a, false, nil
	}
	// On the version read only: a token ended (or used) meanwhile is not
	// brought back, and this use is then simply not renewed.
	err = f.commit(ctx, "noting a web token's use", f.update(t, map[string]value{
		"last_used_at": timestamp(now), "expires_at": timestamp(now.Add(WebLife)),
	}))
	return a, err == nil, nil
}

func (f *Firestore) AccountByID(ctx context.Context, id string) (Account, error) {
	a, _, err := f.account(ctx, id)
	return a, err
}

func (f *Firestore) Logout(ctx context.Context, tokenHash [32]byte) error {
	return f.retried(ctx, func() error {
		return f.commit(ctx, "ending a token", write{Delete: f.name("tokens/" + hexHash(tokenHash))})
	})
}

func (f *Firestore) LogoutWeb(ctx context.Context, tokenHash [32]byte) error {
	return f.race(ctx, func() (bool, error) {
		t, err := f.get(ctx, "tokens/"+hexHash(tokenHash))
		if err != nil || t == nil || kindOf(t.str("kind")) != KindWeb {
			return true, err // gone (perhaps by a lost answer's commit) or not a web token
		}
		// On the version checked: a token changed meanwhile is read again.
		return false, f.commit(ctx, "ending a web token", write{Delete: t.Name, Current: &precondition{UpdateTime: t.UpdateTime}})
	})
}

// EndSignIns finds the account's tokens by account_id alone, which needs no
// index of its own, and deletes them without a precondition: a write that
// notes a token's use needs the token to be there, so none comes back. No
// version is checked either: each sign-in makes a new random token, so a hash
// names one sign-in, and with the check a use noted at that moment would
// leave the sign-in alive. It looks again after deleting, until it finds none.
func (f *Firestore) EndSignIns(ctx context.Context, id string) (SignIns, error) {
	if _, _, err := f.account(ctx, id); err != nil {
		return SignIns{}, err
	}
	const most = 300 // tokens ended in one commit
	var ended SignIns
	for range tries {
		found, err := f.accountTokens(ctx, id)
		if err != nil || len(found) == 0 {
			return ended, err
		}
		for some := range slices.Chunk(found, most) {
			var writes []write
			for _, t := range some {
				writes = append(writes, write{Delete: t.Name})
			}
			if err := f.retried(ctx, func() error { return f.commit(ctx, "ending an account's sign-ins", writes...) }); err != nil {
				return ended, err
			}
			for _, t := range some {
				ended.add(kindOf(t.str("kind")))
			}
		}
	}
	return ended, errors.New("accounts: new sign-ins of this account keep being completed")
}

// accountTokens is the token documents of the account with ID id.
func (f *Firestore) accountTokens(ctx context.Context, id string) ([]*doc, error) {
	return f.query(ctx, "reading an account's sign-ins", "", map[string]any{
		"from":  []any{map[string]any{"collectionId": "tokens"}},
		"where": where("account_id", "EQUAL", str(id)),
	})
}

// query is the documents that the structured query q finds under parent
// ("" for the root, or "/" and a document's path).
func (f *Firestore) query(ctx context.Context, op, parent string, q map[string]any) ([]*doc, error) {
	var rows []struct {
		Document *doc `json:"document"`
	}
	if err := f.retried(ctx, func() error {
		rows = nil
		return f.do(ctx, op, http.MethodPost, f.docs+parent+":runQuery", map[string]any{"structuredQuery": q}, &rows)
	}); err != nil {
		return nil, err
	}
	var found []*doc
	for _, r := range rows {
		if r.Document != nil { // an empty result is one row without one
			found = append(found, r.Document)
		}
	}
	return found, nil
}

// where is a structured query's filter on one field.
func where(field, op string, v value) map[string]any {
	return map[string]any{"fieldFilter": map[string]any{"field": map[string]any{"fieldPath": field}, "op": op, "value": v}}
}

func (f *Firestore) Publish(ctx context.Context, account string, b Bot) (Bot, []Bot, error) {
	if err := checkFingerprint(b.Fingerprint); err != nil {
		return Bot{}, nil, err
	}
	if account == "" || strings.Contains(account, "/") {
		return Bot{}, nil, fmt.Errorf("accounts: bad account %q", account)
	}
	var retired []Bot
	err := f.race(ctx, func() (bool, error) {
		retired = nil
		if mine, err := f.Bot(ctx, b.Fingerprint); err == nil {
			if mine.Account == account && mine.Upload == b.Upload {
				b = mine // an earlier try's commit happened
				return true, nil
			}
			return true, &ExistsError{mine}
		} else if !errors.Is(err, ErrNotFound) {
			return true, err
		}
		a, ad, err := f.account(ctx, account)
		if err != nil {
			return true, err
		}
		// The account's active bots of b's name, each retired on the
		// version read here: a bot of the name filed meanwhile changes
		// the account's version, so this commit fails and the next try
		// retires that one too.
		docs, err := f.activeBotDocs(ctx, account)
		if err != nil {
			return true, err
		}
		writes := []write{
			f.create("fingerprints/"+b.Fingerprint, map[string]value{"account_id": str(account)}),
			{}, // b's own document, once b is complete
		}
		for _, d := range docs {
			if old := bot(d, account); SameName(old.Name, b.Name) {
				old.Active = false
				retired = append(retired, old)
				writes = append(writes, f.update(d, map[string]value{"active": boolean(false)}))
			}
		}
		if a.ActiveBots-len(retired) >= MaxActiveBots || a.ActiveBots < len(retired) {
			// A refusal stands only on reads that fit together: the
			// account read again, unchanged, means no bot of its was
			// filed or retired between the count and the listing (each
			// changes the account). Changed, the try is read again.
			now, err := f.get(ctx, "accounts/"+account)
			if err != nil {
				return true, err
			}
			if now == nil || now.UpdateTime != ad.UpdateTime {
				return false, errChanged
			}
			if a.ActiveBots < len(retired) {
				return true, fmt.Errorf("accounts: account %s has %d bots named %q active and active_bots %d", account, len(retired), b.Name, a.ActiveBots)
			}
			return true, ErrAtCap
		}
		b.Coach, b.PublishedAt, b.Active, b.Account = a.Coach, f.now().UTC().Truncate(time.Microsecond), true, account
		writes[1] = f.create("accounts/"+account+"/bots/"+b.Fingerprint, botFields(b))
		writes = append(writes, f.update(ad, map[string]value{"active_bots": integer(int64(a.ActiveBots + 1 - len(retired)))}))
		return false, f.commit(ctx, "publishing "+b.Fingerprint, writes...)
	})
	if err != nil {
		return Bot{}, nil, err
	}
	newestFirst(retired)
	return b, retired, nil
}

func (f *Firestore) Retire(ctx context.Context, account, fingerprint string) (Bot, Account, error) {
	if account == "" || strings.Contains(account, "/") {
		return Bot{}, Account{}, fmt.Errorf("accounts: bad account %q", account)
	}
	if checkFingerprint(fingerprint) != nil {
		return Bot{}, Account{}, ErrNotFound
	}
	var b Bot
	var a Account
	err := f.race(ctx, func() (bool, error) {
		// The account's own document for the fingerprint: another
		// account's bot is not there, as one never published is not.
		bd, err := f.get(ctx, "accounts/"+account+"/bots/"+fingerprint)
		if err != nil {
			return true, err
		}
		if bd == nil {
			return true, ErrNotFound
		}
		var ad *doc
		if a, ad, err = f.account(ctx, account); err != nil {
			return true, err
		}
		if b = bot(bd, account); !b.Active {
			return true, nil // retired already, or by an earlier try's commit
		}
		if a.ActiveBots < 1 {
			// The account, read after the bot, counts none active. Another
			// retire of this bot may have landed between the two reads, so
			// the bot is read again: only one still as it was first read
			// is a count gone wrong, which a retire must not make worse.
			now, err := f.get(ctx, "accounts/"+account+"/bots/"+fingerprint)
			if err != nil {
				return true, err
			}
			if now == nil || now.UpdateTime != bd.UpdateTime {
				return false, errChanged
			}
			return true, fmt.Errorf("accounts: account %s has bot %s active and active_bots %d", account, fingerprint, a.ActiveBots)
		}
		b.Active = false
		a.ActiveBots--
		return false, f.commit(ctx, "retiring "+fingerprint,
			f.update(bd, map[string]value{"active": boolean(false)}),
			f.update(ad, map[string]value{"active_bots": integer(int64(a.ActiveBots))}),
		)
	})
	if err != nil {
		return Bot{}, Account{}, err
	}
	return b, a, nil
}

// maxWrites is the most writes one Firestore commit takes.
const maxWrites = 500

func (f *Firestore) Rename(ctx context.Context, id, coach string) (Account, error) {
	key, err := signupName(coach)
	if err != nil {
		return Account{}, err
	}
	if id == "" || strings.Contains(id, "/") {
		return Account{}, fmt.Errorf("accounts: %w: %q", ErrAccountNotFound, id)
	}
	var a Account
	err = f.race(ctx, func() (bool, error) {
		var ad *doc
		var err error
		if a, ad, err = f.account(ctx, id); err != nil {
			return true, err
		}
		if a.Provider == "team" {
			return true, ErrTeamName
		}
		taken, err := f.get(ctx, "coach_names/"+key)
		if err != nil {
			return true, err
		}
		if taken != nil && taken.str("account_id") != id {
			return true, &NameError{"taken"}
		}
		// Every bot of the account's, each written on the version read:
		// a bot published or retired meanwhile changes the account too,
		// so this commit fails and the next try reads it.
		docs, err := f.botDocs(ctx, id)
		if err != nil {
			return true, err
		}
		writes := []write{f.update(ad, map[string]value{"coach_name": str(coach)})}
		if taken == nil {
			writes = append(writes, f.create("coach_names/"+key, map[string]value{"account_id": str(id)}))
		}
		if old, err := Normalize(a.Coach); err == nil && old != key {
			od, err := f.get(ctx, "coach_names/"+old)
			if err != nil {
				return true, err
			}
			if od != nil && od.str("account_id") == id {
				writes = append(writes, write{Delete: od.Name, Current: &precondition{UpdateTime: od.UpdateTime}})
			}
		}
		for _, d := range docs {
			writes = append(writes, f.update(d, map[string]value{"coach_name": str(coach)}))
		}
		if len(writes) > maxWrites {
			return true, fmt.Errorf("accounts: account %s has %d bots, too many to rename in one write", id, len(docs))
		}
		a.Coach = coach
		return false, f.commit(ctx, "renaming account "+id, writes...)
	})
	if err != nil {
		return Account{}, err
	}
	return a, nil
}

func botFields(b Bot) map[string]value {
	return map[string]value{
		"name": str(b.Name), "version": str(b.Version), "coach_name": str(b.Coach), "shared_at": timestamp(b.PublishedAt),
		"active": boolean(b.Active), "share": str(b.Upload), "wasm_bytes": integer(b.WasmBytes), "data_bytes": integer(b.DataBytes),
		"sdk_version": str(b.SDK), "memory_peak": integer(b.MemoryPeak),
	}
}

// bot is the bot in document d, published by account.
func bot(d *doc, account string) Bot {
	return Bot{
		Fingerprint: d.Name[strings.LastIndex(d.Name, "/")+1:], Name: d.str("name"), Version: d.str("version"),
		Coach: d.str("coach_name"), PublishedAt: d.time("shared_at"), WasmBytes: d.int("wasm_bytes"),
		DataBytes: d.int("data_bytes"), MemoryPeak: d.int("memory_peak"), Active: d.bool("active"), SDK: d.str("sdk_version"), Upload: d.str("share"), Account: account,
	}
}

func (f *Firestore) Bot(ctx context.Context, fingerprint string) (Bot, error) {
	d, account, err := f.botDoc(ctx, fingerprint)
	if err != nil {
		return Bot{}, err
	}
	return bot(d, account), nil
}

// botDoc is the document of the bot published under fingerprint, and the
// account that published it, or ErrNotFound.
func (f *Firestore) botDoc(ctx context.Context, fingerprint string) (*doc, string, error) {
	if checkFingerprint(fingerprint) != nil {
		return nil, "", ErrNotFound
	}
	fp, err := f.get(ctx, "fingerprints/"+fingerprint)
	if err != nil {
		return nil, "", err
	}
	if fp == nil {
		return nil, "", ErrNotFound
	}
	account := fp.str("account_id")
	d, err := f.get(ctx, "accounts/"+account+"/bots/"+fingerprint)
	if err != nil {
		return nil, "", err
	}
	if d == nil {
		return nil, "", fmt.Errorf("accounts: fingerprint %s names account %s, which has no such bot", fingerprint, account)
	}
	return d, account, nil
}

func (f *Firestore) SetMemoryPeak(ctx context.Context, fingerprint string, peak int64) (Bot, error) {
	if peak <= 0 {
		return Bot{}, errBadPeak
	}
	var b Bot
	err := f.race(ctx, func() (bool, error) {
		d, account, err := f.botDoc(ctx, fingerprint)
		if err != nil {
			return true, err
		}
		if b = bot(d, account); b.MemoryPeak != 0 {
			return true, nil // measured already, or by an earlier try's commit
		}
		b.MemoryPeak = peak
		return false, f.commit(ctx, "filing the memory peak of "+fingerprint,
			f.update(d, map[string]value{"memory_peak": integer(peak)}))
	})
	if err != nil {
		return Bot{}, err
	}
	return b, nil
}

// Pool reads the active bots with a collection-group query on bots
// (active == true), which needs that field indexed for collection-group
// queries; it sorts them itself, so it needs no composite index.
func (f *Firestore) Pool(ctx context.Context) ([]Bot, error) {
	docs, err := f.query(ctx, "reading the pool", "", map[string]any{
		"from":  []any{map[string]any{"collectionId": "bots", "allDescendants": true}},
		"where": where("active", "EQUAL", boolean(true)),
	})
	if err != nil {
		return nil, err
	}
	var bots []Bot
	for _, d := range docs {
		// .../documents/accounts/{id}/bots/{fp}
		parts := strings.Split(d.Name, "/")
		if len(parts) < 4 || parts[len(parts)-4] != "accounts" {
			continue
		}
		bots = append(bots, bot(d, parts[len(parts)-3]))
	}
	newestFirst(bots)
	return bots, nil
}

func (f *Firestore) Bots(ctx context.Context, account string) ([]Bot, error) {
	return listed(account, func() ([]*doc, error) { return f.botDocs(ctx, account) })
}

func (f *Firestore) ActiveBots(ctx context.Context, account string) ([]Bot, error) {
	return listed(account, func() ([]*doc, error) { return f.activeBotDocs(ctx, account) })
}

// listed is the account's bots that read reads, newest first.
func listed(account string, read func() ([]*doc, error)) ([]Bot, error) {
	if account == "" || strings.Contains(account, "/") {
		return nil, fmt.Errorf("accounts: bad account %q", account)
	}
	docs, err := read()
	if err != nil {
		return nil, err
	}
	bots := make([]Bot, 0, len(docs))
	for _, d := range docs {
		bots = append(bots, bot(d, account))
	}
	newestFirst(bots)
	return bots, nil
}

// activeBotDocs is the account's active bots' documents, with their versions.
// The retired ones, which only grow in number, aren't read. The query is on
// one field of one collection, so it needs no index of its own.
func (f *Firestore) activeBotDocs(ctx context.Context, account string) ([]*doc, error) {
	return f.query(ctx, "listing an account's active bots", "/accounts/"+url.PathEscape(account), map[string]any{
		"from":  []any{map[string]any{"collectionId": "bots"}},
		"where": where("active", "EQUAL", boolean(true)),
	})
}

// botDocs is every one of the account's bot documents, with its version.
func (f *Firestore) botDocs(ctx context.Context, account string) ([]*doc, error) {
	var docs []*doc
	token := ""
	for {
		var page struct {
			Documents     []*doc `json:"documents"`
			NextPageToken string `json:"nextPageToken"`
		}
		u := f.docs + "/accounts/" + url.PathEscape(account) + "/bots?pageSize=300"
		if token != "" {
			u += "&pageToken=" + url.QueryEscape(token)
		}
		if err := f.retried(ctx, func() error {
			page.Documents, page.NextPageToken = nil, ""
			return f.do(ctx, "listing an account's bots", http.MethodGet, u, nil, &page)
		}); err != nil {
			return nil, err
		}
		docs = append(docs, page.Documents...)
		if token = page.NextPageToken; token == "" {
			return docs, nil
		}
	}
}

// session runs op on a txn of the records it may change: the account's
// open session, and the session id names (the open session's if id is
// ""), read; then commits what op changed, all together, each on the
// version it read (race reads again after a lost race).
func (f *Firestore) session(ctx context.Context, account, id string, op func(t *sessionTxn) error) error {
	if account == "" || strings.Contains(account, "/") {
		return fmt.Errorf("accounts: bad account %q", account)
	}
	return f.race(ctx, func() (bool, error) {
		_, ad, err := f.account(ctx, account)
		if err != nil {
			return true, err
		}
		t := &sessionTxn{now: f.now(), account: account, open: ad.str("open_session"), cooldown: ad.time("cooldown_until")}
		sid := id
		if sid == "" {
			sid = t.open
		}
		var sd *doc
		read := func(id string) (*doc, *Session, error) {
			d, err := f.get(ctx, "sessions/"+id)
			if err != nil || d == nil {
				return nil, nil, err
			}
			s, err := sessionOf(d)
			return d, &s, err
		}
		t.filed = func(id string) (*Session, error) {
			_, s, err := read(id)
			return s, err
		}
		if sid != "" {
			if sd, t.session, err = read(sid); err != nil {
				return true, err
			}
		}
		if err := op(t); err != nil {
			return true, err
		}
		var writes []write
		if t.created != nil {
			fields, err := sessionFields(*t.created)
			if err != nil {
				return true, err
			}
			writes = append(writes, f.create("sessions/"+t.created.ID, fields))
		}
		if t.sessionSet {
			fields, err := sessionFields(*t.session)
			if err != nil {
				return true, err
			}
			writes = append(writes, f.update(sd, fields))
		}
		// The account is one write: its open session and its cooldown on
		// the version read.
		acct := map[string]value{}
		if t.openSet {
			acct["open_session"] = str(t.open)
		}
		if t.cooldownSet {
			acct["cooldown_until"] = timestamp(t.cooldown)
		}
		if len(acct) > 0 {
			writes = append(writes, f.update(ad, acct))
		}
		if len(writes) == 0 {
			if len(t.added) > 0 || len(t.rests) > 0 {
				return true, errors.New("accounts: stats to add or rests to file with no session change")
			}
			return true, nil
		}
		// The stats are added to only beside a session or account write
		// on its read version (see sessionTxn.added): a try whose answer
		// was lost reads that change made next time and adds nothing.
		for fp, st := range t.added {
			if checkFingerprint(fp) != nil {
				return true, fmt.Errorf("accounts: bad fingerprint %q", fp)
			}
			writes = append(writes, f.increment("bot_stats/"+fp, statsFields(*st)))
		}
		for _, r := range t.rests {
			writes = append(writes, f.create("bot_rests/"+r.id(), restFields(r)))
		}
		return false, f.commit(ctx, "changing a league session", writes...)
	})
}

func sessionFields(s Session) (map[string]value, error) {
	raw, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	return map[string]value{
		"account": str(s.Account), "challenger": str(s.Challenger), "state": str(s.State),
		"expires_at": timestamp(s.ExpiresAt), "record": str(string(raw)),
	}, nil
}

func sessionOf(d *doc) (Session, error) {
	var s Session
	if err := json.Unmarshal([]byte(d.str("record")), &s); err != nil {
		return Session{}, fmt.Errorf("accounts: %s: %w", d.Name, err)
	}
	return s, nil
}

func statsFields(st Stats) map[string]value {
	return map[string]value{
		"rows": integer(int64(st.Rows)), "sum": double(st.Sum), "sumsq": double(st.SumSq),
		"challenger_rows": integer(int64(st.ChallengerRows)), "issued": integer(int64(st.Issued)), "missing": integer(int64(st.Missing)),
	}
}

// statsOf is the stats in d (nil: none yet).
func statsOf(d *doc) Stats {
	if d == nil {
		return Stats{}
	}
	return Stats{Rows: int(d.int("rows")), Sum: d.double("sum"), SumSq: d.double("sumsq"),
		ChallengerRows: int(d.int("challenger_rows")), Issued: int(d.int("issued")), Missing: int(d.int("missing"))}
}

func (f *Firestore) IssueSession(ctx context.Context, s Session) (Session, error) {
	if err := checkSessionID(s.ID); err != nil {
		return Session{}, fmt.Errorf("accounts: bad session id %q", s.ID)
	}
	var got Session
	var refused error
	err := f.session(ctx, s.Account, "", func(t *sessionTxn) error {
		got, refused = t.issue(s)
		return nil
	})
	if err == nil {
		err = refused
	}
	return got, err
}

func (f *Firestore) Session(ctx context.Context, id string) (Session, error) {
	if checkSessionID(id) != nil {
		return Session{}, ErrNoSession
	}
	d, err := f.get(ctx, "sessions/"+id)
	if err != nil {
		return Session{}, err
	}
	if d == nil {
		return Session{}, ErrNoSession
	}
	return sessionOf(d)
}

func (f *Firestore) CurrentSession(ctx context.Context, account string) (Session, error) {
	var s Session
	found := false
	err := f.session(ctx, account, "", func(t *sessionTxn) (err error) {
		var ok bool
		s, ok, err = t.current()
		found = ok
		return err
	})
	if err == nil && !found {
		return Session{}, ErrNoSession
	}
	return s, err
}

func (f *Firestore) ReturnTable(ctx context.Context, account, id string, n int, r Return) (Outcome, error) {
	if checkSessionID(id) != nil {
		return 0, ErrNoSession
	}
	var o Outcome
	err := f.session(ctx, account, id, func(t *sessionTxn) (err error) {
		o, err = t.returnTable(n, r)
		return err
	})
	return o, err
}

func (f *Firestore) AbandonSession(ctx context.Context, account, id string) (Abandoned, error) {
	if checkSessionID(id) != nil {
		return Abandoned{}, ErrNoSession
	}
	var k Abandoned
	err := f.session(ctx, account, id, func(t *sessionTxn) (err error) {
		k, err = t.abandon()
		return err
	})
	return k, err
}

func restFields(r Rest) map[string]value {
	return map[string]value{
		"bot": str(r.Bot), "reporter": str(r.Reporter), "session": str(r.Session),
		"table": integer(int64(r.Table)), "chair": integer(int64(r.Chair)), "kind": str(r.Kind), "hand": integer(int64(r.Hand)),
		"at": timestamp(r.At), "until": timestamp(r.Until),
	}
}

func restOf(d *doc) Rest {
	return Rest{Bot: d.str("bot"), Reporter: d.str("reporter"), Session: d.str("session"),
		Table: int(d.int("table")), Chair: int(d.int("chair")), Kind: d.str("kind"), Hand: int(d.int("hand")),
		At: d.time("at"), Until: d.time("until"), Lifted: d.time("lifted_at")}
}

// Rests queries bot_rests on until alone, which needs no index of its own.
func (f *Firestore) Rests(ctx context.Context, after time.Time) ([]Rest, error) {
	docs, err := f.query(ctx, "reading the bots' rests", "", map[string]any{
		"from":  []any{map[string]any{"collectionId": "bot_rests"}},
		"where": where("until", "GREATER_THAN", timestamp(after)),
	})
	if err != nil {
		return nil, err
	}
	var out []Rest
	for _, d := range docs {
		out = append(out, restOf(d))
	}
	oldestFirst(out)
	return out, nil
}

func (f *Firestore) LiftRests(ctx context.Context, match func(Rest) bool) ([]Rest, error) {
	now := f.now().UTC().Truncate(time.Microsecond)
	rests, err := f.Rests(ctx, now)
	if err != nil {
		return nil, err
	}
	var out []Rest
	for _, r := range rests {
		if !r.InForce(now) || !match(r) {
			continue
		}
		err := f.race(ctx, func() (bool, error) {
			d, err := f.get(ctx, "bot_rests/"+r.id())
			if err != nil {
				return true, err
			}
			if d == nil {
				return true, fmt.Errorf("accounts: rest %s is gone", r.id())
			}
			if r = restOf(d); !r.Lifted.IsZero() {
				return true, nil // by a try whose answer was lost
			}
			r.Lifted = now
			return false, f.commit(ctx, "lifting a bot's rest", f.update(d, map[string]value{"lifted_at": timestamp(now)}))
		})
		if err != nil {
			return out, err
		}
		out = append(out, r)
	}
	return out, nil
}

func (f *Firestore) BotStats(ctx context.Context, fingerprint string) (Stats, error) {
	if checkFingerprint(fingerprint) != nil {
		return Stats{}, nil
	}
	d, err := f.get(ctx, "bot_stats/"+fingerprint)
	if err != nil {
		return Stats{}, err
	}
	return statsOf(d), nil
}
