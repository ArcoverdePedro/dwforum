package main

// End-to-end tests through the handler, plus the real server for what only
// it does (PROXY line, missing Date header).

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

func TestMain(m *testing.M) {
	// Cost 12 takes a quarter second per hash, much more under -race.
	bcryptCost = bcrypt.MinCost
	os.Exit(m.Run())
}

type testApp struct {
	t   *testing.T
	a   *app
	h   http.Handler
	dir string
}

func newTestApp(t *testing.T, tweak func(*app)) *testApp {
	t.Helper()
	t.Parallel()
	dir := t.TempDir()
	a, err := newApp(config{
		dbPath:       filepath.Join(dir, "forum.db"),
		title:        "Test",
		regOpen:      true,
		postCooldown: 0,
		postBurst:    1,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)
	if tweak != nil {
		tweak(a)
	}
	return &testApp{t: t, a: a, h: a.routes(), dir: dir}
}

func noLimits(a *app) {
	a.regLim = newLimiter(0, 1)
	a.regAllLim = newLimiter(0, 1)
	a.loginLim = newLimiter(0, 1)
	a.loginNameLim = newLimiter(0, 1)
	a.pageLim = newLimiter(0, 1)
}

func (ta *testApp) exec(q string) {
	ta.t.Helper()
	if _, err := ta.a.writer.Exec(q); err != nil {
		ta.t.Fatal(err)
	}
}

func (ta *testApp) count(q string) int64 {
	ta.t.Helper()
	var n int64
	if err := ta.a.writer.QueryRow(q).Scan(&n); err != nil {
		ta.t.Fatal(err)
	}
	return n
}

// client is a browser stand-in: it keeps cookies and follows redirects.
type client struct {
	ta  *testApp
	mu  sync.Mutex
	jar map[string]string
	// The Tor circuit the requests come in on, as serve would tag them.
	circuit string
}

func (ta *testApp) client() *client { return &client{ta: ta, jar: map[string]string{}} }

func (ta *testApp) clientOn(circuit string) *client {
	c := ta.client()
	c.circuit = circuit
	return c
}

func (c *client) send(method, path string, form url.Values) (int, string) {
	for {
		var body io.Reader
		if form != nil {
			body = strings.NewReader(form.Encode())
		}
		req := httptest.NewRequest(method, path, body)
		if c.circuit != "" {
			req = req.WithContext(context.WithValue(req.Context(), circuitKey, c.circuit))
		}
		if form != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		c.mu.Lock()
		for k, v := range c.jar {
			req.AddCookie(&http.Cookie{Name: k, Value: v}) // #nosec G124 -- request cookie in a test
		}
		c.mu.Unlock()
		rec := httptest.NewRecorder()
		c.ta.h.ServeHTTP(rec, req)
		res := rec.Result()
		c.mu.Lock()
		for _, ck := range res.Cookies() {
			if ck.MaxAge < 0 {
				delete(c.jar, ck.Name)
			} else {
				c.jar[ck.Name] = ck.Value
			}
		}
		c.mu.Unlock()
		if res.StatusCode >= 300 && res.StatusCode < 400 {
			path, _, _ = strings.Cut(res.Header.Get("Location"), "#")
			method, form = http.MethodGet, nil
			continue
		}
		return res.StatusCode, rec.Body.String()
	}
}

func (c *client) get(path string) (int, string) { return c.send(http.MethodGet, path, nil) }

func (c *client) csrf() string {
	c.mu.Lock()
	tok, ok := c.jar["csrf"]
	c.mu.Unlock()
	if !ok {
		c.get("/")
		c.mu.Lock()
		tok = c.jar["csrf"]
		c.mu.Unlock()
	}
	return maskToken(tok) // as a page would carry it
}

// post sends fields (name, value, name, value...) with the CSRF token,
// unless fields bring their own.
func (c *client) post(path string, fields ...string) (int, string) {
	form := url.Values{}
	for i := 0; i+1 < len(fields); i += 2 {
		form.Add(fields[i], fields[i+1])
	}
	if !form.Has("csrf") {
		form.Set("csrf", c.csrf())
	}
	return c.send(http.MethodPost, path, form)
}

const goodPW = "correct horse battery"

func (c *client) register(name string) {
	c.ta.t.Helper()
	code, body := c.post("/register", "name", name, "password", goodPW, "password2", goodPW)
	if code != 200 || !strings.Contains(body, name) {
		c.ta.t.Fatalf("register %s: %d %s", name, code, body)
	}
}

func (c *client) login(name, pw string) (int, string) {
	return c.post("/login", "name", name, "password", pw)
}

func wantCode(t *testing.T, got, want int, what string) {
	t.Helper()
	if got != want {
		t.Errorf("%s: got %d, want %d", what, got, want)
	}
}

func TestForumFlow(t *testing.T) {
	ta := newTestApp(t, noLimits)
	admin := ta.client()
	admin.register("admin")
	ta.exec("UPDATE users SET is_admin = 1 WHERE name = 'admin'")

	code, _ := admin.post("/admin/boards", "slug", "news", "name", "News", "description", "Announcements")
	wantCode(t, code, 200, "create board")

	user := ta.client()
	user.register("alice")

	// Regular users cannot reach admin pages.
	code, _ = user.get("/admin")
	wantCode(t, code, 404, "user on /admin")

	code, body := user.post("/b/general", "title", "Hello world", "body", "<script>alert(1)</script>")
	if code != 200 || !strings.Contains(body, "Hello world") {
		t.Fatalf("new thread: %d", code)
	}
	if strings.Contains(body, "<script>") || !strings.Contains(body, "&lt;script&gt;") {
		t.Error("post body was not escaped")
	}

	code, body = user.post("/t/1", "body", "second message")
	if code != 200 || !strings.Contains(body, "second message") {
		t.Errorf("reply: %d", code)
	}

	// Anonymous visitors can read but not post.
	anon := ta.client()
	if code, body := anon.get("/b/general"); code != 200 || !strings.Contains(body, "Hello world") {
		t.Errorf("anon board view: %d", code)
	}
	if code, body := anon.post("/t/1", "body", "spam"); code != 200 || !strings.Contains(body, "<h1>Log in</h1>") {
		t.Errorf("anon reply should redirect to login: %d", code)
	}

	// Admin locks the thread; user can no longer reply.
	admin.post("/admin/threads/1/lock", "locked", "1")
	code, _ = user.post("/t/1", "body", "after locking")
	wantCode(t, code, 403, "reply to locked thread")

	// Ban with purge removes the user's content and session.
	admin.post("/admin/ban", "name", "alice", "purge", "yes")
	code, _ = user.get("/t/1")
	wantCode(t, code, 404, "purged thread")
	if _, body := user.get("/"); strings.Contains(body, "alice") {
		t.Error("banned user still logged in")
	}
	code, _ = user.login("alice", goodPW)
	wantCode(t, code, 401, "banned user login")
}

func TestCSRFRejected(t *testing.T) {
	ta := newTestApp(t, nil)
	c := ta.client()
	c.csrf()
	code, _ := c.post("/register", "csrf", "wrong", "name", "bob", "password", "0123456789", "password2", "0123456789")
	wantCode(t, code, 403, "wrong CSRF token")
}

func TestPostCooldown(t *testing.T) {
	ta := newTestApp(t, func(a *app) { a.postLim = newLimiter(time.Minute, 1) })
	ta.exec("INSERT INTO boards (slug, name) VALUES ('b', 'B')")
	c := ta.client()
	c.register("carol")
	code, _ := c.post("/b/b", "title", "ab", "body", "x")
	wantCode(t, code, 400, "short title")
	code, _ = c.post("/b/b", "title", "first", "body", "x")
	wantCode(t, code, 200, "first post")
	code, body := c.post("/b/b", "title", "second", "body", "x")
	wantCode(t, code, 429, "cooldown")
	if !strings.Contains(body, "Wait 60 seconds") {
		t.Errorf("wait shown: %s", body)
	}
}

func TestSecurityHeaders(t *testing.T) {
	ta := newTestApp(t, nil)
	rec := httptest.NewRecorder()
	ta.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	h := rec.Result().Header
	if csp := h.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") || strings.Contains(csp, "script-src") {
		t.Errorf("CSP: %s", csp)
	}
	if v := h.Get("Referrer-Policy"); v != "no-referrer" {
		t.Errorf("Referrer-Policy: %s", v)
	}
	if v := h.Get("Cache-Control"); v != "private, no-cache" {
		t.Errorf("page Cache-Control: %s", v)
	}
	// POST results (one shows a new password) and plain text are never stored.
	code, _ := ta.client().send(http.MethodPost, "/login", url.Values{"csrf": {"x"}})
	wantCode(t, code, 403, "bad CSRF")
	rec = httptest.NewRecorder()
	ta.h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/login", strings.NewReader("csrf=x")))
	if v := rec.Header().Get("Cache-Control"); v != "no-store" {
		t.Errorf("POST Cache-Control: %s", v)
	}
	for _, name := range []string{"Server", "X-Powered-By"} {
		if _, ok := h[name]; ok {
			t.Errorf("response leaks header %s", name)
		}
	}
}

