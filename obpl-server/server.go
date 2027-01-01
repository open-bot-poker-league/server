// Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
// Licensed under the GNU AGPL, version 3, with additional terms:
// see the server's LICENSE and ADDITIONAL-TERMS.md.

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/open-bot-poker-league/botpoker/internal/botlabel"
	"github.com/open-bot-poker-league/botpoker/internal/fingerprint"
	"github.com/open-bot-poker-league/botpoker/internal/limits"
	"github.com/open-bot-poker-league/botpoker/internal/version"
	"github.com/open-bot-poker-league/botpoker/internal/wasmshape"
	sdkpkg "github.com/open-bot-poker-league/botpoker/sdk"
	"github.com/open-bot-poker-league/botpoker/server/accounts"
	"github.com/open-bot-poker-league/botpoker/server/boards"
	"github.com/open-bot-poker-league/botpoker/server/loginweb"
	"github.com/open-bot-poker-league/botpoker/server/serverlog"
	"github.com/open-bot-poker-league/botpoker/server/site"
	"github.com/open-bot-poker-league/botpoker/server/store"
)

// Body limits. An upload's data.tar carries, beside its files' bytes, a
// header and padding per entry: limits.TarSlack covers that. Meta is a
// small JSON document.
const (
	metaBytes   = 64 << 10
	uploadBytes = metaBytes + limits.WasmBytes + limits.DataBytes + limits.TarSlack + 1<<20
)

// server answers the obpl API from its stores: the bots' files, the
// league tables returned and feedback in store; the coaches' accounts, and which bot is whose, in
// accounts.
type server struct {
	store    store.Store
	accounts accounts.Store
	now      func() time.Time
	// beginner reads the list of the pool's Starter Bots, one
	// fingerprint per line (nil for none); beginnerFrom names where it
	// is, for the log.
	beginner     func(context.Context) ([]byte, error)
	beginnerFrom string
	// site serves the web pages at every path the
	// API does not use (nil for none).
	site       *site.Site
	boardCache *boards.Cache
	// feedbackLimit counts each sender's feedback messages, nameLimit
	// their coach-name checks (setLimits).
	feedbackLimit, nameLimit *rateLimit
	// origin is where coaches complete a sign-in in the browser
	// ("https://openbotpokerleague.org"); "" for a server that signs no
	// one in, which has no sign-in routes. web serves those pages (nil:
	// none, as in tests that complete codes through the store).
	origin string
	web    *loginweb.Web
	// current and minimum are the botpoker versions the server calls
	// current ("": sdk.Version) and the oldest it takes publishes and
	// league tables from ("": none); see setVersions.
	current, minimum string
	// proxied: the server runs behind Cloud Run's front end, which names
	// the sender in X-Forwarded-For (address).
	proxied bool
	// inviteOnly: a new account needs an invite (setSignup).
	inviteOnly bool
	// allowed is who the server answers; nil for everybody (setAllowed).
	allowed []netip.Prefix
	// sessionTables and sessionHands are a league session's size; 0 for
	// limits' (setSessions).
	sessionTables, sessionHands int
	// log writes the lines about requests (nil: serverlog's default, which
	// main sets; tests set their own).
	log *serverlog.Logger
}

// open is a server keeping its stores in dir (its accounts in
// accounts.json there), its starter list in the file beginner ("" for
// none).
func open(dir, beginner string) (*server, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	disk, err := store.NewDisk(dir)
	if err != nil {
		return nil, err
	}
	acc, err := accounts.NewFile(filepath.Join(dir, "accounts.json"))
	if err != nil {
		return nil, err
	}
	s := &server{store: disk, accounts: acc, now: time.Now, boardCache: new(boards.Cache), beginnerFrom: beginner}
	acc.SetClock(s.clock)
	s.setLimits()
	if beginner != "" {
		s.beginner = func(context.Context) ([]byte, error) {
			raw, err := os.ReadFile(beginner)
			if errors.Is(err, fs.ErrNotExist) {
				return nil, nil
			}
			return raw, err
		}
	}
	return s, nil
}

// openCloud is a server keeping its files and its starter list in a
// Cloud Storage bucket, and its accounts in project's Firestore database.
func openCloud(ctx context.Context, bucket, project string) (*server, error) {
	g, err := store.NewGCS(ctx, bucket)
	if err != nil {
		return nil, err
	}
	acc, err := accounts.NewFirestore(ctx, project)
	if err != nil {
		return nil, err
	}
	s := &server{store: g, accounts: acc, now: time.Now, boardCache: new(boards.Cache), beginner: g.Beginner, beginnerFrom: "gs://" + bucket + "/config/beginner.txt"}
	acc.SetClock(s.clock)
	s.setLimits()
	return s, nil
}

