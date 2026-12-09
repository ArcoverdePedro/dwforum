//! Routes, handlers and pages.

use std::sync::Arc;
use std::time::Duration;

use askama::Template;
use axum::extract::{FromRequestParts, Path, Request, State};
use axum::http::header::{self, HeaderName};
use axum::http::request::Parts;
use axum::http::{HeaderValue, StatusCode, Uri};
use axum::middleware::{self, Next};
use axum::response::{Html, IntoResponse, Redirect, Response};
use axum::routing::{get, post};
use axum::{Extension, Router};
use rusqlite::Connection;
use tokio::sync::{Mutex, OwnedMutexGuard, OwnedSemaphorePermit, Semaphore};

use crate::auth::{self, Circuit, Csrf, Limiter, PostForm, add_cookie, set_cookie, start_session};
use crate::db::{self, Board, Post, ThreadRow, User, UserRow};

pub struct Config {
    pub addr: String,
    pub db_path: String,
    pub title: String,
    pub reg_open: bool,
    pub post_cooldown: Duration,
    pub post_burst: u32,
}

impl Config {
    pub fn from_env() -> Self {
        let env = |k: &str, def: &str| {
            std::env::var(k)
                .ok()
                .filter(|v| !v.is_empty())
                .unwrap_or(def.into())
        };
        Self {
            addr: env("FORUM_ADDR", ":8080"),
            db_path: env("FORUM_DB", "/data/forum.db"),
            title: env("FORUM_TITLE", "Fórum"),
            reg_open: env("FORUM_REGISTRATION_OPEN", "true") == "true",
            post_cooldown: Duration::from_secs(
                env("FORUM_POST_COOLDOWN", "15").parse().unwrap_or(15),
            ),
            post_burst: env("FORUM_POST_BURST", "5").parse().unwrap_or(5),
        }
    }
}

pub struct App {
    /// SQLite allows one writer at a time: one connection does every write.
    writer: Arc<Mutex<Connection>>,
    /// WAL lets reads run in parallel with each other and with the writer,
    /// so pages are served from a small pool of read-only connections.
    readers: Vec<Arc<Mutex<Connection>>>,
    read_slots: Arc<Semaphore>,
    pub cfg: Config,
    dummy_hash: String,
    /// Sign-ups per Tor circuit, then for the whole site: one visitor cannot
    /// use up the site-wide allowance alone.
    pub reg_lim: Limiter,
    pub reg_all_lim: Limiter,
    /// Logins per Tor circuit (per name off Tor): one visitor cannot flood
    /// the login with tries.
    pub login_lim: Limiter,
    /// Wrong passwords in a row per account name: 10, then one a minute; a
    /// right password clears it. Opening circuits is cheap, so without this
    /// an attacker with many circuits could guess one account's password as
    /// fast as the bcrypt slots allow. A member is held up only after 10
    /// wrong tries in a row, never by a single request.
    pub login_name_lim: Limiter,
    pub post_lim: Limiter,
    /// Caps how many bcrypt hashes run at once, so a flood of logins with
    /// random names cannot take every CPU and stall the whole site.
    pw_slots: Arc<Semaphore>,
}

/// A borrowed reader. Fields drop in order: the connection is free again
/// before the slot that lets the next request look for one.
struct Lease {
    conn: OwnedMutexGuard<Connection>,
    _slot: OwnedSemaphorePermit,
}

impl App {
    pub fn new(db_path: &str, cfg: Config) -> rusqlite::Result<Self> {
        let writer = db::open(db_path)?; // first: it creates the schema
        let n = std::thread::available_parallelism().map_or(2, |n| n.get().clamp(2, 8));
        let readers = (0..n)
            .map(|_| db::open_reader(db_path).map(|c| Arc::new(Mutex::new(c))))
            .collect::<rusqlite::Result<_>>()?;
        Ok(Self {
            writer: Arc::new(Mutex::new(writer)),
            readers,
            read_slots: Arc::new(Semaphore::new(n)),
            dummy_hash: auth::hash_password("dummy-password-for-timing"),
            reg_lim: Limiter::new(Duration::from_secs(60)),
            reg_all_lim: Limiter::with_burst(Duration::from_secs(10), 30),
            login_lim: Limiter::new(Duration::from_secs(2)),
            login_name_lim: Limiter::with_burst(Duration::from_secs(60), 10),
            post_lim: Limiter::with_burst(cfg.post_cooldown, cfg.post_burst),
            pw_slots: Arc::new(Semaphore::new(2)),
            cfg,
        })
    }

