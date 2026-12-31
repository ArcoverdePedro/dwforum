package main

// Profiles, the account page, notices, moderators, recent threads, search.

import (
	"context"
	"database/sql"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

// PostRow is a post in a list outside its thread.
type PostRow struct {
	ID        int64
	ThreadID  int64
	Title     string
	Author    string
	Excerpt   string
	CreatedAt int64
	Position  int64
	// Notices only: "quote" or "reply", and whether it was seen.
	Kind string
	Seen bool
}

func (p PostRow) URL() string { return postURL(p.ThreadID, p.Position, p.ID) }

// postRows is the common part of the lists of posts: from picks them, as
// "p" and, for notices, "n" with its kind and seen.
func postRows(ctx context.Context, db dbtx, words []string, query string, args ...any) ([]PostRow, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PostRow
	for rows.Next() {
		var (
			p    PostRow
			body string
		)
		if err := rows.Scan(&p.ID, &p.ThreadID, &p.Title, &p.Author, &body, &p.CreatedAt, &p.Position, &p.Kind, &p.Seen); err != nil {
			return nil, err
		}
		p.Excerpt = excerpt(body, words)
		out = append(out, p)
	}
	return out, rows.Err()
}

const postCols = `p.id, p.thread_id, t.title, u.name, p.body, p.created_at,
	(SELECT COUNT(*) FROM posts q WHERE q.thread_id = p.thread_id AND q.id <= p.id)`

const postJoins = ` JOIN threads t ON t.id = p.thread_id JOIN users u ON u.id = p.user_id `

// ---- profiles ----

type Profile struct {
	ID        int64
	Name      string
	IsAdmin   bool
	Banned    bool
	CreatedAt int64
	Threads   int64
	Posts     int64
	Bio       string
	Signature string
	BioHTML   template.HTML
	SigHTML   template.HTML
	// The sections they moderate.
	Mods []Board
}

func profileByName(ctx context.Context, db dbtx, name string) (*Profile, error) {
	var p Profile
	err := db.QueryRowContext(ctx, `
		SELECT id, name, is_admin, banned, created_at, bio, signature,
		       (SELECT COUNT(*) FROM threads WHERE user_id = u.id),
		       (SELECT COUNT(*) FROM posts WHERE user_id = u.id)
		FROM users u WHERE name = ?`, name).
		Scan(&p.ID, &p.Name, &p.IsAdmin, &p.Banned, &p.CreatedAt, &p.Bio, &p.Signature, &p.Threads, &p.Posts)
	if ok, err := noRows(err); !ok {
		return nil, err
	}
	p.BioHTML, p.SigHTML = formatText(p.Bio, nil), formatText(p.Signature, nil)
	rows, err := db.QueryContext(ctx, `SELECT b.slug, b.name FROM board_mods m JOIN boards b ON b.id = m.board_id
		WHERE m.user_id = ? ORDER BY b.id`, p.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var b Board
		if err := rows.Scan(&b.Slug, &b.Name); err != nil {
			return nil, err
		}
		p.Mods = append(p.Mods, b)
	}
	return &p, rows.Err()
}

func (a *app) profile(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !validName(name) {
		a.notFound(w, r)
		return
	}
	p, err := profileByName(r.Context(), a.readers, name)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	if p == nil {
		a.fail(w, r, http.StatusNotFound, "User not found.")
		return
	}
	page, pages := pageParam(r), pageCount(p.Posts)
	if page > pages {
		a.notFound(w, r)
		return
	}
	posts, err := postRows(r.Context(), a.readers, nil, `SELECT `+postCols+`, '', 1 FROM posts p`+postJoins+`
		WHERE p.user_id = ? ORDER BY p.created_at DESC, p.id DESC LIMIT ? OFFSET ?`, p.ID, perPage, offset(page))
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	a.render(w, r, http.StatusOK, "profile", view{Profile: p, Found: posts, Page: page, Pages: pages, Base: "/u/" + p.Name})
}

// ---- own account ----

func (a *app) account(w http.ResponseWriter, r *http.Request) {
	p, err := profileByName(r.Context(), a.readers, currentUser(r).Name)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	if p == nil {
		a.notFound(w, r) // deleted just now
		return
	}
	a.render(w, r, http.StatusOK, "account", view{Profile: p})
}

func (a *app) saveProfile(w http.ResponseWriter, r *http.Request) {
	bio, ok1 := cleanText(r.PostForm.Get("bio"), 0, 1000)
	sig, ok2 := cleanText(r.PostForm.Get("signature"), 0, 200)
	// Shown under every post: two lines at most.
	if !ok1 || !ok2 || strings.Count(sig, "\n") > 1 {
		a.fail(w, r, http.StatusBadRequest, "About you: up to 1000 characters. Signature: up to 200, on at most 2 lines.")
		return
	}
	u := currentUser(r)
	if _, err := a.writer.ExecContext(r.Context(), `UPDATE users SET bio = ?, signature = ? WHERE id = ?`, bio, sig, u.ID); err != nil {
		a.serverError(w, r, err)
		return
	}
	redirect(w, r, "/u/"+u.Name)
}

// changePassword replaces the password, but only while old is still the
// account's hash (see createSession), and logs the account out everywhere.
func changePassword(ctx context.Context, db *sql.DB, id int64, old, hash []byte) (changed bool, err error) {
	err = inTx(ctx, db, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE users SET pass_hash = ? WHERE id = ? AND CAST(pass_hash AS BLOB) = ?`, hash, id, old)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
		changed = true
		_, err = tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, id)
		return err
	})
	return changed, err
}

// passwordAgain checks the password typed again in "current", with the same
// count of wrong ones as the login: someone at a browser left logged in
// cannot take the account over. It returns nil when it has answered the
// request, through bad if the password is wrong.
func (a *app) passwordAgain(w http.ResponseWriter, r *http.Request, bad func()) *credentials {
	name, pw := currentUser(r).Name, r.PostForm.Get("current")
	if !validPassword(pw) {
		bad()
		return nil
	}
	if !a.loginNameLim.allow(strings.ToLower(name)) {
		a.fail(w, r, http.StatusTooManyRequests, "Too many wrong passwords for this account. Wait a few seconds.")
		return nil
	}
	c, err := loginRow(r.Context(), a.readers, name)
	if err != nil {
		a.serverError(w, r, err)
		return nil
	}
	ok := false
	if err := a.bcrypt(r.Context(), func() { ok = c != nil && verifyPassword(pw, c.hash) }); err != nil {
		a.busy(w, r)
		return nil
	}
	if !ok {
		bad()
		return nil
	}
	return c
}

func (a *app) savePassword(w http.ResponseWriter, r *http.Request) {
	pw := r.PostForm.Get("password")
	if !validPassword(pw) {
		a.fail(w, r, http.StatusBadRequest, "The password must have 10 to 72 bytes.")
		return
	}
	if pw != r.PostForm.Get("password2") {
		a.fail(w, r, http.StatusBadRequest, "The passwords do not match.")
		return
	}
	bad := func() { a.fail(w, r, http.StatusForbidden, "The current password is wrong.") }
	c := a.passwordAgain(w, r, bad)
	if c == nil {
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
	ok, err := changePassword(r.Context(), a.writer, c.id, c.hash, hash)
	if err == nil && ok {
		a.loginNameLim.reset(strings.ToLower(currentUser(r).Name))
		_, err = a.startSession(w, r, c.id, hash, c.totp)
	}
	switch {
	case err != nil:
		a.serverError(w, r, err)
	case !ok:
		bad() // changed while this one was being checked
	default:
		a.done(w, r, "Password changed. This account's other sessions were logged out.")
	}
}

// ---- notices ----

func (a *app) notices(w http.ResponseWriter, r *http.Request) {
	u, page := currentUser(r), pageParam(r)
	var total int64
	if err := a.readers.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM notifications WHERE user_id = ?`, u.ID).Scan(&total); err != nil {
		a.serverError(w, r, err)
		return
	}
	pages := pageCount(total)
	if page > pages {
		a.notFound(w, r)
		return
	}
	list, err := postRows(r.Context(), a.readers, nil, `SELECT `+postCols+`, n.kind, n.seen
		FROM notifications n JOIN posts p ON p.id = n.post_id`+postJoins+`
		WHERE n.user_id = ? ORDER BY n.id DESC LIMIT ? OFFSET ?`, u.ID, perPage, offset(page))
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	a.render(w, r, http.StatusOK, "notices", view{Found: list, Page: page, Pages: pages, Base: "/notices"})
}

func (a *app) noticesSeen(w http.ResponseWriter, r *http.Request) {
	if _, err := a.writer.ExecContext(r.Context(), `UPDATE notifications SET seen = 1 WHERE user_id = ? AND seen = 0`, currentUser(r).ID); err != nil {
		a.serverError(w, r, err)
		return
	}
	redirect(w, r, "/notices")
}

// ---- recent threads and search ----

func (a *app) recent(w http.ResponseWriter, r *http.Request) {
	page := pageParam(r)
	threads, total, err := listThreads(r.Context(), a.readers, 0, userID(r), page)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	pages := pageCount(total)
	if page > pages {
		a.notFound(w, r)
		return
	}
	a.render(w, r, http.StatusOK, "recent", view{Threads: threads, ShowBoard: true, Page: page, Pages: pages, Base: "/recent"})
}

// maxFound: a search counts and pages through this many posts at most, so a
// common word costs no more than a rare one.
const maxFound = 1000

// searchWords splits what was typed into words. Only letters and digits are
// kept: nothing in it can act as FTS5 query syntax.
func searchWords(q string) []string {
	words := strings.FieldsFunc(q, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.Is(unicode.M, r)
	})
	var out []string
	for _, w := range words {
		if len(out) < 10 && strings.ContainsFunc(w, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) {
			out = append(out, w)
		}
	}
	return out
}

