package main

// Tests for what makes the forum a community: formatting, quotes, notices,
// read marks, edits, reactions, polls, reports, moderators, profiles, search.

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func has(t *testing.T, body, want, what string) {
	t.Helper()
	if !strings.Contains(body, want) {
		t.Errorf("%s: %q missing", what, want)
	}
}

func hasNot(t *testing.T, body, bad, what string) {
	t.Helper()
	if strings.Contains(body, bad) {
		t.Errorf("%s: %q should not be there", what, bad)
	}
}

// member registers a user on an app with no limits.
func (ta *testApp) member(name string) *client {
	c := ta.client()
	c.register(name)
	return c
}

func (ta *testApp) admin(name string) *client {
	c := ta.member(name)
	ta.exec("UPDATE users SET is_admin = 1 WHERE name = '" + name + "'")
	return c
}

func TestFormat(t *testing.T) {
	refs := map[int64]ref{12: {URL: "/t/1?p=1#p12", Author: "anna"}}
	for in, want := range map[string]string{
		"a **b** *c* `*d*`":      "a <strong>b</strong> <em>c</em> <code>*d*</code>",
		"2*3*4 and ** and *":     "2*3*4 and ** and *",
		"**a *b* c**":            "<strong>a <em>b</em> c</strong>",
		"||x||":                  `<span class="spoiler" tabindex="0">x</span>`,
		"<b>&":                   "&lt;b&gt;&amp;",
		"**<i>**":                "<strong>&lt;i&gt;</strong>",
		"a\nb":                   "a\nb",
		"> q\n> r\ns":            "<blockquote>q\nr</blockquote>s",
		"> > q":                  "<blockquote><blockquote>q</blockquote></blockquote>",
		"```\n**<x>**\n```\nend": "<pre>\n**&lt;x&gt;**</pre>end",
		"```\nno end":            "<pre>\nno end</pre>",
		">>12 hi >>13":           `<a href="/t/1?p=1#p12">&gt;&gt;12 (anna)</a> hi &gt;&gt;13`,
		"see http://x.onion/a).": `see <a href="http://x.onion/a" rel="nofollow noopener noreferrer">http://x.onion/a</a>).`,
		`http://x/"onclick=1`:    `<a href="http://x/" rel="nofollow noopener noreferrer">http://x/</a>&#34;onclick=1`,
		"javascript:alert(1)":    "javascript:alert(1)",
		"http://":                "http://",
		"":                       "",
		"``` ":                   "<pre>\n</pre>",
		"*":                      "*",
		"**":                     "**",
		"||||":                   "||||",
	} {
		if got := string(formatText(in, refs)); got != want {
			t.Errorf("%q:\n got %q\nwant %q", in, got, want)
		}
	}
}

// Hostile posts must not take long to show.
func TestFormatIsFast(t *testing.T) {
	start := time.Now()
	for _, s := range []string{"*a ", "**", "||", "`", ">", "> ", ">\n", "http://", ">>1", "*", "**a", "||a*", "```\n"} {
		formatText(strings.Repeat(s, 20000/len(s)), nil)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %v", d)
	}
}

func FuzzFormat(f *testing.F) {
	f.Add("**a** ||b|| > c\n> *d*\n```\nx")
	f.Add("http://a>>12*`")
	f.Fuzz(func(t *testing.T, s string) {
		out := string(formatText(s, map[int64]ref{1: {URL: "/x", Author: "a"}}))
		for _, tag := range []string{"strong", "em", "span", "code", "pre", "blockquote", "a"} {
			opens := strings.Count(out, "<"+tag+">") + strings.Count(out, "<"+tag+" ")
			if opens != strings.Count(out, "</"+tag+">") {
				t.Errorf("unbalanced <%s> in %q", tag, out)
			}
		}
		excerpt(s, []string{"a"})
		quoteText(1, s)
	})
}