    /// The writer, for tests and tools that run outside a request.
    #[cfg(test)]
    pub fn conn(&self) -> tokio::sync::MutexGuard<'_, Connection> {
        self.writer.try_lock().expect("writer idle")
    }

    /// Runs a write off the async threads. Waiting for the writer is async,
    /// so a burst of posts queues without holding a thread each.
    pub async fn db<T, F>(&self, f: F) -> Result<T, AppErr>
    where
        T: Send + 'static,
        F: FnOnce(&Connection) -> rusqlite::Result<T> + Send + 'static,
    {
        // Moved into the task: a request that times out cannot free the
        // writer while its query is still running.
        let c = self.writer.clone().lock_owned().await;
        Ok(tokio::task::spawn_blocking(move || f(&c)).await??)
    }

    /// Runs a read-only query on a free reader.
    pub async fn read<T, F>(&self, f: F) -> Result<T, AppErr>
    where
        T: Send + 'static,
        F: FnOnce(&Connection) -> rusqlite::Result<T> + Send + 'static,
    {
        let slot = self.read_slots.clone().acquire_owned().await?;
        // One slot per reader, so holding a slot means one is unlocked.
        let conn = self
            .readers
            .iter()
            .find_map(|m| m.clone().try_lock_owned().ok())
            .expect("a free reader for every slot");
        let lease = Lease { conn, _slot: slot };
        Ok(tokio::task::spawn_blocking(move || f(&lease.conn)).await??)
    }

    /// Runs bcrypt off the async threads once a slot is free; None when
    /// none frees up within 5 seconds. Waiting a little, instead of giving
    /// up at once, lets real logins through between a flood's requests.
    async fn bcrypt<T: Send + 'static>(
        &self,
        f: impl FnOnce() -> T + Send + 'static,
    ) -> Result<Option<T>, AppErr> {
        let wait = self.pw_slots.clone().acquire_owned();
        let Ok(slot) = tokio::time::timeout(Duration::from_secs(5), wait).await else {
            return Ok(None);
        };
        let slot = slot?;
        // The slot lives as long as the hash runs, even if the request is gone.
        Ok(Some(
            tokio::task::spawn_blocking(move || {
                let _slot = slot;
                f()
            })
            .await?,
        ))
    }
}

/// Any failure that ends in a 500. The details go to the log only.
pub struct AppErr(pub(crate) String);

impl<E: std::fmt::Display> From<E> for AppErr {
    fn from(e: E) -> Self {
        AppErr(e.to_string())
    }
}

impl IntoResponse for AppErr {
    fn into_response(self) -> Response {
        eprintln!("error: {:?}", self.0);
        (StatusCode::INTERNAL_SERVER_ERROR, "erro interno").into_response()
    }
}

type Res = Result<Response, AppErr>;

/// What every page needs: site name, visitor and CSRF token.
#[derive(Clone)]
pub struct Ctx {
    pub site: String,
    pub user: Option<User>,
    pub csrf: String,
    pub reg_open: bool,
    pub circuit: Option<String>,
}

impl Ctx {
    pub fn is_admin(&self) -> bool {
        self.user.as_ref().is_some_and(|u| u.is_admin)
    }
}