// setLimits gives s its rate limits, on its clock.
func (s *server) setLimits() {
	s.feedbackLimit = newFeedbackLimit(s.clock)
	s.nameLimit = newNameLimit(s.clock)
}

// clock is s.now, read at each call: tests set s.now after open.
func (s *server) clock() time.Time { return s.now() }

// setVersions sets the botpoker version s calls current ("": sdk.Version)
// and the oldest it takes publishes and league tables from ("": none, so it
// refuses no botpoker). Each must be a version (major.minor.patch), and
// minimum no newer than current. A minimum is only ever set on purpose:
// raising it stops every older botpoker publishing bots and playing league sessions.
func (s *server) setVersions(current, minimum string) error {
	if current == "" {
		current = sdkpkg.Version
	}
	if _, ok := version.Parse(current); !ok {
		return fmt.Errorf("botpoker version %q is not major.minor.patch", current)
	}
	if minimum != "" {
		if _, ok := version.Parse(minimum); !ok {
			return fmt.Errorf("botpoker version %q is not major.minor.patch", minimum)
		}
		if version.Older(current, minimum) {
			return fmt.Errorf("the minimum botpoker version, %s, is newer than the current one, %s", minimum, current)
		}
	}
	s.current, s.minimum = current, minimum
	return nil
}

// versions are the botpoker version s calls current, and the oldest it
// takes publishes and league tables from ("" for none).
func (s *server) versions() (current, minimum string) {
	if s.current == "" {
		return sdkpkg.Version, s.minimum
	}
	return s.current, s.minimum
}

// tooOld refuses r, with 426 and how to update, if s has a minimum and r
// comes from a botpoker older than it (its User-Agent says which). A
// request that names no botpoker version is let through: the check is
// there to tell a coach to update, not to keep anyone out.
func (s *server) tooOld(r *http.Request) error {
	v, ok := strings.CutPrefix(r.Header.Get("User-Agent"), "botpoker/")
	_, minimum := s.versions()
	if !ok || !version.Older(v, minimum) { // nothing is older than no minimum ("")
		return nil
	}
	return refuse(http.StatusUpgradeRequired, "botpoker %s is older than %s, the oldest botpoker this server takes publishes and league tables from; to update, %s",
		v, minimum, version.Steps)
}

func (s *server) routes() http.Handler {
	return s.keptOnHTTPS(serverlog.Into(s.log, s.onlyAllowed(s.stamped(s.mux()))))
}

// keptOnHTTPS is h with every answer telling the browser to come back only by
// https, for a day, when the server's own address (origin) is https.
func (s *server) keptOnHTTPS(h http.Handler) http.Handler {
	if !strings.HasPrefix(s.origin, "https://") {
		return h
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Strict-Transport-Security", "max-age=86400")
		h.ServeHTTP(w, r)
	})
}

// stamped is h with the botpoker versions in the headers of every answer
// under /v1/: the current one, and the minimum if s has one.
func (s *server) stamped(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1/") {
			current, minimum := s.versions()
			w.Header().Set(version.HeaderCurrent, current)
			if minimum != "" {
				w.Header().Set(version.HeaderMinimum, minimum)
			}
		}
		h.ServeHTTP(w, r)
	})
}

func (s *server) mux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/bots", s.publish)
	mux.HandleFunc("GET /v1/pool", s.pool)
	mux.HandleFunc("GET /v1/boards", s.boardAPI)
	mux.HandleFunc("GET /v1/bots/{fp}/wasm", s.download(s.store.Wasm, "application/wasm"))
	mux.HandleFunc("GET /v1/bots/{fp}/data.tar", s.download(s.store.Data, "application/x-tar"))
	mux.HandleFunc("GET /files/{name}", s.file)
	mux.HandleFunc("GET /v1/me", s.me)
	mux.HandleFunc("GET /v1/my/bots", s.myBots)
	mux.HandleFunc("POST /v1/my/bots/{fp}/retire", s.retire)
	mux.HandleFunc("DELETE /v1/tokens/current", s.logout)
	if s.web != nil {
		s.web.Register(mux)
	}
	if s.origin != "" {
		mux.HandleFunc("POST /v1/login", s.startLogin)
		mux.HandleFunc("GET /v1/login/{code}", s.pollLogin)
		mux.HandleFunc("GET /v1/coach-names/{name}", s.coachName)
	}
	mux.HandleFunc("POST /v1/sessions", s.issue)
	mux.HandleFunc("GET /v1/sessions/current", s.currentSession)
	mux.HandleFunc("GET /v1/sessions/{id}", s.ownSession)
	mux.HandleFunc("POST /v1/sessions/{id}/tables/{n}", s.returnTable)
	mux.HandleFunc("POST /v1/sessions/{id}/abandon", s.abandon)
	mux.HandleFunc("POST /v1/feedback", s.feedback)
	if s.site != nil {
		mux.HandleFunc("GET /boards/{$}", s.boardPage)
		mux.HandleFunc("GET /coaches/{id}", s.coachPage)
		mux.HandleFunc("GET /sessions", s.forCoach(s.mySessions))
		mux.HandleFunc("GET /sessions/{id}", s.pageFor(s.sessionPage, true))
		mux.HandleFunc("GET /bots", s.forCoach(s.myBotsPage))
		mux.HandleFunc("GET /bots/{fp}", s.forCoach(s.botPage))
		mux.HandleFunc("GET "+site.FeedbackPath, s.feedbackPage)
		mux.HandleFunc("POST "+site.FeedbackPath, s.feedbackForm)
		mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
			s.site.ServeWithHeader(w, r, s.pageHeader)
		})
	}
	return mux
}

