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
	refs := map[int64]ref{12: {URL: "/t/1?p=1#p12", Author: "ana"}}
	for in, want := range map[string]string{
		"a **b** *c* `*d*`":       "a <strong>b</strong> <em>c</em> <code>*d*</code>",
		"2*3*4 e ** e *":          "2*3*4 e ** e *",
		"**a *b* c**":             "<strong>a <em>b</em> c</strong>",
		"||x||":                   `<span class="spoiler" tabindex="0">x</span>`,
		"<b>&":                    "&lt;b&gt;&amp;",
		"**<i>**":                 "<strong>&lt;i&gt;</strong>",
		"a\nb":                    "a\nb",
		"> q\n> r\ns":             "<blockquote>q\nr</blockquote>s",
		"> > q":                   "<blockquote><blockquote>q</blockquote></blockquote>",
		"```\n**<x>**\n```\nfim":  "<pre>\n**&lt;x&gt;**</pre>fim",
		"```\nsem fim":            "<pre>\nsem fim</pre>",
		">>12 oi >>13":            `<a href="/t/1?p=1#p12">&gt;&gt;12 (ana)</a> oi &gt;&gt;13`,
		"veja http://x.onion/a).": `veja <a href="http://x.onion/a" rel="nofollow noopener noreferrer">http://x.onion/a</a>).`,
		`http://x/"onclick=1`:     `<a href="http://x/" rel="nofollow noopener noreferrer">http://x/</a>&#34;onclick=1`,
		"javascript:alert(1)":     "javascript:alert(1)",
		"http://":                 "http://",
		"":                        "",
		"``` ":                    "<pre>\n</pre>",
		"*":                       "*",
		"**":                      "**",
		"||||":                    "||||",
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
	if got := excerpt("o fim é ||ele morre|| ok", nil); got != "o fim é [spoiler] ok" {
		t.Error(got)
	}
	hasNot(t, quoteText(3, "||segredo||"), "segredo", "quote")
	long := strings.Repeat("palavra ", 200) + "ALVO aqui"
	has(t, excerpt(long, []string{"alvo"}), "ALVO", "excerpt around the match")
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
		INSERT INTO boards (slug, name) VALUES ('velha', 'Velha');
		INSERT INTO users (name, pass_hash, created_at) VALUES ('antigo', x'00', 1);
		INSERT INTO threads (board_id, user_id, title, created_at, bumped_at) VALUES (1, 1, 'Tópico antigo', 1, 1);
		INSERT INTO posts (thread_id, user_id, body, created_at) VALUES (1, 1, 'mensagem de outrora', 1);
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
		if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM posts_fts WHERE posts_fts MATCH 'outrora'), (SELECT read_up_to FROM users)`).Scan(&n, &read); err != nil {
			t.Fatal(err)
		}
		if n != 1 || read != 1 {
			t.Errorf("open %d: %d old posts found, read up to %d", i+1, n, read)
		}
		// The earlier version runs in between: its schema, its version number,
		// its way to insert. Its posts must be searchable afterwards.
		if _, err := db.Exec(schema + `PRAGMA user_version = 1;
			INSERT INTO posts (thread_id, user_id, body, created_at) VALUES (1, 1, 'intermediária', 2)`); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow(`SELECT COUNT(*) FROM posts_fts WHERE posts_fts MATCH 'intermediaria'`).Scan(&n); err != nil || n != i+1 {
			t.Errorf("open %d: %d posts of the earlier version found (%v)", i+1, n, err)
		}
		_ = db.Close()
	}
}

func TestQuoteAndNotices(t *testing.T) {
	ta := newTestApp(t, noLimits)
	ana, bia, caio := ta.member("ana"), ta.member("bia"), ta.member("caio")
	ana.post("/b/geral", "title", "Assunto", "body", "abertura")
	bia.post("/t/1", "body", "da bia\nsegunda")

	_, body := caio.get("/t/1/reply?quote=2")
	has(t, body, "&gt;&gt;2\n&gt; da bia\n&gt; segunda", "quote form")

	_, body = caio.post("/t/1", "body", ">>2\n> da bia\nconcordo")
	has(t, body, `<a href="#p2">&gt;&gt;2 (bia)</a>`, "reference on the same page")

	// bia was quoted; ana, who opened the thread, got two replies.
	_, body = bia.get("/")
	has(t, body, `avisos <span class="new">1</span>`, "bia's notices")
	_, body = ana.get("/notices")
	has(t, body, `<span class="new">2</span>`, "ana's notices")
	has(t, body, "respondeu ao seu tópico", "kind of notice")
	_, body = bia.get("/notices")
	has(t, body, "citou você", "kind of notice")
	if _, body = caio.get("/"); strings.Contains(body, `avisos <span`) {
		t.Error("caio was told about his own post")
	}

	// Seeing the posts is enough.
	_, body = bia.get("/t/1")
	hasNot(t, body, `avisos <span`, "bia after reading")
	ana.post("/notices")
	_, body = ana.get("/")
	hasNot(t, body, `avisos <span`, "ana after marking all")
}

func TestUnread(t *testing.T) {
	ta := newTestApp(t, noLimits)
	ana := ta.member("ana")
	ana.post("/b/geral", "title", "Primeiro", "body", "x")
	bia := ta.member("bia") // what was there before her is not new to her
	const badge = `class="new" href="/t/`
	_, body := bia.get("/b/geral")
	hasNot(t, body, badge, "older thread")
	for i := range 55 {
		ana.post("/t/1", "body", fmt.Sprint("resposta ", i))
	}
	_, body = bia.get("/recent")
	has(t, body, `href="/t/1?p=1#p2">novo`, "first unread post")
	has(t, body, `href="/t/1?p=2#p56"`, "last post")
	_, body = ana.get("/recent")
	hasNot(t, body, badge, "own posts")
	_, body = ta.client().get("/recent")
	hasNot(t, body, badge, "visitor")

	bia.get("/t/1")
	_, body = bia.get("/recent")
	has(t, body, `href="/t/1?p=2#p51">novo`, "after reading page 1")
	bia.get("/t/1?p=2")
	_, body = bia.get("/recent")
	hasNot(t, body, badge, "after reading all")
	bia.get("/t/1") // going back does not unread
	ana.post("/b/geral", "title", "Outro", "body", "y")
	_, body = bia.get("/recent")
	has(t, body, `href="/t/2?p=1#p57">novo`, "new thread")
	hasNot(t, body, `href="/t/1?p=2#p51">novo`, "read thread")
	bia.post("/read")
	_, body = bia.get("/recent")
	hasNot(t, body, badge, "after marking all")
}

