package main

// Routes, handlers and pages.

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"embed"
	"encoding/base64"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"os"
	"path"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
)

//go:embed templates/*.html
var templateFS embed.FS

// css goes inside every page (layout.html) rather than in a file of its
// own: over Tor a separate file costs a round trip (~1 s measured) on each
// first visit, and Tor Browser forgets its cache with every new identity.
// About 1.5 KB once gzipped.
//
//go:embed static/style.css
var css string

// csp: no JavaScript at all, no third-party resources, no framing. Styles
// only from the stylesheet above, allowed by its hash: no other inline
// style can apply, even if some markup got through.
var csp = func() string {
	h := sha256.Sum256([]byte(css))
	return "default-src 'none'; style-src 'sha256-" + base64.StdEncoding.EncodeToString(h[:]) +
		"'; img-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'"
}()

type config struct {
	addr         string
	dbPath       string
	title        string
	regOpen      bool
	postCooldown time.Duration
	postBurst    int
	regCode      string // asked for at sign-up; "" asks for none
	maxDB        int64  // bytes; 0 for no limit
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// loadConfig reads the settings. A wrong one stops the start: a typo must not
// open or close something without a word.
func loadConfig() (config, error) {
	var errs []error
	envInt := func(key string, def int) int {
		n, err := strconv.Atoi(env(key, strconv.Itoa(def)))
		if err != nil || n < 0 || n > 1<<30 {
			errs = append(errs, fmt.Errorf("%s must be a whole number, 0 or more", key))
		}
		return n
	}
	regOpen, err := strconv.ParseBool(env("FORUM_REGISTRATION_OPEN", "true"))
	if err != nil {
		errs = append(errs, errors.New("FORUM_REGISTRATION_OPEN must be true or false"))
	}
	regCode := env("FORUM_REGISTRATION_CODE", "")
	if regCode != "" && len(regCode) < 10 {
		errs = append(errs, errors.New("FORUM_REGISTRATION_CODE must have at least 10 characters"))
	}
	cfg := config{
		addr:         env("FORUM_ADDR", ":8080"),
		dbPath:       env("FORUM_DB", "/data/forum.db"),
		title:        env("FORUM_TITLE", "Forum"),
		regOpen:      regOpen,
		postCooldown: time.Duration(envInt("FORUM_POST_COOLDOWN", 15)) * time.Second,
		postBurst:    envInt("FORUM_POST_BURST", 5),
		regCode:      regCode,
		maxDB:        int64(envInt("FORUM_MAX_DB_MB", 2048)) << 20,
	}
	return cfg, errors.Join(errs...)
}

type app struct {
	cfg config
	// SQLite allows one writer at a time: one connection does every write.
	writer *sql.DB
	// Pages are served from a small pool of read-only connections.
	readers   *sql.DB
	pages     map[string]*template.Template
	dummyHash []byte
	// Sign-ups per Tor circuit, then for the whole site: one visitor cannot
	// use up the site-wide allowance alone. A few in a row, since a name
	// already taken costs a try.
	regLim    *limiter
	regAllLim *limiter
	// Logins per Tor circuit (per name off Tor): one visitor cannot flood
	// the login with tries.
	loginLim *limiter
	// Wrong passwords in a row per account name: 30, then one a second; a
	// right password clears it. Opening circuits is cheap, so without this
	// an attacker with many circuits could guess one account's password as
	// fast as the bcrypt slots allow. It must refill faster than loginLim
	// lets one circuit try: otherwise one visitor could keep it empty and
	// lock the account's owner out for good.
	loginNameLim *limiter
	// Codes of the two-step login per account, taken only once the password
	// is right.
	totpLim *limiter
	postLim *limiter
	// Bytes of text per account: the 5 longest posts at once, 2 MB a day.
	// postLim alone would let one account write almost 1 GB a day.
	textLim *limiter
	// Reactions, votes and reports per account; searches per Tor circuit.
	actLim    *limiter
	searchLim *limiter
	// Requests of any kind per Tor circuit. The proof of work is paid once per
	// circuit, so without this a few circuits could keep every build slot busy.
	pageLim *limiter
	// Caps how many bcrypt hashes run at once.
	pwSlots chan struct{}
	// Caps how many pages are built at once.
	buildSlots chan struct{}
	// Bytes of big pages built and not sent yet (maxBigPages).
	bigPages atomic.Int64
}

// A page is built whole in memory and stays there until the visitor has read
// it, which a slow one puts off for as long as WriteTimeout allows. A page of
// 50 of the longest posts takes some 7 MB: every connection asking for one
// and not reading it would take 7 GB. So big pages share an allowance, and
// past it answer 503. Normal pages never do.
const (
	maxBuilds   = 16
	smallPage   = 128 << 10
	maxBigPages = 128 << 20
)

func newApp(cfg config) (*app, error) {
	writer, err := openDB(cfg.dbPath) // first: it creates the schema
	if err != nil {
		return nil, err
	}
	readers, err := openReaders(cfg.dbPath, min(max(runtime.NumCPU(), 2), 8))
	if err != nil {
		_ = writer.Close()
		return nil, err
	}
	pages, err := parsePages()
	if err != nil {
		return nil, err
	}
	dummy, err := hashPassword("dummy-password-for-timing")
	if err != nil {
		return nil, err
	}
	return &app{
		cfg:          cfg,
		writer:       writer,
		readers:      readers,
		pages:        pages,
		dummyHash:    dummy,
		regLim:       newLimiter(time.Minute, 3),
		regAllLim:    newLimiter(10*time.Second, 30),
		loginLim:     newLimiter(2*time.Second, 1),
		loginNameLim: newLimiter(time.Second, 30),
		totpLim:      newLimiter(30*time.Second, 5),
		postLim:      newLimiter(cfg.postCooldown, cfg.postBurst),
		textLim:      newLimiter(24*time.Hour/(2<<20), 400<<10),
		actLim:       newLimiter(time.Second, 20),
		searchLim:    newLimiter(time.Second, 10),
		pageLim:      newLimiter(500*time.Millisecond, 30), // 30 at once, then 2 a second
		pwSlots:      make(chan struct{}, 2),
		buildSlots:   make(chan struct{}, maxBuilds),
	}, nil
}

func (a *app) close() {
	_ = a.readers.Close()
	_ = a.writer.Close()
}

// ---- templates ----

// pageLinks returns the page numbers the pager shows: the first, the last
// and two on each side of the current one. 0 marks the pages left out
// between them.
func pageLinks(page, pages int64) []int64 {
	var out []int64
	for n := int64(1); n <= pages; n++ {
		if n == 1 || n == pages || (n-page <= 2 && page-n <= 2) {
			out = append(out, n)
		} else if len(out) > 0 && out[len(out)-1] != 0 {
			out = append(out, 0)
		}
	}
	return out
}

func parsePages() (map[string]*template.Template, error) {
	funcs := template.FuncMap{
		"date":      fmtDate,
		"month":     func(ts int64) string { return time.Unix(ts, 0).UTC().Format("2006-01") },
		"pageLinks": pageLinks,
		"css":       func() template.CSS { return template.CSS(css) }, // #nosec G203 -- our own embedded file
	}
	base, err := template.New("layout.html").Funcs(funcs).ParseFS(templateFS, "templates/layout.html", "templates/pager.html", "templates/parts.html")
	if err != nil {
		return nil, err
	}
	pages := map[string]*template.Template{}
	for _, n := range []string{"index", "board", "thread", "login", "register", "admin", "error",
		"adminboard", "recent", "search", "profile", "account", "notices", "compose", "report", "reports", "totp"} {
		b, err := base.Clone()
		if err != nil {
			return nil, err
		}
		if pages[n], err = b.ParseFS(templateFS, "templates/"+n+".html"); err != nil {
			return nil, err
		}
	}
	return pages, nil
}

// view is what the pages get: the common part (site name, visitor, CSRF
// token) and the fields of the page being shown.
type view struct {
	path    string // of the request, for Here
	Site    string
	User    *User
	CSRF    string
	RegOpen bool
	RegCode bool // sign-up asks for an invitation code

	Boards  []Board
	Board   *Board
	Threads []ThreadRow
	Thread  *ThreadRow
	Posts   []Post
	Users   []UserRow
	Page    int64
	Pages   int64
	Base    string
	Status  string
	Message string

	Totals    totals
	ShowBoard bool // the list of threads names each one's section
	CanMod    bool // the visitor moderates this section
	Poll      *Poll
	Mods      []string
	Profile   *Profile
	Compose   *compose
	Target    *postInfo // the post being reported
	Excerpt   string
	Reports   []Report
	// Lists of posts: search results, notices, a profile's posts.
	Found  []PostRow
	Titles []ThreadRow
	Query  string
	Total  int64
	Capped bool // there are more than Total
	// Two-step login: the new secret, alone and as an address for the app.
	TOTPSecret string
	TOTPURI    string
}

type totals struct{ Threads, Posts, Users int64 }

// Categories groups the front page's sections, which come sorted that way.
func (v *view) Categories() [][]Board {
	return chunkBoards(v.Boards)
}

func chunkBoards(boards []Board) [][]Board {
	var out [][]Board
	for i, b := range boards {
		if i == 0 || boards[i-1].Category != b.Category {
			out = append(out, nil)
		}
		out[len(out)-1] = append(out[len(out)-1], b)
	}
	return out
}

// PageURL is page n of the current list.
func (v *view) PageURL(n int64) string {
	sep := "?"
	if strings.Contains(v.Base, "?") {
		sep = "&"
	}
	return fmt.Sprintf("%s%sp=%d", v.Base, sep, n)
}

func (v *view) IsAdmin() bool { return v.User != nil && v.User.IsAdmin }

// Here marks a link of the top bar when the visitor is on one of its pages,
// or on a page below it.
func (v *view) Here(paths ...string) template.HTMLAttr {
	for _, p := range paths {
		// Names ignore case, so /u/Anna and /u/anna are the same page.
		if strings.EqualFold(v.path, p) || strings.HasPrefix(v.path, p+"/") {
			return ` aria-current="page"`
		}
	}
	return ""
}

// render builds the page whole in memory, then sends it the way that costs
// the fewest bytes and round trips over Tor:
//   - GET pages, except those in neverStored, may stay in the browser's memory (Tor Browser keeps no disk
//     cache), so Back shows them without a round trip. Everything else, POST
//     results included (one shows a new password), is never stored.
//   - Each GET 200 is tagged with a hash of its HTML (ETag), so a reload asks
//     "still this one?" and an unchanged page comes back as an empty 304.
//     Pages with a form never match, as their CSRF token is masked afresh
//     each time: in practice this serves visitors who are not logged in.
//   - gzip for browsers that accept it: a page of 50 posts runs to 50-80 KB
//     and shrinks 3-4x. Safe with the CSRF token in the page thanks to the
//     masking (maskToken).
func (a *app) render(w http.ResponseWriter, r *http.Request, status int, page string, v view) {
	v.path = r.URL.Path
	v.Site, v.User, v.CSRF = a.cfg.title, currentUser(r), maskToken(csrfToken(r))
	v.RegOpen, v.RegCode = a.cfg.regOpen, a.cfg.regCode != ""
	var buf bytes.Buffer
	if err := a.pages[page].Execute(&buf, &v); err != nil {
		a.serverError(w, r, err)
		return
	}
	releaseBuild(r)
	if n := int64(buf.Cap()); n > smallPage {
		defer a.bigPages.Add(-n)
		if a.bigPages.Add(n) > maxBigPages {
			overloaded(w)
			return
		}
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Vary", "Accept-Encoding")
	if r.Method == http.MethodGet && !slices.Contains(neverStored, page) {
		h.Set("Cache-Control", "private, no-cache")
	}
	if r.Method == http.MethodGet && status == http.StatusOK {
		sum := sha256.Sum256(buf.Bytes())
		// Weak: the same page gzipped or not is the same version.
		tag := `W/"` + base64.RawURLEncoding.EncodeToString(sum[:16]) + `"`
		h.Set("ETag", tag)
		if etagMatches(r.Header.Get("If-None-Match"), tag) {
			h.Del("Content-Type")
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	if !acceptsGzip(r.Header) {
		w.WriteHeader(status)
		_, _ = buf.WriteTo(w) // client went away; nothing left to do
		return
	}
	h.Set("Content-Encoding", "gzip")
	w.WriteHeader(status)
	gz := gzipPool.Get().(*gzip.Writer)
	defer gzipPool.Put(gz)
	gz.Reset(w)
	_, _ = buf.WriteTo(gz)
	_ = gz.Close()
}

// neverStored are the pages that "back" must not show after logging out.
var neverStored = []string{"admin", "adminboard", "reports", "notices", "account", "totp"}

// gzipPool reuses compressors: each one holds a few hundred KB of tables.
var gzipPool = sync.Pool{New: func() any { return gzip.NewWriter(nil) }}

// etagMatches: If-None-Match lists tag (weak comparison) or is "*".
func etagMatches(header, tag string) bool {
	for t := range strings.SplitSeq(header, ",") {
		t = strings.TrimSpace(t)
		if t == "*" || strings.TrimPrefix(t, "W/") == tag[2:] {
			return true
		}
	}
	return false
}

// acceptsGzip: Accept-Encoding lists gzip without q=0.
func acceptsGzip(h http.Header) bool {
	for _, v := range h.Values("Accept-Encoding") {
		for item := range strings.SplitSeq(v, ",") {
			name, params, _ := strings.Cut(item, ";")
			if !strings.EqualFold(strings.TrimSpace(name), "gzip") {
				continue
			}
			q, hasQ := strings.CutPrefix(strings.TrimSpace(params), "q=")
			if f, err := strconv.ParseFloat(strings.TrimSpace(q), 64); hasQ && err == nil && f == 0 {
				continue
			}
			return true
		}
	}
	return false
}

func (a *app) fail(w http.ResponseWriter, r *http.Request, status int, msg string) {
	a.render(w, r, status, "error", view{Status: strconv.Itoa(status), Message: msg})
}

// done shows the same "OK" page the admin sees after an action.
func (a *app) done(w http.ResponseWriter, r *http.Request, msg string) {
	a.render(w, r, http.StatusOK, "error", view{Status: "OK", Message: msg})
}

func (a *app) notFound(w http.ResponseWriter, r *http.Request) {
	a.fail(w, r, http.StatusNotFound, "Page not found.")
}

func (a *app) busy(w http.ResponseWriter, r *http.Request) {
	a.fail(w, r, http.StatusTooManyRequests, "Server busy. Try again in a few seconds.")
}

// serverError logs the details and shows a bare 500.
func (a *app) serverError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, context.Canceled) {
		return // the visitor went away
	}
	if errors.Is(err, context.DeadlineExceeded) {
		log.Printf("timeout: %s %q", r.Method, r.URL.Path) // #nosec G706 -- %q escapes newlines, so a path cannot forge log lines
		http.Error(w, "timed out", http.StatusServiceUnavailable)
		return
	}
	log.Printf("error: %s %q: %v", r.Method, r.URL.Path, err) // #nosec G706 -- %q escapes newlines, so a path cannot forge log lines
	http.Error(w, "internal error", http.StatusInternalServerError)
}

func overloaded(w http.ResponseWriter) {
	http.Error(w, "server busy, try again in a minute", http.StatusServiceUnavailable)
}

// withBuildSlot makes GETs wait for one of the few slots for building pages.
// render gives it back before sending the page, so slow visitors hold none.
func (a *app) withBuildSlot(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost || r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		t := time.NewTimer(10 * time.Second)
		defer t.Stop()
		select {
		case a.buildSlots <- struct{}{}:
		case <-t.C:
			overloaded(w)
			return
		case <-r.Context().Done():
			a.serverError(w, r, r.Context().Err())
			return
		}
		release := sync.OnceFunc(func() { <-a.buildSlots })
		defer release()
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), buildKey, release)))
	})
}

