package main

// Attacks that once worked.

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// 100,000 characters, not a post's 20,000: far apart from linear time.
func TestMalformedLinksAreFast(t *testing.T) {
	for _, s := range []string{"http://[", "http:///"} {
		start := time.Now()
		formatText(strings.Repeat(s, 100000/len(s)), nil)
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("%q repeated took %v", s, d)
		}
	}
	if out := string(formatText("http:/// then http://ok.example/a", nil)); !strings.Contains(out, `href="http://ok.example/a"`) {
		t.Errorf("link after a malformed one: %s", out)
	}
}

// onDisk: some file of the database at path still holds text, in any case.
func onDisk(t *testing.T, path, text string) bool {
	t.Helper()
	files, err := filepath.Glob(path + "*")
	if err != nil || len(files) == 0 {
		t.Fatalf("no database at %s (%v)", path, err)
	}
	for _, f := range files {
		b, err := os.ReadFile(f) // #nosec G304 -- files of the test's own temporary directory
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(bytes.ToLower(b), []byte(text)) {
			return true
		}
	}
	return false
}

func TestDeletedTextLeavesDisk(t *testing.T) {
	ta := newTestApp(t, noLimits)
	ta.member("anna")
	ctx, path := context.Background(), filepath.Join(ta.dir, "forum.db")
	id, err := createThread(ctx, ta.a.writer, 1, 1, "Plain", "opening", nil)
	if err != nil {
		t.Fatal(err)
	}
	post, _, err := createPost(ctx, ta.a.writer, id, 1, "zanzibarmarker "+strings.Repeat("pad ", 200))
	if err != nil {
		t.Fatal(err)
	}
	gone, err := createThread(ctx, ta.a.writer, 1, 1, "Timbuktumarker", "opening of another", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !onDisk(t, path, "zanzibarmarker") || !onDisk(t, path, "timbuktumarker") {
		t.Fatal("the test does not see the text before it is deleted")
	}
	if _, _, _, err := deletePost(ctx, ta.a.writer, post, false); err != nil {
		t.Fatal(err)
	}
	ta.exec("DELETE FROM threads WHERE id = " + strconv.FormatInt(gone, 10))
	if err := maintain(ctx, ta.a.writer, now()); err != nil {
		t.Fatal(err)
	}
	// The index keeps words in pieces, without what they share with the one before.
	for _, text := range []string{"zanzibarmarker", "anzibarmarker", "timbuktumarker", "imbuktumarker"} {
		if onDisk(t, path, text) {
			t.Errorf("%q is still on disk", text)
		}
	}
}

// What earlier versions left in the file goes away with the update.
func TestUpdateScrubsDeletedText(t *testing.T) {
	path := filepath.Join(t.TempDir(), "forum.db")
	v1(t, path)
	db, err := sql.Open("sqlite", dsn(path, "journal_mode(WAL)"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO posts (thread_id, user_id, body, created_at) VALUES (1, 1, 'zanzibarmarker', 1);
		DELETE FROM posts WHERE body = 'zanzibarmarker'`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	if !onDisk(t, path, "zanzibarmarker") {
		t.Fatal("nothing left behind: the test proves nothing")
	}
	if db, err = openDB(path); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if onDisk(t, path, "zanzibarmarker") {
		t.Error("still on disk after the update")
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM posts_fts WHERE posts_fts MATCH 'yesteryear'`).Scan(&n); err != nil || n != 1 {
		t.Errorf("search after the update: %d (%v)", n, err)
	}
}

// Connections that ask for a huge page and never read it cannot take all the
// memory, and normal pages still come.
func TestUnreadPagesAreBounded(t *testing.T) {
	ta := newTestApp(t, noLimits)
	ta.member("anna")
	ctx := context.Background()
	id, err := createThread(ctx, ta.a.writer, 1, 1, "Big", strings.Repeat(`"`, 20000), nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range perPage - 1 {
		if _, _, err := createPost(ctx, ta.a.writer, id, 1, strings.Repeat(`"`, 19990)+strconv.Itoa(i)); err != nil {
			t.Fatal(err)
		}
	}
	sock := filepath.Join(ta.dir, "forum.sock")
	ln, trust, err := listen("unix:" + sock)
	if err != nil {
		t.Fatal(err)
	}
	startServer(t, ta, ln, trust)
	big := fmt.Sprintf("GET /t/%d HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n", id)
	refused := make(chan bool, 40)
	for range 40 {
		c, err := net.Dial("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if _, err := io.WriteString(c, big); err != nil {
			t.Fatal(err)
		}
		go func() { // reads the status line only
			b := make([]byte, 12)
			_, _ = io.ReadFull(c, b)
			refused <- string(b) == "HTTP/1.1 503"
		}()
	}
	n := 0
	for range 40 {
		if <-refused {
			n++
		}
	}
	if n == 0 || n == 40 {
		t.Errorf("%d of 40 huge pages refused, want some", n)
	}
	if res := roundTrip(t, "unix", sock, "GET / HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n"); !strings.HasPrefix(res, "HTTP/1.1 200") {
		t.Errorf("front page meanwhile: %.60s", res)
	}
}

// Pages are limited per circuit: the proof of work is paid once per circuit,
// so a few circuits must not be able to keep every build slot busy.
func TestPageLimitPerCircuit(t *testing.T) {
	ta := newTestApp(t, func(a *app) { a.pageLim = newLimiter(time.Hour, 3) })
	c := ta.clientOn("one")
	for range 3 {
		code, _ := c.get("/")
		wantCode(t, code, http.StatusOK, "within the limit")
	}
	for _, path := range []string{"/", "/healthz", "/b/../x"} {
		code, _ := c.get(path)
		wantCode(t, code, http.StatusTooManyRequests, "past the limit: "+path)
	}
	code, _ := ta.clientOn("two").get("/")
	wantCode(t, code, http.StatusOK, "another circuit")
	for range 10 { // the healthcheck
		code, _ = ta.client().get("/healthz")
		wantCode(t, code, http.StatusOK, "no circuit")
	}
	for _, path := range []string{"/healthz", "/b/../x"} { // these count too
		c := ta.clientOn(path)
		for range 3 {
			c.get(path)
		}
		code, _ := c.get("/")
		wantCode(t, code, http.StatusTooManyRequests, "after 3 of "+path)
	}
}

// The real limit leaves room for someone who opens many threads at once.
func TestPageLimitAllowsBurst(t *testing.T) {
	ta := newTestApp(t, nil)
	c := ta.clientOn("reader")
	for i := range 30 {
		code, _ := c.get("/")
		wantCode(t, code, http.StatusOK, fmt.Sprint("page ", i+1))
	}
}

// With an invitation code, those without it cannot create accounts nor use up
// the site-wide allowance for those who have it.
func TestInvitationCode(t *testing.T) {
	ta := newTestApp(t, func(a *app) { a.cfg.regCode = "open-sesame-1" })
	if _, body := ta.client().get("/register"); !strings.Contains(body, `name="code"`) {
		t.Error("the form does not ask for the code")
	}
	sign := func(circuit, name, code string) int {
		got, _ := ta.clientOn(circuit).post("/register", "name", name, "password", goodPW, "password2", goodPW, "code", code)
		return got
	}
	for i := range 40 {
		wantCode(t, sign(fmt.Sprint("evil", i), fmt.Sprint("evil", i), "guess"), http.StatusForbidden, "wrong code")
	}
	wantCode(t, sign("honest", "honest", " open-sesame-1 "), http.StatusOK, "right code")
	if n := ta.count("SELECT COUNT(*) FROM users"); n != 1 {
		t.Errorf("%d accounts, want 1", n)
	}
}

func TestTextPerAccount(t *testing.T) {
	ta := newTestApp(t, noLimits)
	c := ta.member("filler")
	last := 0
	for i := range 7 {
		last, _ = c.post("/b/general", "title", fmt.Sprint("Thread ", i), "body", strings.Repeat("\U00020000", 20000))
	}
	wantCode(t, last, http.StatusTooManyRequests, "seventh longest post in a row")
	code, _ := ta.member("other").post("/b/general", "title", "Thread", "body", "hello")
	wantCode(t, code, http.StatusOK, "another account")
}

func TestFullDatabase(t *testing.T) {
	ta := newTestApp(t, noLimits)
	c, boss := ta.member("anna"), ta.admin("boss")
	ta.a.cfg.maxDB = 1
	code, _ := c.post("/b/general", "title", "Thread", "body", "hello")
	wantCode(t, code, http.StatusServiceUnavailable, "member posts")
	code, _ = ta.client().post("/register", "name", "late", "password", goodPW, "password2", goodPW)
	wantCode(t, code, http.StatusServiceUnavailable, "sign-up")
	code, _ = c.login("anna", goodPW)
	wantCode(t, code, http.StatusOK, "login")
	code, _ = boss.post("/b/general", "title", "Notice", "body", "hello")
	wantCode(t, code, http.StatusOK, "admin posts")
}

// A password published in the README must not open anybody's admin account.
func TestExamplePasswordsRefused(t *testing.T) {
	readme, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	examples := regexp.MustCompile(`SUPERPASS(?:: |=)([\w-]+)`).FindAllSubmatch(readme, -1)
	if len(examples) == 0 {
		t.Fatal("no example found in README.md")
	}
	ta := newTestApp(t, noLimits)
	for _, m := range examples {
		if _, err := ensureSuperuser(context.Background(), ta.a, "boss", string(m[1])); err == nil {
			t.Errorf("accepted %s", m[1])
		}
	}
}

func TestRename(t *testing.T) {
	ta := newTestApp(t, noLimits)
	ta.admin("realname")
	ta.member("other")
	ctx := context.Background()
	for _, c := range [][2]string{{"realname", "x"}, {"realname", "Other"}, {"nobody", "keeper"}} {
		if err := rename(ctx, ta.a, c[0], c[1]); err == nil {
			t.Errorf("accepted %q", c)
		}
	}
	if err := rename(ctx, ta.a, "RealName", "keeper"); err != nil {
		t.Fatal(err)
	}
	code, _ := ta.client().get("/u/realname")
	wantCode(t, code, http.StatusNotFound, "old name")
	if code, body := ta.client().login("keeper", goodPW); code != 200 || !strings.Contains(body, "/admin") {
		t.Errorf("login with the new name: %d", code)
	}
}

func TestPrivatePagesNotStored(t *testing.T) {
	ta := newTestApp(t, noLimits)
	c := ta.admin("boss")
	for path, want := range map[string]string{
		"/": "private, no-cache", "/admin": "no-store", "/admin/boards/1": "no-store",
		"/reports": "no-store", "/notices": "no-store", "/account": "no-store", "/account/totp": "no-store",
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(&http.Cookie{Name: "sid", Value: c.jar["sid"]}) // #nosec G124 -- request cookie in a test
		rec := httptest.NewRecorder()
		ta.h.ServeHTTP(rec, req)
		if got := rec.Header().Get("Cache-Control"); rec.Code != 200 || got != want {
			t.Errorf("%s: %d, Cache-Control %q, want %q", path, rec.Code, got, want)
		}
	}
}

func TestWrongSettingsRefused(t *testing.T) {
	if _, err := loadConfig(); err != nil {
		t.Fatalf("defaults: %v", err)
	}
	for key, bad := range map[string]string{
		"FORUM_REGISTRATION_OPEN": "flase", "FORUM_REGISTRATION_CODE": "short", "FORUM_POST_COOLDOWN": "15s",
		"FORUM_POST_BURST": "-1", "FORUM_MAX_DB_MB": "2GB",
	} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, bad)
			if _, err := loadConfig(); err == nil {
				t.Errorf("accepted %q", bad)
			}
		})
	}
}

// Open sign-ups without an invitation code are said out loud at the start.
func TestOpenSignupsWarning(t *testing.T) {
	const code = "open-sesame-1"
	for _, c := range []struct {
		open bool
		code string
		want bool
	}{{true, "", true}, {true, code, false}, {false, "", false}, {false, code, false}} {
		got := signupWarning(config{regOpen: c.open, regCode: c.code})
		if (got != "") != c.want {
			t.Errorf("open %v, code %q: warning %q", c.open, c.code, got)
		}
	}
}

// The README's example code must be changed, or everybody would know it.
func TestExampleCodeRefused(t *testing.T) {
	readme, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`FORUM_REGISTRATION_CODE: (\S+)`).FindSubmatch(readme)
	if m == nil {
		t.Fatal("no example found in README.md")
	}
	t.Setenv("FORUM_REGISTRATION_CODE", string(m[1]))
	if _, err := loadConfig(); err == nil {
		t.Errorf("accepted %s", m[1])
	}
}