impl FromRequestParts<Arc<App>> for Ctx {
    type Rejection = std::convert::Infallible;
    async fn from_request_parts(p: &mut Parts, a: &Arc<App>) -> Result<Self, Self::Rejection> {
        Ok(Ctx {
            site: a.cfg.title.clone(),
            user: p.extensions.get::<User>().cloned(),
            csrf: p
                .extensions
                .get::<Csrf>()
                .map(|c| c.0.clone())
                .unwrap_or_default(),
            reg_open: a.cfg.reg_open,
            circuit: p.extensions.get::<Circuit>().and_then(|c| c.0.clone()),
        })
    }
}

/// The {id} path segment as a positive integer; anything else is a 404.
pub struct Id(i64);

impl FromRequestParts<Arc<App>> for Id {
    type Rejection = Response;
    async fn from_request_parts(p: &mut Parts, a: &Arc<App>) -> Result<Self, Self::Rejection> {
        match Path::<String>::from_request_parts(p, a)
            .await
            .ok()
            .and_then(|Path(s)| s.parse().ok())
        {
            Some(id) if id > 0 => Ok(Id(id)),
            _ => {
                let Ok(c) = Ctx::from_request_parts(p, a).await;
                Err(not_found_page(c))
            }
        }
    }
}

// ---- pages ----

#[derive(Template)]
#[template(path = "index.html")]
struct IndexPage {
    c: Ctx,
    boards: Vec<Board>,
}

#[derive(Template)]
#[template(path = "board.html")]
struct BoardPage {
    c: Ctx,
    board: Board,
    threads: Vec<ThreadRow>,
    page: i64,
    pages: i64,
    base: String,
}

#[derive(Template)]
#[template(path = "thread.html")]
struct ThreadPage {
    c: Ctx,
    board: Board,
    thread: ThreadRow,
    posts: Vec<Post>,
    page: i64,
    pages: i64,
    base: String,
}

#[derive(Template)]
#[template(path = "login.html")]
struct LoginPage {
    c: Ctx,
}

#[derive(Template)]
#[template(path = "register.html")]
struct RegisterPage {
    c: Ctx,
}

#[derive(Template)]
#[template(path = "admin.html")]
struct AdminPage {
    c: Ctx,
    boards: Vec<Board>,
    users: Vec<UserRow>,
    page: i64,
    pages: i64,
    base: String,
}

#[derive(Template)]
#[template(path = "error.html")]
struct ErrorPage {
    c: Ctx,
    status: String,
    message: String,
}

fn render(status: StatusCode, page: impl Template) -> Res {
    Ok((status, Html(page.render()?)).into_response())
}

fn fail(c: Ctx, status: StatusCode, msg: impl Into<String>) -> Res {
    render(
        status,
        ErrorPage {
            c,
            status: status.as_u16().to_string(),
            message: msg.into(),
        },
    )
}

/// The same "OK" page the admin sees after an action.
fn done(c: Ctx, msg: String) -> Res {
    render(
        StatusCode::OK,
        ErrorPage {
            c,
            status: "OK".into(),
            message: msg,
        },
    )
}

fn not_found_page(c: Ctx) -> Response {
    fail(c, StatusCode::NOT_FOUND, "Página não encontrada.").into_response()
}

async fn not_found(c: Ctx) -> Response {
    not_found_page(c)
}

fn redirect(to: &str) -> Res {
    Ok(Redirect::to(to).into_response())
}

fn page_param(uri: &Uri) -> i64 {
    form_urlencoded::parse(uri.query().unwrap_or("").as_bytes())
        .find(|(k, _)| k == "p")
        .and_then(|(_, v)| v.parse().ok())
        .filter(|p| *p >= 1)
        .unwrap_or(1)
}

fn page_count(total: i64) -> i64 {
    if total <= 0 {
        1
    } else {
        (total + db::PER_PAGE - 1) / db::PER_PAGE
    }
}

/// Trims, normalizes newlines and checks the length in characters.
pub fn clean_text(s: &str, min: usize, max: usize) -> Option<String> {
    let s = s.replace("\r\n", "\n").trim().to_string();
    (min..=max).contains(&s.chars().count()).then_some(s)
}