// The id of a deleted last post is not given to the next one.
func TestPostIDsNotReused(t *testing.T) {
	ta := newTestApp(t, noLimits)
	ana := ta.member("ana")
	ana.post("/b/geral", "title", "Assunto", "body", "um")
	ana.post("/t/1", "body", "dois")
	code, _ := ana.post("/p/2/delete", "confirm", "yes")
	wantCode(t, code, 200, "delete own reply")
	ana.post("/t/1", "body", "três")
	if n := ta.count("SELECT MAX(id) FROM posts"); n != 3 {
		t.Errorf("next post has id %d, want 3", n)
	}
}

func TestEditAndDeleteOwn(t *testing.T) {
	ta := newTestApp(t, noLimits)
	ana, bia := ta.member("ana"), ta.member("bia")
	ana.post("/b/geral", "title", "Assunto", "body", "errado")
	bia.post("/t/1", "body", "oi")

	code, _ := bia.post("/p/1/edit", "title", "Hackeado", "body", "x")
	wantCode(t, code, 403, "edit someone else's post")
	code, _ = bia.post("/p/1/delete", "confirm", "yes")
	wantCode(t, code, 403, "delete someone else's post")
	if _, body := ta.client().get("/p/1/edit"); !strings.Contains(body, "Entrar") {
		t.Error("visitor reached the edit form")
	}

	_, body := ana.post("/p/1/edit", "title", "Assunto", "body", "errado")
	hasNot(t, body, "editado", "unchanged post")
	_, body = ana.post("/p/1/edit", "title", "Assunto novo", "body", "certo", "action", "preview")
	has(t, body, "Prévia", "edit preview")
	hasNot(t, ta.text(ana, "/t/1"), "certo", "preview was saved")
	_, body = ana.post("/p/1/edit", "title", "Assunto novo", "body", "certo")
	has(t, body, "editado", "edited post")
	has(t, body, "Assunto novo", "edited title")
	has(t, ta.text(ana, "/search?q=certo"), "/t/1?p=1#p1", "search finds the new text")
	hasNot(t, ta.text(ana, "/search?q=errado"), "/t/1?p=1#p1", "search finds the old text")

	code, _ = ana.post("/p/1/delete", "confirm", "yes")
	wantCode(t, code, 409, "delete a thread with replies")
	code, _ = bia.post("/p/2/delete")
	wantCode(t, code, 400, "delete without confirming")
	bia.post("/p/2/delete", "confirm", "yes")
	code, _ = ana.post("/p/1/delete", "confirm", "yes")
	wantCode(t, code, 200, "delete a thread without replies")
	if n := ta.count("SELECT COUNT(*) FROM threads"); n != 0 {
		t.Errorf("%d threads left", n)
	}

	ana.post("/b/geral", "title", "Trancado", "body", "x")
	ta.exec("UPDATE threads SET locked = 1")
	code, _ = ana.post("/p/3/edit", "title", "Trancado", "body", "y")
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
	ana := ta.member("ana")
	_, body := ana.post("/b/geral", "title", "Título", "body", "**forte** <x>", "action", "preview",
		"question", "Qual?", "options", "a\nb")
	has(t, body, "<strong>forte</strong> &lt;x&gt;", "preview")
	has(t, body, "**forte** &lt;x&gt;</textarea>", "text kept for editing")
	has(t, body, "Enquete: Qual?", "poll preview")
	if n := ta.count("SELECT COUNT(*) FROM posts"); n != 0 {
		t.Errorf("preview saved %d posts", n)
	}
}