// refusal is an answer other than success: an HTTP status and one
// sentence a coach can act on; login marks one that signing in answers.
type refusal struct {
	status int
	msg    string
	// reason is what the log says of it: a constant from the code (refuse's
	// format), never msg, which can quote the request.
	reason string
	// cause, if set, is a failure behind the refusal (a store that didn't
	// answer, say): logged at ERROR in place of the refusal.
	cause error
	login bool
	// mark names the one key, set to true beside the error, that tells a
	// refusal from others of its status ("retired", "pool", "returned",
	// "other_bot", "no_session", "none_open", "not_yours", "bad_table", "too_late"):
	// botpoker tells them apart by it, never by the text.
	mark string
}

func (r *refusal) Error() string { return r.msg }

func refuse(status int, format string, a ...any) error {
	return &refusal{status: status, msg: fmt.Sprintf(format, a...), reason: format}
}

// refuseMarked is refuse with the refusal's mark (see refusal).
func refuseMarked(status int, mark, format string, a ...any) error {
	return &refusal{status: status, msg: fmt.Sprintf(format, a...), reason: format, mark: mark}
}

// logRefusal logs ref: its cause at ERROR if it has one, else the
// refusal, by its reason (its status's name if it has none).
func logRefusal(r *http.Request, ref *refusal) {
	switch {
	case ref.cause != nil:
		serverlog.Failed(r, ref.cause)
	case ref.reason != "":
		serverlog.Refused(r, ref.status, ref.reason)
	default:
		serverlog.Refused(r, ref.status, http.StatusText(ref.status))
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		serverlog.Problem(slog.LevelWarn, "writing an answer", err)
	}
}

// fail answers err, and logs it: a refusal as it says, a body over its
// limit as 413, anything else as 500 (its text logged, not shown).
func fail(w http.ResponseWriter, r *http.Request, err error) {
	var ref *refusal
	var big *http.MaxBytesError
	switch {
	case errors.As(err, &ref):
		logRefusal(r, ref)
	case errors.As(err, &big):
		serverlog.Refused(r, http.StatusRequestEntityTooLarge, "the request is over its limit", serverlog.Bytes(big.Limit))
	default:
		serverlog.Failed(r, err)
	}
	switch {
	case errors.As(err, &ref) && ref.login:
		writeJSON(w, ref.status, map[string]any{"error": ref.msg, "login": true})
	case errors.As(err, &ref) && ref.mark != "":
		writeJSON(w, ref.status, map[string]any{"error": ref.msg, ref.mark: true})
	case errors.As(err, &ref):
		writeJSON(w, ref.status, map[string]string{"error": ref.msg})
	case errors.As(err, &big):
		writeJSON(w, http.StatusRequestEntityTooLarge,
			map[string]string{"error": fmt.Sprintf("the request is over %d bytes", big.Limit)})
	default:
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "the server failed; try again later"})
	}
}

// decodeOne reads exactly one JSON value from r into v, with no field v
// doesn't have; anything after it but white space is an error.
func decodeOne(r io.Reader, v any) error {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	return one(dec, v)
}

// one decodes exactly one JSON value from dec into v; anything after it
// but white space is an error.
func one(dec *json.Decoder, v any) error {
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		if err == nil {
			err = errors.New("more follows the first JSON value")
		}
		return err
	}
	return nil
}

// meta is the upload's description of the bot it carries. Coach is what
// a botpoker from before sign-in sent; the coach is the account's now, and
// Coach is ignored.
type meta struct {
	Name        string `json:"name"`
	Version     string `json:"version"`
	Coach       string `json:"coach"`
	Fingerprint string `json:"fingerprint"`
	// MemoryPeak is the most wasm memory botpoker saw the bot hold; 0 or
	// absent if it wasn't measured, as from a botpoker older than the field.
	MemoryPeak int64 `json:"memory_peak"`
}