/// The page numbers the pager shows: the first, the last and two on each
/// side of the current one. None marks the pages left out between them.
pub fn page_links(page: i64, pages: i64) -> Vec<Option<i64>> {
    let mut out = Vec::new();
    for n in 1..=pages {
        if n == 1 || n == pages || (n - page).abs() <= 2 {
            out.push(Some(n));
        } else if out.last() != Some(&None) {
            out.push(None);
        }
    }
    out
}

pub const NAME_RULE: &str = "use 3 to 24 of A-Z a-z 0-9 _ -";

/// 3 to 24 of A-Z a-z 0-9 _ -
pub fn valid_name(s: &str) -> bool {
    (3..=24).contains(&s.len())
        && s.bytes()
            .all(|b| b.is_ascii_alphanumeric() || b == b'_' || b == b'-')
}

/// 10 to 72 bytes: bcrypt ignores anything past 72.
pub fn valid_password(s: &str) -> bool {
    (10..=72).contains(&s.len())
}

fn valid_slug(s: &str) -> bool {
    (1..=32).contains(&s.len())
        && s.bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
}

fn is_unique_violation(e: &AppErr) -> bool {
    e.0.contains("UNIQUE")
}

// ---- routes and middleware ----

pub fn routes(a: Arc<App>) -> Router {
    let admin = Router::new()
        .route("/admin", get(admin_page))
        .route("/admin/boards", post(admin_create_board))
        .route("/admin/boards/{id}/delete", post(admin_delete_board))
        .route("/admin/posts/{id}/delete", post(admin_delete_post))
        .route("/admin/threads/{id}/lock", post(admin_set_lock))
        .route("/admin/ban", post(admin_ban))
        .route("/admin/users/{id}/unban", post(admin_unban))
        .route("/admin/users/{id}/password", post(admin_reset_password))
        .route("/admin/users/{id}/delete", post(admin_delete_user))
        .route_layer(middleware::from_fn_with_state(a.clone(), require_admin));

    Router::new()
        .route("/static/{file}", get(static_file))
        .route("/healthz", get(|| async { "ok" }))
        .route("/", get(index))
        .route("/b/{slug}", get(board).post(new_thread))
        .route("/t/{id}", get(thread).post(reply))
        .route("/register", get(register_form).post(register))
        .route("/login", get(login_form).post(login))
        .route("/logout", post(logout))
        .merge(admin)
        // The app's own 404 everywhere: default error pages and 405s would
        // tell visitors what the server runs.
        .fallback(not_found)
        .method_not_allowed_fallback(not_found)
        .layer(middleware::from_fn_with_state(a.clone(), auth::with_user))
        .layer(middleware::from_fn(auth::with_csrf))
        .layer(middleware::from_fn(security_headers))
        .with_state(a)
}

async fn security_headers(req: Request, next: Next) -> Response {
    let cacheable = req.uri().path().starts_with("/static/");
    let mut res = match tokio::time::timeout(Duration::from_secs(60), next.run(req)).await {
        Ok(r) => r,
        Err(_) => (StatusCode::REQUEST_TIMEOUT, "tempo esgotado").into_response(),
    };
    let h = res.headers_mut();
    for (k, v) in [
        // No JavaScript at all, no third-party resources, no framing.
        (
            "content-security-policy",
            "default-src 'none'; style-src 'self'; img-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'",
        ),
        ("x-content-type-options", "nosniff"),
        ("x-frame-options", "DENY"),
        ("referrer-policy", "no-referrer"),
        (
            "permissions-policy",
            "interest-cohort=(), camera=(), microphone=(), geolocation=()",
        ),
        ("cross-origin-opener-policy", "same-origin"),
        ("cross-origin-resource-policy", "same-origin"),
    ] {
        h.insert(HeaderName::from_static(k), HeaderValue::from_static(v));
    }
    if !cacheable {
        h.insert(header::CACHE_CONTROL, HeaderValue::from_static("no-store"));
    }
    res
}

