package main

// SQLite storage. The schema has not changed since the first version, so
// any existing forum.db keeps working.

import (
	"context"
	"database/sql"
	"errors"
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
		"foreign_keys(1)", "journal_mode(WAL)", "synchronous(NORMAL)",
		"busy_timeout(5000)", "temp_store(MEMORY)"))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	// A brand-new database starts with one section, so the forum works at once.
	// user_version marks it as set up: deleting that section later sticks.
	_, err = db.Exec(schema + `
		INSERT INTO boards (slug, name) SELECT 'geral', 'Geral'
		WHERE (SELECT user_version FROM pragma_user_version) = 0 AND NOT EXISTS (SELECT 1 FROM boards);
		PRAGMA user_version = 1;`)
	if err != nil {
		_ = db.Close() // already failing; the schema error is the one to report
		return nil, err
	}
	return db, nil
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

// maintain is the hourly upkeep: it drops expired sessions and lets SQLite
// refresh the statistics its query planner uses.
func maintain(ctx context.Context, db *sql.DB, now int64) error {
	if _, err := db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, now); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, `PRAGMA optimize`)
	return err
}

func now() int64 { return time.Now().Unix() }

// fmtDate formats a Unix time as "2006-01-02 15:04 UTC".
func fmtDate(ts int64) string { return time.Unix(ts, 0).UTC().Format("2006-01-02 15:04 UTC") }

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
}

type Board struct {
	ID          int64
	Slug        string
	Name        string
	Description string
	Threads     int64
}

type ThreadRow struct {
	ID       int64
	BoardID  int64
	Title    string
	Author   string
	Replies  int64
	Locked   bool
	BumpedAt int64
}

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
	IsFirst   bool
}

// Initial is the author's first letter, for the avatar (names are ASCII).
func (p Post) Initial() string {
	if p.Author == "" {
		return "?"
	}
	return p.Author[:1]
}

func sessionUser(ctx context.Context, db dbtx, tokenHash []byte, now int64) (*User, error) {
	var u User
	err := db.QueryRowContext(ctx, `
		SELECT u.id, u.name, u.is_admin FROM sessions s JOIN users u ON u.id = s.user_id
		WHERE s.token_hash = ? AND s.expires_at > ? AND u.banned = 0`, tokenHash, now).
		Scan(&u.ID, &u.Name, &u.IsAdmin)
	if ok, err := noRows(err); !ok {
		return nil, err
	}
	return &u, nil
}