func TestExcerptHidesSpoilers(t *testing.T) {
	if got := excerpt("the end: ||he dies|| ok", nil); got != "the end: [spoiler] ok" {
		t.Error(got)
	}
	hasNot(t, quoteText(3, "||secret||"), "secret", "quote")
	long := strings.Repeat("word ", 200) + "TARGET here"
	has(t, excerpt(long, []string{"target"}), "TARGET", "excerpt around the match")
}

// v1 is the database as the first version left it.
func v1(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", dsn(path, "foreign_keys(1)", "journal_mode(WAL)"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(schema + `
		INSERT INTO boards (slug, name) VALUES ('old', 'Old');
		INSERT INTO users (name, pass_hash, created_at) VALUES ('oldtimer', x'00', 1);
		INSERT INTO threads (board_id, user_id, title, created_at, bumped_at) VALUES (1, 1, 'Old thread', 1, 1);
		INSERT INTO posts (thread_id, user_id, body, created_at) VALUES (1, 1, 'message from yesteryear', 1);
		PRAGMA user_version = 1;`); err != nil {
		t.Fatal(err)
	}
}

func TestMigrateFromV1(t *testing.T) {
	path := filepath.Join(t.TempDir(), "forum.db")
	v1(t, path)
	for i := range 3 {
		db, err := openDB(path)
		if err != nil {
			t.Fatalf("open %d: %v", i+1, err)
		}
		var n, read int
		if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM posts_fts WHERE posts_fts MATCH 'yesteryear'), (SELECT read_up_to FROM users)`).Scan(&n, &read); err != nil {
			t.Fatal(err)
		}
		if n != 1 || read != 1 {
			t.Errorf("open %d: %d old posts found, read up to %d", i+1, n, read)
		}
		// The earlier version runs in between: its schema, its version number,
		// its way to insert. Its posts must be searchable afterwards.
		if _, err := db.Exec(schema + `PRAGMA user_version = 1;
			INSERT INTO posts (thread_id, user_id, body, created_at) VALUES (1, 1, 'naïveté', 2)`); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow(`SELECT COUNT(*) FROM posts_fts WHERE posts_fts MATCH 'naivete'`).Scan(&n); err != nil || n != i+1 {
			t.Errorf("open %d: %d posts of the earlier version found (%v)", i+1, n, err)
		}
		_ = db.Close()
	}
}

// The first section's old non-English name goes away, unless another section
// already has the new address.
func TestFirstSectionRenamed(t *testing.T) {
	for _, c := range []struct{ setup, want string }{
		{`INSERT INTO boards (slug, name) VALUES ('geral', 'Geral')`, "general/General"},
		{`INSERT INTO boards (slug, name) VALUES ('geral', 'Lounge')`, "general/Lounge"},
		{`INSERT INTO boards (slug, name) VALUES ('geral', 'Geral'), ('general', 'Other')`, "geral/Geral general/Other"},
	} {
		path := filepath.Join(t.TempDir(), "forum.db")
		db, err := sql.Open("sqlite", dsn(path))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(schema + c.setup + `; PRAGMA user_version = 1`); err != nil {
			t.Fatal(err)
		}
		_ = db.Close()
		for range 2 {
			if db, err = openDB(path); err != nil {
				t.Fatal(err)
			}
			var got string
			if err := db.QueryRow(`SELECT group_concat(slug || '/' || name, ' ' ORDER BY id) FROM boards`).Scan(&got); err != nil || got != c.want {
				t.Errorf("got %q (%v), want %q", got, err, c.want)
			}
			_ = db.Close()
		}
	}
}