func TestReactions(t *testing.T) {
	ta := newTestApp(t, noLimits)
	ana, bia := ta.member("ana"), ta.member("bia")
	ana.post("/b/geral", "title", "Assunto", "body", "x")
	bia.post("/react", "r", "1:up:1")
	_, body := bia.post("/react", "r", "1:up:1") // twice: still one
	has(t, body, "👍 1", "reaction")
	has(t, body, `value="1:up:0"`, "own reaction can be taken back")
	has(t, ta.text(ta.client(), "/t/1"), "👍 1", "visitor sees it")
	_, body = bia.post("/react", "r", "1:up:0")
	hasNot(t, body, "👍 1", "taken back")
	// A vote down takes the vote up back; the thinking face goes with either.
	bia.post("/react", "r", "1:up:1")
	bia.post("/react", "r", "1:think:1")
	_, body = bia.post("/react", "r", "1:down:1")
	for _, want := range []string{"👍 0", "👎 1", "🤔 1"} {
		has(t, body, want, "vote changed")
	}
	for _, bad := range []string{"", "1", "1:evil:1", "x:up:1", "99:up:1"} {
		if code, _ := bia.post("/react", "r", bad); code < 400 {
			t.Errorf("reaction %q: got %d", bad, code)
		}
	}
}

func TestPoll(t *testing.T) {
	ta := newTestApp(t, noLimits)
	ana, bia := ta.member("ana"), ta.member("bia")
	code, _ := ana.post("/b/geral", "title", "Enquete", "body", "x", "question", "Qual?", "options", "só uma")
	wantCode(t, code, 400, "one option")
	_, body := ana.post("/b/geral", "title", "Enquete", "body", "x", "question", "Qual?", "options", "azul\r\nverde\r\n\r\nazul")
	has(t, body, "Qual?", "poll shown")
	if n := ta.count("SELECT COUNT(*) FROM poll_options"); n != 2 {
		t.Fatalf("%d options, want 2", n)
	}
	ana.post("/t/1/vote", "option", "1")
	_, body = bia.post("/t/1/vote", "option", "1")
	has(t, body, "2 (100%) · seu voto", "votes")
	_, body = bia.post("/t/1/vote", "option", "2")
	has(t, body, "1 (50%) · seu voto", "changed vote")
	if n := ta.count("SELECT COUNT(*) FROM poll_votes"); n != 2 {
		t.Errorf("%d votes, want 2", n)
	}
	code, _ = bia.post("/t/1/vote", "option", "77")
	wantCode(t, code, 400, "option of no poll")
	ta.exec("UPDATE threads SET locked = 1")
	code, _ = bia.post("/t/1/vote", "option", "1")
	wantCode(t, code, 403, "vote in a locked thread")
	ta.exec("DELETE FROM threads")
	if n := ta.count("SELECT COUNT(*) FROM poll_votes"); n != 0 {
		t.Error("votes outlived the thread")
	}
}

