//! SQLite storage. The schema is the same as the Go version's, so an
//! existing forum.db keeps working.

use rusqlite::{Connection, OptionalExtension, Result, params};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

pub const PER_PAGE: i64 = 50;

const SCHEMA: &str = "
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
";

pub fn open(path: &str) -> Result<Connection> {
    let c = Connection::open(path)?;
    c.pragma_update(None, "foreign_keys", "ON")?;
    c.pragma_update(None, "journal_mode", "WAL")?;
    c.pragma_update(None, "synchronous", "NORMAL")?;
    c.busy_timeout(Duration::from_secs(5))?;
    c.pragma_update(None, "temp_store", "MEMORY")?;
    c.execute_batch(SCHEMA)?;
    // A brand-new database starts with one section, so the forum works at once.
    // user_version marks it as set up: deleting that section later sticks.
    c.execute_batch(
        "INSERT INTO boards (slug, name) SELECT 'geral', 'Geral'
         WHERE (SELECT user_version FROM pragma_user_version) = 0 AND NOT EXISTS (SELECT 1 FROM boards);
         PRAGMA user_version = 1;",
    )?;
    Ok(c)
}

/// A connection that can only read: a bug or injection on a page can never
/// change data through it. Open after open(), which sets up the database.
pub fn open_reader(path: &str) -> Result<Connection> {
    let c = Connection::open(path)?;
    c.busy_timeout(Duration::from_secs(5))?;
    c.pragma_update(None, "temp_store", "MEMORY")?;
    c.pragma_update(None, "query_only", "ON")?;
    Ok(c)
}

/// Hourly upkeep: drops expired sessions and lets SQLite refresh the
/// statistics its query planner uses.
pub fn maintain(c: &Connection, now: i64) -> Result<()> {
    delete_expired_sessions(c, now)?;
    c.execute_batch("PRAGMA optimize;")
}

pub fn now() -> i64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map_or(0, |d| d.as_secs() as i64)
}

/// Formats a Unix time as "2006-01-02 15:04 UTC" (days-to-date from
/// Howard Hinnant's civil calendar algorithm).
pub fn fmt_date(ts: i64) -> String {
    let (days, secs) = (ts.div_euclid(86400), ts.rem_euclid(86400));
    let z = days + 719_468;
    let era = z.div_euclid(146_097);
    let doe = z.rem_euclid(146_097);
    let yoe = (doe - doe / 1460 + doe / 36524 - doe / 146_096) / 365;
    let doy = doe - (365 * yoe + yoe / 4 - yoe / 100);
    let mp = (5 * doy + 2) / 153;
    let d = doy - (153 * mp + 2) / 5 + 1;
    let m = if mp < 10 { mp + 3 } else { mp - 9 };
    let y = yoe + era * 400 + i64::from(m <= 2);
    format!(
        "{y:04}-{m:02}-{d:02} {:02}:{:02} UTC",
        secs / 3600,
        secs % 3600 / 60
    )
}

fn offset(page: i64) -> i64 {
    (page - 1).saturating_mul(PER_PAGE)
}

#[derive(Clone)]
pub struct User {
    pub id: i64,
    pub name: String,
    pub is_admin: bool,
}

pub struct Board {
    pub id: i64,
    pub slug: String,
    pub name: String,
    pub description: String,
    pub threads: i64,
}

pub struct ThreadRow {
    pub id: i64,
    pub board_id: i64,
    pub title: String,
    pub author: String,
    pub replies: i64,
    pub locked: bool,
    pub bumped_at: i64,
}

impl ThreadRow {
    pub fn bumped(&self) -> String {
        fmt_date(self.bumped_at)
    }
}

pub struct UserRow {
    pub id: i64,
    pub name: String,
    pub is_admin: bool,
    pub banned: bool,
    pub created_at: i64,
    pub posts: i64,
}

impl UserRow {
    pub fn created(&self) -> String {
        fmt_date(self.created_at)
    }
}

pub struct Post {
    pub id: i64,
    pub author: String,
    pub body: String,
    pub created_at: i64,
    pub is_first: bool,
}

impl Post {
    pub fn created(&self) -> String {
        fmt_date(self.created_at)
    }
    /// First letter of the author, for the avatar (names are ASCII).
    pub fn initial(&self) -> &str {
        self.author.get(..1).unwrap_or("?")
    }
}

