package main

// SQLite storage. openDB brings any forum.db from an earlier version up to
// date without removing anything: the earlier version can still open the
// result, so going back to it after an update keeps working.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"html/template"
	"net/url"
	"os"
	"time"

	_ "modernc.org/sqlite"
)

const perPage = 50

const schema = `
CREATE TABLE IF NOT EXISTS users (
	id         INTEGER PRIMARY KEY,
	name       TEXT    NOT NULL UNIQUE COLLATE NOCASE,
	pass_hash  BLOB    NOT NULL,
	is_admin   INTEGER NOT NULL DEFAULT 0,
	banned     INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS sessions (
	token_hash BLOB    PRIMARY KEY,
	user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	expires_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS boards (
	id          INTEGER PRIMARY KEY,
	slug        TEXT    NOT NULL UNIQUE,
	name        TEXT    NOT NULL,
	description TEXT    NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS threads (
	id         INTEGER PRIMARY KEY,
	board_id   INTEGER NOT NULL REFERENCES boards(id) ON DELETE CASCADE,
	user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	title      TEXT    NOT NULL,
	locked     INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	bumped_at  INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS threads_board_bump ON threads(board_id, bumped_at DESC);
CREATE TABLE IF NOT EXISTS posts (
	id         INTEGER PRIMARY KEY,
	thread_id  INTEGER NOT NULL REFERENCES threads(id) ON DELETE CASCADE,
	user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	body       TEXT    NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS posts_thread ON posts(thread_id, id);
CREATE INDEX IF NOT EXISTS posts_user ON posts(user_id, created_at);
`

// columns added after the first version. Checked one by one instead of
// through user_version: earlier versions set that back to 1 when they run.
var newColumns = []struct{ table, name, add string }{
	{"users", "bio", `ALTER TABLE users ADD COLUMN bio TEXT NOT NULL DEFAULT ''`},
	{"users", "signature", `ALTER TABLE users ADD COLUMN signature TEXT NOT NULL DEFAULT ''`},
	// Posts up to this id count as read. Everything already there does, or
	// the whole forum would show as new after the update.
	{"users", "read_up_to", `ALTER TABLE users ADD COLUMN read_up_to INTEGER NOT NULL DEFAULT 0;
		UPDATE users SET read_up_to = (SELECT COALESCE(MAX(id), 0) FROM posts)`},
	// Two-step login of admins (totp.go); an earlier version ignores it.
	{"users", "totp_secret", `ALTER TABLE users ADD COLUMN totp_secret TEXT NOT NULL DEFAULT ''`},
	{"users", "totp_last", `ALTER TABLE users ADD COLUMN totp_last INTEGER NOT NULL DEFAULT 0`},
	{"boards", "category", `ALTER TABLE boards ADD COLUMN category TEXT NOT NULL DEFAULT ''`},
	{"threads", "pinned", `ALTER TABLE threads ADD COLUMN pinned INTEGER NOT NULL DEFAULT 0`},
	{"posts", "edited_at", `ALTER TABLE posts ADD COLUMN edited_at INTEGER NOT NULL DEFAULT 0`},
}