func TestLoginWrongPassword(t *testing.T) {
	ta := newTestApp(t, nil)
	ta.client().register("dave")
	other := ta.client()
	code, _ := other.login("dave", "wrong password!")
	wantCode(t, code, 401, "wrong password")
	code, _ = other.login("nobody", "whatever123")
	wantCode(t, code, 401, "unknown user")
}

// A name no account can have is refused before the rate limiter stores it,
// so a flood of huge random names cannot fill memory.
func TestLoginInvalidNameNotStored(t *testing.T) {
	ta := newTestApp(t, nil)
	code, _ := ta.client().login(strings.Repeat("x", 300), "whatever123")
	wantCode(t, code, 401, "invalid name")
	if n := len(ta.a.loginLim.fullAt); n != 0 {
		t.Errorf("limiter stored an invalid name (%d keys)", n)
	}
}

// Deleting an opening post or a board must also remove other users' replies.
// This relies on ON DELETE CASCADE, which only works with foreign_keys on.
func TestDeleteCascades(t *testing.T) {
	ta := newTestApp(t, noLimits)
	admin := ta.client()
	admin.register("admin")
	ta.exec("UPDATE users SET is_admin = 1 WHERE name = 'admin'")
	bob := ta.client()
	bob.register("bob")

	// Thread by admin, reply by bob; deleting the opening post removes both.
	admin.post("/b/general", "title", "first", "body", "opening")
	bob.post("/t/1", "body", "me too")
	if n := ta.count("SELECT COUNT(*) FROM posts"); n != 2 {
		t.Fatalf("setup: %d posts", n)
	}
	first := ta.count("SELECT MIN(id) FROM posts WHERE thread_id = 1")
	code, _ := admin.post(fmt.Sprintf("/admin/posts/%d/delete", first))
	wantCode(t, code, 400, "delete a whole thread without confirm")
	if n := ta.count("SELECT COUNT(*) FROM posts"); n != 2 {
		t.Errorf("unconfirmed delete left %d posts, want 2", n)
	}
	admin.post(fmt.Sprintf("/admin/posts/%d/delete", first), "confirm", "yes")
	if n := ta.count("SELECT COUNT(*) FROM posts"); n != 0 {
		t.Errorf("deleting the opening post left %d posts", n)
	}

	// Deleting a board removes its threads and every post in them.
	admin.post("/b/general", "title", "second", "body", "opening")
	bob.post("/t/2", "body", "me too")
	board := ta.count("SELECT id FROM boards WHERE slug = 'general'")
	admin.post(fmt.Sprintf("/admin/boards/%d/delete", board), "confirm", "yes")
	if n := ta.count("SELECT COUNT(*) FROM threads") + ta.count("SELECT COUNT(*) FROM posts"); n != 0 {
		t.Errorf("deleting a board left %d threads and posts", n)
	}
}