// upload is a bot arriving: its meta, and its two files streamed into a
// store upload as they come in, fingerprinted on the way.
type upload struct {
	dest       store.Upload
	meta       meta
	onMeta     func(meta) error // when set, called once the meta part is read
	haveMeta   bool
	haveWasm   bool
	haveData   bool
	wasmSHA256 string
	wasmBytes  int64
	files      []fingerprint.File // the data.tar's, as TarFiles read them
}

// publish files an uploaded bot for the signed-in coach: POST /v1/bots,
// multipart with parts meta (JSON), wasm and data.tar (optional; none is a
// bot without data), in any order. The coach's active bots of the bot's
// name are retired as it is filed, in the same write, and the answer
// lists them (retired_bots). A coach at the cap is refused once the meta
// part is read, unless the bot replaces one of its name; a bot published
// already, before its files are kept.
func (s *server) publish(w http.ResponseWriter, r *http.Request) {
	if err := s.tooOld(r); err != nil {
		fail(w, r, err)
		return
	}
	acc, err := s.signedIn(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	u := &upload{}
	if acc.ActiveBots >= accounts.MaxActiveBots {
		u.onMeta = func(m meta) error { return s.replaces(r.Context(), acc.ID, m.Name) }
	}
	r.Body = http.MaxBytesReader(w, r.Body, uploadBytes)
	sh, err := s.store.NewUpload(r.Context())
	if err != nil {
		fail(w, r, err)
		return
	}
	defer sh.Drop()
	u.dest = sh
	b, err := s.receive(r, u)
	if err == nil {
		if old, berr := s.accounts.Bot(r.Context(), b.Fingerprint); berr == nil {
			err = &accounts.ExistsError{Existing: old}
		} else if !errors.Is(berr, accounts.ErrNotFound) {
			err = berr
		}
	}
	if err == nil {
		err = sh.Keep(r.Context())
	}
	var retired []accounts.Bot
	if err == nil {
		b.Upload, b.SDK = sh.ID(), sdk(r)
		b, retired, err = s.accounts.Publish(r.Context(), acc.ID, b)
		var exists *accounts.ExistsError
		if errors.As(err, &exists) || errors.Is(err, accounts.ErrAtCap) {
			// Certainly no bot's: its files go. Any other failure may
			// have filed it, so they stay.
			sh.Lost()
		}
	}
	var exists *accounts.ExistsError
	switch {
	case errors.As(err, &exists):
		serverlog.Refused(r, http.StatusConflict, "published already", serverlog.Account(acc.ID), serverlog.Fingerprint(exists.Existing.Fingerprint))
		writeJSON(w, http.StatusConflict, publishedAlready(exists.Existing))
	case errors.Is(err, accounts.ErrAtCap):
		fail(w, r, atCap())
	case err != nil:
		fail(w, r, err)
	default:
		serverlog.Event(r, serverlog.Publish, serverlog.Account(acc.ID), serverlog.Fingerprint(b.Fingerprint), serverlog.Bytes(b.WasmBytes+b.DataBytes))
		ans := published{entry: poolBot(b)}
		for _, old := range retired {
			ans.RetiredBots = append(ans.RetiredBots, poolBot(old))
		}
		writeJSON(w, http.StatusCreated, ans)
	}
}

// published is the answer to a bot filed: its entry, and the coach's bots
// of its name it retired, if any.
type published struct {
	entry
	RetiredBots []entry `json:"retired_bots,omitempty"`
}

// replaces refuses a bot named name from an account that was at the cap
// when it signed in, if the account's active bots, listed now, are still at
// the cap and none of them has that name, which the new one would replace.
// It decides on the listing alone (one read), so a bot retired
// since the sign-in's count makes room here rather than a false refusal.
// The store decides for good as it files the bot; this spares reading the
// rest of an upload it would refuse.
func (s *server) replaces(ctx context.Context, account, name string) error {
	bots, err := s.accounts.ActiveBots(ctx, account)
	if err != nil {
		return err
	}
	if len(bots) < accounts.MaxActiveBots || slices.ContainsFunc(bots, func(b accounts.Bot) bool { return accounts.SameName(b.Name, name) }) {
		return nil
	}
	return atCap()
}

// publishedAlready is the 409 answer to a publish of a bot that is published
// already, as old: the entry it has, and, if it has been retired since,
// retired: true and words that say so (the pool does not list it, and it
// can't come back).
func publishedAlready(old accounts.Bot) map[string]any {
	as := fmt.Sprintf("%s %s (%s)", old.Name, old.Version, fingerprint.Short(old.Fingerprint))
	if !old.Active {
		return map[string]any{
			"error":    "this bot was published before, as " + as + ", and has been retired: a retired bot can't be published again",
			"existing": poolBot(old),
			"retired":  true,
		}
	}
	return map[string]any{"error": "this bot is published already, as " + as, "existing": poolBot(old)}
}

// atCap refuses a bot from a coach with accounts.MaxActiveBots bots
// active, and says how to make room.
func atCap() error {
	return refuse(http.StatusForbidden, "you have %d bots in the pool, the most a coach can have; to make room, retire one with `botpoker retire`, or publish a new version of one of them under its name, which replaces it", accounts.MaxActiveBots)
}

// sdk is the botpoker that sent r, as its User-Agent says: "botpoker/<version>",
// or "" for anything else.
func sdk(r *http.Request) string {
	ua := r.Header.Get("User-Agent")
	v, ok := strings.CutPrefix(ua, "botpoker/")
	if !ok || v == "" || len(v) > 64 {
		return ""
	}
	for _, c := range v {
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || strings.ContainsRune(".-+_", c)) {
			return ""
		}
	}
	return ua
}