// schema2 is what came after the first version, once newColumns are in.
const schema2 = `
CREATE INDEX IF NOT EXISTS threads_board_pin ON threads(board_id, pinned DESC, bumped_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS threads_bump ON threads(bumped_at DESC, id DESC);
CREATE TABLE IF NOT EXISTS thread_reads (
	user_id      INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	thread_id    INTEGER NOT NULL REFERENCES threads(id) ON DELETE CASCADE,
	last_post_id INTEGER NOT NULL,
	PRIMARY KEY (user_id, thread_id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS thread_reads_thread ON thread_reads(thread_id);
CREATE TABLE IF NOT EXISTS notifications (
	id      INTEGER PRIMARY KEY,
	user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	post_id INTEGER NOT NULL REFERENCES posts(id) ON DELETE CASCADE,
	kind    TEXT    NOT NULL,
	seen    INTEGER NOT NULL DEFAULT 0,
	UNIQUE (post_id, user_id)
);
CREATE INDEX IF NOT EXISTS notifications_user ON notifications(user_id, seen);
CREATE TABLE IF NOT EXISTS reactions (
	post_id INTEGER NOT NULL REFERENCES posts(id) ON DELETE CASCADE,
	user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	kind    TEXT    NOT NULL,
	PRIMARY KEY (post_id, user_id, kind)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS reactions_user ON reactions(user_id);
CREATE TABLE IF NOT EXISTS polls (
	thread_id INTEGER PRIMARY KEY REFERENCES threads(id) ON DELETE CASCADE,
	question  TEXT    NOT NULL
);
CREATE TABLE IF NOT EXISTS poll_options (
	id        INTEGER PRIMARY KEY,
	thread_id INTEGER NOT NULL REFERENCES polls(thread_id) ON DELETE CASCADE,
	label     TEXT    NOT NULL
);
CREATE INDEX IF NOT EXISTS poll_options_thread ON poll_options(thread_id);
CREATE TABLE IF NOT EXISTS poll_votes (
	thread_id INTEGER NOT NULL REFERENCES polls(thread_id) ON DELETE CASCADE,
	user_id   INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	option_id INTEGER NOT NULL REFERENCES poll_options(id) ON DELETE CASCADE,
	PRIMARY KEY (thread_id, user_id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS poll_votes_user ON poll_votes(user_id);
CREATE INDEX IF NOT EXISTS poll_votes_option ON poll_votes(option_id);
CREATE TABLE IF NOT EXISTS board_mods (
	board_id INTEGER NOT NULL REFERENCES boards(id) ON DELETE CASCADE,
	user_id  INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	PRIMARY KEY (board_id, user_id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS board_mods_user ON board_mods(user_id);
CREATE TABLE IF NOT EXISTS reports (
	id         INTEGER PRIMARY KEY,
	post_id    INTEGER NOT NULL REFERENCES posts(id) ON DELETE CASCADE,
	user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	reason     TEXT    NOT NULL,
	created_at INTEGER NOT NULL,
	UNIQUE (post_id, user_id)
);
CREATE INDEX IF NOT EXISTS reports_user ON reports(user_id);

-- The highest post id ever deleted. SQLite would hand the id of a deleted
-- last post to the next one, and a ">>12" or a read mark would then point
-- to a different post.
CREATE TABLE IF NOT EXISTS post_ids (last INTEGER NOT NULL);
INSERT INTO post_ids SELECT 0 WHERE NOT EXISTS (SELECT 1 FROM post_ids);
CREATE TRIGGER IF NOT EXISTS posts_ids_ad AFTER DELETE ON posts BEGIN
	UPDATE post_ids SET last = old.id WHERE last < old.id;
END;
`

// searchSchema is the search index (FTS5, accents ignored). Triggers keep it
// in step with the text, which it does not store a second time.
const searchSchema = `
CREATE VIRTUAL TABLE posts_fts USING fts5(body, content='posts', content_rowid='id', tokenize='unicode61 remove_diacritics 2');
CREATE VIRTUAL TABLE threads_fts USING fts5(title, content='threads', content_rowid='id', tokenize='unicode61 remove_diacritics 2');
CREATE TRIGGER posts_fts_ai AFTER INSERT ON posts BEGIN
	INSERT INTO posts_fts(rowid, body) VALUES (new.id, new.body);
END;
CREATE TRIGGER posts_fts_ad AFTER DELETE ON posts BEGIN
	INSERT INTO posts_fts(posts_fts, rowid, body) VALUES ('delete', old.id, old.body);
END;
CREATE TRIGGER posts_fts_au AFTER UPDATE OF body ON posts BEGIN
	INSERT INTO posts_fts(posts_fts, rowid, body) VALUES ('delete', old.id, old.body);
	INSERT INTO posts_fts(rowid, body) VALUES (new.id, new.body);
END;
CREATE TRIGGER threads_fts_ai AFTER INSERT ON threads BEGIN
	INSERT INTO threads_fts(rowid, title) VALUES (new.id, new.title);
END;
CREATE TRIGGER threads_fts_ad AFTER DELETE ON threads BEGIN
	INSERT INTO threads_fts(threads_fts, rowid, title) VALUES ('delete', old.id, old.title);
END;
CREATE TRIGGER threads_fts_au AFTER UPDATE OF title ON threads BEGIN
	INSERT INTO threads_fts(threads_fts, rowid, title) VALUES ('delete', old.id, old.title);
	INSERT INTO threads_fts(rowid, title) VALUES (new.id, new.title);
END;
INSERT INTO posts_fts(posts_fts) VALUES ('rebuild');
INSERT INTO threads_fts(threads_fts) VALUES ('rebuild');
`