// The top bar marks the page the visitor is on, and only that one.
func TestCurrentPageMarked(t *testing.T) {
	ta := newTestApp(t, noLimits)
	anna, boss := ta.member("anna"), ta.member("boss")
	ta.exec("UPDATE users SET is_admin = 1 WHERE name = 'boss'")
	for _, c := range []struct {
		who        *client
		page, want string
	}{
		{ta.client(), "/", ""},
		{ta.client(), "/login", "/login"},
		{ta.client(), "/recent?page=1", "/recent"},
		{anna, "/", ""},
		{anna, "/b/general", ""},
		{anna, "/search", "/search"},
		{anna, "/notices", "/notices"},
		{anna, "/u/anna", "/u/anna"},
		{anna, "/u/ANNA", "/u/anna"},
		{anna, "/account", "/u/anna"},
		{anna, "/u/boss", ""},
		{boss, "/reports", "/reports"},
		{boss, "/admin", "/admin"},
		{boss, "/admin/boards/1", "/admin"},
	} {
		body := ta.text(c.who, c.page)
		n := 0
		if c.want != "" {
			n = 1
			has(t, body, `href="`+c.want+`" aria-current="page"`, c.page)
		}
		if got := strings.Count(body, `aria-current="page"`); got != n {
			t.Errorf("%s: %d links marked, want %d", c.page, got, n)
		}
	}
}

func TestQuoteAndNotices(t *testing.T) {
	ta := newTestApp(t, noLimits)
	anna, beth, carl := ta.member("anna"), ta.member("beth"), ta.member("carl")
	anna.post("/b/general", "title", "Subject", "body", "opening")
	beth.post("/t/1", "body", "from beth\nsecond")

	_, body := carl.get("/t/1/reply?quote=2")
	has(t, body, "&gt;&gt;2\n&gt; from beth\n&gt; second", "quote form")

	_, body = carl.post("/t/1", "body", ">>2\n> from beth\nI agree")
	has(t, body, `<a href="#p2">&gt;&gt;2 (beth)</a>`, "reference on the same page")

	// beth was quoted; anna, who opened the thread, got two replies.
	_, body = beth.get("/")
	has(t, body, `notices <span class="new">1</span>`, "beth's notices")
	_, body = anna.get("/notices")
	has(t, body, `<span class="new">2</span>`, "anna's notices")
	has(t, body, "replied to your thread", "kind of notice")
	_, body = beth.get("/notices")
	has(t, body, "quoted you", "kind of notice")
	if _, body = carl.get("/"); strings.Contains(body, `notices <span`) {
		t.Error("carl was told about his own post")
	}

	// Seeing the posts is enough.
	_, body = beth.get("/t/1")
	hasNot(t, body, `notices <span`, "beth after reading")
	anna.post("/notices")
	_, body = anna.get("/")
	hasNot(t, body, `notices <span`, "anna after marking all")
}

func TestUnread(t *testing.T) {
	ta := newTestApp(t, noLimits)
	anna := ta.member("anna")
	anna.post("/b/general", "title", "First", "body", "x")
	beth := ta.member("beth") // what was there before her is not new to her
	const badge = `class="new" href="/t/`
	_, body := beth.get("/b/general")
	hasNot(t, body, badge, "older thread")
	for i := range 55 {
		anna.post("/t/1", "body", fmt.Sprint("reply ", i))
	}
	_, body = beth.get("/recent")
	has(t, body, `href="/t/1?p=1#p2">new`, "first unread post")
	has(t, body, `href="/t/1?p=2#p56"`, "last post")
	_, body = anna.get("/recent")
	hasNot(t, body, badge, "own posts")
	_, body = ta.client().get("/recent")
	hasNot(t, body, badge, "visitor")

	beth.get("/t/1")
	_, body = beth.get("/recent")
	has(t, body, `href="/t/1?p=2#p51">new`, "after reading page 1")
	beth.get("/t/1?p=2")
	_, body = beth.get("/recent")
	hasNot(t, body, badge, "after reading all")
	beth.get("/t/1") // going back does not unread
	anna.post("/b/general", "title", "Other", "body", "y")
	_, body = beth.get("/recent")
	has(t, body, `href="/t/2?p=1#p57">new`, "new thread")
	hasNot(t, body, `href="/t/1?p=2#p51">new`, "read thread")
	beth.post("/read")
	_, body = beth.get("/recent")
	hasNot(t, body, badge, "after marking all")
}