// receive reads the upload's parts into its store upload and checks the bot
// against the limits and its claimed fingerprint, giving back what it is.
func (s *server) receive(r *http.Request, u *upload) (accounts.Bot, error) {
	mr, err := r.MultipartReader()
	if err != nil {
		return accounts.Bot{}, refuse(http.StatusBadRequest, "send the bot as multipart/form-data with parts meta, wasm and data.tar")
	}
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return accounts.Bot{}, badBody(err)
		}
		if err := u.part(r.Context(), p); err != nil {
			return accounts.Bot{}, err
		}
	}
	if !u.haveMeta {
		return accounts.Bot{}, refuse(http.StatusBadRequest, "the upload has no meta part")
	}
	if !u.haveWasm {
		return accounts.Bot{}, refuse(http.StatusBadRequest, "the upload has no wasm part")
	}
	got, err := fingerprint.Files(u.wasmSHA256, u.wasmBytes, u.files)
	if err != nil {
		return accounts.Bot{}, fingerprintRefusal(err)
	}
	if got.Hex != u.meta.Fingerprint {
		return accounts.Bot{}, refuse(http.StatusBadRequest, "the meta's fingerprint %q is not the bot's: its wasm and data.tar give %s", u.meta.Fingerprint, got.Hex)
	}
	if peak := u.meta.MemoryPeak; peak != 0 {
		if err := limits.CheckMemoryPeak(peak, got.DataBytes); err != nil {
			return accounts.Bot{}, refuse(http.StatusBadRequest, "the meta's memory_peak: %v", err)
		}
	}
	return accounts.Bot{
		Fingerprint: got.Hex,
		Name:        u.meta.Name,
		Version:     u.meta.Version,
		WasmBytes:   got.WasmBytes,
		DataBytes:   got.DataBytes,
		MemoryPeak:  u.meta.MemoryPeak,
	}, nil
}

// fingerprintRefusal is the answer to a bot the fingerprint refuses: over
// a limit is 413, anything else 400.
func fingerprintRefusal(err error) error {
	if errors.Is(err, fingerprint.ErrTooBig) {
		return &refusal{status: http.StatusRequestEntityTooLarge, msg: err.Error(), reason: "the data is over a size limit"}
	}
	return &refusal{status: http.StatusBadRequest, msg: err.Error(), reason: "the data.tar is not one the fingerprint takes"}
}

// badBody is a read of the request body that failed: past its limit (the
// MaxBytesError passes through for a 413) or a malformed body.
func badBody(err error) error {
	var big *http.MaxBytesError
	if errors.As(err, &big) {
		return err
	}
	return refuse(http.StatusBadRequest, "the upload could not be read: %v", err)
}

// part takes one part of the upload. A part refused or broken is left
// unread: closing it would read the rest of it off the network to find
// the next part, and the answer is the same without it.
func (u *upload) part(ctx context.Context, p *multipart.Part) error {
	if err := u.take(ctx, p); err != nil {
		return err
	}
	return p.Close()
}