// migrate creates or completes the schema; run again, it changes nothing.
func migrate(ctx context.Context, tx *sql.Tx) error {
	// A brand-new database starts with one section, so the forum works at once.
	// user_version marks it as set up: deleting that section later sticks.
	if _, err := tx.ExecContext(ctx, schema+`
		INSERT INTO boards (slug, name) SELECT 'general', 'General'
		WHERE (SELECT user_version FROM pragma_user_version) = 0 AND NOT EXISTS (SELECT 1 FROM boards);
		PRAGMA user_version = 1;
		-- The first section used to be created under a non-English name.
		UPDATE OR IGNORE boards SET slug = 'general', name = CASE name WHEN 'Geral' THEN 'General' ELSE name END
		WHERE slug = 'geral';`); err != nil {
		return err
	}
	for _, c := range newColumns {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, c.table, c.name).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			if _, err := tx.ExecContext(ctx, c.add); err != nil {
				return err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, schema2); err != nil {
		return err
	}
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE name = 'posts_fts'`).Scan(&n); err != nil || n > 0 {
		return err
	}
	_, err := tx.ExecContext(ctx, searchSchema)
	return err
}

func dsn(path string, pragmas ...string) string {
	q := url.Values{}
	for _, p := range pragmas {
		q.Add("_pragma", p)
	}
	return "file:" + path + "?" + q.Encode()
}

// openDB opens the one connection that does every write (SQLite allows one
// writer at a time) and sets up the database.
func openDB(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", dsn(path,
		"secure_delete(1)", "foreign_keys(1)", "journal_mode(WAL)", "synchronous(NORMAL)",
		"busy_timeout(5000)", "temp_store(MEMORY)"))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	err = inTx(ctx, db, func(tx *sql.Tx) error { return migrate(ctx, tx) })
	if err == nil {
		err = scrub(ctx, db)
	}
	if err != nil {
		_ = db.Close() // already failing; the schema error is the one to report
		return nil, err
	}
	return db, nil
}

// scrub makes the search index erase the words of deleted posts, as the
// secure_delete pragma does for the rest of the file. The first time, it also
// clears what earlier versions left behind. The option is set last, so an
// interrupted run starts over.
func scrub(ctx context.Context, db *sql.DB) error {
	var done bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM threads_fts_config WHERE k = 'secure-delete' AND v = 1)`).Scan(&done); err != nil || done {
		return err
	}
	for _, q := range []string{
		`INSERT INTO posts_fts(posts_fts) VALUES ('rebuild')`,
		`INSERT INTO threads_fts(threads_fts) VALUES ('rebuild')`,
		`VACUUM`,
		`PRAGMA wal_checkpoint(TRUNCATE)`,
		`INSERT INTO posts_fts(posts_fts, rank) VALUES ('secure-delete', 1)`,
		`INSERT INTO threads_fts(threads_fts, rank) VALUES ('secure-delete', 1)`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

// openReaders opens a pool of n connections that can only read: a bug or
// injection on a page can never change data through them. WAL lets them run
// in parallel with each other and with the writer. Open after openDB.
func openReaders(path string, n int) (*sql.DB, error) {
	db, err := sql.Open("sqlite", dsn(path, "busy_timeout(5000)", "temp_store(MEMORY)", "query_only(1)"))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(n)
	db.SetMaxIdleConns(n)
	return db, nil
}

// dbtx is what the queries need: a pool or a transaction.
type dbtx interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// inTx runs f in a transaction on db, committing if it returns nil.
func inTx(ctx context.Context, db *sql.DB, f func(tx *sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// maintain is the hourly upkeep: it drops expired sessions and notices about
// posts over 90 days old, lets SQLite refresh the statistics its query planner
// uses, and empties the write-ahead log, which still holds deleted text.
func maintain(ctx context.Context, db *sql.DB, now int64) error {
	if _, err := db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, now); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM notifications
		WHERE post_id IN (SELECT id FROM posts WHERE created_at < ?)`, now-90*24*3600); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `PRAGMA optimize`); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	return err
}

// dbSize is the size of the database in bytes, without the free space inside.
func dbSize(ctx context.Context, db dbtx) (n int64, err error) {
	err = db.QueryRowContext(ctx, `SELECT (page_count - freelist_count) * page_size
		FROM pragma_page_count, pragma_freelist_count, pragma_page_size`).Scan(&n)
	return n, err
}

func now() int64 { return time.Now().Unix() }

// fmtDate formats a Unix time in UTC.
func fmtDate(ts int64) string { return time.Unix(ts, 0).UTC().Format("2006-01-02 15:04") }

func offset(page int64) int64 { return (page - 1) * perPage }

// noRows turns sql.ErrNoRows into found == false.
func noRows(err error) (found bool, _ error) {
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

type User struct {
	ID      int64
	Name    string
	IsAdmin bool
	// Moderates at least one section.
	IsMod bool
	// Notices not seen yet, and reports waiting (admins and moderators).
	Notices int64
	Reports int64
}

type Board struct {
	ID          int64
	Slug        string
	Name        string
	Description string
	Category    string
	Threads     int64
	Posts       int64
	// The thread with the latest activity; nil in an empty section.
	Last *ThreadRow
}

type ThreadRow struct {
	ID        int64
	BoardID   int64
	BoardSlug string
	BoardName string
	Title     string
	Author    string
	Replies   int64
	Locked    bool
	Pinned    bool
	BumpedAt  int64
	// The latest post.
	LastID     int64
	LastAuthor string
	// For a logged-in reader: the first post not read yet (0 if none) and
	// how many come before it.
	NewID int64
	Seen  int64
}

// postURL is a post's address. It names the page outright: a redirect to it
// would cost one more round trip over Tor.
func postURL(threadID, position, postID int64) string {
	return fmt.Sprintf("/t/%d?p=%d#p%d", threadID, pageCount(position), postID)
}

func (t ThreadRow) LastURL() string { return postURL(t.ID, t.Replies+1, t.LastID) }
func (t ThreadRow) NewURL() string  { return postURL(t.ID, t.Seen+1, t.NewID) }

type UserRow struct {
	ID        int64
	Name      string
	IsAdmin   bool
	Banned    bool
	CreatedAt int64
	Posts     int64
}

type Post struct {
	ID        int64
	Author    string
	Body      string
	CreatedAt int64
	EditedAt  int64
	IsFirst   bool
	Mine      bool
	// Body and the author's signature, formatted.
	HTML      template.HTML
	Signature template.HTML
	// About the author.
	AuthorAdmin bool
	AuthorMod   bool
	AuthorPosts int64
	AuthorSince int64
	Reactions   []Reaction
}

func sessionUser(ctx context.Context, db dbtx, tokenHash []byte, now int64) (*User, error) {
	var u User
	err := db.QueryRowContext(ctx, `
		SELECT u.id, u.name, u.is_admin,
		       EXISTS (SELECT 1 FROM board_mods m WHERE m.user_id = u.id),
		       (SELECT COUNT(*) FROM notifications n WHERE n.user_id = u.id AND n.seen = 0)
		FROM sessions s JOIN users u ON u.id = s.user_id
		WHERE s.token_hash = ? AND s.expires_at > ? AND u.banned = 0`, tokenHash, now).
		Scan(&u.ID, &u.Name, &u.IsAdmin, &u.IsMod, &u.Notices)
	if ok, err := noRows(err); !ok {
		return nil, err
	}
	if u.IsAdmin || u.IsMod {
		if u.Reports, err = countReports(ctx, db, &u); err != nil {
			return nil, err
		}
	}
	return &u, nil
}

// createSession logs the user in, but only while passHash and totp, the hash
// and the secret their login was checked against, are still the account's: a
// password reset, or two-step login turned on, during the slow bcrypt check
// must win. created is false when one changed.
func createSession(ctx context.Context, db dbtx, tokenHash []byte, userID int64, passHash []byte, totp string, expiresAt int64) (created bool, err error) {
	res, err := db.ExecContext(ctx, `INSERT INTO sessions (token_hash, user_id, expires_at)
		SELECT ?, id, ? FROM users WHERE id = ? AND CAST(pass_hash AS BLOB) = ? AND totp_secret = ?`,
		tokenHash, expiresAt, userID, passHash, totp)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func deleteSession(ctx context.Context, db dbtx, tokenHash []byte) error {
	_, err := db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, tokenHash)
	return err
}

// credentials are what a login is checked against.
type credentials struct {
	id     int64
	hash   []byte // bcrypt
	banned bool
	totp   string // secret of the two-step login; "" when off
}

// loginRow returns the credentials for a login name, case-insensitive; nil
// if there is no such account.
func loginRow(ctx context.Context, db dbtx, name string) (*credentials, error) {
	var c credentials
	err := db.QueryRowContext(ctx, `SELECT id, pass_hash, banned, totp_secret FROM users WHERE name = ?`, name).
		Scan(&c.id, &c.hash, &c.banned, &c.totp)
	if found, err := noRows(err); !found {
		return nil, err
	}
	return &c, nil
}

// adminFlag says whether the account is an admin; found is false if no
// account has that name.
func adminFlag(ctx context.Context, db dbtx, name string) (admin, found bool, err error) {
	err = db.QueryRowContext(ctx, `SELECT is_admin FROM users WHERE name = ?`, name).Scan(&admin)
	found, err = noRows(err)
	return admin, found, err
}

func createUser(ctx context.Context, db dbtx, name string, hash []byte, isAdmin bool) (int64, error) {
	res, err := db.ExecContext(ctx, `INSERT INTO users (name, pass_hash, is_admin, created_at, read_up_to)
		VALUES (?, ?, ?, ?, (SELECT COALESCE(MAX(id), 0) FROM posts))`,
		name, hash, isAdmin, now())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// listBoards returns the sections, those of a category together, in the
// order the categories were first used.
func listBoards(ctx context.Context, db dbtx) ([]Board, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT b.id, b.slug, b.name, b.description, b.category,
		       (SELECT COUNT(*) FROM threads t WHERE t.board_id = b.id),
		       (SELECT COUNT(*) FROM threads t JOIN posts p ON p.thread_id = t.id WHERE t.board_id = b.id),
		       COALESCE(l.id, 0), COALESCE(l.title, ''), COALESCE(l.bumped_at, 0),
		       (SELECT COUNT(*) - 1 FROM posts p WHERE p.thread_id = l.id),
		       COALESCE(p.id, 0), COALESCE(u.name, '')
		FROM boards b
		LEFT JOIN threads l ON l.id = (SELECT id FROM threads WHERE board_id = b.id ORDER BY bumped_at DESC LIMIT 1)
		LEFT JOIN posts p ON p.id = (SELECT MAX(id) FROM posts WHERE thread_id = l.id)
		LEFT JOIN users u ON u.id = p.user_id
		ORDER BY (SELECT MIN(id) FROM boards c WHERE c.category = b.category), b.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Board
	for rows.Next() {
		var (
			b Board
			t ThreadRow
		)
		if err := rows.Scan(&b.ID, &b.Slug, &b.Name, &b.Description, &b.Category, &b.Threads, &b.Posts,
			&t.ID, &t.Title, &t.BumpedAt, &t.Replies, &t.LastID, &t.LastAuthor); err != nil {
			return nil, err
		}
		if t.ID != 0 {
			b.Last = &t
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func boardWhere(ctx context.Context, db dbtx, cond string, arg any) (*Board, error) {
	var b Board
	err := db.QueryRowContext(ctx, `SELECT id, slug, name, description, category FROM boards WHERE `+cond, arg).
		Scan(&b.ID, &b.Slug, &b.Name, &b.Description, &b.Category)
	if ok, err := noRows(err); !ok {
		return nil, err
	}
	return &b, nil
}

func boardBySlug(ctx context.Context, db dbtx, slug string) (*Board, error) {
	return boardWhere(ctx, db, "slug = ?", slug)
}

func boardByID(ctx context.Context, db dbtx, id int64) (*Board, error) {
	return boardWhere(ctx, db, "id = ?", id)
}

func createBoard(ctx context.Context, db dbtx, slug, name, desc, category string) error {
	_, err := db.ExecContext(ctx, `INSERT INTO boards (slug, name, description, category) VALUES (?, ?, ?, ?)`,
		slug, name, desc, category)
	return err
}

func updateBoard(ctx context.Context, db dbtx, id int64, name, desc, category string) error {
	_, err := db.ExecContext(ctx, `UPDATE boards SET name = ?, description = ?, category = ? WHERE id = ?`,
		name, desc, category, id)
	return err
}

func deleteBoard(ctx context.Context, db dbtx, id int64) error {
	_, err := db.ExecContext(ctx, `DELETE FROM boards WHERE id = ?`, id)
	return err
}

// listThreads returns one page of threads and the total: a section's, pinned
// ones first, or with boardID 0 those of the whole forum. userID (0: nobody)
// is whose unread posts to look for.
func listThreads(ctx context.Context, db dbtx, boardID, userID, page int64) ([]ThreadRow, int64, error) {
	var total int64
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM threads WHERE ?1 = 0 OR board_id = ?1`, boardID).Scan(&total); err != nil {
		return nil, 0, err
	}
	pick := `SELECT * FROM threads WHERE board_id = ?1 ORDER BY pinned DESC, bumped_at DESC, id DESC LIMIT ?3 OFFSET ?4`
	order := `t.pinned DESC, t.bumped_at DESC, t.id DESC`
	if boardID == 0 {
		pick = `SELECT * FROM threads WHERE ?1 = 0 ORDER BY bumped_at DESC, id DESC LIMIT ?3 OFFSET ?4`
		order = `t.bumped_at DESC, t.id DESC`
	}
	// #nosec G202 -- only the constant strings above
	rows, err := db.QueryContext(ctx, `
		WITH t AS MATERIALIZED (`+pick+`),
		m AS MATERIALIZED (
			SELECT t.id, CASE WHEN ?2 = 0 THEN 9223372036854775807 ELSE MAX(
				COALESCE((SELECT read_up_to FROM users WHERE id = ?2), 0),
				COALESCE((SELECT last_post_id FROM thread_reads WHERE user_id = ?2 AND thread_id = t.id), 0)) END AS mark
			FROM t)
		SELECT t.id, t.board_id, b.slug, b.name, t.title, u.name, t.locked, t.pinned, t.bumped_at,
		       (SELECT COUNT(*) - 1 FROM posts p WHERE p.thread_id = t.id),
		       COALESCE(l.id, 0), COALESCE(lu.name, ''),
		       COALESCE((SELECT MIN(id) FROM posts p WHERE p.thread_id = t.id AND p.id > m.mark), 0),
		       CASE WHEN ?2 = 0 THEN 0 ELSE (SELECT COUNT(*) FROM posts p WHERE p.thread_id = t.id AND p.id <= m.mark) END
		FROM t JOIN m ON m.id = t.id
		JOIN users u ON u.id = t.user_id
		JOIN boards b ON b.id = t.board_id
		LEFT JOIN posts l ON l.id = (SELECT MAX(id) FROM posts WHERE thread_id = t.id)
		LEFT JOIN users lu ON lu.id = l.user_id
		ORDER BY `+order, boardID, userID, perPage, offset(page))
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []ThreadRow
	for rows.Next() {
		var t ThreadRow
		if err := rows.Scan(&t.ID, &t.BoardID, &t.BoardSlug, &t.BoardName, &t.Title, &t.Author, &t.Locked, &t.Pinned,
			&t.BumpedAt, &t.Replies, &t.LastID, &t.LastAuthor, &t.NewID, &t.Seen); err != nil {
			return nil, 0, err
		}
		out = append(out, t)
	}
	return out, total, rows.Err()
}

func threadByID(ctx context.Context, db dbtx, id int64) (*ThreadRow, error) {
	var t ThreadRow
	err := db.QueryRowContext(ctx, `
		SELECT t.id, t.board_id, t.title, u.name, t.locked, t.pinned, t.bumped_at
		FROM threads t JOIN users u ON u.id = t.user_id WHERE t.id = ?`, id).
		Scan(&t.ID, &t.BoardID, &t.Title, &t.Author, &t.Locked, &t.Pinned, &t.BumpedAt)
	if ok, err := noRows(err); !ok {
		return nil, err
	}
	return &t, nil
}

func setPinned(ctx context.Context, db dbtx, id int64, pinned bool) error {
	_, err := db.ExecContext(ctx, `UPDATE threads SET pinned = ? WHERE id = ?`, pinned, id)
	return err
}

func setLocked(ctx context.Context, db dbtx, id int64, locked bool) error {
	_, err := db.ExecContext(ctx, `UPDATE threads SET locked = ? WHERE id = ?`, locked, id)
	return err
}

func countPosts(ctx context.Context, db dbtx, threadID int64) (int64, error) {
	var n int64
	err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM posts WHERE thread_id = ?`, threadID).Scan(&n)
	return n, err
}

// listPosts returns one page of a thread. userID (0: nobody) is the reader.
// Bodies come raw: formatPosts fills in HTML.
func listPosts(ctx context.Context, db dbtx, threadID, userID, page int64) ([]Post, error) {
	rows, err := db.QueryContext(ctx, `
		WITH p AS MATERIALIZED (SELECT * FROM posts WHERE thread_id = ?1 ORDER BY id LIMIT ?3 OFFSET ?4),
		c AS MATERIALIZED (SELECT user_id, COUNT(*) AS n FROM posts WHERE user_id IN (SELECT user_id FROM p) GROUP BY user_id)
		SELECT p.id, u.name, p.body, p.created_at, p.edited_at,
		       p.id = (SELECT MIN(id) FROM posts WHERE thread_id = ?1), p.user_id = ?2,
		       u.signature, u.is_admin, c.n, u.created_at,
		       EXISTS (SELECT 1 FROM board_mods m JOIN threads t ON t.board_id = m.board_id
		               WHERE t.id = ?1 AND m.user_id = u.id)
		FROM p JOIN users u ON u.id = p.user_id JOIN c ON c.user_id = p.user_id
		ORDER BY p.id`, threadID, userID, perPage, offset(page))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Post
	for rows.Next() {
		var (
			p   Post
			sig string
		)
		if err := rows.Scan(&p.ID, &p.Author, &p.Body, &p.CreatedAt, &p.EditedAt, &p.IsFirst, &p.Mine,
			&sig, &p.AuthorAdmin, &p.AuthorPosts, &p.AuthorSince, &p.AuthorMod); err != nil {
			return nil, err
		}
		p.Signature = formatText(sig, nil)
		out = append(out, p)
	}
	return out, rows.Err()
}

// insertPost adds a post under an id no post has had before (see post_ids).
func insertPost(ctx context.Context, tx *sql.Tx, threadID, userID int64, body string, ts int64) (int64, error) {
	res, err := tx.ExecContext(ctx, `INSERT INTO posts (id, thread_id, user_id, body, created_at)
		VALUES (1 + MAX((SELECT COALESCE(MAX(id), 0) FROM posts), (SELECT last FROM post_ids)), ?, ?, ?, ?)`,
		threadID, userID, body, ts)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// repeatWindow: the same text by the same user within this many seconds is a
// second click over a slow Tor link, not a second post.
const repeatWindow = 60

// createThread opens a thread, with a poll if poll is not nil. A repeat
// returns the thread already there.
func createThread(ctx context.Context, db *sql.DB, boardID, userID int64, title, body string, poll *newPoll) (id int64, err error) {
	err = inTx(ctx, db, func(tx *sql.Tx) error {
		ts := now()
		err := tx.QueryRowContext(ctx, `
			SELECT t.id FROM posts p JOIN threads t ON t.id = p.thread_id
			WHERE p.user_id = ? AND p.created_at > ? AND p.body = ?
			  AND t.user_id = p.user_id AND t.board_id = ? AND t.title = ?`,
			userID, ts-repeatWindow, body, boardID, title).Scan(&id)
		if repeat, err := noRows(err); repeat || err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO threads (board_id, user_id, title, created_at, bumped_at) VALUES (?, ?, ?, ?, ?)`,
			boardID, userID, title, ts, ts)
		if err != nil {
			return err
		}
		if id, err = res.LastInsertId(); err != nil {
			return err
		}
		postID, err := insertPost(ctx, tx, id, userID, body, ts)
		if err != nil {
			return err
		}
		if poll != nil {
			if err := insertPoll(ctx, tx, id, poll); err != nil {
				return err
			}
		}
		return notify(ctx, tx, id, postID, userID, body)
	})
	return id, err
}