// Parallel posts must not slip past the cooldown.
func TestPostCooldownParallel(t *testing.T) {
	ta := newTestApp(t, func(a *app) { a.postLim = newLimiter(time.Minute, 1) })
	ta.exec("INSERT INTO boards (slug, name) VALUES ('b', 'B')")
	c := ta.client()
	c.register("eve")
	c.csrf()
	var wg sync.WaitGroup
	for i := range 50 {
		// Different texts: equal ones would count as one repeated click.
		wg.Go(func() { c.post("/b/b", "title", "spam spam", "body", fmt.Sprint(i)) })
	}
	wg.Wait()
	if n := ta.count("SELECT COUNT(*) FROM threads WHERE board_id = (SELECT id FROM boards WHERE slug = 'b')"); n != 1 {
		t.Errorf("%d threads, want 1", n)
	}
}

// A 20000-character post in a non-Latin script must fit the body cap.
func TestLongNonLatinPost(t *testing.T) {
	ta := newTestApp(t, nil)
	c := ta.client()
	c.register("ivan")
	code, _ := c.post("/b/general", "title", "russian", "body", strings.Repeat("д", 20000))
	wantCode(t, code, 200, "long post")
}

// The daily backup must produce a database that opens and holds the data.
func TestBackup(t *testing.T) {
	ta := newTestApp(t, nil)
	ta.exec("INSERT INTO users (name, pass_hash, created_at) VALUES ('zoe', x'00', 0)")
	path := filepath.Join(ta.dir, "backup.db")
	ctx := context.Background()
	for range 2 { // overwriting yesterday's copy must work
		if err := backupDB(ctx, ta.a.writer, path); err != nil {
			t.Fatal(err)
		}
	}
	b, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	var n int
	if err := b.QueryRow("SELECT COUNT(*) FROM users WHERE name = 'zoe'").Scan(&n); err != nil || n != 1 {
		t.Errorf("backup: %d users, %v", n, err)
	}
}

// Unknown paths, wrong methods and the static folder get the app's own 404
// page, never a default page or a directory listing.
func TestNoDefaultPages(t *testing.T) {
	ta := newTestApp(t, nil)
	c := ta.client()
	for _, p := range []string{"/nope", "/static/", "/static/style.css", "/static/../go.mod", "/t/abc", "/t/-1", "/admin"} {
		if code, body := c.get(p); code != 404 || !strings.Contains(body, "Back to home") {
			t.Errorf("GET %s: %d %s", p, code, body)
		}
	}
	if code, body := c.send(http.MethodPut, "/b/x", nil); code != 404 || !strings.Contains(body, "Back to home") {
		t.Errorf("PUT: %d", code)
	}
	// Answered at once, not through a redirect to the cleaned path, whose
	// page would be Go's default one.
	rec := httptest.NewRecorder()
	ta.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/static/../go.mod", nil))
	if rec.Code != 404 || !strings.Contains(rec.Body.String(), "Back to home") {
		t.Errorf("unclean path: %d %s", rec.Code, rec.Body.String())
	}
}

// A body over the cap is refused with 413 before anything is stored.
func TestBodyTooLarge(t *testing.T) {
	ta := newTestApp(t, nil)
	code, _ := ta.client().post("/register", "name", strings.Repeat("a", 300<<10))
	wantCode(t, code, 413, "huge body")
}