func (u *upload) take(ctx context.Context, p *multipart.Part) error {
	switch name := p.FormName(); name {
	case "meta":
		if u.haveMeta {
			return refuse(http.StatusBadRequest, "the upload has two meta parts")
		}
		raw, err := io.ReadAll(io.LimitReader(p, metaBytes+1))
		if err != nil {
			return badBody(err)
		}
		if len(raw) > metaBytes {
			return refuse(http.StatusRequestEntityTooLarge, "the meta part is over %d bytes", metaBytes)
		}
		if !utf8.Valid(raw) {
			// JSON decoding would turn the bytes into U+FFFD unseen.
			return refuse(http.StatusBadRequest, "the meta part is not valid UTF-8")
		}
		if err := decodeOne(bytes.NewReader(raw), &u.meta); err != nil {
			return refuse(http.StatusBadRequest, "the meta part is not one JSON object {name, version, fingerprint}: %v", err)
		}
		if !fingerprint.Valid(u.meta.Fingerprint) {
			return refuse(http.StatusBadRequest, "the meta's fingerprint %q is not 64 lowercase hex digits", u.meta.Fingerprint)
		}
		if err := botlabel.CheckName(u.meta.Name); err != nil {
			return refuse(http.StatusBadRequest, "%v", err)
		}
		if err := botlabel.CheckVersion(u.meta.Version); err != nil {
			return refuse(http.StatusBadRequest, "%v", err)
		}
		u.haveMeta = true
		if u.onMeta != nil {
			if err := u.onMeta(u.meta); err != nil {
				return err
			}
		}
	case "wasm":
		if u.haveWasm {
			return refuse(http.StatusBadRequest, "the upload has two wasm parts")
		}
		u.haveWasm = true
		h := sha256.New()
		var head prefix
		var shape shaped // its refusal stops the write there
		in := &body{r: io.LimitReader(p, limits.WasmBytes+1)}
		n, err := u.dest.Write(ctx, store.PartWasm, io.TeeReader(in, io.MultiWriter(h, &head, &shape)))
		if in.err != nil {
			return badBody(in.err)
		}
		if err != nil && shape.refused == nil {
			return err // the store's own failure
		}
		if string(head.b) != "\x00asm" {
			return refuse(http.StatusBadRequest, "the wasm part is not a WebAssembly module")
		}
		var over *wasmshape.OverLimit
		if serr := shape.Close(); errors.As(serr, &over) {
			return refuse(http.StatusRequestEntityTooLarge, "the wasm part: %v", serr)
		} else if serr != nil && n <= limits.WasmBytes { // one byte past the limit is cut short: the fingerprint refuses it
			return refuse(http.StatusBadRequest, "the wasm part: %v", serr)
		}
		// One past the limit is enough for the fingerprint to refuse it.
		u.wasmSHA256, u.wasmBytes = hex.EncodeToString(h.Sum(nil)), n
	case "data.tar":
		if u.haveData {
			return refuse(http.StatusBadRequest, "the upload has two data.tar parts")
		}
		u.haveData = true
		return u.data(ctx, p)
	default:
		return refuse(http.StatusBadRequest, "the upload has a part %q; its parts are meta, wasm and data.tar", name)
	}
	return nil
}

// data streams the data.tar part into the store upload while reading its files
// for the fingerprint. A data.tar the fingerprint refuses, or one with
// more than zeros after its end or more than limits.TarSlack beyond its
// files' bytes, stops the write there: the rest of the part is not
// stored (nor read: the part is left unread).
func (u *upload) data(ctx context.Context, p io.Reader) error {
	pr, pw := io.Pipe()
	type read struct {
		files []fingerprint.File
		err   error
	}
	done := make(chan read, 1)
	go func() {
		cr := &counted{r: pr}
		files, err := fingerprint.TarFiles(cr)
		if err == nil {
			err = padding(cr, files)
		}
		if err != nil {
			pr.CloseWithError(errRefused) // fails the write at once
		}
		done <- read{files, err}
	}()
	in := &body{r: io.LimitReader(p, limits.DataBytes+limits.TarSlack+1)}
	n, err := u.dest.Write(ctx, store.PartData, io.TeeReader(in, pw))
	pw.CloseWithError(err)
	tr := <-done
	switch {
	case in.err != nil:
		return badBody(in.err)
	case n > limits.DataBytes+limits.TarSlack:
		return refuse(http.StatusRequestEntityTooLarge, "the data is over %d GiB", limits.DataBytes>>30)
	case errors.Is(tr.err, errOverSlack):
		return &refusal{status: http.StatusRequestEntityTooLarge, msg: tr.err.Error(), reason: "data.tar: more than its slack beyond its files' bytes"}
	case tr.err != nil && (err == nil || errors.Is(err, errRefused)):
		return fingerprintRefusal(tr.err)
	case err != nil:
		return err // the store's own failure
	}
	u.files = tr.files
	return nil
}

// errRefused stops a data.tar's write into the store once the
// fingerprint has refused it.
var errRefused = errors.New("the data.tar is refused")

var (
	errNotZero   = errors.New("data.tar: bytes after its end that are not zeros")
	errOverSlack = fmt.Errorf("data.tar: more than %d MiB beyond its files' bytes", limits.TarSlack>>20)
)