func releaseBuild(r *http.Request) {
	if release, ok := r.Context().Value(buildKey).(func()); ok {
		release()
	}
}

func redirect(w http.ResponseWriter, r *http.Request, to string) {
	http.Redirect(w, r, to, http.StatusSeeOther)
}

func pageParam(r *http.Request) int64 {
	p, err := strconv.ParseInt(r.URL.Query().Get("p"), 10, 64)
	if err != nil || p < 1 {
		return 1
	}
	return p
}

func pageCount(total int64) int64 {
	if total <= 0 {
		return 1
	}
	return (total + perPage - 1) / perPage
}

// blanks are letters and symbols that Unicode calls visible but that draw
// nothing: Hangul fillers and the empty Braille pattern.
const blanks = "\u115f\u1160\u2800\u3164\uffa0"

// visible: s has something to see, not only spaces and zero-width characters.
func visible(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool {
		return unicode.IsGraphic(r) && !unicode.IsSpace(r) && !unicode.Is(unicode.M, r) && !strings.ContainsRune(blanks, r)
	})
}

// cleanText trims, normalizes newlines and checks the length in characters.
// Text that is required (minLen > 0) must also be visible.
func cleanText(s string, minLen, maxLen int) (string, bool) {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
	n := utf8.RuneCountInString(s)
	return s, utf8.ValidString(s) && n >= minLen && n <= maxLen && (minLen == 0 || visible(s))
}