// matchQuery finds what has all the words, also as beginnings of longer ones
// when they have 3 letters or more.
func matchQuery(words []string) string {
	var b strings.Builder
	for _, w := range words {
		b.WriteString(`"` + w + `"`)
		if utf8.RuneCountInString(w) >= 3 {
			b.WriteByte('*')
		}
		b.WriteByte(' ')
	}
	return b.String()
}

func (a *app) search(w http.ResponseWriter, r *http.Request) {
	q, ok := cleanText(r.URL.Query().Get("q"), 0, 100)
	if !ok {
		a.fail(w, r, http.StatusBadRequest, "Search for up to 100 characters.")
		return
	}
	v := view{Query: q, Page: pageParam(r), Pages: 1, Base: "/search?q=" + url.QueryEscape(q)}
	words := searchWords(q)
	if len(words) == 0 {
		a.render(w, r, http.StatusOK, "search", v)
		return
	}
	key := circuit(r)
	if key == "" {
		key = "local"
	}
	if !a.searchLim.allow(key) {
		a.fail(w, r, http.StatusTooManyRequests, "Too many searches in a row. Wait a few seconds.")
		return
	}
	ctx, match := r.Context(), matchQuery(words)
	err := a.readers.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM posts_fts WHERE posts_fts MATCH ? LIMIT ?)`,
		match, maxFound).Scan(&v.Total)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	if v.Pages = pageCount(v.Total); v.Page > v.Pages {
		a.notFound(w, r)
		return
	}
	v.Capped = v.Total == maxFound
	if v.Page == 1 {
		if v.Titles, err = searchTitles(ctx, a.readers, match); err != nil {
			a.serverError(w, r, err)
			return
		}
	}
	// Newest first: ranking would have to read every match.
	v.Found, err = postRows(ctx, a.readers, words, `
		WITH f AS MATERIALIZED (SELECT rowid AS id FROM posts_fts WHERE posts_fts MATCH ? ORDER BY rowid DESC LIMIT ? OFFSET ?)
		SELECT `+postCols+`, '', 1 FROM f JOIN posts p ON p.id = f.id`+postJoins+`ORDER BY p.id DESC`,
		match, perPage, offset(v.Page))
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	a.render(w, r, http.StatusOK, "search", v)
}

// searchTitles returns the 20 newest threads with match in the title.
func searchTitles(ctx context.Context, db dbtx, match string) ([]ThreadRow, error) {
	rows, err := db.QueryContext(ctx, `
		WITH f AS MATERIALIZED (SELECT rowid AS id FROM threads_fts WHERE threads_fts MATCH ? ORDER BY rowid DESC LIMIT 20)
		SELECT t.id, t.title, b.name, u.name FROM f JOIN threads t ON t.id = f.id
		JOIN boards b ON b.id = t.board_id JOIN users u ON u.id = t.user_id ORDER BY t.id DESC`, match)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ThreadRow
	for rows.Next() {
		var t ThreadRow
		if err := rows.Scan(&t.ID, &t.Title, &t.BoardName, &t.Author); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ---- section settings (admin) ----

func listMods(ctx context.Context, db dbtx, boardID int64) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT u.name FROM board_mods m JOIN users u ON u.id = m.user_id
		WHERE m.board_id = ? ORDER BY u.name`, boardID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (a *app) adminBoard(w http.ResponseWriter, r *http.Request, id int64) {
	b, err := boardByID(r.Context(), a.readers, id)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	if b == nil {
		a.fail(w, r, http.StatusNotFound, "Section not found.")
		return
	}
	mods, err := listMods(r.Context(), a.readers, id)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	a.render(w, r, http.StatusOK, "adminboard", view{Board: b, Mods: mods})
}