// The id of a deleted last post is not given to the next one.
func TestPostIDsNotReused(t *testing.T) {
	ta := newTestApp(t, noLimits)
	anna := ta.member("anna")
	anna.post("/b/general", "title", "Subject", "body", "one")
	anna.post("/t/1", "body", "two")
	code, _ := anna.post("/p/2/delete", "confirm", "yes")
	wantCode(t, code, 200, "delete own reply")
	anna.post("/t/1", "body", "three")
	if n := ta.count("SELECT MAX(id) FROM posts"); n != 3 {
		t.Errorf("next post has id %d, want 3", n)
	}
}

func TestEditAndDeleteOwn(t *testing.T) {
	ta := newTestApp(t, noLimits)
	anna, beth := ta.member("anna"), ta.member("beth")
	anna.post("/b/general", "title", "Subject", "body", "mistaken")
	beth.post("/t/1", "body", "hi")

	code, _ := beth.post("/p/1/edit", "title", "Hacked", "body", "x")
	wantCode(t, code, 403, "edit someone else's post")
	code, _ = beth.post("/p/1/delete", "confirm", "yes")
	wantCode(t, code, 403, "delete someone else's post")
	if _, body := ta.client().get("/p/1/edit"); !strings.Contains(body, "<h1>Log in</h1>") {
		t.Error("visitor reached the edit form")
	}

	_, body := anna.post("/p/1/edit", "title", "Subject", "body", "mistaken")
	hasNot(t, body, "edited", "unchanged post")
	_, body = anna.post("/p/1/edit", "title", "New subject", "body", "corrected", "action", "preview")
	has(t, body, "<h2>Preview</h2>", "edit preview")
	hasNot(t, ta.text(anna, "/t/1"), "corrected", "preview was saved")
	_, body = anna.post("/p/1/edit", "title", "New subject", "body", "corrected")
	has(t, body, "edited", "edited post")
	has(t, body, "New subject", "edited title")
	has(t, ta.text(anna, "/search?q=corrected"), "/t/1?p=1#p1", "search finds the new text")
	hasNot(t, ta.text(anna, "/search?q=mistaken"), "/t/1?p=1#p1", "search finds the old text")

	code, _ = anna.post("/p/1/delete", "confirm", "yes")
	wantCode(t, code, 409, "delete a thread with replies")
	code, _ = beth.post("/p/2/delete")
	wantCode(t, code, 400, "delete without confirming")
	beth.post("/p/2/delete", "confirm", "yes")
	code, _ = anna.post("/p/1/delete", "confirm", "yes")
	wantCode(t, code, 200, "delete a thread without replies")
	if n := ta.count("SELECT COUNT(*) FROM threads"); n != 0 {
		t.Errorf("%d threads left", n)
	}

	anna.post("/b/general", "title", "Locked", "body", "x")
	ta.exec("UPDATE threads SET locked = 1")
	code, _ = anna.post("/p/3/edit", "title", "Locked", "body", "y")
	wantCode(t, code, 403, "edit in a locked thread")
}

func (ta *testApp) text(c *client, path string) string {
	ta.t.Helper()
	code, body := c.get(path)
	wantCode(ta.t, code, 200, path)
	return body
}

func TestPreviewSavesNothing(t *testing.T) {
	ta := newTestApp(t, noLimits)
	anna := ta.member("anna")
	_, body := anna.post("/b/general", "title", "Title", "body", "**loud** <x>", "action", "preview",
		"question", "Which?", "options", "a\nb")
	has(t, body, "<strong>loud</strong> &lt;x&gt;", "preview")
	has(t, body, "**loud** &lt;x&gt;</textarea>", "text kept for editing")
	has(t, body, "Poll: Which?", "poll preview")
	if n := ta.count("SELECT COUNT(*) FROM posts"); n != 0 {
		t.Errorf("preview saved %d posts", n)
	}
}

