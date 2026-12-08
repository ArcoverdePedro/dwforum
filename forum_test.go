package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type client struct {
	t   *testing.T
	srv *httptest.Server
	c   *http.Client
}

func newTestApp(t *testing.T) (*app, *httptest.Server) {
	t.Helper()
	db, err := openDB(filepath.Join(t.TempDir(), "forum.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	a, err := newApp(db, config{title: "Teste", regOpen: true})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.routes())
	t.Cleanup(srv.Close)
	return a, srv
}

func newClient(t *testing.T, srv *httptest.Server) *client {
	jar, _ := cookiejar.New(nil)
	return &client{t: t, srv: srv, c: &http.Client{Jar: jar}}
}

func (c *client) get(path string) (int, string) {
	c.t.Helper()
	resp, err := c.c.Get(c.srv.URL + path)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func (c *client) csrf() string {
	u, _ := url.Parse(c.srv.URL)
	for _, ck := range c.c.Jar.Cookies(u) {
		if ck.Name == "csrf" {
			return ck.Value
		}
	}
	c.get("/") // obtain a token
	return c.csrf()
}

func (c *client) post(path string, form url.Values) (int, string) {
	c.t.Helper()
	if form.Get("csrf") == "" {
		form.Set("csrf", c.csrf())
	}
	resp, err := c.c.PostForm(c.srv.URL+path, form)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func (c *client) register(name string) {
	c.t.Helper()
	code, body := c.post("/register", url.Values{"name": {name}, "password": {"correct horse battery"}, "password2": {"correct horse battery"}})
	if code != 200 || !strings.Contains(body, name) {
		c.t.Fatalf("register %s: %d %s", name, code, body)
	}
}

func TestForumFlow(t *testing.T) {
	a, srv := newTestApp(t)
	admin := newClient(t, srv)
	admin.register("admin")
	if _, err := a.db.Exec(`UPDATE users SET is_admin = 1 WHERE name = 'admin'`); err != nil {
		t.Fatal(err)
	}

	if code, _ := admin.post("/admin/boards", url.Values{"slug": {"avisos"}, "name": {"Avisos"}, "description": {"Recados"}}); code != 200 {
		t.Fatalf("create board: %d", code)
	}

	a.regLimit = newLimiter(0)
	user := newClient(t, srv)
	user.register("alice")

	// Regular users cannot reach admin pages.
	if code, _ := user.get("/admin"); code != 404 {
		t.Fatalf("non-admin got /admin: %d", code)
	}

	code, body := user.post("/b/geral", url.Values{"title": {"Olá mundo"}, "body": {"<script>alert(1)</script>"}})
	if code != 200 || !strings.Contains(body, "Olá mundo") {
		t.Fatalf("new thread: %d %s", code, body)
	}
	if strings.Contains(body, "<script>") || !strings.Contains(body, "&lt;script&gt;") {
		t.Fatal("post body was not escaped")
	}

	code, body = user.post("/t/1", url.Values{"body": {"segunda mensagem"}})
	if code != 200 || !strings.Contains(body, "segunda mensagem") {
		t.Fatalf("reply: %d %s", code, body)
	}

	// Anonymous visitors can read but not post.
	anon := newClient(t, srv)
	if code, body := anon.get("/b/geral"); code != 200 || !strings.Contains(body, "Olá mundo") {
		t.Fatalf("anon board view: %d", code)
	}
	if code, body := anon.post("/t/1", url.Values{"body": {"spam"}}); code != 200 || !strings.Contains(body, "Entrar") {
		t.Fatalf("anon reply should redirect to login: %d", code)
	}

	// Admin locks the thread; user can no longer reply.
	admin.post("/admin/threads/1/lock", url.Values{})
	if code, _ := user.post("/t/1", url.Values{"body": {"depois de trancar"}}); code != 403 {
		t.Fatalf("reply to locked thread: %d", code)
	}

	// Ban with purge removes the user's content and session.
	admin.post("/admin/ban", url.Values{"name": {"alice"}, "purge": {"yes"}})
	if code, _ := user.get("/t/1"); code != 404 {
		t.Fatalf("purged thread still visible: %d", code)
	}
	if _, body := user.get("/"); strings.Contains(body, "alice") {
		t.Fatal("banned user still logged in")
	}
	if code, _ := user.post("/login", url.Values{"name": {"alice"}, "password": {"correct horse battery"}}); code != 401 {
		t.Fatalf("banned user could log in: %d", code)
	}
}

func TestCSRFRejected(t *testing.T) {
	_, srv := newTestApp(t)
	c := newClient(t, srv)
	code, _ := c.post("/register", url.Values{"csrf": {"wrong"}, "name": {"bob"}, "password": {"0123456789"}, "password2": {"0123456789"}})
	if code != 403 {
		t.Fatalf("expected 403, got %d", code)
	}
}

func TestPostCooldown(t *testing.T) {
	a, srv := newTestApp(t)
	a.cfg.postCooldown = 60e9
	a.postLim = newLimiter(a.cfg.postCooldown)
	if _, err := a.db.Exec(`INSERT INTO boards (slug, name) VALUES ('b', 'B')`); err != nil {
		t.Fatal(err)
	}
	c := newClient(t, srv)
	c.register("carol")
	if code, _ := c.post("/b/b", url.Values{"title": {"um"}, "body": {"x"}}); code != 400 {
		t.Fatalf("short title should fail: %d", code)
	}
	if code, _ := c.post("/b/b", url.Values{"title": {"primeiro"}, "body": {"x"}}); code != 200 {
		t.Fatalf("first post: %d", code)
	}
	if code, _ := c.post("/b/b", url.Values{"title": {"segundo"}, "body": {"x"}}); code != 429 {
		t.Fatalf("expected cooldown 429, got %d", code)
	}
}

func TestSecurityHeaders(t *testing.T) {
	_, srv := newTestApp(t)
	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	csp := resp.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'none'") || strings.Contains(csp, "script-src") {
		t.Fatalf("unexpected CSP: %q", csp)
	}
	if resp.Header.Get("Referrer-Policy") != "no-referrer" {
		t.Fatal("missing Referrer-Policy")
	}
	for _, h := range []string{"Date", "Server", "X-Powered-By"} {
		if _, ok := resp.Header[h]; ok {
			t.Fatalf("response leaks header %s", h)
		}
	}
}

func TestLoginWrongPassword(t *testing.T) {
	_, srv := newTestApp(t)
	c := newClient(t, srv)
	c.register("dave")
	other := newClient(t, srv)
	if code, _ := other.post("/login", url.Values{"name": {"dave"}, "password": {"wrong password!"}}); code != 401 {
		t.Fatalf("expected 401, got %d", code)
	}
	if code, _ := other.post("/login", url.Values{"name": {"nobody"}, "password": {"whatever123"}}); code != 401 {
		t.Fatalf("expected 401 for unknown user, got %d", code)
	}
}

// A name no account can have is refused before the rate limiter stores it,
// so a flood of huge random names cannot fill memory.
func TestLoginInvalidNameNotStored(t *testing.T) {
	a, srv := newTestApp(t)
	c := newClient(t, srv)
	if code, _ := c.post("/login", url.Values{"name": {strings.Repeat("x", 300)}, "password": {"whatever123"}}); code != 401 {
		t.Fatalf("expected 401, got %d", code)
	}
	if n := len(a.loginLim.last); n != 0 {
		t.Fatalf("limiter stored %d invalid names", n)
	}
}

// Deleting an opening post or a board must also remove other users' replies.
// This relies on ON DELETE CASCADE, which only works with foreign_keys(1).
func TestDeleteCascades(t *testing.T) {
	a, srv := newTestApp(t)
	admin := newClient(t, srv)
	admin.register("admin")
	_, err := a.db.Exec(`UPDATE users SET is_admin = 1 WHERE name = 'admin'`)
	must(t, err)
	a.regLimit = newLimiter(0)
	bob := newClient(t, srv)
	bob.register("bob")
	admin.post("/admin/boards", url.Values{"slug": {"geral"}, "name": {"Geral"}})

	countPosts := func() int {
		var n int
		if err := a.db.QueryRow(`SELECT COUNT(*) FROM posts`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// Thread by admin, reply by bob; deleting the opening post removes both.
	admin.post("/b/geral", url.Values{"title": {"primeiro"}, "body": {"abre"}})
	bob.post("/t/1", url.Values{"body": {"resposta"}})
	if n := countPosts(); n != 2 {
		t.Fatalf("setup: %d posts", n)
	}
	var first int64
	must(t, a.db.QueryRow(`SELECT MIN(id) FROM posts WHERE thread_id = 1`).Scan(&first))
	admin.post(fmt.Sprintf("/admin/posts/%d/delete", first), url.Values{})
	if n := countPosts(); n != 0 {
		t.Fatalf("deleting the opening post left %d posts", n)
	}

	// Deleting a board removes its threads and every post in them.
	admin.post("/b/geral", url.Values{"title": {"segundo"}, "body": {"abre"}})
	bob.post("/t/2", url.Values{"body": {"resposta"}})
	var boardID int64
	must(t, a.db.QueryRow(`SELECT id FROM boards WHERE slug = 'geral'`).Scan(&boardID))
	admin.post(fmt.Sprintf("/admin/boards/%d/delete", boardID), url.Values{"confirm": {"yes"}})
	var threads int
	must(t, a.db.QueryRow(`SELECT COUNT(*) FROM threads`).Scan(&threads))
	if n := countPosts(); n != 0 || threads != 0 {
		t.Fatalf("deleting the board left %d threads, %d posts", threads, n)
	}
}

// Parallel posts must not slip past the cooldown.
func TestPostCooldownParallel(t *testing.T) {
	a, srv := newTestApp(t)
	a.postLim = newLimiter(60e9)
	_, err := a.db.Exec(`INSERT INTO boards (slug, name) VALUES ('b', 'B')`)
	must(t, err)
	c := newClient(t, srv)
	c.register("eve")
	tok := c.csrf()
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := c.c.PostForm(srv.URL+"/b/b", url.Values{"csrf": {tok}, "title": {"spam spam"}, "body": {"x"}})
			if err == nil {
				_ = resp.Body.Close()
			}
		}()
	}
	wg.Wait()
	var n int
	must(t, a.db.QueryRow(`SELECT COUNT(*) FROM threads`).Scan(&n))
	if n != 1 {
		t.Fatalf("expected 1 thread despite parallel posts, got %d", n)
	}
}

// A 20000-character post in a non-Latin script must fit the body cap.
func TestLongNonLatinPost(t *testing.T) {
	a, srv := newTestApp(t)
	_, err := a.db.Exec(`INSERT INTO boards (slug, name) VALUES ('b', 'B')`)
	must(t, err)
	c := newClient(t, srv)
	c.register("ivan")
	if code, _ := c.post("/b/b", url.Values{"title": {"russo"}, "body": {strings.Repeat("д", 20000)}}); code != 200 {
		t.Fatalf("long Cyrillic post: %d", code)
	}
}

// The daily backup must produce a database that opens and holds the data.
func TestBackup(t *testing.T) {
	a, _ := newTestApp(t)
	if _, err := a.db.Exec(`INSERT INTO users (name, pass_hash, created_at) VALUES ('zoe', x'00', 0)`); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "backup.db")
	if err := backupDB(a.db, path); err != nil {
		t.Fatal(err)
	}
	if err := backupDB(a.db, path); err != nil { // overwriting yesterday's copy must work
		t.Fatal(err)
	}
	b, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	var n int
	if err := b.QueryRow(`SELECT COUNT(*) FROM users WHERE name = 'zoe'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("backup missing data: n=%d err=%v", n, err)
	}
}

// Unknown paths, wrong methods and the static folder get the app's own 404
// page, never Go's default pages or a directory listing.
func TestNoDefaultPages(t *testing.T) {
	_, srv := newTestApp(t)
	c := newClient(t, srv)
	for _, p := range []string{"/nope", "/static/", "/static/nope.css", "/static/../go.mod"} {
		if code, body := c.get(p); code != 404 || !strings.Contains(body, "Voltar ao início") {
			t.Fatalf("GET %s: %d %q", p, code, body)
		}
	}
	req, _ := http.NewRequest(http.MethodPut, srv.URL+"/b/x", nil)
	resp, err := c.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("PUT: %d", resp.StatusCode)
	}
	resp, err = c.c.Get(srv.URL + "/static/style.css")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/css") {
		t.Fatalf("style.css: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
}

// A body over the cap is refused with 413 before anything is stored.
func TestBodyTooLarge(t *testing.T) {
	_, srv := newTestApp(t)
	c := newClient(t, srv)
	if code, _ := c.post("/register", url.Values{"name": {strings.Repeat("a", 300<<10)}}); code != 413 {
		t.Fatalf("expected 413, got %d", code)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// A new database has one section; once deleted, it does not come back.
func TestSeedBoard(t *testing.T) {
	path := filepath.Join(t.TempDir(), "forum.db")
	db, err := openDB(path)
	must(t, err)
	var n int
	must(t, db.QueryRow(`SELECT COUNT(*) FROM boards WHERE slug = 'geral'`).Scan(&n))
	if n != 1 {
		t.Fatalf("new database has %d 'geral' sections", n)
	}
	_, err = db.Exec(`DELETE FROM boards`)
	must(t, err)
	must(t, db.Close())
	db, err = openDB(path)
	must(t, err)
	defer db.Close()
	must(t, db.QueryRow(`SELECT COUNT(*) FROM boards`).Scan(&n))
	if n != 0 {
		t.Fatal("deleted section came back after restart")
	}
}

// -make-admin creates the account with a working password, or promotes it.
func TestMakeAdmin(t *testing.T) {
	a, srv := newTestApp(t)
	pw, err := makeAdmin(a.db, "chefe")
	must(t, err)
	if len(pw) != 20 {
		t.Fatalf("password %q", pw)
	}
	c := newClient(t, srv)
	if code, body := c.post("/login", url.Values{"name": {"chefe"}, "password": {pw}}); code != 200 || !strings.Contains(body, "admin") {
		t.Fatalf("new admin cannot log in: %d", code)
	}
	newClient(t, srv).register("bia")
	if pw, err := makeAdmin(a.db, "bia"); err != nil || pw != "" {
		t.Fatalf("promote existing: %q %v", pw, err)
	}
	if _, err := makeAdmin(a.db, "x y"); err == nil {
		t.Fatal("invalid name accepted")
	}
}

// Admins can unban, reset passwords and delete accounts; other admins are safe.
func TestAdminManagesUsers(t *testing.T) {
	a, srv := newTestApp(t)
	pw, err := makeAdmin(a.db, "chefe")
	must(t, err)
	admin := newClient(t, srv)
	admin.post("/login", url.Values{"name": {"chefe"}, "password": {pw}})
	a.loginLim = newLimiter(0) // this test logs in as davi several times in a row
	user := newClient(t, srv)
	user.register("davi")
	user.post("/b/geral", url.Values{"title": {"meu tópico"}, "body": {"oi"}})
	var id int64
	must(t, a.db.QueryRow(`SELECT id FROM users WHERE name = 'davi'`).Scan(&id))

	if _, body := admin.get("/admin"); !strings.Contains(body, "davi") {
		t.Fatal("user list does not show davi")
	}

	// Ban, then unban: the account can log in again.
	admin.post("/admin/ban", url.Values{"name": {"davi"}})
	admin.post(fmt.Sprintf("/admin/users/%d/unban", id), url.Values{})
	if code, _ := newClient(t, srv).post("/login", url.Values{"name": {"davi"}, "password": {"correct horse battery"}}); code != 200 {
		t.Fatalf("unbanned user cannot log in: %d", code)
	}

	// New password: shown to the admin, old sessions end, old password fails.
	code, body := admin.post(fmt.Sprintf("/admin/users/%d/password", id), url.Values{})
	i := strings.Index(body, "Nova senha de davi: ")
	if code != 200 || i < 0 {
		t.Fatalf("reset password: %d", code)
	}
	newPw := body[i+len("Nova senha de davi: ") : i+len("Nova senha de davi: ")+20]
	if _, body := user.get("/"); strings.Contains(body, "davi") {
		t.Fatal("old session survived password reset")
	}
	if code, _ := newClient(t, srv).post("/login", url.Values{"name": {"davi"}, "password": {newPw}}); code != 200 {
		t.Fatalf("new password does not work: %d", code)
	}

	// Delete needs the checkbox, then removes the account and its content.
	if code, _ := admin.post(fmt.Sprintf("/admin/users/%d/delete", id), url.Values{}); code != 400 {
		t.Fatalf("delete without confirm: %d", code)
	}
	admin.post(fmt.Sprintf("/admin/users/%d/delete", id), url.Values{"confirm": {"yes"}})
	var users, threads int
	must(t, a.db.QueryRow(`SELECT COUNT(*) FROM users WHERE name = 'davi'`).Scan(&users))
	must(t, a.db.QueryRow(`SELECT COUNT(*) FROM threads`).Scan(&threads))
	if users != 0 || threads != 0 {
		t.Fatalf("after delete: %d users, %d threads", users, threads)
	}

	// Admin accounts cannot be deleted or reset through the site.
	var adminID int64
	must(t, a.db.QueryRow(`SELECT id FROM users WHERE name = 'chefe'`).Scan(&adminID))
	if code, _ := admin.post(fmt.Sprintf("/admin/users/%d/delete", adminID), url.Values{"confirm": {"yes"}}); code != 404 {
		t.Fatalf("deleting an admin: %d", code)
	}
	if code, _ := admin.post(fmt.Sprintf("/admin/users/%d/password", adminID), url.Values{}); code != 404 {
		t.Fatalf("resetting an admin password: %d", code)
	}

	// Regular users cannot use any of it.
	if code, _ := user.post(fmt.Sprintf("/admin/users/%d/delete", adminID), url.Values{"confirm": {"yes"}}); code != 404 {
		t.Fatalf("non-admin reached delete: %d", code)
	}
}