const nameRule = "use 3 to 24 of A-Z a-z 0-9 _ -"

// validName: 3 to 24 of A-Z a-z 0-9 _ -
func validName(s string) bool {
	if len(s) < 3 || len(s) > 24 {
		return false
	}
	for _, c := range []byte(s) {
		if !isLower(c) && !isUpper(c) && !isDigit(c) && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

func isLower(c byte) bool { return 'a' <= c && c <= 'z' }
func isUpper(c byte) bool { return 'A' <= c && c <= 'Z' }
func isDigit(c byte) bool { return '0' <= c && c <= '9' }

// validPassword: 10 to 72 bytes, since bcrypt ignores anything past 72.
func validPassword(s string) bool { return len(s) >= 10 && len(s) <= 72 }

func validSlug(s string) bool {
	if len(s) < 1 || len(s) > 32 {
		return false
	}
	for _, c := range []byte(s) {
		if !isLower(c) && !isDigit(c) && c != '-' {
			return false
		}
	}
	return true
}

func isUniqueViolation(err error) bool { return err != nil && strings.Contains(err.Error(), "UNIQUE") }

// ---- routes and middleware ----

func (a *app) routes() http.Handler {
	mux := http.NewServeMux()
	// The app's own 404 everywhere: default error pages, directory listings
	// and 405s would tell visitors what the server runs.
	mux.HandleFunc("/", a.notFound)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })

	mux.HandleFunc("GET /{$}", a.index)
	mux.HandleFunc("GET /b/{slug}", a.board)
	mux.HandleFunc("POST /b/{slug}", a.newThread)
	mux.HandleFunc("GET /t/{id}", a.withID(a.thread))
	mux.HandleFunc("POST /t/{id}", a.withID(a.reply))
	mux.HandleFunc("GET /recent", a.recent)
	mux.HandleFunc("GET /search", a.search)
	mux.HandleFunc("GET /u/{name}", a.profile)

	user := func(p string, h http.HandlerFunc) { mux.HandleFunc(p, a.requireUser(h)) }
	user("GET /t/{id}/reply", a.withID(a.replyForm))
	user("POST /t/{id}/vote", a.withID(a.vote))
	user("GET /p/{id}/edit", a.withID(a.editForm))
	user("POST /p/{id}/edit", a.withID(a.edit))
	user("POST /p/{id}/delete", a.withID(a.deleteOwn))
	user("GET /p/{id}/report", a.withID(a.reportForm))
	user("POST /p/{id}/report", a.withID(a.report))
	user("POST /p/{id}/resolve", a.withID(a.resolveReports))
	user("POST /react", a.react)
	user("GET /reports", a.reports)
	user("GET /notices", a.notices)
	user("POST /notices", a.noticesSeen)
	user("POST /read", a.readAll)
	user("GET /account", a.account)
	user("POST /account", a.saveProfile)
	user("POST /account/password", a.savePassword)

	mux.HandleFunc("GET /register", a.registerForm)
	mux.HandleFunc("POST /register", a.register)
	mux.HandleFunc("GET /login", a.loginForm)
	mux.HandleFunc("POST /login", a.login)
	mux.HandleFunc("POST /logout", a.logout)

	admin := func(p string, h http.HandlerFunc) { mux.HandleFunc(p, a.requireAdmin(h)) }
	admin("GET /account/totp", a.totpForm)
	admin("POST /account/totp", a.totpOn)
	admin("POST /account/totp/off", a.totpOffForm)
	admin("GET /admin", a.adminPage)
	admin("POST /admin/boards", a.adminCreateBoard)
	admin("POST /admin/boards/{id}/delete", a.withID(a.adminDeleteBoard))
	admin("GET /admin/boards/{id}", a.withID(a.adminBoard))
	admin("POST /admin/boards/{id}", a.withID(a.adminUpdateBoard))
	admin("POST /admin/boards/{id}/mods", a.withID(a.adminSetMod))
	// These three are for the section's moderators too: they check for it.
	mux.HandleFunc("POST /admin/posts/{id}/delete", a.withID(a.adminDeletePost))
	mux.HandleFunc("POST /admin/threads/{id}/lock", a.withID(a.adminSetLock))
	mux.HandleFunc("POST /admin/threads/{id}/pin", a.withID(a.adminSetPin))
	admin("POST /admin/ban", a.adminBan)
	admin("POST /admin/users/{id}/unban", a.withID(a.adminUnban))
	admin("POST /admin/users/{id}/password", a.withID(a.adminResetPassword))
	admin("POST /admin/users/{id}/delete", a.withID(a.adminDeleteUser))

	// The page limit comes before anything that costs work, odd paths included.
	return securityHeaders(withTimeout(withCircuit(a.withPageLimit(
		cleanPathsOnly(a, withCSRF(a.withUser(a.withBuildSlot(mux))))))))
}