func TestReactions(t *testing.T) {
	ta := newTestApp(t, noLimits)
	anna, beth := ta.member("anna"), ta.member("beth")
	anna.post("/b/general", "title", "Subject", "body", "x")
	beth.post("/react", "r", "1:up:1")
	_, body := beth.post("/react", "r", "1:up:1") // twice: still one
	has(t, body, "👍 1", "reaction")
	has(t, body, `value="1:up:0"`, "own reaction can be taken back")
	has(t, ta.text(ta.client(), "/t/1"), "👍 1", "visitor sees it")
	_, body = beth.post("/react", "r", "1:up:0")
	hasNot(t, body, "👍 1", "taken back")
	// A vote down takes the vote up back; the thinking face goes with either.
	beth.post("/react", "r", "1:up:1")
	beth.post("/react", "r", "1:think:1")
	_, body = beth.post("/react", "r", "1:down:1")
	for _, want := range []string{"👍 0", "👎 1", "🤔 1"} {
		has(t, body, want, "vote changed")
	}
	for _, bad := range []string{"", "1", "1:evil:1", "x:up:1", "99:up:1"} {
		if code, _ := beth.post("/react", "r", bad); code < 400 {
			t.Errorf("reaction %q: got %d", bad, code)
		}
	}
}

func TestPoll(t *testing.T) {
	ta := newTestApp(t, noLimits)
	anna, beth := ta.member("anna"), ta.member("beth")
	code, _ := anna.post("/b/general", "title", "Poll", "body", "x", "question", "Which?", "options", "only one")
	wantCode(t, code, 400, "one option")
	_, body := anna.post("/b/general", "title", "Poll", "body", "x", "question", "Which?", "options", "blue\r\ngreen\r\n\r\nblue")
	has(t, body, "Which?", "poll shown")
	if n := ta.count("SELECT COUNT(*) FROM poll_options"); n != 2 {
		t.Fatalf("%d options, want 2", n)
	}
	anna.post("/t/1/vote", "option", "1")
	_, body = beth.post("/t/1/vote", "option", "1")
	has(t, body, "2 (100%) · your vote", "votes")
	_, body = beth.post("/t/1/vote", "option", "2")
	has(t, body, "1 (50%) · your vote", "changed vote")
	if n := ta.count("SELECT COUNT(*) FROM poll_votes"); n != 2 {
		t.Errorf("%d votes, want 2", n)
	}
	code, _ = beth.post("/t/1/vote", "option", "77")
	wantCode(t, code, 400, "option of no poll")
	ta.exec("UPDATE threads SET locked = 1")
	code, _ = beth.post("/t/1/vote", "option", "1")
	wantCode(t, code, 403, "vote in a locked thread")
	ta.exec("DELETE FROM threads")
	if n := ta.count("SELECT COUNT(*) FROM poll_votes"); n != 0 {
		t.Error("votes outlived the thread")
	}
}