pub fn session_user(c: &Connection, token_hash: &[u8], now: i64) -> Result<Option<User>> {
    c.query_row(
        "SELECT u.id, u.name, u.is_admin FROM sessions s JOIN users u ON u.id = s.user_id
         WHERE s.token_hash = ? AND s.expires_at > ? AND u.banned = 0",
        params![token_hash, now],
        |r| {
            Ok(User {
                id: r.get(0)?,
                name: r.get(1)?,
                is_admin: r.get(2)?,
            })
        },
    )
    .optional()
}

pub fn create_session(
    c: &Connection,
    token_hash: &[u8],
    user_id: i64,
    expires_at: i64,
) -> Result<()> {
    c.execute(
        "INSERT INTO sessions (token_hash, user_id, expires_at) VALUES (?, ?, ?)",
        params![token_hash, user_id, expires_at],
    )?;
    Ok(())
}

pub fn delete_session(c: &Connection, token_hash: &[u8]) -> Result<()> {
    c.execute("DELETE FROM sessions WHERE token_hash = ?", [token_hash])?;
    Ok(())
}

fn delete_expired_sessions(c: &Connection, now: i64) -> Result<()> {
    c.execute("DELETE FROM sessions WHERE expires_at <= ?", [now])?;
    Ok(())
}

/// Returns (id, bcrypt hash, banned) for a login name, case-insensitive.
pub fn login_row(c: &Connection, name: &str) -> Result<Option<(i64, String, bool)>> {
    c.query_row(
        "SELECT id, pass_hash, banned FROM users WHERE name = ?",
        [name],
        |r| {
            let hash: Vec<u8> = r.get(1)?;
            Ok((
                r.get(0)?,
                String::from_utf8_lossy(&hash).into_owned(),
                r.get(2)?,
            ))
        },
    )
    .optional()
}

/// Whether the account is an admin, or None if no account has that name.
pub fn admin_flag(c: &Connection, name: &str) -> Result<Option<bool>> {
    c.query_row("SELECT is_admin FROM users WHERE name = ?", [name], |r| {
        r.get(0)
    })
    .optional()
}

pub fn create_user(c: &Connection, name: &str, hash: &str, is_admin: bool) -> Result<i64> {
    c.execute(
        "INSERT INTO users (name, pass_hash, is_admin, created_at) VALUES (?, ?, ?, ?)",
        params![name, hash.as_bytes(), is_admin, now()],
    )?;
    Ok(c.last_insert_rowid())
}

pub fn list_boards(c: &Connection) -> Result<Vec<Board>> {
    let mut st = c.prepare(
        "SELECT b.id, b.slug, b.name, b.description,
                (SELECT COUNT(*) FROM threads t WHERE t.board_id = b.id)
         FROM boards b ORDER BY b.id",
    )?;
    st.query_map([], |r| {
        Ok(Board {
            id: r.get(0)?,
            slug: r.get(1)?,
            name: r.get(2)?,
            description: r.get(3)?,
            threads: r.get(4)?,
        })
    })?
    .collect()
}

fn board_where(c: &Connection, cond: &str, arg: &dyn rusqlite::ToSql) -> Result<Option<Board>> {
    c.query_row(
        &format!("SELECT id, slug, name, description FROM boards WHERE {cond}"),
        [arg],
        |r| {
            Ok(Board {
                id: r.get(0)?,
                slug: r.get(1)?,
                name: r.get(2)?,
                description: r.get(3)?,
                threads: 0,
            })
        },
    )
    .optional()
}

pub fn board_by_slug(c: &Connection, slug: &str) -> Result<Option<Board>> {
    board_where(c, "slug = ?", &slug)
}

pub fn board_by_id(c: &Connection, id: i64) -> Result<Option<Board>> {
    board_where(c, "id = ?", &id)
}

pub fn create_board(c: &Connection, slug: &str, name: &str, desc: &str) -> Result<()> {
    c.execute(
        "INSERT INTO boards (slug, name, description) VALUES (?, ?, ?)",
        params![slug, name, desc],
    )?;
    Ok(())
}

pub fn delete_board(c: &Connection, id: i64) -> Result<()> {
    c.execute("DELETE FROM boards WHERE id = ?", [id])?;
    Ok(())
}