async fn require_admin(c: Ctx, req: Request, next: Next) -> Response {
    if !c.is_admin() {
        return not_found_page(c);
    }
    next.run(req).await
}

const CSS: &str = include_str!("../static/style.css");

/// Changes whenever style.css does (FNV-1a), so pages link to
/// /static/style.css?v=<it> and browsers may keep the file for good: over
/// Tor every saved round trip is a noticeably faster page.
pub const CSS_VERSION: u64 = {
    let (b, mut h, mut i) = (CSS.as_bytes(), 0xcbf2_9ce4_8422_2325_u64, 0);
    while i < b.len() {
        h = (h ^ b[i] as u64).wrapping_mul(0x0100_0000_01b3);
        i += 1;
    }
    h
};

async fn static_file(c: Ctx, Path(file): Path<String>) -> Response {
    match file.as_str() {
        "style.css" => (
            [
                (header::CONTENT_TYPE, "text/css; charset=utf-8"),
                (header::CACHE_CONTROL, "public, max-age=31536000, immutable"),
            ],
            CSS,
        )
            .into_response(),
        _ => not_found_page(c),
    }
}

// ---- public pages ----

async fn index(State(a): State<Arc<App>>, c: Ctx) -> Res {
    let boards = a.read(db::list_boards).await?;
    render(StatusCode::OK, IndexPage { c, boards })
}

async fn board(State(a): State<Arc<App>>, c: Ctx, Path(slug): Path<String>, uri: Uri) -> Res {
    let page = page_param(&uri);
    let found = a
        .read(move |c| {
            let Some(b) = db::board_by_slug(c, &slug)? else {
                return Ok(None);
            };
            let (threads, total) = db::list_threads(c, b.id, page)?;
            Ok(Some((b, threads, total)))
        })
        .await?;
    let Some((board, threads, total)) = found else {
        return fail(c, StatusCode::NOT_FOUND, "Seção não encontrada.");
    };
    let base = format!("/b/{}", board.slug);
    render(
        StatusCode::OK,
        BoardPage {
            c,
            board,
            threads,
            page,
            pages: page_count(total),
            base,
        },
    )
}

async fn thread(State(a): State<Arc<App>>, c: Ctx, Id(id): Id, uri: Uri) -> Res {
    let page = page_param(&uri);
    let found = a
        .read(move |c| {
            let Some(t) = db::thread_by_id(c, id)? else {
                return Ok(None);
            };
            let Some(b) = db::board_by_id(c, t.board_id)? else {
                return Ok(None);
            };
            Ok(Some((
                t,
                b,
                db::count_posts(c, id)?,
                db::list_posts(c, id, page)?,
            )))
        })
        .await?;
    let Some((thread, board, total, posts)) = found else {
        return fail(c, StatusCode::NOT_FOUND, "Tópico não encontrado.");
    };
    render(
        StatusCode::OK,
        ThreadPage {
            c,
            board,
            thread,
            posts,
            page,
            pages: page_count(total),
            base: format!("/t/{id}"),
        },
    )
}

// ---- posting ----

/// Limits how fast one account posts: a few posts in a row are fine (a
/// normal conversation never notices), a steady flood is not.
/// shortcut: in memory, so the limit resets when the app restarts.
fn cooldown(a: &App, c: &Ctx, u: &User) -> Option<Res> {
    if u.is_admin {
        return None;
    }
    let wait = a.post_lim.take(&u.id.to_string()).err()?;
    let secs = wait.as_secs() + u64::from(wait.subsec_nanos() > 0); // round up
    Some(fail(
        c.clone(),
        StatusCode::TOO_MANY_REQUESTS,
        format!("Muitas mensagens seguidas. Aguarde {secs} segundos para postar de novo."),
    ))
}