func TestModeratorOnlyInOwnSection(t *testing.T) {
	ta := newTestApp(t, noLimits)
	admin, mod, anna := ta.admin("boss"), ta.member("mod"), ta.member("anna")
	admin.post("/admin/boards", "slug", "other", "name", "Other", "category", "Extras")
	anna.post("/b/general", "title", "In general", "body", "x")
	anna.post("/b/other", "title", "In other", "body", "y")
	code, _ := mod.post("/admin/threads/1/pin", "pinned", "1")
	wantCode(t, code, 404, "pin before being a moderator")
	code, _ = admin.post("/admin/boards/1/mods", "name", "nobody", "on", "1")
	wantCode(t, code, 404, "unknown moderator")
	for range 2 { // a second click is fine
		code, body := admin.post("/admin/boards/1/mods", "name", "MOD", "on", "1")
		wantCode(t, code, 200, "add moderator")
		has(t, body, `href="/u/mod"`, "moderator listed")
	}

	_, body := mod.post("/admin/threads/1/pin", "pinned", "1")
	has(t, body, "📌", "pinned")
	mod.post("/admin/threads/1/lock", "locked", "1")
	code, _ = mod.post("/t/1", "body", "closing")
	wantCode(t, code, 200, "moderator replies in a locked thread")
	has(t, ta.text(anna, "/t/1"), "moderator", "tag")

	for _, path := range []string{"/admin/threads/2/pin", "/admin/threads/2/lock", "/admin/posts/2/delete", "/p/2/resolve", "/admin/ban", "/admin/boards/1", "/admin/users/3/delete"} {
		code, _ = mod.post(path, "confirm", "yes", "name", "anna", "locked", "1", "pinned", "1")
		wantCode(t, code, 404, "moderator on "+path)
	}
	code, _ = mod.get("/admin")
	wantCode(t, code, 404, "moderator on /admin")

	// Reports reach the moderator of the section only.
	anna.post("/p/3/report", "reason", "insult")
	mod.post("/p/2/report", "reason", "spam")
	body = ta.text(mod, "/reports")
	has(t, body, "insult", "report in own section")
	hasNot(t, body, "spam", "report in another section")
	has(t, body, `reports <span class="new">1</span>`, "count")
	body = ta.text(admin, "/reports")
	has(t, body, "spam", "admin sees all")
	code, _ = anna.get("/reports")
	wantCode(t, code, 404, "reports for a member")
	body = func() string { _, b := mod.post("/p/3/resolve"); return b }()
	hasNot(t, body, "insult", "resolved report")

	admin.post("/admin/boards/1/mods", "name", "mod")
	code, _ = mod.post("/admin/threads/1/pin", "pinned", "0")
	wantCode(t, code, 404, "after being removed")
}

func TestPinnedFirst(t *testing.T) {
	ta := newTestApp(t, noLimits)
	anna := ta.member("anna")
	anna.post("/b/general", "title", "Fixed", "body", "x")
	anna.post("/b/general", "title", "Newer", "body", "y")
	ta.exec("UPDATE threads SET pinned = id = 1, bumped_at = id")
	body := ta.text(anna, "/b/general")
	if strings.Index(body, ">Fixed<") > strings.Index(body, ">Newer<") {
		t.Error("pinned thread is not first in its section")
	}
	body = ta.text(anna, "/recent")
	if strings.Index(body, ">Fixed<") < strings.Index(body, ">Newer<") {
		t.Error("recent threads are not in order")
	}
}

func TestCategories(t *testing.T) {
	ta := newTestApp(t, noLimits)
	admin := ta.admin("boss")
	admin.post("/admin/boards", "slug", "one", "name", "One", "category", "Games")
	admin.post("/admin/boards", "slug", "two", "name", "Two")
	admin.post("/admin/boards", "slug", "three", "name", "Three", "category", "Games")
	body := ta.text(admin, "/")
	if n := strings.Count(body, "Games"); n != 1 {
		t.Errorf("category shown %d times", n)
	}
	last := -1
	for _, s := range []string{"/b/general", "/b/two", "Games", "/b/one", "/b/three"} {
		i := strings.Index(body, s)
		if i < last {
			t.Errorf("%s is out of order", s)
		}
		last = i
	}
	admin.post("/admin/boards/2", "name", "Renamed", "description", "d", "category", "")
	has(t, ta.text(admin, "/"), "Renamed", "edited section")
}