// A new database has one section; once deleted, it does not come back.
func TestSeedBoard(t *testing.T) {
	path := filepath.Join(t.TempDir(), "forum.db")
	countBoards := func(q string) int {
		db, err := openDB(path)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var n int
		if err := db.QueryRow(q).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("DELETE FROM boards"); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := countBoards("SELECT COUNT(*) FROM boards WHERE slug = 'general'"); n != 1 {
		t.Errorf("new database: %d 'general' boards", n)
	}
	if n := countBoards("SELECT COUNT(*) FROM boards"); n != 0 {
		t.Error("deleted section came back after restart")
	}
}

// -make-admin creates the account with a working password, or promotes it.
func TestMakeAdmin(t *testing.T) {
	ta := newTestApp(t, noLimits)
	ctx := context.Background()
	pw, err := makeAdminPW(ctx, ta.a, "boss")
	if err != nil || len(pw) != 20 {
		t.Fatalf("make-admin: %q %v", pw, err)
	}
	if code, body := ta.client().login("boss", pw); code != 200 || !strings.Contains(body, "/admin") {
		t.Errorf("new admin cannot log in: %d", code)
	}
	ta.client().register("beth")
	if pw, err := makeAdminPW(ctx, ta.a, "beth"); pw != "" || err != nil {
		t.Errorf("promote existing: %q %v", pw, err)
	}
	if _, err := makeAdminPW(ctx, ta.a, "x y"); err == nil {
		t.Error("invalid name accepted")
	}
}

// SUPERUSER/SUPERPASS create the admin once; an existing account is untouched.
func TestSuperuserFromEnv(t *testing.T) {
	ta := newTestApp(t, noLimits)
	ensure := func(n, p string) (superuser, error) { return ensureSuperuser(context.Background(), ta.a, n, p) }
	if su, err := ensure("", ""); su != suNotSet || err != nil {
		t.Errorf("nothing set: %v %v", su, err)
	}
	for _, c := range [][2]string{{"boss", ""}, {"x y", "long-password-1"}, {"boss", "short"}} {
		if _, err := ensure(c[0], c[1]); err == nil {
			t.Errorf("accepted %q", c)
		}
	}
	if su, err := ensure("boss", "long-password-1"); su != suCreated || err != nil {
		t.Errorf("create: %v %v", su, err)
	}
	if su, _ := ensure("BOSS", "other-password-2"); su != suExistsAdmin {
		t.Errorf("existing account (any case) is ignored: %v", su)
	}
	ta.client().register("beth")
	if su, _ := ensure("beth", "long-password-1"); su != suExistsMember {
		t.Errorf("a member's account is neither changed nor promoted: %v", su)
	}
	if code, body := ta.client().login("boss", "long-password-1"); code != 200 || !strings.Contains(body, "/admin") {
		t.Errorf("superuser: %d", code)
	}
	code, _ := ta.client().login("boss", "other-password-2")
	wantCode(t, code, 401, "password changed by a second start")
}

// Admins can unban, reset passwords and delete accounts; other admins are safe.
func TestAdminManagesUsers(t *testing.T) {
	ta := newTestApp(t, noLimits)
	pw, err := makeAdminPW(context.Background(), ta.a, "boss")
	if err != nil {
		t.Fatal(err)
	}
	admin := ta.client()
	admin.login("boss", pw)
	user := ta.client()
	user.register("derek")
	user.post("/b/general", "title", "my thread", "body", "hi")
	id := ta.count("SELECT id FROM users WHERE name = 'derek'")

	if _, body := admin.get("/admin"); !strings.Contains(body, "derek") {
		t.Error("user list does not show derek")
	}

	// Ban, then unban: the account can log in again.
	admin.post("/admin/ban", "name", "derek")
	admin.post(fmt.Sprintf("/admin/users/%d/unban", id))
	code, _ := ta.client().login("derek", goodPW)
	wantCode(t, code, 200, "unbanned user login")

	// New password: shown to the admin, old sessions end, old password fails.
	code, body := admin.post(fmt.Sprintf("/admin/users/%d/password", id))
	const marker = "New password for derek: "
	i := strings.Index(body, marker)
	if i < 0 {
		t.Fatalf("reset password: %d %s", code, body)
	}
	newPW := body[i+len(marker) : i+len(marker)+20]
	if _, body := user.get("/"); strings.Contains(body, "/notices") {
		t.Error("old session survived password reset")
	}
	code, _ = ta.client().login("derek", newPW)
	wantCode(t, code, 200, "new password")
	code, _ = ta.client().login("derek", goodPW)
	wantCode(t, code, 401, "old password")

	// Delete needs the checkbox, then removes the account and its content.
	code, _ = admin.post(fmt.Sprintf("/admin/users/%d/delete", id))
	wantCode(t, code, 400, "delete without confirm")
	admin.post(fmt.Sprintf("/admin/users/%d/delete", id), "confirm", "yes")
	if n := ta.count("SELECT COUNT(*) FROM users WHERE name = 'derek'") + ta.count("SELECT COUNT(*) FROM threads"); n != 0 {
		t.Error("deleted account or its threads remain")
	}

	// Admin accounts cannot be deleted or reset through the site.
	adminID := ta.count("SELECT id FROM users WHERE name = 'boss'")
	code, _ = admin.post(fmt.Sprintf("/admin/users/%d/delete", adminID), "confirm", "yes")
	wantCode(t, code, 404, "delete admin")
	code, _ = admin.post(fmt.Sprintf("/admin/users/%d/password", adminID))
	wantCode(t, code, 404, "reset admin password")

	// Regular users cannot use any of it.
	other := ta.client()
	other.register("eve")
	code, _ = other.post(fmt.Sprintf("/admin/users/%d/delete", adminID), "confirm", "yes")
	wantCode(t, code, 404, "member deletes admin")
}

func TestDates(t *testing.T) {
	for ts, want := range map[int64]string{
		0:             "1970-01-01 00:00",
		951_782_400:   "2000-02-29 00:00",
		1_700_000_000: "2023-11-14 22:13",
	} {
		if got := fmtDate(ts); got != want {
			t.Errorf("fmtDate(%d) = %s, want %s", ts, got, want)
		}
	}
}

// startServer runs serve on ln until the test ends.
func startServer(t *testing.T, ta *testApp, ln net.Listener, trustProxy bool) {
	t.Helper()
	startServerLimit(t, ta, ln, trustProxy, maxConns)
}

func startServerLimit(t *testing.T, ta *testApp, ln net.Listener, trustProxy bool, limit int) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, ln, trustProxy, ta.h, limit) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
}