// requestTimeout bounds each request. Every slow step (SQLite, bcrypt,
// waiting for a slot) stops when the request's context ends, and serverError
// answers 503; the server's WriteTimeout covers writing the answer.
const requestTimeout = 60 * time.Second

func withTimeout(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
		defer cancel()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// cleanPathsOnly answers the app's own 404 for paths such as /b/../x.
// ServeMux would redirect them to the cleaned path with Go's default page,
// which tells visitors what the server runs.
func cleanPathsOnly(a *app, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if path.Clean(r.URL.Path) != r.URL.Path {
			a.notFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Permissions-Policy", "interest-cohort=(), camera=(), microphone=(), geolocation=()")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		// Go adds a Date header by default. Its seconds-precise server clock
		// lets an observer match clock skew against candidate servers.
		h["Date"] = nil
		// Never stored, unless render says otherwise for a page.
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// withCircuit copies the circuit from the connection's PROXY line, read by
// serve, into the request context.
func withCircuit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if pc, ok := r.Context().Value(connKey).(*proxyConn); ok {
			r = r.WithContext(context.WithValue(r.Context(), circuitKey, pc.circuit()))
		}
		next.ServeHTTP(w, r)
	})
}

// withPageLimit limits requests per Tor circuit. The answer is plain text:
// building a page to refuse one would undo part of the gain. Requests without
// a circuit (the healthcheck, plain TCP in development) are not limited; the
// path of the healthcheck is, since visitors can open it too.
func (a *app) withPageLimit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c := circuit(r); c != "" && !a.pageLim.allow(c) {
			w.Header().Set("Retry-After", "5")
			http.Error(w, "too many requests, wait a few seconds", http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (a *app) requireAdmin(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if u := currentUser(r); u == nil || !u.IsAdmin {
			a.notFound(w, r)
			return
		}
		h(w, r)
	}
}

// withID passes the {id} path segment as a positive integer; anything else
// is a 404.
func (a *app) withID(h func(http.ResponseWriter, *http.Request, int64)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || id <= 0 {
			a.notFound(w, r)
			return
		}
		h(w, r, id)
	}
}

