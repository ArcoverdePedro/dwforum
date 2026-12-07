package main

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"time"

	_ "modernc.org/sqlite"
)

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

const perPage = 50

func openDB(path string) (*sql.DB, error) {
	q := url.Values{}
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(NORMAL)")
	db, err := sql.Open("sqlite", "file:"+path+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	// One writer at a time keeps SQLite simple and avoids SQLITE_BUSY.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		_ = db.Close() // already failing; the schema error is the one to report
		return nil, err
	}
	// A brand-new database starts with one section, so the forum works at once.
	// user_version marks it as set up: deleting that section later sticks.
	if _, err := db.Exec(`
		INSERT INTO boards (slug, name) SELECT 'geral', 'Geral'
		WHERE (SELECT user_version FROM pragma_user_version) = 0 AND NOT EXISTS (SELECT 1 FROM boards);
		PRAGMA user_version = 1;`); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

type Board struct {
	ID          int64
	Slug        string
	Name        string
	Description string
	Threads     int
}

type ThreadRow struct {
	ID       int64
	BoardID  int64
	Title    string
	Author   string
	Replies  int
	Locked   bool
	BumpedAt int64
}

type UserRow struct {
	ID        int64
	Name      string
	IsAdmin   bool
	Banned    bool
	CreatedAt int64
	Posts     int
}

type Post struct {
	ID        int64
	Author    string
	Body      string
	CreatedAt int64
	IsFirst   bool
}

func now() int64 { return time.Now().Unix() }

func (a *app) listBoards(ctx context.Context) ([]Board, error) {
	rows, err := a.db.QueryContext(ctx, `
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

func (a *app) boardBySlug(ctx context.Context, slug string) (*Board, error) {
	var b Board
	err := a.db.QueryRowContext(ctx, `SELECT id, slug, name, description FROM boards WHERE slug = ?`, slug).
		Scan(&b.ID, &b.Slug, &b.Name, &b.Description)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &b, err
}

func (a *app) listThreads(ctx context.Context, boardID int64, page int) ([]ThreadRow, int, error) {
	var total int
	if err := a.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM threads WHERE board_id = ?`, boardID).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := a.db.QueryContext(ctx, `
		SELECT t.id, t.board_id, t.title, u.name, t.locked, t.bumped_at,
		       (SELECT COUNT(*) - 1 FROM posts p WHERE p.thread_id = t.id)
		FROM threads t JOIN users u ON u.id = t.user_id
		WHERE t.board_id = ?
		ORDER BY t.bumped_at DESC, t.id DESC
		LIMIT ? OFFSET ?`, boardID, perPage, (page-1)*perPage)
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

func (a *app) threadByID(ctx context.Context, id int64) (*ThreadRow, error) {
	var t ThreadRow
	err := a.db.QueryRowContext(ctx, `
		SELECT t.id, t.board_id, t.title, u.name, t.locked, t.bumped_at
		FROM threads t JOIN users u ON u.id = t.user_id WHERE t.id = ?`, id).
		Scan(&t.ID, &t.BoardID, &t.Title, &t.Author, &t.Locked, &t.BumpedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &t, err
}

func (a *app) boardByID(ctx context.Context, id int64) (*Board, error) {
	var b Board
	err := a.db.QueryRowContext(ctx, `SELECT id, slug, name, description FROM boards WHERE id = ?`, id).
		Scan(&b.ID, &b.Slug, &b.Name, &b.Description)
	return &b, err
}

func (a *app) countPosts(ctx context.Context, threadID int64) (int, error) {
	var n int
	err := a.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM posts WHERE thread_id = ?`, threadID).Scan(&n)
	return n, err
}

func (a *app) listPosts(ctx context.Context, threadID int64, page int) ([]Post, error) {
	rows, err := a.db.QueryContext(ctx, `
		SELECT p.id, u.name, p.body, p.created_at,
		       p.id = (SELECT MIN(id) FROM posts WHERE thread_id = p.thread_id)
		FROM posts p JOIN users u ON u.id = p.user_id
		WHERE p.thread_id = ?
		ORDER BY p.id
		LIMIT ? OFFSET ?`, threadID, perPage, (page-1)*perPage)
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

func (a *app) createThread(ctx context.Context, boardID, userID int64, title, body string) (int64, error) {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	ts := now()
	res, err := tx.Exec(`INSERT INTO threads (board_id, user_id, title, created_at, bumped_at) VALUES (?, ?, ?, ?, ?)`,
		boardID, userID, title, ts, ts)
	if err != nil {
		return 0, err
	}
	id, _ := res.LastInsertId()
	if _, err := tx.Exec(`INSERT INTO posts (thread_id, user_id, body, created_at) VALUES (?, ?, ?, ?)`,
		id, userID, body, ts); err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

func (a *app) createPost(ctx context.Context, threadID, userID int64, body string) (int64, error) {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	ts := now()
	res, err := tx.Exec(`INSERT INTO posts (thread_id, user_id, body, created_at) VALUES (?, ?, ?, ?)`,
		threadID, userID, body, ts)
	if err != nil {
		return 0, err
	}
	id, _ := res.LastInsertId()
	if _, err := tx.Exec(`UPDATE threads SET bumped_at = ? WHERE id = ?`, ts, threadID); err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

// deletePost removes a post; removing the opening post removes the thread.
// It returns the thread id and whether the whole thread was deleted.
func (a *app) deletePost(ctx context.Context, postID int64) (threadID int64, threadGone bool, err error) {
	var first int64
	err = a.db.QueryRowContext(ctx, `
		SELECT p.thread_id, (SELECT MIN(id) FROM posts WHERE thread_id = p.thread_id)
		FROM posts p WHERE p.id = ?`, postID).Scan(&threadID, &first)
	if err != nil {
		return 0, false, err
	}
	if first == postID {
		_, err = a.db.ExecContext(ctx, `DELETE FROM threads WHERE id = ?`, threadID)
		return threadID, true, err
	}
	_, err = a.db.ExecContext(ctx, `DELETE FROM posts WHERE id = ?`, postID)
	return threadID, false, err
}

func (a *app) banUser(ctx context.Context, name string, purge bool) (bool, error) {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var id int64
	err = tx.QueryRow(`SELECT id FROM users WHERE name = ? AND is_admin = 0`, name).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	stmts := []string{`UPDATE users SET banned = 1 WHERE id = ?`, `DELETE FROM sessions WHERE user_id = ?`}
	if purge {
		stmts = append(stmts, `DELETE FROM threads WHERE user_id = ?`, `DELETE FROM posts WHERE user_id = ?`)
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s, id); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

// listUsers returns one page of accounts, newest first.
func (a *app) listUsers(ctx context.Context, page int) ([]UserRow, int, error) {
	var total int
	if err := a.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := a.db.QueryContext(ctx, `
		SELECT u.id, u.name, u.is_admin, u.banned, u.created_at,
		       (SELECT COUNT(*) FROM posts p WHERE p.user_id = u.id)
		FROM users u ORDER BY u.id DESC LIMIT ? OFFSET ?`, perPage, (page-1)*perPage)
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

func (a *app) unbanUser(ctx context.Context, id int64) error {
	_, err := a.db.ExecContext(ctx, `UPDATE users SET banned = 0 WHERE id = ? AND is_admin = 0`, id)
	return err
}

// deleteUser removes the account and, through ON DELETE CASCADE, its
// sessions, its threads (with every reply in them) and its posts.
func (a *app) deleteUser(ctx context.Context, id int64) (bool, error) {
	res, err := a.db.ExecContext(ctx, `DELETE FROM users WHERE id = ? AND is_admin = 0`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// setPassword replaces the password and logs the user out everywhere.
// It returns the user's name, or "" if there is no such non-admin user.
func (a *app) setPassword(ctx context.Context, id int64, hash []byte) (string, error) {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var name string
	err = tx.QueryRowContext(ctx, `SELECT name FROM users WHERE id = ? AND is_admin = 0`, id).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE users SET pass_hash = ? WHERE id = ?`, hash, id); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, id); err != nil {
		return "", err
	}
	return name, tx.Commit()
}