func (a *app) adminUpdateBoard(w http.ResponseWriter, r *http.Request, id int64) {
	name, desc, category, ok := boardFields(r)
	if !ok {
		a.fail(w, r, http.StatusBadRequest, "Name up to 60. Description up to 200. Category up to 60.")
		return
	}
	if err := updateBoard(r.Context(), a.writer, id, name, desc, category); err != nil {
		a.serverError(w, r, err)
		return
	}
	redirect(w, r, "/admin")
}

func boardFields(r *http.Request) (name, desc, category string, ok bool) {
	name, ok1 := cleanText(r.PostForm.Get("name"), 1, 60)
	desc, ok2 := cleanText(r.PostForm.Get("description"), 0, 200)
	category, ok3 := cleanText(r.PostForm.Get("category"), 0, 60)
	return name, desc, category, ok1 && ok2 && ok3
}

// adminSetMod adds (on=1) or removes a moderator of the section.
func (a *app) adminSetMod(w http.ResponseWriter, r *http.Request, id int64) {
	name := strings.TrimSpace(r.PostForm.Get("name"))
	q := `DELETE FROM board_mods WHERE board_id = ? AND user_id = (SELECT id FROM users WHERE name = ?)`
	if r.PostForm.Get("on") == "1" {
		q = `INSERT INTO board_mods (board_id, user_id)
			SELECT b.id, u.id FROM boards b, users u WHERE b.id = ? AND u.name = ? AND u.banned = 0
			ON CONFLICT DO UPDATE SET user_id = excluded.user_id`
	}
	res, err := a.writer.ExecContext(r.Context(), q, id, name)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 && r.PostForm.Get("on") == "1" {
		a.fail(w, r, http.StatusNotFound, "User not found (or banned).")
		return
	}
	redirect(w, r, fmt.Sprintf("/admin/boards/%d", id))
}