func TestProfileAndPassword(t *testing.T) {
	ta := newTestApp(t, noLimits)
	anna := ta.member("anna")
	elsewhere := ta.client()
	elsewhere.login("anna", goodPW)
	anna.post("/b/general", "title", "Subject", "body", "my message")
	_, body := anna.post("/account", "bio", "I like **café** <x>", "signature", "see *you*")
	has(t, body, "I like <strong>café</strong> &lt;x&gt;", "bio")
	has(t, body, "my message", "posts on the profile")
	has(t, ta.text(ta.client(), "/t/1"), "see <em>you</em>", "signature")
	code, _ := anna.post("/account", "signature", "a\nb\nc")
	wantCode(t, code, 400, "tall signature")
	code, _ = anna.get("/u/nobody")
	wantCode(t, code, 404, "unknown profile")

	const newPW = "another long password" // #nosec G101 -- test account
	code, _ = anna.post("/account/password", "current", "wrong password!", "password", newPW, "password2", newPW)
	wantCode(t, code, 403, "wrong current password")
	code, _ = anna.post("/account/password", "current", goodPW, "password", newPW, "password2", newPW)
	wantCode(t, code, 200, "change password")
	has(t, ta.text(anna, "/"), "/u/anna", "still logged in here")
	hasNot(t, ta.text(elsewhere, "/"), "/notices", "logged out elsewhere")
	code, _ = elsewhere.login("anna", goodPW)
	wantCode(t, code, 401, "old password")
	code, _ = elsewhere.login("anna", newPW)
	wantCode(t, code, 200, "new password")
}

func TestSearch(t *testing.T) {
	ta := newTestApp(t, noLimits)
	ta.a.searchLim = newLimiter(0, 1)
	anna := ta.member("anna")
	anna.post("/b/general", "title", "Crème brûlée recipes", "body", "Slow sauté <b>")
	for i := range 60 {
		anna.post("/t/1", "body", fmt.Sprint("flour ", i))
	}
	body := ta.text(ta.client(), "/search?q=saute")
	has(t, body, "/t/1?p=1#p1", "accents ignored")
	has(t, body, "&lt;b&gt;", "escaped excerpt")
	has(t, ta.text(anna, "/search?q=CREME"), "Crème brûlée recipes", "title")
	body = ta.text(anna, "/search?q=flour")
	has(t, body, "/search?q=flour&amp;p=2", "pager keeps the query")
	has(t, ta.text(anna, "/search?q=flour&p=2"), "flour 0<", "page 2")
	for _, q := range []string{"", "%22", "a+OR", "NEAR(", "body:x", "*", "-", "%22a%22+AND+NOT", "^x", "%CC%81", "(((", "%00", "%F0%9F%98%80"} {
		ta.text(anna, "/search?q="+q)
	}
	has(t, ta.text(anna, "/search?q=nonexistent"), "Nothing found", "no results")
	ta.exec("DELETE FROM threads")
	hasNot(t, ta.text(anna, "/search?q=flour"), "/t/1", "deleted posts")
	ta.exec("INSERT INTO posts_fts(posts_fts, rank) VALUES ('integrity-check', 1)")
	ta.exec("INSERT INTO threads_fts(threads_fts, rank) VALUES ('integrity-check', 1)")
}

func TestActionLimits(t *testing.T) {
	ta := newTestApp(t, func(a *app) {
		a.actLim = newLimiter(time.Minute, 1)
		a.searchLim = newLimiter(time.Minute, 1)
	})
	anna := ta.member("anna")
	anna.post("/b/general", "title", "Subject", "body", "x")
	anna.post("/react", "r", "1:up:1")
	code, _ := anna.post("/react", "r", "1:think:1")
	wantCode(t, code, 429, "second reaction")
	anna.get("/search?q=x")
	code, _ = anna.get("/search?q=x")
	wantCode(t, code, 429, "second search")
}

func TestOldNoticesDropped(t *testing.T) {
	ta := newTestApp(t, noLimits)
	anna, beth := ta.member("anna"), ta.member("beth")
	anna.post("/b/general", "title", "Subject", "body", "x")
	beth.post("/t/1", "body", "older")
	beth.post("/t/1", "body", "newer")
	ta.exec("UPDATE posts SET created_at = 1 WHERE id = 2")
	if err := maintain(t.Context(), ta.a.writer, now()); err != nil {
		t.Fatal(err)
	}
	if n := ta.count("SELECT COUNT(*) FROM notifications"); n != 1 {
		t.Errorf("%d notices left, want 1", n)
	}
}