// roundTrip sends raw bytes and returns all the server answered.
func roundTrip(t *testing.T, network, addr, raw string) string {
	t.Helper()
	c, err := net.Dial(network, addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(c, raw); err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(c)
	return string(b)
}

const proxyHealthz = "PROXY TCP6 fc00:dead:beef:4dad::0:2a ::1 65535 42\r\n" +
	"GET /healthz HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n"

// Through the real HTTP server: no Date header (clock-skew fingerprint), a
// large form still arrives whole, and a PROXY line is not trusted on TCP.
func TestRealServer(t *testing.T) {
	ta := newTestApp(t, nil)
	ln, trust, err := listen("127.0.0.1:0")
	if err != nil || trust {
		t.Fatalf("listen: %v (trust %v)", err, trust)
	}
	addr := ln.Addr().String()
	startServer(t, ta, ln, trust)

	body := "csrf=x&name=" + strings.Repeat("a", 100<<10)
	res := roundTrip(t, "tcp", addr, fmt.Sprintf("POST /register HTTP/1.1\r\nHost: x\r\nConnection: close\r\n"+
		"Cookie: csrf=%s\r\nContent-Type: application/x-www-form-urlencoded\r\nContent-Length: %d\r\n\r\n%s",
		strings.Repeat("y", 64), len(body), body))
	// The whole body was read and the (wrong) CSRF token checked.
	if !strings.HasPrefix(res, "HTTP/1.1 403") {
		t.Errorf("large form: %.200s", res)
	}
	if strings.Contains(strings.ToLower(res), "\r\ndate:") {
		t.Errorf("Date header sent: %.400s", res)
	}

	// On TCP anyone could send a PROXY line with a made-up circuit: it is
	// read as (bad) HTTP.
	if res := roundTrip(t, "tcp", addr, proxyHealthz); !strings.HasPrefix(res, "HTTP/1.1 400") {
		t.Errorf("PROXY trusted on TCP: %.200s", res)
	}

	if code := healthcheck(addr); code != 0 {
		t.Errorf("healthcheck: %d", code)
	}
}

// On the Unix socket, which only Tor reaches, the PROXY line is read and
// taken off before the request; a broken one drops the connection.
func TestProxyLineOnUnixSocket(t *testing.T) {
	ta := newTestApp(t, nil)
	path := filepath.Join(ta.dir, "forum.sock")
	ln, trust, err := listen("unix:" + path)
	if err != nil || !trust {
		t.Fatalf("listen: %v (trust %v)", err, trust)
	}
	startServer(t, ta, ln, trust)

	for _, c := range []struct{ sent, want string }{
		{proxyHealthz, "HTTP/1.1 200"},
		// The healthcheck sends no PROXY line.
		{"GET /healthz HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n", "HTTP/1.1 200"},
		{"PROXY " + strings.Repeat("x", 200), ""},
	} {
		res := roundTrip(t, "unix", path, c.sent)
		if !strings.HasPrefix(res, c.want) || (c.want == "" && res != "") {
			t.Errorf("%q: %.200s", c.want, res)
		}
	}
	if code := healthcheck("unix:" + path); code != 0 {
		t.Errorf("healthcheck: %d", code)
	}
}

// The circuit is the PROXY line's source address. If the parser took the
// wrong word, every Tor visitor would share one login bucket.
func TestProxyLineParsing(t *testing.T) {
	read := func(s string) (string, error) { return readProxyLine(bufio.NewReader(strings.NewReader(s))) }
	if c, err := read("PROXY TCP6 fc00:dead:beef:4dad::0:2a ::1 65535 42\r\nGET /"); c != "fc00:dead:beef:4dad::0:2a" || err != nil {
		t.Errorf("TCP6: %q %v", c, err)
	}
	if c, err := read("GET / HTTP/1.1\r\n"); c != "" || err != nil {
		t.Errorf("no PROXY line: %q %v", c, err)
	}
	if c, err := read("PROXY UNKNOWN\r\n"); c != "" || err != nil {
		t.Errorf("UNKNOWN: %q %v", c, err)
	}
	if _, err := read("PROXY " + strings.Repeat("x", 200) + "\r\n"); err == nil {
		t.Error("line past 107 bytes accepted")
	}
	if _, err := read("PROXY TCP6 a b 1 2\n"); err == nil {
		t.Error("no CR accepted")
	}
}

// Pages read through query_only connections: they cannot change data.
func TestReadersCannotWrite(t *testing.T) {
	ta := newTestApp(t, nil)
	if _, err := ta.a.readers.Exec("DELETE FROM boards"); err == nil {
		t.Error("reader deleted rows")
	}
	if n := ta.count("SELECT COUNT(*) FROM boards"); n != 1 {
		t.Errorf("%d boards", n)
	}
}

// Pages keep loading while the writer is busy.
func TestReadsDoNotWaitForWriter(t *testing.T) {
	ta := newTestApp(t, nil)
	// Holds the only writer connection until the test ends.
	tx, err := ta.a.writer.BeginTx(context.Background(), &sql.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	done := make(chan int, 1)
	go func() { code, _ := ta.client().get("/"); done <- code }()
	select {
	case code := <-done:
		wantCode(t, code, 200, "page while writer busy")
	case <-time.After(5 * time.Second):
		t.Fatal("page waited for the writer")
	}
}

// The stylesheet is inside the page, and the CSP allows exactly it: its
// hash must match what the browser sees between the tags.
func TestStylesheetInline(t *testing.T) {
	ta := newTestApp(t, nil)
	rec := httptest.NewRecorder()
	ta.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	_, rest, _ := strings.Cut(rec.Body.String(), "<style>")
	style, _, ok := strings.Cut(rest, "</style>")
	if !ok || !strings.Contains(style, "body") {
		t.Fatalf("no stylesheet in page")
	}
	sum := sha256.Sum256([]byte(style))
	want := "style-src 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
	if got := rec.Header().Get("Content-Security-Policy"); !strings.Contains(got, want) {
		t.Errorf("CSP %q lacks %q", got, want)
	}
}

// Pages go gzipped to browsers that ask, and a reload of an unchanged page
// gets an empty 304.
func TestGzipAndETag(t *testing.T) {
	ta := newTestApp(t, nil)
	get := func(hdr ...string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		rec := httptest.NewRecorder()
		ta.h.ServeHTTP(rec, req)
		return rec
	}
	plain := get()
	if plain.Header().Get("Content-Encoding") != "" || !strings.Contains(plain.Body.String(), "</html>") {
		t.Fatalf("plain page: %q", plain.Header().Get("Content-Encoding"))
	}
	gz := get("Accept-Encoding", "br, gzip")
	if gz.Header().Get("Content-Encoding") != "gzip" || gz.Header().Get("Vary") != "Accept-Encoding" {
		t.Fatalf("gzip headers: %v", gz.Header())
	}
	zr, err := gzip.NewReader(gz.Body)
	if err != nil {
		t.Fatal(err)
	}
	page, err := io.ReadAll(zr)
	if err != nil || !strings.Contains(string(page), "</html>") {
		t.Fatalf("gunzip: %v", err)
	}
	if no := get("Accept-Encoding", "gzip;q=0"); no.Header().Get("Content-Encoding") != "" {
		t.Error("gzip sent despite q=0")
	}
	tag := plain.Header().Get("ETag")
	if tag == "" || gz.Header().Get("ETag") != tag {
		t.Fatalf("ETag %q, gzipped %q", tag, gz.Header().Get("ETag"))
	}
	again := get("If-None-Match", tag)
	if again.Code != http.StatusNotModified || again.Body.Len() != 0 {
		t.Errorf("reload: %d, %d bytes", again.Code, again.Body.Len())
	}
	if other := get("If-None-Match", `W/"other"`); other.Code != 200 {
		t.Errorf("other tag: %d", other.Code)
	}
}

// The token in pages changes every time, yet each one is accepted; the
// bare cookie value is not a valid form token.
func TestCSRFMasked(t *testing.T) {
	ta := newTestApp(t, nil)
	c := ta.client()
	_, p1 := c.get("/login")
	_, p2 := c.get("/login")
	field := regexp.MustCompile(`name="csrf" value="([0-9a-f]{128})"`)
	m1, m2 := field.FindStringSubmatch(p1), field.FindStringSubmatch(p2)
	if m1 == nil || m2 == nil || m1[1] == m2[1] {
		t.Fatalf("masked tokens: %v %v", m1, m2)
	}
	for _, tok := range []string{m1[1], m2[1]} {
		if code, _ := c.post("/login", "csrf", tok, "name", "x", "password", "y"); code == 403 {
			t.Errorf("masked token %s refused", tok[:8])
		}
	}
	c.mu.Lock()
	raw := c.jar["csrf"]
	c.mu.Unlock()
	if code, _ := c.post("/login", "csrf", raw, "name", "x", "password", "y"); code != 403 {
		t.Errorf("bare cookie value accepted: %d", code)
	}
}

// A few posts in a row go through; past the burst the user waits for one
// interval, and the wait shown is the real one.
func TestLimiterBurst(t *testing.T) {
	l := newLimiter(15*time.Second, 3)
	for i := range 3 {
		if !l.allow("u") {
			t.Fatalf("burst refused at %d", i)
		}
	}
	if wait, ok := l.take("u"); ok || wait <= 14*time.Second || wait > 15*time.Second {
		t.Errorf("wait %v ok %v", wait, ok)
	}
	if !l.allow("v") {
		t.Error("keys share a bucket")
	}
	// burst 1 is the old "once per interval".
	one := newLimiter(time.Minute, 1)
	if !one.allow("u") || one.allow("u") {
		t.Error("burst 1")
	}
	off := newLimiter(0, 1)
	for range 10 {
		if !off.allow("u") {
			t.Error("zero interval limited")
		}
	}
}

// Trying someone's name from one Tor circuit does not lock them out on
// another: login limits follow the circuit, not the name.
func TestLoginLimitPerCircuit(t *testing.T) {
	// A long interval, so slow hashing in a busy test run cannot refill it.
	ta := newTestApp(t, func(a *app) { a.loginLim = newLimiter(time.Minute, 1) })
	ta.client().register("alice")
	attacker := ta.clientOn("fc00:dead:beef:4dad::0:1")
	code, _ := attacker.login("alice", "wrong-password")
	wantCode(t, code, 401, "first try")
	code, _ = attacker.login("alice", "wrong-password")
	wantCode(t, code, 429, "same circuit again")
	code, _ = ta.clientOn("fc00:dead:beef:4dad::0:2").login("alice", goodPW)
	wantCode(t, code, 200, "alice on another circuit")
}

// Sign-ups: one per circuit for a while, then a site-wide cap.
func TestRegisterLimitPerCircuit(t *testing.T) {
	ta := newTestApp(t, func(a *app) { a.regLim = newLimiter(time.Minute, 1) })
	a := ta.clientOn("c1")
	a.register("anna")
	code, _ := a.post("/register", "name", "anna2", "password", goodPW, "password2", goodPW)
	wantCode(t, code, 429, "same circuit again")
	ta.clientOn("c2").register("brian")
}

// Sending "lock" twice (a double click over a slow link) keeps it locked.
func TestLockIsNotAToggle(t *testing.T) {
	ta := newTestApp(t, noLimits)
	admin := ta.client()
	admin.register("admin")
	ta.exec("UPDATE users SET is_admin = 1 WHERE name = 'admin'")
	admin.post("/b/general", "title", "thread", "body", "hi")
	for range 2 {
		admin.post("/admin/threads/1/lock", "locked", "1")
	}
	if ta.count("SELECT locked FROM threads WHERE id = 1") != 1 {
		t.Error("second click unlocked it")
	}
	admin.post("/admin/threads/1/lock", "locked", "0")
	if ta.count("SELECT locked FROM threads WHERE id = 1") != 0 {
		t.Error("unlock")
	}
}

// A session past its expiry no longer logs anyone in, and upkeep removes it.
func TestSessionExpires(t *testing.T) {
	ta := newTestApp(t, noLimits)
	c := ta.client()
	c.register("rupert")
	ta.exec("UPDATE sessions SET expires_at = 0")
	if _, body := c.get("/"); strings.Contains(body, "rupert") {
		t.Error("expired session works")
	}
	if err := maintain(context.Background(), ta.a.writer, now()); err != nil {
		t.Fatal(err)
	}
	if n := ta.count("SELECT COUNT(*) FROM sessions"); n != 0 {
		t.Errorf("%d sessions left", n)
	}
}

func TestPagerWindow(t *testing.T) {
	show := func(page, pages int64) string {
		var s []string
		for _, n := range pageLinks(page, pages) {
			if n == 0 {
				s = append(s, "…")
			} else {
				s = append(s, fmt.Sprint(n))
			}
		}
		return strings.Join(s, " ")
	}
	for _, c := range []struct {
		page, pages int64
		want        string
	}{
		{1, 1, "1"},
		{1, 4, "1 2 3 4"},
		{1, 400, "1 2 3 … 400"},
		{200, 400, "1 … 198 199 200 201 202 … 400"},
		{400, 400, "1 … 398 399 400"},
	} {
		if got := show(c.page, c.pages); got != c.want {
			t.Errorf("pageLinks(%d, %d) = %s, want %s", c.page, c.pages, got, c.want)
		}
	}
}

// Many circuits cannot guess one account's password fast: the account's
// wrong tries in a row are capped, and a right password clears them.
func TestLoginLimitPerName(t *testing.T) {
	ta := newTestApp(t, func(a *app) {
		noLimits(a)
		a.loginNameLim = newLimiter(time.Minute, 3)
	})
	ta.client().register("alice")
	ta.client().register("bob")
	on := func(n int) *client { return ta.clientOn(fmt.Sprintf("fc00:dead:beef:4dad::0:%d", n)) }
	for n := range 3 {
		code, _ := on(n).login("alice", "wrong-password")
		wantCode(t, code, 401, "wrong try")
	}
	code, _ := on(9).login("alice", goodPW)
	wantCode(t, code, 429, "4th try from a new circuit")

	// bob: 2 wrong, then right; the count starts over.
	for n := range 2 {
		on(n).login("bob", "wrong-password")
	}
	code, _ = on(2).login("bob", goodPW)
	wantCode(t, code, 200, "right password")
	for n := range 3 {
		code, _ := on(n).login("bob", "wrong-password")
		wantCode(t, code, 401, "a right password did not clear the count")
	}
}

// Accounts created by the Rust version ($2b$ bcrypt hashes) still log in.
func TestBcrypt2bHashes(t *testing.T) {
	ta := newTestApp(t, noLimits)
	h, err := hashPassword(goodPW)
	if err != nil {
		t.Fatal(err)
	}
	// $2a$ and $2b$ differ only in how other libraries treated long
	// passwords; the hash itself is the same.
	h2b := strings.Replace(string(h), "$2a$", "$2b$", 1)
	if _, err := ta.a.writer.Exec("INSERT INTO users (name, pass_hash, created_at) VALUES ('oldie', ?, 0)", []byte(h2b)); err != nil {
		t.Fatal(err)
	}
	code, _ := ta.client().login("oldie", goodPW)
	wantCode(t, code, 200, "$2b$ login")
}

// The circuit in the PROXY line reaches the rate limits through the real
// server. If it got lost, every Tor visitor would share one sign-up bucket.
func TestCircuitReachesLimits(t *testing.T) {
	ta := newTestApp(t, func(a *app) { a.regLim = newLimiter(time.Minute, 1) })
	path := filepath.Join(ta.dir, "forum.sock")
	ln, trust, err := listen("unix:" + path)
	if err != nil {
		t.Fatal(err)
	}
	startServer(t, ta, ln, trust)
	tok := strings.Repeat("a", 64)
	register := func(circuit, name string) string {
		body := url.Values{"csrf": {maskToken(tok)}, "name": {name}, "password": {goodPW}, "password2": {goodPW}}.Encode()
		return roundTrip(t, "unix", path, fmt.Sprintf("PROXY TCP6 %s ::1 65535 42\r\n"+
			"POST /register HTTP/1.1\r\nHost: x\r\nConnection: close\r\nCookie: csrf=%s\r\n"+
			"Content-Type: application/x-www-form-urlencoded\r\nContent-Length: %d\r\n\r\n%s",
			circuit, tok, len(body), body))
	}
	for _, c := range []struct{ circuit, name, want string }{
		{"fc00:dead:beef:4dad::0:1", "anna", "HTTP/1.1 303"},
		{"fc00:dead:beef:4dad::0:2", "brian", "HTTP/1.1 303"},
		{"fc00:dead:beef:4dad::0:1", "carol", "HTTP/1.1 429"},
	} {
		if res := register(c.circuit, c.name); !strings.HasPrefix(res, c.want) {
			t.Errorf("%s on %s: want %s, got %.80s", c.name, c.circuit, c.want, res)
		}
	}
}

// With every slot taken, an idle keep-alive connection is closed to make
// room: connections left open on purpose cannot lock visitors out.
func TestIdleConnMakesRoom(t *testing.T) {
	ta := newTestApp(t, nil)
	ln, _, err := listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	startServerLimit(t, ta, ln, false, 1)

	idle, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	_ = idle.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(idle, "GET /healthz HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	res, err := http.ReadResponse(bufio.NewReader(idle), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()
	// idle now holds the only slot, waiting for its next request.
	if res := roundTrip(t, "tcp", addr, "GET /healthz HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n"); !strings.HasPrefix(res, "HTTP/1.1 200") {
		t.Errorf("new visitor locked out by an idle connection: %.80s", res)
	}
}

// Every way a connection ends gives its slot back, a dropped bad PROXY line
// included: otherwise the server would stop accepting for good.
func TestSlotsReleased(t *testing.T) {
	ta := newTestApp(t, nil)
	path := filepath.Join(ta.dir, "forum.sock")
	ln, trust, err := listen("unix:" + path)
	if err != nil {
		t.Fatal(err)
	}
	startServerLimit(t, ta, ln, trust, 1)
	for range 3 {
		if res := roundTrip(t, "unix", path, "PROXY "+strings.Repeat("x", 200)); res != "" {
			t.Fatalf("bad PROXY line answered: %.80s", res)
		}
		if res := roundTrip(t, "unix", path, proxyHealthz); !strings.HasPrefix(res, "HTTP/1.1 200") {
			t.Fatalf("slot not given back: %.80s", res)
		}
	}
}

// A request past its time limit gets a 503, not a generic 500.
func TestRequestTimeout(t *testing.T) {
	ta := newTestApp(t, nil)
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	rec := httptest.NewRecorder()
	ta.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx))
	wantCode(t, rec.Code, http.StatusServiceUnavailable, "expired request")
}

// One circuit, trying as fast as loginLim lets it, must not be able to keep
// an account's own limit empty: that would lock its owner out for good.
func TestOneCircuitCannotLockAccount(t *testing.T) {
	a := newTestApp(t, nil).a
	if a.loginNameLim.every >= a.loginLim.every || a.loginNameLim.burst < 10 {
		t.Errorf("one circuit tries every %v; the account refills every %v, burst %d",
			a.loginLim.every, a.loginNameLim.every, a.loginNameLim.burst)
	}
}

// Choosing a name that is taken must not block the next try.
func TestRegisterAfterTakenName(t *testing.T) {
	ta := newTestApp(t, nil)
	ta.clientOn("c1").register("anna")
	c := ta.clientOn("c2")
	code, _ := c.post("/register", "name", "anna", "password", goodPW, "password2", goodPW)
	wantCode(t, code, 409, "taken name")
	c.register("brenda")
}

// A second click on a slow link sends the form again: one thread, one reply,
// and both clicks land on it. The same text later, or by someone else, counts.
func TestRepeatedPost(t *testing.T) {
	ta := newTestApp(t, noLimits)
	c := ta.client()
	c.register("beth")
	for range 2 {
		code, body := c.post("/b/general", "title", "twice sent", "body", "opening")
		if code != 200 || !strings.Contains(body, "twice sent") {
			t.Errorf("thread: %d", code)
		}
	}
	for range 2 {
		code, body := c.post("/t/1", "body", "me too")
		if code != 200 || !strings.Contains(body, "me too") {
			t.Errorf("reply: %d", code)
		}
	}
	threads, posts := "SELECT COUNT(*) FROM threads", "SELECT COUNT(*) FROM posts"
	if nt, np := ta.count(threads), ta.count(posts); nt != 1 || np != 2 {
		t.Errorf("after double clicks: %d threads, %d posts; want 1, 2", nt, np)
	}
	other := ta.client()
	other.register("carl")
	other.post("/t/1", "body", "me too")
	c.post("/b/general", "title", "another thread", "body", "opening")
	ta.exec("UPDATE posts SET created_at = created_at - 120")
	c.post("/t/1", "body", "me too")
	if nt, np := ta.count(threads), ta.count(posts); nt != 2 || np != 5 {
		t.Errorf("real posts: %d threads, %d posts; want 2, 5", nt, np)
	}
}

// A password reset while a login with the old password waits for its bcrypt
// check: that login must not end up with a session.
func TestResetDuringLogin(t *testing.T) {
	ta := newTestApp(t, noLimits)
	ta.client().register("eve")
	c := ta.client()
	c.csrf()
	for range cap(ta.a.pwSlots) { // hold every slot: the login waits
		ta.a.pwSlots <- struct{}{}
	}
	done := make(chan int, 1)
	go func() { code, _ := c.login("eve", goodPW); done <- code }()
	time.Sleep(200 * time.Millisecond) // it has read the old hash by now
	hash, err := hashPassword("another password")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := setPassword(context.Background(), ta.a.writer, ta.count("SELECT id FROM users"), hash); err != nil {
		t.Fatal(err)
	}
	for range cap(ta.a.pwSlots) {
		<-ta.a.pwSlots
	}
	wantCode(t, <-done, 401, "old password after a reset")
	if n := ta.count("SELECT COUNT(*) FROM sessions"); n != 0 {
		t.Errorf("%d sessions survived the reset", n)
	}
}

func TestVisibleText(t *testing.T) {
	for s, want := range map[string]bool{
		"abc": true, "café": true, "日本語": true, "🙂🙂🙂": true, "a\u200bb": true,
		"\u200b\u200b\u200b": false, "\u200b \u200b": false, "\u3164\u3164\u3164": false, "\u2800\u2800\u2800": false,
	} {
		if _, ok := cleanText(s, 3, 120); ok != want {
			t.Errorf("cleanText(%+q) = %v, want %v", s, ok, want)
		}
	}
	if _, ok := cleanText("", 0, 200); !ok {
		t.Error("empty optional text refused")
	}
}

// Pages past the last are a 404, numbers that overflow the offset included.
func TestPagePastEnd(t *testing.T) {
	ta := newTestApp(t, noLimits)
	c := ta.client()
	c.register("admin")
	ta.exec("UPDATE users SET is_admin = 1")
	c.post("/b/general", "title", "thread", "body", "hi")
	for _, p := range []string{"/b/general", "/t/1", "/admin"} {
		code, _ := c.get(p + "?p=1")
		wantCode(t, code, 200, p+" first page")
		for _, n := range []string{"2", "9223372036854775807"} {
			code, _ := c.get(p + "?p=" + n)
			wantCode(t, code, 404, p+" page "+n)
		}
	}
}