async fn new_thread(
    State(a): State<Arc<App>>,
    c: Ctx,
    Path(slug): Path<String>,
    Extension(f): Extension<PostForm>,
) -> Res {
    let Some(u) = c.user.clone() else {
        return redirect("/login");
    };
    let Some(b) = a.read(move |c| db::board_by_slug(c, &slug)).await? else {
        return fail(c, StatusCode::NOT_FOUND, "Seção não encontrada.");
    };
    let (Some(title), Some(body)) = (
        clean_text(f.get("title"), 3, 120),
        clean_text(f.get("body"), 1, 20000),
    ) else {
        return fail(
            c,
            StatusCode::BAD_REQUEST,
            "Título deve ter de 3 a 120 caracteres e a mensagem de 1 a 20000.",
        );
    };
    if let Some(r) = cooldown(&a, &c, &u) {
        return r;
    }
    let id = a
        .db(move |c| db::create_thread(c, b.id, u.id, &title, &body))
        .await?;
    redirect(&format!("/t/{id}"))
}

async fn reply(
    State(a): State<Arc<App>>,
    c: Ctx,
    Id(id): Id,
    Extension(f): Extension<PostForm>,
) -> Res {
    let Some(u) = c.user.clone() else {
        return redirect("/login");
    };
    let Some(t) = a.read(move |c| db::thread_by_id(c, id)).await? else {
        return fail(c, StatusCode::NOT_FOUND, "Tópico não encontrado.");
    };
    if t.locked && !u.is_admin {
        return fail(c, StatusCode::FORBIDDEN, "Este tópico está trancado.");
    }
    let Some(body) = clean_text(f.get("body"), 1, 20000) else {
        return fail(
            c,
            StatusCode::BAD_REQUEST,
            "A mensagem deve ter de 1 a 20000 caracteres.",
        );
    };
    if let Some(r) = cooldown(&a, &c, &u) {
        return r;
    }
    let (post_id, total) = a
        .db(move |c| {
            let p = db::create_post(c, id, u.id, &body)?;
            Ok((p, db::count_posts(c, id)?))
        })
        .await?;
    redirect(&format!("/t/{id}?p={}#p{post_id}", page_count(total)))
}

// ---- accounts ----

async fn register_form(State(a): State<Arc<App>>, c: Ctx) -> Res {
    if !a.cfg.reg_open {
        return fail(c, StatusCode::FORBIDDEN, "Cadastros estão fechados.");
    }
    render(StatusCode::OK, RegisterPage { c })
}

async fn register(State(a): State<Arc<App>>, c: Ctx, Extension(f): Extension<PostForm>) -> Res {
    if !a.cfg.reg_open {
        return fail(c, StatusCode::FORBIDDEN, "Cadastros estão fechados.");
    }
    let name = f.get("name").trim().to_string();
    let pw = f.get("password").to_string();
    if !valid_name(&name) {
        return fail(
            c,
            StatusCode::BAD_REQUEST,
            "Nome deve ter de 3 a 24 caracteres: letras, números, _ ou -.",
        );
    }
    if !valid_password(&pw) {
        return fail(
            c,
            StatusCode::BAD_REQUEST,
            "Senha deve ter de 10 a 72 bytes.",
        );
    }
    if pw != f.get("password2") {
        return fail(c, StatusCode::BAD_REQUEST, "As senhas não conferem.");
    }
    // Per circuit first, so one visitor never spends the site-wide allowance.
    let circuit = c.circuit.as_deref().unwrap_or("local");
    if !a.reg_lim.allow(circuit) || !a.reg_all_lim.allow("all") {
        return fail(
            c,
            StatusCode::TOO_MANY_REQUESTS,
            "Muitos cadastros agora. Tente de novo em alguns segundos.",
        );
    }
    let Some(hash) = a.bcrypt(move || auth::hash_password(&pw)).await? else {
        return fail(
            c,
            StatusCode::TOO_MANY_REQUESTS,
            "Servidor ocupado. Tente de novo em alguns segundos.",
        );
    };
    let id = match a.db(move |c| db::create_user(c, &name, &hash, false)).await {
        Ok(id) => id,
        Err(e) if is_unique_violation(&e) => {
            return fail(c, StatusCode::CONFLICT, "Esse nome já está em uso.");
        }
        Err(e) => return Err(e),
    };
    let ck = start_session(&a, id).await?;
    Ok(add_cookie(Redirect::to("/").into_response(), ck))
}