// padding reads what follows a data.tar's end, from r: zeros only, with
// the whole tar within its files' bytes and limits.TarSlack. A download
// over that is refused, so the server files none.
func padding(r *counted, files []fingerprint.File) error {
	budget := int64(limits.TarSlack)
	for _, f := range files {
		budget += f.Size
	}
	buf := make([]byte, 32<<10)
	for {
		n, err := r.Read(buf)
		for _, c := range buf[:n] {
			if c != 0 {
				return errNotZero
			}
		}
		if r.n > budget {
			return errOverSlack
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err // the write's own failure, which it reports
		}
	}
}

// counted is a reader that counts what it has read.
type counted struct {
	r io.Reader
	n int64
}

func (c *counted) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// body is an upload part being read: it keeps the first error reading
// it, so a failed store write can tell the coach's broken upload from its
// own failure.
type body struct {
	r   io.Reader
	err error
}

func (b *body) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err != nil && err != io.EOF && b.err == nil {
		b.err = err
	}
	return n, err
}

// failed is the error of a store write that read from b: the upload's
// own read error first (a 400 or 413), else the store's (a 500).
func (b *body) failed(err error) error {
	if b.err != nil {
		return badBody(b.err)
	}
	return err
}

// shaped checks a wasm part's code against the caps on what a module may
// cost to compile (wasmshape) as it is written, and keeps its refusal,
// which also fails the write.
type shaped struct {
	wasmshape.Checker
	refused error
}

func (s *shaped) Write(p []byte) (int, error) {
	n, err := s.Checker.Write(p)
	if err != nil {
		s.refused = err
	}
	return n, err
}

// prefix keeps the first four bytes written to it: a wasm module's magic.
type prefix struct{ b []byte }

func (p *prefix) Write(b []byte) (int, error) {
	if k := 4 - len(p.b); k > 0 {
		p.b = append(p.b, b[:min(k, len(b))]...)
	}
	return len(b), nil
}

// entry is a pool bot as GET /v1/pool lists it, and a publish answers it:
// what it is, and whether it is one of the bots starter tables draw from.
// Only the server's operator says which those are, in the starter list;
// an upload can't.
type entry struct {
	Fingerprint string    `json:"fingerprint"`
	Name        string    `json:"name"`
	Version     string    `json:"version"`
	Coach       string    `json:"coach"`
	PublishedAt time.Time `json:"shared_at"`
	WasmBytes   int64     `json:"wasm_bytes"`
	DataBytes   int64     `json:"data_bytes"`
	MemoryPeak  int64     `json:"memory_peak,omitempty"` // absent for a bot that wasn't measured
	Beginner    bool      `json:"beginner"`              // the Starter Bots' first name, which installed botpokers read
}

func poolBot(b accounts.Bot) entry {
	return entry{Fingerprint: b.Fingerprint, Name: b.Name, Version: b.Version, Coach: b.Coach,
		PublishedAt: b.PublishedAt, WasmBytes: b.WasmBytes, DataBytes: b.DataBytes, MemoryPeak: b.MemoryPeak}
}

// pool lists the active bots: GET /v1/pool.
func (s *server) pool(w http.ResponseWriter, r *http.Request) {
	bots, err := s.accounts.Pool(r.Context())
	if err != nil {
		fail(w, r, err)
		return
	}
	beginner := s.beginners(r.Context())
	pool := make([]entry, len(bots))
	for i, b := range bots {
		pool[i] = poolBot(b)
		pool[i].Beginner = beginner[b.Fingerprint]
	}
	writeJSON(w, http.StatusOK, pool)
}

// beginners reads the starter list afresh: a fingerprint per line,
// with blank lines and anything after a '#' ignored. A line's first word is
// its fingerprint, in either case; what follows it (a bot's name, say) is
// ignored, as is a byte-order mark. No list names no bots. A line whose
// first word isn't a fingerprint, or a list that can't be read, is
// logged and names nothing, so the pool still lists.
func (s *server) beginners(ctx context.Context) map[string]bool {
	set := map[string]bool{}
	if s.beginner == nil {
		return set
	}
	raw, err := s.beginner(ctx)
	if err != nil {
		serverlog.Problem(slog.LevelError, "Starter Bots: reading the list", err)
		return set
	}
	text := strings.TrimPrefix(string(raw), "\uFEFF")
	for n, line := range strings.Split(text, "\n") {
		line, _, _ = strings.Cut(line, "#")
		if words := strings.Fields(line); len(words) > 0 {
			line = strings.ToLower(words[0])
		} else {
			line = ""
		}
		switch {
		case line == "":
		case fingerprint.Valid(line):
			set[line] = true
		default:
			slog.Warn("Starter Bots: a line is not a fingerprint", "list", s.beginnerFrom, "line", n+1)
		}
	}
	return set
}