func TestModeratorOnlyInOwnSection(t *testing.T) {
	ta := newTestApp(t, noLimits)
	admin, mod, ana := ta.admin("chefe"), ta.member("mod"), ta.member("ana")
	admin.post("/admin/boards", "slug", "outra", "name", "Outra", "category", "Extras")
	ana.post("/b/geral", "title", "Na geral", "body", "x")
	ana.post("/b/outra", "title", "Na outra", "body", "y")
	code, _ := mod.post("/admin/threads/1/pin", "pinned", "1")
	wantCode(t, code, 404, "pin before being a moderator")
	code, _ = admin.post("/admin/boards/1/mods", "name", "ninguem", "on", "1")
	wantCode(t, code, 404, "unknown moderator")
	for range 2 { // a second click is fine
		code, body := admin.post("/admin/boards/1/mods", "name", "MOD", "on", "1")
		wantCode(t, code, 200, "add moderator")
		has(t, body, `href="/u/mod"`, "moderator listed")
	}

	_, body := mod.post("/admin/threads/1/pin", "pinned", "1")
	has(t, body, "📌", "pinned")
	mod.post("/admin/threads/1/lock", "locked", "1")
	code, _ = mod.post("/t/1", "body", "fechando")
	wantCode(t, code, 200, "moderator replies in a locked thread")
	has(t, ta.text(ana, "/t/1"), "moderador", "tag")

	for _, path := range []string{"/admin/threads/2/pin", "/admin/threads/2/lock", "/admin/posts/2/delete", "/p/2/resolve", "/admin/ban", "/admin/boards/1", "/admin/users/3/delete"} {
		code, _ = mod.post(path, "confirm", "yes", "name", "ana", "locked", "1", "pinned", "1")
		wantCode(t, code, 404, "moderator on "+path)
	}
	code, _ = mod.get("/admin")
	wantCode(t, code, 404, "moderator on /admin")

	// Reports reach the moderator of the section only.
	ana.post("/p/3/report", "reason", "ofensa")
	mod.post("/p/2/report", "reason", "spam")
	body = ta.text(mod, "/reports")
	has(t, body, "ofensa", "report in own section")
	hasNot(t, body, "spam", "report in another section")
	has(t, body, `denúncias <span class="new">1</span>`, "count")
	body = ta.text(admin, "/reports")
	has(t, body, "spam", "admin sees all")
	code, _ = ana.get("/reports")
	wantCode(t, code, 404, "reports for a member")
	body = func() string { _, b := mod.post("/p/3/resolve"); return b }()
	hasNot(t, body, "ofensa", "resolved report")

	admin.post("/admin/boards/1/mods", "name", "mod")
	code, _ = mod.post("/admin/threads/1/pin", "pinned", "0")
	wantCode(t, code, 404, "after being removed")
}

func TestPinnedFirst(t *testing.T) {
	ta := newTestApp(t, noLimits)
	ana := ta.member("ana")
	ana.post("/b/geral", "title", "Fixo", "body", "x")
	ana.post("/b/geral", "title", "Novo", "body", "y")
	ta.exec("UPDATE threads SET pinned = id = 1, bumped_at = id")
	body := ta.text(ana, "/b/geral")
	if strings.Index(body, ">Fixo<") > strings.Index(body, ">Novo<") {
		t.Error("pinned thread is not first in its section")
	}
	body = ta.text(ana, "/recent")
	if strings.Index(body, ">Fixo<") < strings.Index(body, ">Novo<") {
		t.Error("recent threads are not in order")
	}
}

func TestCategories(t *testing.T) {
	ta := newTestApp(t, noLimits)
	admin := ta.admin("chefe")
	admin.post("/admin/boards", "slug", "um", "name", "Um", "category", "Jogos")
	admin.post("/admin/boards", "slug", "dois", "name", "Dois")
	admin.post("/admin/boards", "slug", "tres", "name", "Três", "category", "Jogos")
	body := ta.text(admin, "/")
	if n := strings.Count(body, "Jogos"); n != 1 {
		t.Errorf("category shown %d times", n)
	}
	last := -1
	for _, s := range []string{"/b/geral", "/b/dois", "Jogos", "/b/um", "/b/tres"} {
		i := strings.Index(body, s)
		if i < last {
			t.Errorf("%s is out of order", s)
		}
		last = i
	}
	admin.post("/admin/boards/2", "name", "Renomeada", "description", "d", "category", "")
	has(t, ta.text(admin, "/"), "Renomeada", "edited section")
}