async fn login_form(c: Ctx) -> Res {
    render(StatusCode::OK, LoginPage { c })
}

async fn login(State(a): State<Arc<App>>, c: Ctx, Extension(f): Extension<PostForm>) -> Res {
    let bad = |c| fail(c, StatusCode::UNAUTHORIZED, "Nome ou senha incorretos.");
    let name = f.get("name").trim().to_string();
    let pw = f.get("password").to_string();
    // No account can have any other name; checking first also keeps the
    // limiter's keys short, so huge random names cannot fill memory.
    if !valid_name(&name) {
        return bad(c);
    }
    let name_key = name.to_lowercase();
    let key = c.circuit.clone().unwrap_or_else(|| name_key.clone());
    if !a.login_lim.allow(&key) {
        return fail(
            c,
            StatusCode::TOO_MANY_REQUESTS,
            "Muitas tentativas. Aguarde alguns segundos.",
        );
    }
    if !valid_password(&pw) {
        return bad(c); // no account has such a password
    }
    // Taken before the hash, not after a failure: parallel guesses cannot
    // all pass a check that has not counted the others yet.
    if !a.login_name_lim.allow(&name_key) {
        return fail(
            c,
            StatusCode::TOO_MANY_REQUESTS,
            "Muitas senhas erradas para esta conta. Aguarde um minuto.",
        );
    }
    let row = a.read(move |c| db::login_row(c, &name)).await?;
    // Verify in roughly constant time whether or not the user exists, so
    // response timing does not reveal registered names.
    let dummy = a.dummy_hash.clone();
    let id = a
        .bcrypt(move || match row {
            Some((id, hash, banned)) => {
                (auth::verify_password(&pw, &hash) && !banned).then_some(id)
            }
            None => {
                auth::verify_password(&pw, &dummy);
                None
            }
        })
        .await?;
    match id {
        None => fail(
            c,
            StatusCode::TOO_MANY_REQUESTS,
            "Servidor ocupado. Tente de novo em alguns segundos.",
        ),
        Some(None) => bad(c),
        Some(Some(id)) => {
            a.login_name_lim.reset(&name_key);
            let ck = start_session(&a, id).await?;
            Ok(add_cookie(Redirect::to("/").into_response(), ck))
        }
    }
}

async fn logout(State(a): State<Arc<App>>, headers: axum::http::HeaderMap) -> Res {
    if let Some(tok) = auth::cookie(&headers, "sid") {
        let h = auth::hash_token(&tok);
        a.db(move |c| db::delete_session(c, &h)).await?;
    }
    Ok(add_cookie(
        Redirect::to("/").into_response(),
        set_cookie("sid", "", -1),
    ))
}

// ---- moderation ----

async fn admin_page(State(a): State<Arc<App>>, c: Ctx, uri: Uri) -> Res {
    let page = page_param(&uri);
    let (boards, (users, total)) = a
        .read(move |c| Ok((db::list_boards(c)?, db::list_users(c, page)?)))
        .await?;
    render(
        StatusCode::OK,
        AdminPage {
            c,
            boards,
            users,
            page,
            pages: page_count(total),
            base: "/admin".into(),
        },
    )
}

async fn admin_create_board(
    State(a): State<Arc<App>>,
    c: Ctx,
    Extension(f): Extension<PostForm>,
) -> Res {
    let slug = f.get("slug").trim().to_string();
    let (true, Some(name), Some(desc)) = (
        valid_slug(&slug),
        clean_text(f.get("name"), 1, 60),
        clean_text(f.get("description"), 0, 200),
    ) else {
        return fail(
            c,
            StatusCode::BAD_REQUEST,
            "Slug: a-z, 0-9 e -, até 32. Nome até 60. Descrição até 200.",
        );
    };
    match a
        .db(move |c| db::create_board(c, &slug, &name, &desc))
        .await
    {
        Ok(()) => redirect("/admin"),
        Err(e) if is_unique_violation(&e) => fail(
            c,
            StatusCode::CONFLICT,
            "Já existe uma seção com esse slug.",
        ),
        Err(e) => Err(e),
    }
}