// download sends one of a published bot's files, from the store upload the accounts
// store names, streamed: the handler sets
// no Content-Length, so a file bigger than Go's write buffer goes out
// chunked over HTTP/1.1 (Go sizes a reply that fits the buffer itself).
// Cloud Run caps an HTTP/1 response at 32 MiB unless it is chunked or
// streamed. The client checks what it gets against the pool's sizes and
// the fingerprint. A retired bot downloads while its files are kept; once
// they are removed it is 410 Gone. Files missing for a bot in the pool are
// a fault: 500.
func (s *server) download(open func(context.Context, string) (io.ReadCloser, error), contentType string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		fp := r.PathValue("fp")
		b, err := s.accounts.Bot(r.Context(), fp)
		if errors.Is(err, accounts.ErrNotFound) {
			fail(w, r, refuse(http.StatusNotFound, "no bot %s is published", fp))
			return
		}
		if err != nil {
			fail(w, r, err)
			return
		}
		f, err := open(r.Context(), b.Upload)
		if errors.Is(err, store.ErrNotFound) {
			if !b.Active {
				// Retired, and its files removed since (an operator's
				// deliberate delete): gone, not a fault. A bot still in
				// the pool whose files are missing stays a 500 below.
				fail(w, r, refuse(http.StatusGone, "bot %s (%s %s) was retired, and its files are no longer kept", fingerprint.Short(fp), b.Name, b.Version))
				return
			}
			err = fmt.Errorf("bot %s: its files, upload %s, are missing", fp, b.Upload)
		}
		if err != nil {
			fail(w, r, err)
			return
		}
		send(w, r, f, contentType)
	}
}

// files are the names of the files the server publishes as they are, at
// /files/<name>, from the store's files/ (store.File). They are named here,
// so no request's text reaches the store: any other name is not found.
// Each one's size and sha256 are in the docs that link to it.
var files = map[string]bool{
	"piranha-checkpoint.pt": true, // Piranha's training checkpoint (starterbots/piranha/train)
	"sturgeon-state.bin":    true, // Sturgeon's training state (starterbots/sturgeon/train)
}

// file answers GET /files/<name>: one of files, downloaded as it is, or
// 404 if it is no such file or the store has none by that name.
func (s *server) file(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !files[name] {
		fail(w, r, refuse(http.StatusNotFound, "no file %q is published", name))
		return
	}
	f, err := s.store.File(r.Context(), name)
	if errors.Is(err, store.ErrNotFound) {
		fail(w, r, refuse(http.StatusNotFound, "file %s is not published yet", name))
		return
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	send(w, r, f, "application/octet-stream")
}

// send streams f, as contentType, and closes it. It sets no
// Content-Length, so a reply bigger than Go's write buffer goes out
// chunked, which Cloud Run streams past its 32 MiB cap (see download).
// A store failure before any byte is a 500; after, the reply is cut
// off rather than ended: a clean end would pass a short file off as the
// whole of it. HEAD reads only f's start (headBytes).
func send(w http.ResponseWriter, r *http.Request, f io.ReadCloser, contentType string) {
	defer f.Close()
	w.Header().Set("Content-Type", contentType)
	if r.Method == http.MethodHead {
		start, err := io.ReadAll(io.LimitReader(f, headBytes))
		if err != nil {
			fail(w, r, err)
			return
		}
		if len(start) == 0 { // Go sizes GET's empty reply, but not HEAD's
			w.Header().Set("Content-Length", "0")
		}
		w.Write(start) // never sent; an error is the client gone, its answer had
		return
	}
	sent := &counter{w: w}
	if _, err := io.Copy(sent, f); err != nil {
		if sent.n == 0 && !errors.Is(err, errWrite) {
			fail(w, r, err) // nothing sent yet: a 500 still fits
			return
		}
		serverlog.Failed(r, fmt.Errorf("sending: %w", err))
		panic(http.ErrAbortHandler)
	}
}

// headBytes is how much of a file HEAD reads: more than net/http holds back
// before it sends a reply's headers (2 KiB in HTTP/1.1, 4 KiB in HTTP/2). So
// Go sizes a small file and leaves a bigger one unsized, as it does for GET,
// and a store that fails as it starts to read is a 500.
const headBytes = 8 << 10

// errWrite marks a failed write of a reply, as opposed to a failed read
// of what it sends.
var errWrite = errors.New("writing the reply")

// counter counts the bytes it writes to w, and wraps w's errors in
// errWrite.
type counter struct {
	w io.Writer
	n int64
}

func (c *counter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	if err != nil {
		err = fmt.Errorf("%w: %w", errWrite, err)
	}
	return n, err
}