pub fn list_threads(c: &Connection, board_id: i64, page: i64) -> Result<(Vec<ThreadRow>, i64)> {
    let total = c.query_row(
        "SELECT COUNT(*) FROM threads WHERE board_id = ?",
        [board_id],
        |r| r.get(0),
    )?;
    let mut st = c.prepare(
        "SELECT t.id, t.board_id, t.title, u.name, t.locked, t.bumped_at,
                (SELECT COUNT(*) - 1 FROM posts p WHERE p.thread_id = t.id)
         FROM threads t JOIN users u ON u.id = t.user_id
         WHERE t.board_id = ?
         ORDER BY t.bumped_at DESC, t.id DESC
         LIMIT ? OFFSET ?",
    )?;
    let rows = st
        .query_map(params![board_id, PER_PAGE, offset(page)], |r| {
            Ok(ThreadRow {
                id: r.get(0)?,
                board_id: r.get(1)?,
                title: r.get(2)?,
                author: r.get(3)?,
                locked: r.get(4)?,
                bumped_at: r.get(5)?,
                replies: r.get(6)?,
            })
        })?
        .collect::<Result<_>>()?;
    Ok((rows, total))
}

pub fn thread_by_id(c: &Connection, id: i64) -> Result<Option<ThreadRow>> {
    c.query_row(
        "SELECT t.id, t.board_id, t.title, u.name, t.locked, t.bumped_at
         FROM threads t JOIN users u ON u.id = t.user_id WHERE t.id = ?",
        [id],
        |r| {
            Ok(ThreadRow {
                id: r.get(0)?,
                board_id: r.get(1)?,
                title: r.get(2)?,
                author: r.get(3)?,
                locked: r.get(4)?,
                bumped_at: r.get(5)?,
                replies: 0,
            })
        },
    )
    .optional()
}

pub fn set_locked(c: &Connection, id: i64, locked: bool) -> Result<()> {
    c.execute(
        "UPDATE threads SET locked = ? WHERE id = ?",
        params![locked, id],
    )?;
    Ok(())
}

pub fn count_posts(c: &Connection, thread_id: i64) -> Result<i64> {
    c.query_row(
        "SELECT COUNT(*) FROM posts WHERE thread_id = ?",
        [thread_id],
        |r| r.get(0),
    )
}

pub fn list_posts(c: &Connection, thread_id: i64, page: i64) -> Result<Vec<Post>> {
    let mut st = c.prepare(
        "SELECT p.id, u.name, p.body, p.created_at,
                p.id = (SELECT MIN(id) FROM posts WHERE thread_id = p.thread_id)
         FROM posts p JOIN users u ON u.id = p.user_id
         WHERE p.thread_id = ?
         ORDER BY p.id
         LIMIT ? OFFSET ?",
    )?;
    st.query_map(params![thread_id, PER_PAGE, offset(page)], |r| {
        Ok(Post {
            id: r.get(0)?,
            author: r.get(1)?,
            body: r.get(2)?,
            created_at: r.get(3)?,
            is_first: r.get(4)?,
        })
    })?
    .collect()
}

pub fn create_thread(
    c: &Connection,
    board_id: i64,
    user_id: i64,
    title: &str,
    body: &str,
) -> Result<i64> {
    let tx = c.unchecked_transaction()?;
    let ts = now();
    tx.execute(
        "INSERT INTO threads (board_id, user_id, title, created_at, bumped_at) VALUES (?, ?, ?, ?, ?)",
        params![board_id, user_id, title, ts, ts],
    )?;
    let id = tx.last_insert_rowid();
    tx.execute(
        "INSERT INTO posts (thread_id, user_id, body, created_at) VALUES (?, ?, ?, ?)",
        params![id, user_id, body, ts],
    )?;
    tx.commit()?;
    Ok(id)
}

pub fn create_post(c: &Connection, thread_id: i64, user_id: i64, body: &str) -> Result<i64> {
    let tx = c.unchecked_transaction()?;
    let ts = now();
    tx.execute(
        "INSERT INTO posts (thread_id, user_id, body, created_at) VALUES (?, ?, ?, ?)",
        params![thread_id, user_id, body, ts],
    )?;
    let id = tx.last_insert_rowid();
    tx.execute(
        "UPDATE threads SET bumped_at = ? WHERE id = ?",
        params![ts, thread_id],
    )?;
    tx.commit()?;
    Ok(id)
}

/// Removes a post; removing the opening post removes the thread.
/// Returns the thread id and whether the whole thread was deleted,
/// or None if there is no such post.
pub fn delete_post(c: &Connection, post_id: i64) -> Result<Option<(i64, bool)>> {
    let Some((thread_id, first)) = c
        .query_row(
            "SELECT p.thread_id, (SELECT MIN(id) FROM posts WHERE thread_id = p.thread_id)
             FROM posts p WHERE p.id = ?",
            [post_id],
            |r| Ok((r.get::<_, i64>(0)?, r.get::<_, i64>(1)?)),
        )
        .optional()?
    else {
        return Ok(None);
    };
    if first == post_id {
        c.execute("DELETE FROM threads WHERE id = ?", [thread_id])?;
        return Ok(Some((thread_id, true)));
    }
    c.execute("DELETE FROM posts WHERE id = ?", [post_id])?;
    Ok(Some((thread_id, false)))
}