async fn admin_delete_board(
    State(a): State<Arc<App>>,
    c: Ctx,
    Id(id): Id,
    Extension(f): Extension<PostForm>,
) -> Res {
    if f.get("confirm") != "yes" {
        return fail(
            c,
            StatusCode::BAD_REQUEST,
            "Marque a confirmação para apagar a seção.",
        );
    }
    a.db(move |c| db::delete_board(c, id)).await?;
    redirect("/admin")
}

async fn admin_delete_post(State(a): State<Arc<App>>, c: Ctx, Id(id): Id) -> Res {
    match a.db(move |c| db::delete_post(c, id)).await? {
        None => fail(c, StatusCode::NOT_FOUND, "Post não encontrado."),
        Some((_, true)) => redirect("/"),
        Some((thread_id, false)) => redirect(&format!("/t/{thread_id}")),
    }
}

/// Sets the state the button asked for, not a toggle: a click sent twice
/// over a slow Tor link leaves the thread as the admin wanted.
async fn admin_set_lock(
    State(a): State<Arc<App>>,
    Id(id): Id,
    Extension(f): Extension<PostForm>,
) -> Res {
    let locked = f.get("locked") == "1";
    a.db(move |c| db::set_locked(c, id, locked)).await?;
    redirect(&format!("/t/{id}"))
}

async fn admin_ban(State(a): State<Arc<App>>, c: Ctx, Extension(f): Extension<PostForm>) -> Res {
    let name = f.get("name").trim().to_string();
    let purge = f.get("purge") == "yes";
    let n = name.clone();
    if !a.db(move |c| db::ban_user(c, &n, purge)).await? {
        return fail(
            c,
            StatusCode::NOT_FOUND,
            "Usuário não encontrado (ou é admin).",
        );
    }
    done(c, format!("Usuário {name} banido."))
}

async fn admin_unban(State(a): State<Arc<App>>, Id(id): Id) -> Res {
    a.db(move |c| db::unban_user(c, id)).await?;
    redirect("/admin")
}

/// Gives the user a new random password, shown once to the admin, who
/// passes it on. There is no e-mail to recover accounts.
async fn admin_reset_password(State(a): State<Arc<App>>, c: Ctx, Id(id): Id) -> Res {
    let pw = auth::rand_token()[..20].to_string();
    let p = pw.clone();
    let Some(hash) = a.bcrypt(move || auth::hash_password(&p)).await? else {
        return fail(
            c,
            StatusCode::TOO_MANY_REQUESTS,
            "Servidor ocupado. Tente de novo em alguns segundos.",
        );
    };
    let Some(name) = a.db(move |c| db::set_password(c, id, &hash)).await? else {
        return fail(
            c,
            StatusCode::NOT_FOUND,
            "Usuário não encontrado (ou é admin).",
        );
    };
    done(
        c,
        format!("Nova senha de {name}: {pw} (anote agora: ela não aparece de novo)"),
    )
}

async fn admin_delete_user(
    State(a): State<Arc<App>>,
    c: Ctx,
    Id(id): Id,
    Extension(f): Extension<PostForm>,
) -> Res {
    if f.get("confirm") != "yes" {
        return fail(
            c,
            StatusCode::BAD_REQUEST,
            "Marque a confirmação para apagar a conta.",
        );
    }
    if !a.db(move |c| db::delete_user(c, id)).await? {
        return fail(
            c,
            StatusCode::NOT_FOUND,
            "Usuário não encontrado (ou é admin).",
        );
    }
    redirect("/admin")
}