func TestProfileAndPassword(t *testing.T) {
	ta := newTestApp(t, noLimits)
	ana := ta.member("ana")
	elsewhere := ta.client()
	elsewhere.login("ana", goodPW)
	ana.post("/b/geral", "title", "Assunto", "body", "minha mensagem")
	_, body := ana.post("/account", "bio", "gosto de **café** <x>", "signature", "até *logo*")
	has(t, body, "gosto de <strong>café</strong> &lt;x&gt;", "bio")
	has(t, body, "minha mensagem", "posts on the profile")
	has(t, ta.text(ta.client(), "/t/1"), "até <em>logo</em>", "signature")
	code, _ := ana.post("/account", "signature", "a\nb\nc")
	wantCode(t, code, 400, "tall signature")
	code, _ = ana.get("/u/ninguem")
	wantCode(t, code, 404, "unknown profile")

	const newPW = "outra senha comprida" // #nosec G101 -- test account
	code, _ = ana.post("/account/password", "current", "senha errada!!", "password", newPW, "password2", newPW)
	wantCode(t, code, 403, "wrong current password")
	code, _ = ana.post("/account/password", "current", goodPW, "password", newPW, "password2", newPW)
	wantCode(t, code, 200, "change password")
	has(t, ta.text(ana, "/"), "/u/ana", "still logged in here")
	hasNot(t, ta.text(elsewhere, "/"), "/notices", "logged out elsewhere")
	code, _ = elsewhere.login("ana", goodPW)
	wantCode(t, code, 401, "old password")
	code, _ = elsewhere.login("ana", newPW)
	wantCode(t, code, 200, "new password")
}

func TestSearch(t *testing.T) {
	ta := newTestApp(t, noLimits)
	ta.a.searchLim = newLimiter(0, 1)
	ana := ta.member("ana")
	ana.post("/b/geral", "title", "Receitas de pão", "body", "Fermentação lenta <b>")
	for i := range 60 {
		ana.post("/t/1", "body", fmt.Sprint("farinha ", i))
	}
	body := ta.text(ta.client(), "/search?q=fermentacao")
	has(t, body, "/t/1?p=1#p1", "accents ignored")
	has(t, body, "&lt;b&gt;", "escaped excerpt")
	has(t, ta.text(ana, "/search?q=PAO"), "Receitas de pão", "title")
	body = ta.text(ana, "/search?q=farinha")
	has(t, body, "/search?q=farinha&amp;p=2", "pager keeps the query")
	has(t, ta.text(ana, "/search?q=farinha&p=2"), "farinha 0<", "page 2")
	for _, q := range []string{"", "%22", "a+OR", "NEAR(", "body:x", "*", "-", "%22a%22+AND+NOT", "^x", "%CC%81", "(((", "%00", "%F0%9F%98%80"} {
		ta.text(ana, "/search?q="+q)
	}
	has(t, ta.text(ana, "/search?q=inexistente"), "Nada encontrado", "no results")
	ta.exec("DELETE FROM threads")
	hasNot(t, ta.text(ana, "/search?q=farinha"), "/t/1", "deleted posts")
	ta.exec("INSERT INTO posts_fts(posts_fts, rank) VALUES ('integrity-check', 1)")
	ta.exec("INSERT INTO threads_fts(threads_fts, rank) VALUES ('integrity-check', 1)")
}

func TestActionLimits(t *testing.T) {
	ta := newTestApp(t, func(a *app) {
		a.actLim = newLimiter(time.Minute, 1)
		a.searchLim = newLimiter(time.Minute, 1)
	})
	ana := ta.member("ana")
	ana.post("/b/geral", "title", "Assunto", "body", "x")
	ana.post("/react", "r", "1:up:1")
	code, _ := ana.post("/react", "r", "1:think:1")
	wantCode(t, code, 429, "second reaction")
	ana.get("/search?q=x")
	code, _ = ana.get("/search?q=x")
	wantCode(t, code, 429, "second search")
}

func TestOldNoticesDropped(t *testing.T) {
	ta := newTestApp(t, noLimits)
	ana, bia := ta.member("ana"), ta.member("bia")
	ana.post("/b/geral", "title", "Assunto", "body", "x")
	bia.post("/t/1", "body", "velha")
	bia.post("/t/1", "body", "nova")
	ta.exec("UPDATE posts SET created_at = 1 WHERE id = 2")
	if err := maintain(t.Context(), ta.a.writer, now()); err != nil {
		t.Fatal(err)
	}
	if n := ta.count("SELECT COUNT(*) FROM notifications"); n != 1 {
		t.Errorf("%d notices left, want 1", n)
	}
}