/// Bans a non-admin user and ends their sessions; with purge, also deletes
/// their threads and posts. Returns false if there is no such user.
pub fn ban_user(c: &Connection, name: &str, purge: bool) -> Result<bool> {
    let tx = c.unchecked_transaction()?;
    let Some(id) = tx
        .query_row(
            "SELECT id FROM users WHERE name = ? AND is_admin = 0",
            [name],
            |r| r.get::<_, i64>(0),
        )
        .optional()?
    else {
        return Ok(false);
    };
    let mut stmts = vec![
        "UPDATE users SET banned = 1 WHERE id = ?",
        "DELETE FROM sessions WHERE user_id = ?",
    ];
    if purge {
        stmts.extend([
            "DELETE FROM threads WHERE user_id = ?",
            "DELETE FROM posts WHERE user_id = ?",
        ]);
    }
    for s in stmts {
        tx.execute(s, [id])?;
    }
    tx.commit()?;
    Ok(true)
}

/// One page of accounts, newest first, and the total count.
pub fn list_users(c: &Connection, page: i64) -> Result<(Vec<UserRow>, i64)> {
    let total = c.query_row("SELECT COUNT(*) FROM users", [], |r| r.get(0))?;
    let mut st = c.prepare(
        "SELECT u.id, u.name, u.is_admin, u.banned, u.created_at,
                (SELECT COUNT(*) FROM posts p WHERE p.user_id = u.id)
         FROM users u ORDER BY u.id DESC LIMIT ? OFFSET ?",
    )?;
    let rows = st
        .query_map(params![PER_PAGE, offset(page)], |r| {
            Ok(UserRow {
                id: r.get(0)?,
                name: r.get(1)?,
                is_admin: r.get(2)?,
                banned: r.get(3)?,
                created_at: r.get(4)?,
                posts: r.get(5)?,
            })
        })?
        .collect::<Result<_>>()?;
    Ok((rows, total))
}

// The user-management queries below never touch admin accounts.

pub fn unban_user(c: &Connection, id: i64) -> Result<()> {
    c.execute(
        "UPDATE users SET banned = 0 WHERE id = ? AND is_admin = 0",
        [id],
    )?;
    Ok(())
}

/// Removes the account and, through ON DELETE CASCADE, its sessions, its
/// threads (with every reply in them) and its posts.
pub fn delete_user(c: &Connection, id: i64) -> Result<bool> {
    Ok(c.execute("DELETE FROM users WHERE id = ? AND is_admin = 0", [id])? > 0)
}

/// Replaces the password and logs the user out everywhere. Returns the
/// user's name, or None if there is no such non-admin user.
pub fn set_password(c: &Connection, id: i64, hash: &str) -> Result<Option<String>> {
    let tx = c.unchecked_transaction()?;
    let Some(name) = tx
        .query_row(
            "SELECT name FROM users WHERE id = ? AND is_admin = 0",
            [id],
            |r| r.get::<_, String>(0),
        )
        .optional()?
    else {
        return Ok(None);
    };
    tx.execute(
        "UPDATE users SET pass_hash = ? WHERE id = ?",
        params![hash.as_bytes(), id],
    )?;
    tx.execute("DELETE FROM sessions WHERE user_id = ?", [id])?;
    tx.commit()?;
    Ok(Some(name))
}

/// Promotes name to admin. If the account does not exist, creates it with
/// the given password hash and returns true.
pub fn make_admin(c: &Connection, name: &str, new_hash: impl FnOnce() -> String) -> Result<bool> {
    if c.execute(
        "UPDATE users SET is_admin = 1, banned = 0 WHERE name = ?",
        [name],
    )? > 0
    {
        return Ok(false);
    }
    create_user(c, name, &new_hash(), true)?;
    Ok(true)
}

/// Writes a consistent copy of the database to path. It writes to a
/// temporary file first, so a failed run never leaves a half-written backup.
pub fn backup(c: &Connection, path: &str) -> std::result::Result<(), Box<dyn std::error::Error>> {
    let tmp = format!("{path}.tmp");
    let _ = std::fs::remove_file(&tmp);
    c.execute("VACUUM INTO ?", [&tmp])?;
    std::fs::rename(&tmp, path)?;
    Ok(())
}