// createPost adds a reply and bumps the thread. It returns the post's id and
// its position in the thread, from 1. A repeat returns the reply already there.
func createPost(ctx context.Context, db *sql.DB, threadID, userID int64, body string) (id, position int64, err error) {
	err = inTx(ctx, db, func(tx *sql.Tx) error {
		ts := now()
		err := tx.QueryRowContext(ctx, `
			SELECT id FROM posts WHERE user_id = ? AND created_at > ? AND thread_id = ? AND body = ?`,
			userID, ts-repeatWindow, threadID, body).Scan(&id)
		repeat, err := noRows(err)
		if err != nil {
			return err
		}
		if !repeat {
			if id, err = insertPost(ctx, tx, threadID, userID, body, ts); err != nil {
				return err
			}
			if err = notify(ctx, tx, threadID, id, userID, body); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, `UPDATE threads SET bumped_at = ? WHERE id = ?`, ts, threadID); err != nil {
				return err
			}
		}
		return tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM posts WHERE thread_id = ? AND id <= ?`, threadID, id).Scan(&position)
	})
	return id, position, err
}

// errWholeThread: the post opens a thread, and the caller did not confirm
// deleting all of it.
var errWholeThread = errors.New("opening post: deletes the whole thread")

// deletePost removes a post; removing the opening post removes the thread,
// which wholeThread must allow (errWholeThread otherwise). It returns the thread id and whether the whole thread was deleted; found
// is false if there is no such post.
func deletePost(ctx context.Context, db dbtx, postID int64, wholeThread bool) (threadID int64, threadGone, found bool, err error) {
	var first int64
	err = db.QueryRowContext(ctx, `
		SELECT p.thread_id, (SELECT MIN(id) FROM posts WHERE thread_id = p.thread_id)
		FROM posts p WHERE p.id = ?`, postID).Scan(&threadID, &first)
	if found, err = noRows(err); !found {
		return 0, false, false, err
	}
	if first == postID {
		if !wholeThread {
			return threadID, false, true, errWholeThread
		}
		_, err = db.ExecContext(ctx, `DELETE FROM threads WHERE id = ?`, threadID)
		return threadID, true, true, err
	}
	_, err = db.ExecContext(ctx, `DELETE FROM posts WHERE id = ?`, postID)
	return threadID, false, true, err
}

// banUser bans a non-admin user and ends their sessions; with purge, it also
// deletes their threads and posts. It returns false if there is no such user.
func banUser(ctx context.Context, db *sql.DB, name string, purge bool) (found bool, err error) {
	err = inTx(ctx, db, func(tx *sql.Tx) error {
		var id int64
		err := tx.QueryRowContext(ctx, `SELECT id FROM users WHERE name = ? AND is_admin = 0`, name).Scan(&id)
		if found, err = noRows(err); !found {
			return err
		}
		stmts := []string{`UPDATE users SET banned = 1 WHERE id = ?`, `DELETE FROM sessions WHERE user_id = ?`}
		if purge {
			stmts = append(stmts, `DELETE FROM threads WHERE user_id = ?`, `DELETE FROM posts WHERE user_id = ?`)
		}
		for _, s := range stmts {
			if _, err := tx.ExecContext(ctx, s, id); err != nil {
				return err
			}
		}
		return nil
	})
	return found, err
}

// listUsers returns one page of accounts, newest first, and the total count.
func listUsers(ctx context.Context, db dbtx, page int64) ([]UserRow, int64, error) {
	var total int64
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := db.QueryContext(ctx, `
		SELECT u.id, u.name, u.is_admin, u.banned, u.created_at,
		       (SELECT COUNT(*) FROM posts p WHERE p.user_id = u.id)
		FROM users u ORDER BY u.id DESC LIMIT ? OFFSET ?`, perPage, offset(page))
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []UserRow
	for rows.Next() {
		var u UserRow
		if err := rows.Scan(&u.ID, &u.Name, &u.IsAdmin, &u.Banned, &u.CreatedAt, &u.Posts); err != nil {
			return nil, 0, err
		}
		out = append(out, u)
	}
	return out, total, rows.Err()
}

// The user-management queries below never touch admin accounts.

func unbanUser(ctx context.Context, db dbtx, id int64) error {
	_, err := db.ExecContext(ctx, `UPDATE users SET banned = 0 WHERE id = ? AND is_admin = 0`, id)
	return err
}

// deleteUser removes the account and, through ON DELETE CASCADE, its
// sessions, its threads (with every reply in them) and its posts.
func deleteUser(ctx context.Context, db dbtx, id int64) (bool, error) {
	res, err := db.ExecContext(ctx, `DELETE FROM users WHERE id = ? AND is_admin = 0`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// setPassword replaces the password and logs the user out everywhere. It
// returns the user's name, or "" if there is no such non-admin user.
func setPassword(ctx context.Context, db *sql.DB, id int64, hash []byte) (name string, err error) {
	err = inTx(ctx, db, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT name FROM users WHERE id = ? AND is_admin = 0`, id).Scan(&name)
		if found, err := noRows(err); !found {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE users SET pass_hash = ? WHERE id = ?`, hash, id); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, id)
		return err
	})
	return name, err
}

// makeAdminDB promotes name to admin. If the account does not exist, it
// creates it with the hash newHash returns, and reports created.
func makeAdminDB(ctx context.Context, db dbtx, name string, newHash func() ([]byte, error)) (created bool, err error) {
	res, err := db.ExecContext(ctx, `UPDATE users SET is_admin = 1, banned = 0 WHERE name = ?`, name)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return false, err
	}
	hash, err := newHash()
	if err != nil {
		return false, err
	}
	_, err = createUser(ctx, db, name, hash, true)
	return err == nil, err
}

// backupDB writes a consistent copy of the database to path. It writes to a
// temporary file first, so a failed run never leaves a half-written backup.
func backupDB(ctx context.Context, db dbtx, path string) error {
	// #nosec G703 -- path is the -backup argument of the operator running the command
	tmp := path + ".tmp"
	_ = os.Remove(tmp) // #nosec G703 -- see above
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, tmp); err != nil {
		return err
	}
	return os.Rename(tmp, path) // #nosec G703 -- see above
}
