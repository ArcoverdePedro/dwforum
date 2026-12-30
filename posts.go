package main

// What one can do with posts besides writing them: preview, quote, edit,
// delete, react, vote, report. And what follows from reading and writing
// them: read marks and notices.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ---- queries ----

func idsJSON(ids []int64) string {
	b, _ := json.Marshal(ids) // numbers always marshal
	return string(b)
}

// lookupRefs finds where each post in ids is. Those that do not exist are
// left out.
func lookupRefs(ctx context.Context, db dbtx, ids []int64) (map[int64]ref, error) {
	out := map[int64]ref{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := db.QueryContext(ctx, `
		SELECT p.id, p.thread_id, u.name,
		       (SELECT COUNT(*) FROM posts q WHERE q.thread_id = p.thread_id AND q.id <= p.id)
		FROM posts p JOIN users u ON u.id = p.user_id
		WHERE p.id IN (SELECT value FROM json_each(?))`, idsJSON(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			id, thread, pos int64
			r               ref
		)
		if err := rows.Scan(&id, &thread, &r.Author, &pos); err != nil {
			return nil, err
		}
		r.URL = postURL(thread, pos, id)
		out[id] = r
	}
	return out, rows.Err()
}

// maxRefs is how many different posts one page links to with ">>12".
const maxRefs = 200

// formatPosts fills in the HTML of a page of posts, looking up every post
// they refer to at once.
func formatPosts(ctx context.Context, db dbtx, posts []Post) error {
	var all strings.Builder
	for _, p := range posts {
		all.WriteString(p.Body)
		all.WriteByte('\n')
	}
	refs, err := lookupRefs(ctx, db, refIDs(all.String(), maxRefs))
	if err != nil {
		return err
	}
	for i := range posts {
		if id := posts[i].ID; refs[id].URL != "" {
			refs[id] = ref{URL: fmt.Sprintf("#p%d", id), Author: refs[id].Author}
		}
	}
	for i := range posts {
		posts[i].HTML = formatText(posts[i].Body, refs)
	}
	return nil
}

func formatOne(ctx context.Context, db dbtx, body string) (template.HTML, error) {
	refs, err := lookupRefs(ctx, db, refIDs(body, maxRefs))
	return formatText(body, refs), err
}

// postInfo is a post and what decides who may do what with it.
type postInfo struct {
	ID       int64
	ThreadID int64
	BoardID  int64
	UserID   int64
	Author   string
	Title    string
	Body     string
	Locked   bool
	IsFirst  bool
	Position int64
}

func (p *postInfo) URL() string { return postURL(p.ThreadID, p.Position, p.ID) }

func postByID(ctx context.Context, db dbtx, id int64) (*postInfo, error) {
	var p postInfo
	err := db.QueryRowContext(ctx, `
		SELECT p.id, p.thread_id, t.board_id, p.user_id, u.name, t.title, p.body, t.locked,
		       (SELECT COUNT(*) FROM posts q WHERE q.thread_id = p.thread_id AND q.id <= p.id)
		FROM posts p JOIN threads t ON t.id = p.thread_id JOIN users u ON u.id = p.user_id
		WHERE p.id = ?`, id).
		Scan(&p.ID, &p.ThreadID, &p.BoardID, &p.UserID, &p.Author, &p.Title, &p.Body, &p.Locked, &p.Position)
	if ok, err := noRows(err); !ok {
		return nil, err
	}
	p.IsFirst = p.Position == 1
	return &p, nil
}

// editPost changes a post by its author and, for an opening post, the
// thread's title. Saving it unchanged does not mark it as edited.
func editPost(ctx context.Context, db *sql.DB, p *postInfo, title, body string) error {
	return inTx(ctx, db, func(tx *sql.Tx) error {
		if p.IsFirst {
			if _, err := tx.ExecContext(ctx, `UPDATE threads SET title = ? WHERE id = ? AND title <> ?`, title, p.ThreadID, title); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `UPDATE posts SET body = ?, edited_at = ? WHERE id = ? AND user_id = ? AND body <> ?`,
			body, now(), p.ID, p.UserID, body)
		return err
	})
}

// errHasReplies: the author cannot delete a thread others have replied to.
var errHasReplies = errors.New("thread has replies")

// deleteOwnPost deletes a post for its author. An opening post goes, with
// its thread, only while it has no replies: those are not the author's.
func deleteOwnPost(ctx context.Context, db *sql.DB, p *postInfo) error {
	return inTx(ctx, db, func(tx *sql.Tx) error {
		n, err := countPosts(ctx, tx, p.ThreadID)
		if err != nil {
			return err
		}
		if p.IsFirst && n > 1 {
			return errHasReplies
		}
		_, _, _, err = deletePost(ctx, tx, p.ID, p.IsFirst)
		return err
	})
}

// maxNotified: one post tells at most this many people they were quoted.
const maxNotified = 10

// notify tells the authors of the posts that body refers to, and the
// thread's author, about a new post. Nobody hears about their own posts, and
// each person gets one notice per post.
func notify(ctx context.Context, tx *sql.Tx, threadID, postID, userID int64, body string) error {
	if ids := refIDs(body, maxNotified); len(ids) > 0 {
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO notifications (user_id, post_id, kind)
			SELECT DISTINCT user_id, ?, 'quote' FROM posts
			WHERE id IN (SELECT value FROM json_each(?)) AND user_id <> ?`, postID, idsJSON(ids), userID); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO notifications (user_id, post_id, kind)
		SELECT user_id, ?, 'reply' FROM threads WHERE id = ? AND user_id <> ?`, postID, threadID, userID)
	return err
}

// needsRead: some of the thread's posts up to lastID are not marked as read
// by the user, or have a notice waiting.
func needsRead(ctx context.Context, db dbtx, userID, threadID, lastID int64) (need bool, err error) {
	err = db.QueryRowContext(ctx, `
		SELECT ?3 > MAX((SELECT read_up_to FROM users WHERE id = ?1),
		                COALESCE((SELECT last_post_id FROM thread_reads WHERE user_id = ?1 AND thread_id = ?2), 0))
		    OR EXISTS (SELECT 1 FROM notifications n JOIN posts p ON p.id = n.post_id
		               WHERE n.user_id = ?1 AND n.seen = 0 AND p.thread_id = ?2 AND p.id <= ?3)`,
		userID, threadID, lastID).Scan(&need)
	return need, err
}

// markRead marks a thread's posts up to lastID, and the notices about those
// from firstID on, as read. It returns how many notices that was.
func markRead(ctx context.Context, db *sql.DB, userID, threadID, firstID, lastID int64) (notices int64, err error) {
	err = inTx(ctx, db, func(tx *sql.Tx) error {
		// SELECT: the thread may have been deleted meanwhile.
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO thread_reads (user_id, thread_id, last_post_id)
			SELECT u.id, t.id, ? FROM users u, threads t WHERE u.id = ? AND t.id = ?
			ON CONFLICT (user_id, thread_id) DO UPDATE SET last_post_id = MAX(last_post_id, excluded.last_post_id)`,
			lastID, userID, threadID); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `
			UPDATE notifications SET seen = 1 WHERE user_id = ? AND seen = 0
			AND post_id IN (SELECT id FROM posts WHERE thread_id = ? AND id BETWEEN ? AND ?)`,
			userID, threadID, firstID, lastID)
		if err != nil {
			return err
		}
		notices, err = res.RowsAffected()
		return err
	})
	return notices, err
}

// markAllRead marks everything posted so far as read.
func markAllRead(ctx context.Context, db *sql.DB, userID int64) error {
	return inTx(ctx, db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE users SET read_up_to = (SELECT COALESCE(MAX(id), 0) FROM posts) WHERE id = ?`, userID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM thread_reads WHERE user_id = ?`, userID)
		return err
	})
}

// ---- reactions ----

// Reaction is one kind of reaction to a post.
type Reaction struct {
	Kind  string
	Emoji string
	Label string
	Count int64
	Mine  bool
}

var reactionKinds = []Reaction{
	{Kind: "up", Emoji: "👍", Label: "a favor"},
	{Kind: "down", Emoji: "👎", Label: "contra"},
	{Kind: "think", Emoji: "🤔", Label: "me fez pensar"},
}

// loadReactions gives every post all kinds, those with no reactions too.
func loadReactions(ctx context.Context, db dbtx, posts []Post, userID int64) error {
	ids := make([]int64, len(posts))
	at := map[int64]int{}
	for i := range posts {
		ids[i], at[posts[i].ID] = posts[i].ID, i
		posts[i].Reactions = slices.Clone(reactionKinds)
	}
	rows, err := db.QueryContext(ctx, `
		SELECT post_id, kind, COUNT(*), MAX(user_id = ?) FROM reactions
		WHERE post_id IN (SELECT value FROM json_each(?)) GROUP BY post_id, kind`, userID, idsJSON(ids))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			id int64
			r  Reaction
		)
		if err := rows.Scan(&id, &r.Kind, &r.Count, &r.Mine); err != nil {
			return err
		}
		for i, k := range reactionKinds {
			if k.Kind == r.Kind {
				posts[at[id]].Reactions[i].Count = r.Count
				posts[at[id]].Reactions[i].Mine = r.Mine
			}
		}
	}
	return rows.Err()
}

// setReaction adds or takes back a reaction. A vote up replaces the same
// person's vote down, and the other way round.
func setReaction(ctx context.Context, db *sql.DB, postID, userID int64, kind string, on bool) error {
	return inTx(ctx, db, func(tx *sql.Tx) error {
		gone := kind
		if opposite, ok := map[string]string{"up": "down", "down": "up"}[kind]; ok && on {
			gone = opposite
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM reactions WHERE post_id = ? AND user_id = ? AND kind = ?`, postID, userID, gone); err != nil || !on {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO reactions (post_id, user_id, kind) VALUES (?, ?, ?)`, postID, userID, kind)
		return err
	})
}

// ---- polls ----

type newPoll struct {
	Question string
	Options  []string
}

type Poll struct {
	Question string
	Options  []PollOption
	Total    int64
	Voted    bool
}

type PollOption struct {
	ID    int64
	Label string
	Votes int64
	Mine  bool
}

// Percent of all votes, rounded.
func (p *Poll) Percent(votes int64) int64 {
	if p.Total == 0 {
		return 0
	}
	return (votes*100 + p.Total/2) / p.Total
}

const maxPollOptions = 10

// parsePoll reads the poll fields of the new thread form; nil when they are
// empty. Options come one per line.
func parsePoll(question, options string) (*newPoll, bool) {
	if strings.TrimSpace(question) == "" && strings.TrimSpace(options) == "" {
		return nil, true
	}
	q, ok := cleanText(question, 1, 200)
	if !ok {
		return nil, false
	}
	p := &newPoll{Question: q}
	for line := range strings.SplitSeq(options, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		o, ok := cleanText(line, 1, 100)
		if !ok || len(p.Options) == maxPollOptions {
			return nil, false
		}
		if !slices.Contains(p.Options, o) {
			p.Options = append(p.Options, o)
		}
	}
	return p, len(p.Options) >= 2
}

func insertPoll(ctx context.Context, tx *sql.Tx, threadID int64, p *newPoll) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO polls (thread_id, question) VALUES (?, ?)`, threadID, p.Question); err != nil {
		return err
	}
	for _, o := range p.Options {
		if _, err := tx.ExecContext(ctx, `INSERT INTO poll_options (thread_id, label) VALUES (?, ?)`, threadID, o); err != nil {
			return err
		}
	}
	return nil
}

// loadPoll returns the thread's poll, or nil if it has none.
func loadPoll(ctx context.Context, db dbtx, threadID, userID int64) (*Poll, error) {
	var p Poll
	err := db.QueryRowContext(ctx, `SELECT question FROM polls WHERE thread_id = ?`, threadID).Scan(&p.Question)
	if ok, err := noRows(err); !ok {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `
		SELECT o.id, o.label, COUNT(v.user_id), COALESCE(MAX(v.user_id = ?), 0)
		FROM poll_options o LEFT JOIN poll_votes v ON v.option_id = o.id
		WHERE o.thread_id = ? GROUP BY o.id ORDER BY o.id`, userID, threadID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var o PollOption
		if err := rows.Scan(&o.ID, &o.Label, &o.Votes, &o.Mine); err != nil {
			return nil, err
		}
		p.Total += o.Votes
		p.Voted = p.Voted || o.Mine
		p.Options = append(p.Options, o)
	}
	return &p, rows.Err()
}

// castVote records or changes a vote; false if the thread has no such option.
func castVote(ctx context.Context, db dbtx, threadID, userID, optionID int64) (bool, error) {
	res, err := db.ExecContext(ctx, `
		INSERT INTO poll_votes (thread_id, user_id, option_id)
		SELECT thread_id, ?, id FROM poll_options WHERE id = ? AND thread_id = ?
		ON CONFLICT (thread_id, user_id) DO UPDATE SET option_id = excluded.option_id`, userID, optionID, threadID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// ---- moderators and reports ----

// canMod says whether u moderates the section: its moderators and admins do.
func canMod(ctx context.Context, db dbtx, u *User, boardID int64) (ok bool, err error) {
	if u == nil || u.IsAdmin || !u.IsMod {
		return u != nil && u.IsAdmin, nil
	}
	err = db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM board_mods WHERE board_id = ? AND user_id = ?)`, boardID, u.ID).Scan(&ok)
	return ok, err
}

// Report is a post someone reported.
type Report struct {
	PostRow
	Reporter string
	Reason   string
	SentAt   int64
}

// countReports counts the reports u can deal with.
func countReports(ctx context.Context, db dbtx, u *User) (n int64, err error) {
	err = db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM reports r JOIN posts p ON p.id = r.post_id JOIN threads t ON t.id = p.thread_id
		WHERE ? OR t.board_id IN (SELECT board_id FROM board_mods WHERE user_id = ?)`, u.IsAdmin, u.ID).Scan(&n)
	return n, err
}

// listReports returns one page of the reports u can deal with, oldest first.
func listReports(ctx context.Context, db dbtx, u *User, page int64) ([]Report, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT p.id, p.thread_id, t.title, a.name, p.body, p.created_at,
		       (SELECT COUNT(*) FROM posts q WHERE q.thread_id = p.thread_id AND q.id <= p.id),
		       s.name, r.reason, r.created_at
		FROM reports r JOIN posts p ON p.id = r.post_id JOIN threads t ON t.id = p.thread_id
		JOIN users a ON a.id = p.user_id JOIN users s ON s.id = r.user_id
		WHERE ? OR t.board_id IN (SELECT board_id FROM board_mods WHERE user_id = ?)
		ORDER BY r.id LIMIT ? OFFSET ?`, u.IsAdmin, u.ID, perPage, offset(page))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Report
	for rows.Next() {
		var (
			r    Report
			body string
		)
		if err := rows.Scan(&r.ID, &r.ThreadID, &r.Title, &r.Author, &body, &r.CreatedAt, &r.Position,
			&r.Reporter, &r.Reason, &r.SentAt); err != nil {
			return nil, err
		}
		r.Excerpt = excerpt(body, nil)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---- handlers ----

// compose is the page a post is written on: a reply that quotes, a preview,
// an edit.
type compose struct {
	Heading  string
	Action   string
	Back     string
	Submit   string
	HasTitle bool
	HasPoll  bool
	Title    string
	Body     string
	Question string
	Options  string
	Poll     *newPoll
	Preview  template.HTML
	// Set when the author may delete the post from here.
	DeleteAction string
}

func isPreview(r *http.Request) bool { return r.PostForm.Get("action") == "preview" }

func (a *app) showCompose(w http.ResponseWriter, r *http.Request, c compose) {
	if isPreview(r) {
		var err error
		if c.Preview, err = formatOne(r.Context(), a.readers, c.Body); err != nil {
			a.serverError(w, r, err)
			return
		}
	}
	a.render(w, r, http.StatusOK, "compose", view{Compose: &c})
}

// requireUser sends visitors who are not logged in to the login page.
func (a *app) requireUser(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if currentUser(r) == nil {
			redirect(w, r, "/login")
			return
		}
		h(w, r)
	}
}

// acting limits the small actions (reactions, votes, reports) of an account.
func (a *app) acting(w http.ResponseWriter, r *http.Request) bool {
	if a.actLim.allow(strconv.FormatInt(currentUser(r).ID, 10)) {
		return true
	}
	a.fail(w, r, http.StatusTooManyRequests, "Muitas ações seguidas. Aguarde alguns segundos.")
	return false
}

// post loads the post for a handler; nil when it has answered already.
func (a *app) post(w http.ResponseWriter, r *http.Request, id int64) *postInfo {
	p, err := postByID(r.Context(), a.readers, id)
	if err != nil {
		a.serverError(w, r, err)
		return nil
	}
	if p == nil {
		a.fail(w, r, http.StatusNotFound, "Post não encontrado.")
	}
	return p
}

// ownPost is post for its author only, while the thread is open.
func (a *app) ownPost(w http.ResponseWriter, r *http.Request, id int64) *postInfo {
	p := a.post(w, r, id)
	switch {
	case p == nil:
		return nil
	case p.UserID != currentUser(r).ID:
		a.fail(w, r, http.StatusForbidden, "Este post não é seu.")
		return nil
	case p.Locked && !currentUser(r).IsAdmin:
		a.fail(w, r, http.StatusForbidden, "Este tópico está trancado.")
		return nil
	}
	return p
}

// replyForm is the reply page of its own that "citar" opens.
func (a *app) replyForm(w http.ResponseWriter, r *http.Request, id int64) {
	t, err := threadByID(r.Context(), a.readers, id)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	if t == nil {
		a.fail(w, r, http.StatusNotFound, "Tópico não encontrado.")
		return
	}
	c := composeReply(t)
	if q, err := strconv.ParseInt(r.URL.Query().Get("quote"), 10, 64); err == nil {
		p, err := postByID(r.Context(), a.readers, q)
		if err != nil {
			a.serverError(w, r, err)
			return
		}
		if p != nil && p.ThreadID == id {
			c.Body, c.Back = quoteText(p.ID, p.Body), p.URL()
		}
	}
	a.showCompose(w, r, c)
}

func composeReply(t *ThreadRow) compose {
	path := fmt.Sprintf("/t/%d", t.ID)
	return compose{Heading: "Responder: " + t.Title, Action: path, Back: path, Submit: "Responder"}
}

func composeEdit(p *postInfo) compose {
	return compose{
		Heading: "Editar post", Action: fmt.Sprintf("/p/%d/edit", p.ID), Back: p.URL(), Submit: "Salvar",
		HasTitle: p.IsFirst, Title: p.Title, Body: p.Body, DeleteAction: fmt.Sprintf("/p/%d/delete", p.ID),
	}
}

func (a *app) editForm(w http.ResponseWriter, r *http.Request, id int64) {
	if p := a.ownPost(w, r, id); p != nil {
		a.showCompose(w, r, composeEdit(p))
	}
}

func (a *app) edit(w http.ResponseWriter, r *http.Request, id int64) {
	p := a.ownPost(w, r, id)
	if p == nil {
		return
	}
	title, ok1 := p.Title, true
	if p.IsFirst {
		title, ok1 = cleanText(r.PostForm.Get("title"), 3, 120)
	}
	body, ok2 := cleanText(r.PostForm.Get("body"), 1, 20000)
	if !ok1 || !ok2 {
		a.fail(w, r, http.StatusBadRequest, "Título deve ter de 3 a 120 caracteres e a mensagem de 1 a 20000.")
		return
	}
	if isPreview(r) {
		c := composeEdit(p)
		c.Title, c.Body = title, body
		a.showCompose(w, r, c)
		return
	}
	if !a.cooldown(w, r, currentUser(r)) {
		return
	}
	if err := editPost(r.Context(), a.writer, p, title, body); err != nil {
		a.serverError(w, r, err)
		return
	}
	redirect(w, r, p.URL())
}

func (a *app) deleteOwn(w http.ResponseWriter, r *http.Request, id int64) {
	p := a.ownPost(w, r, id)
	if p == nil {
		return
	}
	if r.PostForm.Get("confirm") != "yes" {
		a.fail(w, r, http.StatusBadRequest, "Marque a confirmação para apagar o post.")
		return
	}
	err := deleteOwnPost(r.Context(), a.writer, p)
	switch {
	case errors.Is(err, errHasReplies):
		a.fail(w, r, http.StatusConflict, "Este tópico já tem respostas. Você pode editar o post, ou pedir a um moderador para apagar o tópico.")
	case err != nil:
		a.serverError(w, r, err)
	case p.IsFirst:
		redirect(w, r, "/")
	default:
		redirect(w, r, fmt.Sprintf("/t/%d?p=%d", p.ThreadID, pageCount(p.Position-1)))
	}
}

// react takes "post:kind:1" or "post:kind:0", the state the button asked for, not a
// toggle (see adminSetLock).
func (a *app) react(w http.ResponseWriter, r *http.Request) {
	f := strings.Split(r.PostForm.Get("r"), ":")
	known := len(f) == 3 && slices.ContainsFunc(reactionKinds, func(k Reaction) bool { return k.Kind == f[1] })
	if !known {
		a.fail(w, r, http.StatusBadRequest, "Reação inválida.")
		return
	}
	id, err := strconv.ParseInt(f[0], 10, 64)
	if err != nil {
		a.notFound(w, r)
		return
	}
	p := a.post(w, r, id)
	if p == nil || !a.acting(w, r) {
		return
	}
	if err := setReaction(r.Context(), a.writer, id, currentUser(r).ID, f[1], f[2] == "1"); err != nil {
		a.serverError(w, r, err)
		return
	}
	redirect(w, r, p.URL())
}

func (a *app) vote(w http.ResponseWriter, r *http.Request, id int64) {
	t, err := threadByID(r.Context(), a.readers, id)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	if t == nil {
		a.fail(w, r, http.StatusNotFound, "Tópico não encontrado.")
		return
	}
	if t.Locked {
		a.fail(w, r, http.StatusForbidden, "Este tópico está trancado: a votação acabou.")
		return
	}
	if !a.acting(w, r) {
		return
	}
	option, _ := strconv.ParseInt(r.PostForm.Get("option"), 10, 64) // 0 is no option
	ok, err := castVote(r.Context(), a.writer, id, currentUser(r).ID, option)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	if !ok {
		a.fail(w, r, http.StatusBadRequest, "Escolha uma das opções.")
		return
	}
	redirect(w, r, fmt.Sprintf("/t/%d", id))
}

func (a *app) reportForm(w http.ResponseWriter, r *http.Request, id int64) {
	if p := a.post(w, r, id); p != nil {
		a.render(w, r, http.StatusOK, "report", view{Target: p, Excerpt: excerpt(p.Body, nil)})
	}
}

func (a *app) report(w http.ResponseWriter, r *http.Request, id int64) {
	p := a.post(w, r, id)
	if p == nil {
		return
	}
	reason, ok := cleanText(r.PostForm.Get("reason"), 1, 500)
	if !ok {
		a.fail(w, r, http.StatusBadRequest, "Diga o motivo, em até 500 caracteres.")
		return
	}
	if !a.acting(w, r) {
		return
	}
	if _, err := a.writer.ExecContext(r.Context(), `INSERT OR IGNORE INTO reports (post_id, user_id, reason, created_at) VALUES (?, ?, ?, ?)`,
		id, currentUser(r).ID, reason, now()); err != nil {
		a.serverError(w, r, err)
		return
	}
	a.done(w, r, "Denúncia enviada. Obrigado: a moderação vai olhar.")
}

func (a *app) reports(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	if !u.IsAdmin && !u.IsMod {
		a.notFound(w, r)
		return
	}
	page, pages := pageParam(r), pageCount(u.Reports)
	if page > pages {
		a.notFound(w, r)
		return
	}
	list, err := listReports(r.Context(), a.readers, u, page)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	a.render(w, r, http.StatusOK, "reports", view{Reports: list, Page: page, Pages: pages, Base: "/reports"})
}

// resolveReports closes every report of a post, which stays up.
func (a *app) resolveReports(w http.ResponseWriter, r *http.Request, id int64) {
	p := a.moderated(w, r, id)
	if p == nil {
		return
	}
	if _, err := a.writer.ExecContext(r.Context(), `DELETE FROM reports WHERE post_id = ?`, id); err != nil {
		a.serverError(w, r, err)
		return
	}
	redirect(w, r, "/reports")
}

// moderated is post for those who moderate its section; to anyone else the
// address does not exist.
func (a *app) moderated(w http.ResponseWriter, r *http.Request, id int64) *postInfo {
	if u := currentUser(r); u == nil || !u.IsAdmin && !u.IsMod {
		a.notFound(w, r)
		return nil
	}
	p := a.post(w, r, id)
	if p == nil {
		return nil
	}
	ok, err := canMod(r.Context(), a.readers, currentUser(r), p.BoardID)
	if err != nil {
		a.serverError(w, r, err)
		return nil
	}
	if !ok {
		a.notFound(w, r)
		return nil
	}
	return p
}

// readTimeout: marking a thread as read waits this long for the database at
// most. The page matters more; the mark is made on the next visit.
const readTimeout = time.Second

// sawPosts marks the posts a page is about to show as read.
func (a *app) sawPosts(r *http.Request, threadID int64, posts []Post) {
	u := currentUser(r)
	if u == nil || len(posts) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), readTimeout)
	defer cancel()
	first, last := posts[0].ID, posts[len(posts)-1].ID
	if need, err := needsRead(ctx, a.readers, u.ID, threadID, last); err != nil || !need {
		return
	}
	if n, err := markRead(ctx, a.writer, u.ID, threadID, first, last); err == nil {
		u.Notices -= n // the header of this page counts them no more
	}
}

func (a *app) readAll(w http.ResponseWriter, r *http.Request) {
	if err := markAllRead(r.Context(), a.writer, currentUser(r).ID); err != nil {
		a.serverError(w, r, err)
		return
	}
	redirect(w, r, "/recent")
}