// userID is the logged-in user's id, 0 for a visitor.
func userID(r *http.Request) int64 {
	if u := currentUser(r); u != nil {
		return u.ID
	}
	return 0
}

// ---- public pages ----

func (a *app) index(w http.ResponseWriter, r *http.Request) {
	boards, err := listBoards(r.Context(), a.readers)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	v := view{Boards: boards}
	for _, b := range boards {
		v.Totals.Threads += b.Threads
		v.Totals.Posts += b.Posts
	}
	if err := a.readers.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM users`).Scan(&v.Totals.Users); err != nil {
		a.serverError(w, r, err)
		return
	}
	a.render(w, r, http.StatusOK, "index", v)
}

func (a *app) board(w http.ResponseWriter, r *http.Request) {
	page := pageParam(r)
	b, err := boardBySlug(r.Context(), a.readers, r.PathValue("slug"))
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	if b == nil {
		a.fail(w, r, http.StatusNotFound, "Section not found.")
		return
	}
	threads, total, err := listThreads(r.Context(), a.readers, b.ID, userID(r), page)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	pages := pageCount(total)
	if page > pages {
		a.notFound(w, r)
		return
	}
	a.render(w, r, http.StatusOK, "board", view{
		Board: b, Threads: threads, Page: page, Pages: pages, Base: "/b/" + b.Slug,
	})
}

func (a *app) thread(w http.ResponseWriter, r *http.Request, id int64) {
	page := pageParam(r)
	// One read transaction: the thread, its board and its posts as of the
	// same moment.
	var (
		v     = view{Page: page, Base: fmt.Sprintf("/t/%d", id)}
		total int64
	)
	err := inTx(r.Context(), a.readers, func(tx *sql.Tx) (err error) {
		ctx := r.Context()
		if v.Thread, err = threadByID(ctx, tx, id); err != nil || v.Thread == nil {
			return err
		}
		if v.Board, err = boardByID(ctx, tx, v.Thread.BoardID); err != nil || v.Board == nil {
			return err
		}
		if total, err = countPosts(ctx, tx, id); err != nil {
			return err
		}
		if v.Posts, err = listPosts(ctx, tx, id, userID(r), page); err != nil {
			return err
		}
		if err = formatPosts(ctx, tx, v.Posts); err != nil {
			return err
		}
		if err = loadReactions(ctx, tx, v.Posts, userID(r)); err != nil {
			return err
		}
		if v.CanMod, err = canMod(ctx, tx, currentUser(r), v.Board.ID); err != nil {
			return err
		}
		if page == 1 {
			v.Poll, err = loadPoll(ctx, tx, id, userID(r))
		}
		return err
	})
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	if v.Thread == nil || v.Board == nil {
		a.fail(w, r, http.StatusNotFound, "Thread not found.")
		return
	}
	v.Pages = pageCount(total)
	if page > v.Pages {
		a.notFound(w, r)
		return
	}
	a.sawPosts(r, id, v.Posts)
	a.render(w, r, http.StatusOK, "thread", v)
}

// ---- posting ----

// hasRoom: the database is below its size limit. Deleting makes room. It
// answers the request when it is not.
func (a *app) hasRoom(w http.ResponseWriter, r *http.Request) bool {
	if a.cfg.maxDB == 0 {
		return true
	}
	size, err := dbSize(r.Context(), a.readers)
	if err != nil {
		a.serverError(w, r, err)
		return false
	}
	if size >= a.cfg.maxDB {
		a.fail(w, r, http.StatusServiceUnavailable, "The forum is full: nothing new fits until an admin makes room.")
		return false
	}
	return true
}

// cooldown limits how fast one account posts: a few posts in a row are fine
// (a normal conversation never notices), a steady flood is not. It answers
// the request and returns false when the user must wait.
// shortcut: in memory, so the limit resets when the app restarts.
// size is how many bytes of text the post has.
func (a *app) cooldown(w http.ResponseWriter, r *http.Request, u *User, size int) bool {
	if u.IsAdmin {
		return true
	}
	if !a.hasRoom(w, r) {
		return false
	}
	key := strconv.FormatInt(u.ID, 10)
	wait, ok := a.postLim.take(key)
	if ok {
		if wait, ok = a.textLim.takeN(key, size); ok {
			return true
		}
		a.fail(w, r, http.StatusTooManyRequests,
			fmt.Sprintf("Too much text in one day. Wait %d minutes before posting again.", wait/time.Minute+1))
		return false
	}
	secs := (wait + time.Second - 1) / time.Second // round up
	a.fail(w, r, http.StatusTooManyRequests,
		fmt.Sprintf("Too many posts in a row. Wait %d seconds before posting again.", secs))
	return false
}

func (a *app) newThread(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	if u == nil {
		redirect(w, r, "/login")
		return
	}
	b, err := boardBySlug(r.Context(), a.readers, r.PathValue("slug"))
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	if b == nil {
		a.fail(w, r, http.StatusNotFound, "Section not found.")
		return
	}
	title, ok1 := cleanText(r.PostForm.Get("title"), 3, 120)
	body, ok2 := cleanText(r.PostForm.Get("body"), 1, 20000)
	if !ok1 || !ok2 {
		a.fail(w, r, http.StatusBadRequest, "The title must have 3 to 120 characters and the message 1 to 20000.")
		return
	}
	question, options := r.PostForm.Get("question"), r.PostForm.Get("options")
	poll, ok := parsePoll(question, options)
	if !ok {
		a.fail(w, r, http.StatusBadRequest, "A poll needs a question (up to 200 characters) and 2 to 10 options, one per line (up to 100 each).")
		return
	}
	if isPreview(r) {
		a.showCompose(w, r, compose{
			Heading: "New thread in " + b.Name, Action: "/b/" + b.Slug, Back: "/b/" + b.Slug, Submit: "Publish",
			HasTitle: true, HasPoll: true, Title: title, Body: body, Question: question, Options: options, Poll: poll,
		})
		return
	}
	if !a.cooldown(w, r, u, len(title)+len(body)+len(question)+len(options)) {
		return
	}
	id, err := createThread(r.Context(), a.writer, b.ID, u.ID, title, body, poll)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	redirect(w, r, fmt.Sprintf("/t/%d", id))
}

func (a *app) reply(w http.ResponseWriter, r *http.Request, id int64) {
	u := currentUser(r)
	if u == nil {
		redirect(w, r, "/login")
		return
	}
	t, err := threadByID(r.Context(), a.readers, id)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	if t == nil {
		a.fail(w, r, http.StatusNotFound, "Thread not found.")
		return
	}
	if t.Locked {
		ok, err := canMod(r.Context(), a.readers, u, t.BoardID)
		if err != nil {
			a.serverError(w, r, err)
			return
		}
		if !ok {
			a.fail(w, r, http.StatusForbidden, "This thread is locked.")
			return
		}
	}
	body, ok := cleanText(r.PostForm.Get("body"), 1, 20000)
	if !ok {
		a.fail(w, r, http.StatusBadRequest, "The message must have 1 to 20000 characters.")
		return
	}
	if isPreview(r) {
		c := composeReply(t)
		c.Body = body
		a.showCompose(w, r, c)
		return
	}
	if !a.cooldown(w, r, u, len(body)) {
		return
	}
	postID, position, err := createPost(r.Context(), a.writer, id, u.ID, body)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	redirect(w, r, postURL(id, position, postID))
}

// ---- accounts ----

func (a *app) registerForm(w http.ResponseWriter, r *http.Request) {
	if !a.cfg.regOpen {
		a.fail(w, r, http.StatusForbidden, "Sign-ups are closed.")
		return
	}
	a.render(w, r, http.StatusOK, "register", view{})
}

func (a *app) register(w http.ResponseWriter, r *http.Request) {
	if !a.cfg.regOpen {
		a.fail(w, r, http.StatusForbidden, "Sign-ups are closed.")
		return
	}
	name := strings.TrimSpace(r.PostForm.Get("name"))
	pw := r.PostForm.Get("password")
	if !validName(name) {
		a.fail(w, r, http.StatusBadRequest, "The name must have 3 to 24 characters: letters, digits, _ or -.")
		return
	}
	if !validPassword(pw) {
		a.fail(w, r, http.StatusBadRequest, "The password must have 10 to 72 bytes.")
		return
	}
	if pw != r.PostForm.Get("password2") {
		a.fail(w, r, http.StatusBadRequest, "The passwords do not match.")
		return
	}
	// Per circuit first, so one visitor never spends the site-wide allowance.
	c := circuit(r)
	if c == "" {
		c = "local"
	}
	tooMany := func() {
		a.fail(w, r, http.StatusTooManyRequests, "Too many sign-ups right now. Wait a minute and try again.")
	}
	if !a.regLim.allow(c) {
		tooMany()
		return
	}
	// Before the site-wide allowance: only those invited can use it up.
	if a.cfg.regCode != "" && subtle.ConstantTimeCompare(hashToken(strings.TrimSpace(r.PostForm.Get("code"))), hashToken(a.cfg.regCode)) != 1 {
		a.fail(w, r, http.StatusForbidden, "Wrong invitation code.")
		return
	}
	if !a.regAllLim.allow("all") {
		tooMany()
		return
	}
	if !a.hasRoom(w, r) {
		return
	}
	var (
		hash []byte
		herr error
	)
	if err := a.bcrypt(r.Context(), func() { hash, herr = hashPassword(pw) }); err != nil {
		a.busy(w, r)
		return
	}
	if herr != nil {
		a.serverError(w, r, herr)
		return
	}
	id, err := createUser(r.Context(), a.writer, name, hash, false)
	if isUniqueViolation(err) {
		a.fail(w, r, http.StatusConflict, "That name is already taken.")
		return
	}
	if err == nil {
		_, err = a.startSession(w, r, id, hash, "")
	}
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	redirect(w, r, "/")
}

func (a *app) loginForm(w http.ResponseWriter, r *http.Request) {
	a.render(w, r, http.StatusOK, "login", view{})
}

func (a *app) login(w http.ResponseWriter, r *http.Request) {
	bad := func() { a.fail(w, r, http.StatusUnauthorized, "Wrong name, password or code.") }
	name := strings.TrimSpace(r.PostForm.Get("name"))
	pw := r.PostForm.Get("password")
	// No account can have any other name; checking first also keeps the
	// limiter's keys short, so huge random names cannot fill memory.
	if !validName(name) {
		bad()
		return
	}
	nameKey := strings.ToLower(name)
	key := circuit(r)
	if key == "" {
		key = nameKey
	}
	if !a.loginLim.allow(key) {
		a.fail(w, r, http.StatusTooManyRequests, "Too many tries. Wait a few seconds.")
		return
	}
	if !validPassword(pw) {
		bad() // no account has such a password
		return
	}
	// Taken before the hash, not after a failure: parallel guesses cannot
	// all pass a check that has not counted the others yet.
	if !a.loginNameLim.allow(nameKey) {
		a.fail(w, r, http.StatusTooManyRequests, "Too many wrong passwords for this account. Wait a few seconds.")
		return
	}
	row, err := loginRow(r.Context(), a.readers, name)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	// Verify in roughly constant time whether or not the user exists, so
	// response timing does not reveal registered names.
	ok := false
	if err := a.bcrypt(r.Context(), func() {
		if row == nil {
			verifyPassword(pw, a.dummyHash)
			return
		}
		ok = verifyPassword(pw, row.hash) && !row.banned
	}); err != nil {
		a.busy(w, r)
		return
	}
	// The code only after the password, and with the same answer: nothing tells
	// that the password was right.
	if ok && row.totp != "" {
		if ok, err = a.useCode(r.Context(), row, r.PostForm.Get("code")); err != nil {
			a.serverError(w, r, err)
			return
		}
	}
	if !ok {
		bad()
		return
	}
	ok, err = a.startSession(w, r, row.id, row.hash, row.totp)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	if !ok {
		bad() // the password or the code's secret changed in the meantime
		return
	}
	a.loginNameLim.reset(nameKey)
	a.totpLim.reset(strconv.FormatInt(row.id, 10))
	redirect(w, r, "/")
}

func (a *app) logout(w http.ResponseWriter, r *http.Request) {
	if tok := cookie(r, "sid"); tok != "" {
		if err := deleteSession(r.Context(), a.writer, hashToken(tok)); err != nil {
			a.serverError(w, r, err)
			return
		}
	}
	setCookie(w, "sid", "", -1)
	redirect(w, r, "/")
}

// ---- moderation ----

func (a *app) adminPage(w http.ResponseWriter, r *http.Request) {
	page := pageParam(r)
	boards, err := listBoards(r.Context(), a.readers)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	users, total, err := listUsers(r.Context(), a.readers, page)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	pages := pageCount(total)
	if page > pages {
		a.notFound(w, r)
		return
	}
	a.render(w, r, http.StatusOK, "admin", view{
		Boards: boards, Users: users, Page: page, Pages: pages, Base: "/admin",
	})
}

func (a *app) adminCreateBoard(w http.ResponseWriter, r *http.Request) {
	slug := strings.TrimSpace(r.PostForm.Get("slug"))
	name, desc, category, ok := boardFields(r)
	if !validSlug(slug) || !ok {
		a.fail(w, r, http.StatusBadRequest, "Slug: a-z, 0-9 and -, up to 32. Name up to 60. Description up to 200. Category up to 60.")
		return
	}
	err := createBoard(r.Context(), a.writer, slug, name, desc, category)
	switch {
	case isUniqueViolation(err):
		a.fail(w, r, http.StatusConflict, "A section with that slug already exists.")
	case err != nil:
		a.serverError(w, r, err)
	default:
		redirect(w, r, "/admin")
	}
}

func (a *app) adminDeleteBoard(w http.ResponseWriter, r *http.Request, id int64) {
	if r.PostForm.Get("confirm") != "yes" {
		a.fail(w, r, http.StatusBadRequest, "Tick the confirmation to delete the section.")
		return
	}
	if err := deleteBoard(r.Context(), a.writer, id); err != nil {
		a.serverError(w, r, err)
		return
	}
	redirect(w, r, "/admin")
}

func (a *app) adminDeletePost(w http.ResponseWriter, r *http.Request, id int64) {
	if a.moderated(w, r, id) == nil {
		return
	}
	threadID, gone, found, err := deletePost(r.Context(), a.writer, id, r.PostForm.Get("confirm") == "yes")
	switch {
	case errors.Is(err, errWholeThread):
		a.fail(w, r, http.StatusBadRequest, "Tick the confirmation to delete the whole thread, with every reply.")
	case err != nil:
		a.serverError(w, r, err)
	case !found:
		a.fail(w, r, http.StatusNotFound, "Post not found.")
	case gone:
		redirect(w, r, "/")
	default:
		redirect(w, r, fmt.Sprintf("/t/%d", threadID))
	}
}

// adminSetLock sets the state the button asked for, not a toggle: a click
// sent twice over a slow Tor link leaves the thread as the admin wanted.
func (a *app) adminSetLock(w http.ResponseWriter, r *http.Request, id int64) {
	if !a.moderatedThread(w, r, id) {
		return
	}
	if err := setLocked(r.Context(), a.writer, id, r.PostForm.Get("locked") == "1"); err != nil {
		a.serverError(w, r, err)
		return
	}
	redirect(w, r, fmt.Sprintf("/t/%d", id))
}

func (a *app) adminSetPin(w http.ResponseWriter, r *http.Request, id int64) {
	if !a.moderatedThread(w, r, id) {
		return
	}
	if err := setPinned(r.Context(), a.writer, id, r.PostForm.Get("pinned") == "1"); err != nil {
		a.serverError(w, r, err)
		return
	}
	redirect(w, r, fmt.Sprintf("/t/%d", id))
}

// moderatedThread: the visitor moderates the thread's section. Otherwise it
// answers that the address does not exist.
func (a *app) moderatedThread(w http.ResponseWriter, r *http.Request, id int64) bool {
	t, err := threadByID(r.Context(), a.readers, id)
	ok := false
	if err == nil && t != nil {
		ok, err = canMod(r.Context(), a.readers, currentUser(r), t.BoardID)
	}
	if err != nil {
		a.serverError(w, r, err)
		return false
	}
	if !ok {
		a.notFound(w, r)
	}
	return ok
}

func (a *app) adminBan(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.PostForm.Get("name"))
	found, err := banUser(r.Context(), a.writer, name, r.PostForm.Get("purge") == "yes")
	switch {
	case err != nil:
		a.serverError(w, r, err)
	case !found:
		a.fail(w, r, http.StatusNotFound, "User not found (or is an admin).")
	default:
		a.done(w, r, fmt.Sprintf("User %s banned.", name))
	}
}

func (a *app) adminUnban(w http.ResponseWriter, r *http.Request, id int64) {
	if err := unbanUser(r.Context(), a.writer, id); err != nil {
		a.serverError(w, r, err)
		return
	}
	redirect(w, r, "/admin")
}

// adminResetPassword gives the user a new random password, shown once to
// the admin, who passes it on. There is no e-mail to recover accounts.
func (a *app) adminResetPassword(w http.ResponseWriter, r *http.Request, id int64) {
	pw := randToken()[:20]
	var (
		hash []byte
		herr error
	)
	if err := a.bcrypt(r.Context(), func() { hash, herr = hashPassword(pw) }); err != nil {
		a.busy(w, r)
		return
	}
	if herr != nil {
		a.serverError(w, r, herr)
		return
	}
	name, err := setPassword(r.Context(), a.writer, id, hash)
	switch {
	case err != nil:
		a.serverError(w, r, err)
	case name == "":
		a.fail(w, r, http.StatusNotFound, "User not found (or is an admin).")
	default:
		a.done(w, r, fmt.Sprintf("New password for %s: %s (write it down now: it is not shown again)", name, pw))
	}
}

func (a *app) adminDeleteUser(w http.ResponseWriter, r *http.Request, id int64) {
	if r.PostForm.Get("confirm") != "yes" {
		a.fail(w, r, http.StatusBadRequest, "Tick the confirmation to delete the account.")
		return
	}
	found, err := deleteUser(r.Context(), a.writer, id)
	switch {
	case err != nil:
		a.serverError(w, r, err)
	case !found:
		a.fail(w, r, http.StatusNotFound, "User not found (or is an admin).")
	default:
		redirect(w, r, "/admin")
	}
}