// createSession logs the user in, but only while passHash, the hash their
// password was checked against, is still the account's: a password reset
// during the slow bcrypt check must win. created is false when it changed.
func createSession(ctx context.Context, db dbtx, tokenHash []byte, userID int64, passHash []byte, expiresAt int64) (created bool, err error) {
	res, err := db.ExecContext(ctx, `INSERT INTO sessions (token_hash, user_id, expires_at)
		SELECT ?, id, ? FROM users WHERE id = ? AND CAST(pass_hash AS BLOB) = ?`,
		tokenHash, expiresAt, userID, passHash)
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

// loginRow returns the id, bcrypt hash and banned flag for a login name,
// case-insensitive; found is false if there is no such account.
func loginRow(ctx context.Context, db dbtx, name string) (id int64, hash []byte, banned, found bool, err error) {
	err = db.QueryRowContext(ctx, `SELECT id, pass_hash, banned FROM users WHERE name = ?`, name).
		Scan(&id, &hash, &banned)
	found, err = noRows(err)
	return id, hash, banned, found, err
}

// adminFlag says whether the account is an admin; found is false if no
// account has that name.
func adminFlag(ctx context.Context, db dbtx, name string) (admin, found bool, err error) {
	err = db.QueryRowContext(ctx, `SELECT is_admin FROM users WHERE name = ?`, name).Scan(&admin)
	found, err = noRows(err)
	return admin, found, err
}

func createUser(ctx context.Context, db dbtx, name string, hash []byte, isAdmin bool) (int64, error) {
	res, err := db.ExecContext(ctx, `INSERT INTO users (name, pass_hash, is_admin, created_at) VALUES (?, ?, ?, ?)`,
		name, hash, isAdmin, now())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func listBoards(ctx context.Context, db dbtx) ([]Board, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT b.id, b.slug, b.name, b.description,
		       (SELECT COUNT(*) FROM threads t WHERE t.board_id = b.id)
		FROM boards b ORDER BY b.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Board
	for rows.Next() {
		var b Board
		if err := rows.Scan(&b.ID, &b.Slug, &b.Name, &b.Description, &b.Threads); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func boardWhere(ctx context.Context, db dbtx, cond string, arg any) (*Board, error) {
	var b Board
	err := db.QueryRowContext(ctx, `SELECT id, slug, name, description FROM boards WHERE `+cond, arg).
		Scan(&b.ID, &b.Slug, &b.Name, &b.Description)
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

func createBoard(ctx context.Context, db dbtx, slug, name, desc string) error {
	_, err := db.ExecContext(ctx, `INSERT INTO boards (slug, name, description) VALUES (?, ?, ?)`, slug, name, desc)
	return err
}

func deleteBoard(ctx context.Context, db dbtx, id int64) error {
	_, err := db.ExecContext(ctx, `DELETE FROM boards WHERE id = ?`, id)
	return err
}

func listThreads(ctx context.Context, db dbtx, boardID, page int64) ([]ThreadRow, int64, error) {
	var total int64
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM threads WHERE board_id = ?`, boardID).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := db.QueryContext(ctx, `
		SELECT t.id, t.board_id, t.title, u.name, t.locked, t.bumped_at,
		       (SELECT COUNT(*) - 1 FROM posts p WHERE p.thread_id = t.id)
		FROM threads t JOIN users u ON u.id = t.user_id
		WHERE t.board_id = ?
		ORDER BY t.bumped_at DESC, t.id DESC
		LIMIT ? OFFSET ?`, boardID, perPage, offset(page))
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []ThreadRow
	for rows.Next() {
		var t ThreadRow
		if err := rows.Scan(&t.ID, &t.BoardID, &t.Title, &t.Author, &t.Locked, &t.BumpedAt, &t.Replies); err != nil {
			return nil, 0, err
		}
		out = append(out, t)
	}
	return out, total, rows.Err()
}

func threadByID(ctx context.Context, db dbtx, id int64) (*ThreadRow, error) {
	var t ThreadRow
	err := db.QueryRowContext(ctx, `
		SELECT t.id, t.board_id, t.title, u.name, t.locked, t.bumped_at
		FROM threads t JOIN users u ON u.id = t.user_id WHERE t.id = ?`, id).
		Scan(&t.ID, &t.BoardID, &t.Title, &t.Author, &t.Locked, &t.BumpedAt)
	if ok, err := noRows(err); !ok {
		return nil, err
	}
	return &t, nil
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

func listPosts(ctx context.Context, db dbtx, threadID, page int64) ([]Post, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT p.id, u.name, p.body, p.created_at,
		       p.id = (SELECT MIN(id) FROM posts WHERE thread_id = p.thread_id)
		FROM posts p JOIN users u ON u.id = p.user_id
		WHERE p.thread_id = ?
		ORDER BY p.id
		LIMIT ? OFFSET ?`, threadID, perPage, offset(page))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Post
	for rows.Next() {
		var p Post
		if err := rows.Scan(&p.ID, &p.Author, &p.Body, &p.CreatedAt, &p.IsFirst); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// repeatWindow: the same text by the same user within this many seconds is a
// second click over a slow Tor link, not a second post.
const repeatWindow = 60

// createThread opens a thread. A repeat returns the thread already there.
func createThread(ctx context.Context, db *sql.DB, boardID, userID int64, title, body string) (id int64, err error) {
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
		_, err = tx.ExecContext(ctx, `INSERT INTO posts (thread_id, user_id, body, created_at) VALUES (?, ?, ?, ?)`,
			id, userID, body, ts)
		return err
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
			res, err := tx.ExecContext(ctx, `INSERT INTO posts (thread_id, user_id, body, created_at) VALUES (?, ?, ?, ?)`,
				threadID, userID, body, ts)
			if err != nil {
				return err
			}
			if id, err = res.LastInsertId(); err != nil {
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
