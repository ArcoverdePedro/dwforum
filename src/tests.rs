//! End-to-end tests through the router, ported from the Go version.

use std::collections::HashMap;
use std::sync::Arc;
use std::time::Duration;

use axum::Router;
use axum::body::{Body, to_bytes};
use axum::http::{Method, Request, header};
use tower::ServiceExt;

use crate::auth::{Circuit, Limiter};
use crate::db;
use crate::web::{App, Config, routes};

struct T {
    a: Arc<App>,
    r: Router,
    _dir: tempfile::TempDir,
}

fn test_app(tweak: impl FnOnce(&mut App)) -> T {
    let dir = tempfile::tempdir().unwrap();
    let cfg = Config {
        addr: String::new(),
        db_path: String::new(),
        title: "Teste".into(),
        reg_open: true,
        post_cooldown: Duration::ZERO,
        post_burst: 1,
    };
    let mut a = App::new(dir.path().join("forum.db").to_str().unwrap(), cfg).unwrap();
    tweak(&mut a);
    let a = Arc::new(a);
    T {
        r: routes(a.clone()),
        a,
        _dir: dir,
    }
}

impl T {
    fn client(&self) -> Client {
        Client {
            r: self.r.clone(),
            jar: HashMap::new(),
            circuit: None,
        }
    }
    fn exec(&self, sql: &str) {
        self.a.conn().execute_batch(sql).unwrap();
    }
    fn count(&self, sql: &str) -> i64 {
        self.a.conn().query_row(sql, [], |r| r.get(0)).unwrap()
    }
}

/// A browser stand-in: keeps cookies, follows redirects.
#[derive(Clone)]
struct Client {
    r: Router,
    jar: HashMap<String, String>,
    /// The Tor circuit the requests come in on, as serve() would tag them.
    circuit: Option<String>,
}

impl Client {
    async fn send(&mut self, method: Method, path: &str, form: Option<String>) -> (u16, String) {
        let (mut method, mut path, mut form) = (method, path.to_string(), form);
        loop {
            let mut req = Request::builder()
                .method(method.clone())
                .uri(&path)
                .extension(Circuit(self.circuit.clone()));
            if !self.jar.is_empty() {
                let c: Vec<_> = self.jar.iter().map(|(k, v)| format!("{k}={v}")).collect();
                req = req.header(header::COOKIE, c.join("; "));
            }
            if form.is_some() {
                req = req.header(header::CONTENT_TYPE, "application/x-www-form-urlencoded");
            }
            let res = self
                .r
                .clone()
                .oneshot(
                    req.body(Body::from(form.clone().unwrap_or_default()))
                        .unwrap(),
                )
                .await
                .unwrap();
            for v in res.headers().get_all(header::SET_COOKIE) {
                let v = v.to_str().unwrap();
                let (kv, attrs) = v.split_once(';').unwrap_or((v, ""));
                let (k, val) = kv.split_once('=').unwrap();
                if attrs.contains("Max-Age=0") {
                    self.jar.remove(k);
                } else {
                    self.jar.insert(k.into(), val.into());
                }
            }
            if res.status().is_redirection() {
                let loc = res.headers()[header::LOCATION].to_str().unwrap();
                path = loc.split('#').next().unwrap().to_string();
                method = Method::GET;
                form = None;
                continue;
            }
            let status = res.status().as_u16();
            let body = to_bytes(res.into_body(), usize::MAX).await.unwrap();
            return (status, String::from_utf8(body.to_vec()).unwrap());
        }
    }

    async fn get(&mut self, path: &str) -> (u16, String) {
        self.send(Method::GET, path, None).await
    }

    async fn csrf(&mut self) -> String {
        if !self.jar.contains_key("csrf") {
            self.get("/").await;
        }
        self.jar["csrf"].clone()
    }

    async fn post(&mut self, path: &str, fields: &[(&str, &str)]) -> (u16, String) {
        let tok = if fields.iter().any(|(k, _)| *k == "csrf") {
            None
        } else {
            Some(self.csrf().await)
        };
        let form = {
            let mut s = form_urlencoded::Serializer::new(String::new());
            if let Some(tok) = tok {
                s.append_pair("csrf", &tok);
            }
            s.extend_pairs(fields);
            s.finish()
        };
        self.send(Method::POST, path, Some(form)).await
    }

    async fn register(&mut self, name: &str) {
        let pw = "correct horse battery";
        let (code, body) = self
            .post(
                "/register",
                &[("name", name), ("password", pw), ("password2", pw)],
            )
            .await;
        assert!(
            code == 200 && body.contains(name),
            "register {name}: {code} {body}"
        );
    }

    async fn login(&mut self, name: &str, pw: &str) -> (u16, String) {
        self.post("/login", &[("name", name), ("password", pw)])
            .await
    }
}

fn no_limits(a: &mut App) {
    a.reg_lim = Limiter::new(Duration::ZERO);
    a.reg_all_lim = Limiter::new(Duration::ZERO);
    a.login_lim = Limiter::new(Duration::ZERO);
    a.login_name_lim = Limiter::new(Duration::ZERO);
}

#[tokio::test]
async fn forum_flow() {
    let t = test_app(no_limits);
    let mut admin = t.client();
    admin.register("admin").await;
    t.exec("UPDATE users SET is_admin = 1 WHERE name = 'admin'");

    let (code, _) = admin
        .post(
            "/admin/boards",
            &[
                ("slug", "avisos"),
                ("name", "Avisos"),
                ("description", "Recados"),
            ],
        )
        .await;
    assert_eq!(code, 200, "create board");

    let mut user = t.client();
    user.register("alice").await;

    // Regular users cannot reach admin pages.
    assert_eq!(user.get("/admin").await.0, 404);

    let (code, body) = user
        .post(
            "/b/geral",
            &[
                ("title", "Olá mundo"),
                ("body", "<script>alert(1)</script>"),
            ],
        )
        .await;
    assert!(
        code == 200 && body.contains("Olá mundo"),
        "new thread: {code}"
    );
    assert!(
        !body.contains("<script>") && body.contains("&#60;script&#62;"),
        "post body was not escaped"
    );

    let (code, body) = user.post("/t/1", &[("body", "segunda mensagem")]).await;
    assert!(
        code == 200 && body.contains("segunda mensagem"),
        "reply: {code}"
    );

    // Anonymous visitors can read but not post.
    let mut anon = t.client();
    let (code, body) = anon.get("/b/geral").await;
    assert!(
        code == 200 && body.contains("Olá mundo"),
        "anon board view: {code}"
    );
    let (code, body) = anon.post("/t/1", &[("body", "spam")]).await;
    assert!(
        code == 200 && body.contains("Entrar"),
        "anon reply should redirect to login: {code}"
    );

    // Admin locks the thread; user can no longer reply.
    admin
        .post("/admin/threads/1/lock", &[("locked", "1")])
        .await;
    assert_eq!(
        user.post("/t/1", &[("body", "depois de trancar")]).await.0,
        403
    );

    // Ban with purge removes the user's content and session.
    admin
        .post("/admin/ban", &[("name", "alice"), ("purge", "yes")])
        .await;
    assert_eq!(user.get("/t/1").await.0, 404, "purged thread still visible");
    assert!(
        !user.get("/").await.1.contains("alice"),
        "banned user still logged in"
    );
    assert_eq!(
        user.login("alice", "correct horse battery").await.0,
        401,
        "banned user could log in"
    );
}

#[tokio::test]
async fn csrf_rejected() {
    let t = test_app(|_| {});
    let mut c = t.client();
    c.csrf().await;
    let f = [
        ("csrf", "wrong"),
        ("name", "bob"),
        ("password", "0123456789"),
        ("password2", "0123456789"),
    ];
    assert_eq!(c.post("/register", &f).await.0, 403);
}

#[tokio::test]
async fn post_cooldown() {
    let t = test_app(|a| a.post_lim = Limiter::new(Duration::from_secs(60)));
    t.exec("INSERT INTO boards (slug, name) VALUES ('b', 'B')");
    let mut c = t.client();
    c.register("carol").await;
    assert_eq!(
        c.post("/b/b", &[("title", "um"), ("body", "x")]).await.0,
        400,
        "short title should fail"
    );
    assert_eq!(
        c.post("/b/b", &[("title", "primeiro"), ("body", "x")])
            .await
            .0,
        200,
        "first post"
    );
    assert_eq!(
        c.post("/b/b", &[("title", "segundo"), ("body", "x")])
            .await
            .0,
        429,
        "cooldown"
    );
}

#[tokio::test]
async fn security_headers() {
    let t = test_app(|_| {});
    let res =
        t.r.clone()
            .oneshot(Request::get("/").body(Body::empty()).unwrap())
            .await
            .unwrap();
    let h = res.headers();
    let csp = h["content-security-policy"].to_str().unwrap();
    assert!(
        csp.contains("default-src 'none'") && !csp.contains("script-src"),
        "CSP: {csp}"
    );
    assert_eq!(h["referrer-policy"], "no-referrer");
    assert_eq!(h["cache-control"], "no-store");
    for name in ["date", "server", "x-powered-by"] {
        assert!(!h.contains_key(name), "response leaks header {name}");
    }
}

#[tokio::test]
async fn login_wrong_password() {
    let t = test_app(|_| {});
    t.client().register("dave").await;
    let mut other = t.client();
    assert_eq!(other.login("dave", "wrong password!").await.0, 401);
    assert_eq!(
        other.login("nobody", "whatever123").await.0,
        401,
        "unknown user"
    );
}

// A name no account can have is refused before the rate limiter stores it,
// so a flood of huge random names cannot fill memory.
#[tokio::test]
async fn login_invalid_name_not_stored() {
    let t = test_app(|_| {});
    let mut c = t.client();
    assert_eq!(c.login(&"x".repeat(300), "whatever123").await.0, 401);
    assert_eq!(
        t.a.login_lim.full_at.lock().unwrap().len(),
        0,
        "limiter stored an invalid name"
    );
}

// Deleting an opening post or a board must also remove other users' replies.
// This relies on ON DELETE CASCADE, which only works with foreign_keys on.
#[tokio::test]
async fn delete_cascades() {
    let t = test_app(no_limits);
    let mut admin = t.client();
    admin.register("admin").await;
    t.exec("UPDATE users SET is_admin = 1 WHERE name = 'admin'");
    let mut bob = t.client();
    bob.register("bob").await;

    // Thread by admin, reply by bob; deleting the opening post removes both.
    admin
        .post("/b/geral", &[("title", "primeiro"), ("body", "abre")])
        .await;
    bob.post("/t/1", &[("body", "resposta")]).await;
    assert_eq!(t.count("SELECT COUNT(*) FROM posts"), 2, "setup");
    let first = t.count("SELECT MIN(id) FROM posts WHERE thread_id = 1");
    admin
        .post(&format!("/admin/posts/{first}/delete"), &[])
        .await;
    assert_eq!(
        t.count("SELECT COUNT(*) FROM posts"),
        0,
        "deleting the opening post left posts"
    );

    // Deleting a board removes its threads and every post in them.
    admin
        .post("/b/geral", &[("title", "segundo"), ("body", "abre")])
        .await;
    bob.post("/t/2", &[("body", "resposta")]).await;
    let board = t.count("SELECT id FROM boards WHERE slug = 'geral'");
    admin
        .post(
            &format!("/admin/boards/{board}/delete"),
            &[("confirm", "yes")],
        )
        .await;
    assert_eq!(t.count("SELECT COUNT(*) FROM threads"), 0);
    assert_eq!(t.count("SELECT COUNT(*) FROM posts"), 0);
}

// Parallel posts must not slip past the cooldown.
#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn post_cooldown_parallel() {
    let t = test_app(|a| a.post_lim = Limiter::new(Duration::from_secs(60)));
    t.exec("INSERT INTO boards (slug, name) VALUES ('b', 'B')");
    let mut c = t.client();
    c.register("eve").await;
    c.csrf().await;
    let tasks: Vec<_> = (0..50)
        .map(|_| {
            let mut c = c.clone();
            tokio::spawn(async move {
                c.post("/b/b", &[("title", "spam spam"), ("body", "x")])
                    .await
            })
        })
        .collect();
    for task in tasks {
        task.await.unwrap();
    }
    assert_eq!(
        t.count(
            "SELECT COUNT(*) FROM threads WHERE board_id = (SELECT id FROM boards WHERE slug = 'b')"
        ),
        1
    );
}

// A 20000-character post in a non-Latin script must fit the body cap.
#[tokio::test]
async fn long_non_latin_post() {
    let t = test_app(|_| {});
    let mut c = t.client();
    c.register("ivan").await;
    let body = "д".repeat(20000);
    assert_eq!(
        c.post("/b/geral", &[("title", "russo"), ("body", &body)])
            .await
            .0,
        200
    );
}

// The daily backup must produce a database that opens and holds the data.
#[test]
fn backup() {
    let t = test_app(|_| {});
    t.exec("INSERT INTO users (name, pass_hash, created_at) VALUES ('zoe', x'00', 0)");
    let path = t._dir.path().join("backup.db");
    let path = path.to_str().unwrap();
    db::backup(&t.a.conn(), path).unwrap();
    db::backup(&t.a.conn(), path).unwrap(); // overwriting yesterday's copy must work
    let b = db::open(path).unwrap();
    let n: i64 = b
        .query_row("SELECT COUNT(*) FROM users WHERE name = 'zoe'", [], |r| {
            r.get(0)
        })
        .unwrap();
    assert_eq!(n, 1);
}

// Unknown paths, wrong methods and the static folder get the app's own 404
// page, never a framework default page or a directory listing.
#[tokio::test]
async fn no_default_pages() {
    let t = test_app(|_| {});
    let mut c = t.client();
    for p in [
        "/nope",
        "/static/",
        "/static/nope.css",
        "/static/../Cargo.toml",
        "/t/abc",
        "/t/-1",
        "/admin",
    ] {
        let (code, body) = c.get(p).await;
        assert!(
            code == 404 && body.contains("Voltar ao início"),
            "GET {p}: {code} {body}"
        );
    }
    let (code, body) = c.send(Method::PUT, "/b/x", None).await;
    assert!(
        code == 404 && body.contains("Voltar ao início"),
        "PUT: {code}"
    );
    let res =
        t.r.clone()
            .oneshot(
                Request::get("/static/style.css")
                    .body(Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
    assert_eq!(res.status(), 200);
    assert!(
        res.headers()[header::CONTENT_TYPE]
            .to_str()
            .unwrap()
            .starts_with("text/css")
    );
    assert_ne!(
        res.headers()["cache-control"],
        "no-store",
        "static files may be cached"
    );
}

// A body over the cap is refused with 413 before anything is stored.
#[tokio::test]
async fn body_too_large() {
    let t = test_app(|_| {});
    let mut c = t.client();
    assert_eq!(
        c.post("/register", &[("name", &"a".repeat(300 << 10))])
            .await
            .0,
        413
    );
}

// A new database has one section; once deleted, it does not come back.
#[test]
fn seed_board() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("forum.db");
    let path = path.to_str().unwrap();
    let c = db::open(path).unwrap();
    let n: i64 = c
        .query_row(
            "SELECT COUNT(*) FROM boards WHERE slug = 'geral'",
            [],
            |r| r.get(0),
        )
        .unwrap();
    assert_eq!(n, 1);
    c.execute("DELETE FROM boards", []).unwrap();
    drop(c);
    let c = db::open(path).unwrap();
    let n: i64 = c
        .query_row("SELECT COUNT(*) FROM boards", [], |r| r.get(0))
        .unwrap();
    assert_eq!(n, 0, "deleted section came back after restart");
}

// -make-admin creates the account with a working password, or promotes it.
#[tokio::test]
async fn make_admin() {
    let t = test_app(no_limits);
    let pw = crate::make_admin_pw(&t.a.conn(), "chefe").unwrap().unwrap();
    assert_eq!(pw.len(), 20);
    let (code, body) = t.client().login("chefe", &pw).await;
    assert!(
        code == 200 && body.contains("/admin"),
        "new admin cannot log in: {code}"
    );
    t.client().register("bia").await;
    assert_eq!(
        crate::make_admin_pw(&t.a.conn(), "bia").unwrap(),
        None,
        "promote existing"
    );
    assert!(
        crate::make_admin_pw(&t.a.conn(), "x y").is_err(),
        "invalid name accepted"
    );
}

// SUPERUSER/SUPERPASS create the admin once; an existing account is untouched.
#[tokio::test]
async fn superuser_from_env() {
    let t = test_app(no_limits);
    use crate::Superuser::*;
    let ensure = |n, p| crate::ensure_superuser(&t.a.conn(), n, p);
    assert_eq!(ensure(None, None), Ok(NotSet), "nothing set");
    assert!(ensure(Some("chefe"), None).is_err(), "only SUPERUSER");
    assert!(
        ensure(Some("x y"), Some("senha-longa-1")).is_err(),
        "bad name"
    );
    assert!(
        ensure(Some("chefe"), Some("curta")).is_err(),
        "short password"
    );
    assert_eq!(ensure(Some("chefe"), Some("senha-longa-1")), Ok(Created));
    assert_eq!(
        ensure(Some("CHEFE"), Some("outra-senha-2")),
        Ok(Exists { admin: true }),
        "existing account (any case) is ignored"
    );
    t.client().register("bia").await;
    assert_eq!(
        ensure(Some("bia"), Some("senha-longa-1")),
        Ok(Exists { admin: false }),
        "a member's account is neither changed nor promoted"
    );
    let (code, body) = t.client().login("chefe", "senha-longa-1").await;
    assert!(code == 200 && body.contains("/admin"), "superuser: {code}");
    let (code, _) = t.client().login("chefe", "outra-senha-2").await;
    assert_eq!(code, 401, "password changed by a second start");
}

// Admins can unban, reset passwords and delete accounts; other admins are safe.
#[tokio::test]
async fn admin_manages_users() {
    let t = test_app(no_limits);
    let pw = crate::make_admin_pw(&t.a.conn(), "chefe").unwrap().unwrap();
    let mut admin = t.client();
    admin.login("chefe", &pw).await;
    let mut user = t.client();
    user.register("davi").await;
    user.post("/b/geral", &[("title", "meu tópico"), ("body", "oi")])
        .await;
    let id = t.count("SELECT id FROM users WHERE name = 'davi'");

    assert!(
        admin.get("/admin").await.1.contains("davi"),
        "user list does not show davi"
    );

    // Ban, then unban: the account can log in again.
    admin.post("/admin/ban", &[("name", "davi")]).await;
    admin.post(&format!("/admin/users/{id}/unban"), &[]).await;
    assert_eq!(
        t.client().login("davi", "correct horse battery").await.0,
        200,
        "unbanned user cannot log in"
    );

    // New password: shown to the admin, old sessions end, old password fails.
    let (code, body) = admin
        .post(&format!("/admin/users/{id}/password"), &[])
        .await;
    let marker = "Nova senha de davi: ";
    let i = body
        .find(marker)
        .unwrap_or_else(|| panic!("reset password: {code}"));
    let new_pw = &body[i + marker.len()..i + marker.len() + 20];
    assert!(
        !user.get("/").await.1.contains("davi"),
        "old session survived password reset"
    );
    assert_eq!(
        t.client().login("davi", new_pw).await.0,
        200,
        "new password does not work"
    );
    assert_eq!(
        t.client().login("davi", "correct horse battery").await.0,
        401,
        "old password still works"
    );

    // Delete needs the checkbox, then removes the account and its content.
    assert_eq!(
        admin
            .post(&format!("/admin/users/{id}/delete"), &[])
            .await
            .0,
        400
    );
    admin
        .post(&format!("/admin/users/{id}/delete"), &[("confirm", "yes")])
        .await;
    assert_eq!(t.count("SELECT COUNT(*) FROM users WHERE name = 'davi'"), 0);
    assert_eq!(t.count("SELECT COUNT(*) FROM threads"), 0);

    // Admin accounts cannot be deleted or reset through the site.
    let admin_id = t.count("SELECT id FROM users WHERE name = 'chefe'");
    assert_eq!(
        admin
            .post(
                &format!("/admin/users/{admin_id}/delete"),
                &[("confirm", "yes")]
            )
            .await
            .0,
        404
    );
    assert_eq!(
        admin
            .post(&format!("/admin/users/{admin_id}/password"), &[])
            .await
            .0,
        404
    );

    // Regular users cannot use any of it.
    let mut other = t.client();
    other.register("eva").await;
    assert_eq!(
        other
            .post(
                &format!("/admin/users/{admin_id}/delete"),
                &[("confirm", "yes")]
            )
            .await
            .0,
        404
    );
}

#[test]
fn dates() {
    assert_eq!(db::fmt_date(0), "1970-01-01 00:00 UTC");
    assert_eq!(db::fmt_date(951_782_400), "2000-02-29 00:00 UTC");
    assert_eq!(db::fmt_date(1_700_000_000), "2023-11-14 22:13 UTC");
}

// Through the real HTTP server: no Date header (clock-skew fingerprint),
// and a large form still arrives whole.
#[tokio::test]
async fn real_server() {
    use tokio::io::{AsyncReadExt, AsyncWriteExt};
    let t = test_app(|_| {});
    let ln = crate::Listener::bind("127.0.0.1:0").unwrap();
    let crate::Listener::Tcp(ref l) = ln else {
        unreachable!()
    };
    let addr = l.local_addr().unwrap();
    let (stop, stopped) = tokio::sync::oneshot::channel::<()>();
    let server = tokio::spawn(crate::serve(ln, t.r.clone(), async {
        let _ = stopped.await;
    }));

    let body = format!("csrf=x&name={}", "a".repeat(100 << 10));
    let mut s = tokio::net::TcpStream::connect(addr).await.unwrap();
    let req = format!(
        "POST /register HTTP/1.1\r\nHost: x\r\nConnection: close\r\nCookie: csrf={}\r\n\
         Content-Type: application/x-www-form-urlencoded\r\nContent-Length: {}\r\n\r\n{body}",
        "y".repeat(64),
        body.len()
    );
    s.write_all(req.as_bytes()).await.unwrap();
    let mut res = String::new();
    s.read_to_string(&mut res).await.unwrap();
    // The whole body was read and the (wrong) CSRF token checked.
    assert!(res.starts_with("HTTP/1.1 403"), "{res}");
    assert!(
        !res.to_ascii_lowercase().contains("\r\ndate:"),
        "Date header sent: {res}"
    );

    // On TCP a PROXY line is not trusted: anyone could send one with a
    // made-up circuit. It is read as (bad) HTTP.
    let mut s = tokio::net::TcpStream::connect(addr).await.unwrap();
    s.write_all(PROXY_HEALTHZ).await.unwrap();
    let mut res = String::new();
    s.read_to_string(&mut res).await.unwrap();
    assert!(
        res.starts_with("HTTP/1.1 400"),
        "PROXY trusted on TCP: {res}"
    );

    stop.send(()).unwrap();
    server.await.unwrap();
}

const PROXY_HEALTHZ: &[u8] = b"PROXY TCP6 fc00:dead:beef:4dad::0:2a ::1 65535 42\r\n\
    GET /healthz HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n";

// On the Unix socket, which only Tor reaches, the PROXY line is read and
// taken off before the request; a broken one drops the connection.
#[tokio::test]
async fn proxy_line_on_unix_socket() {
    use tokio::io::{AsyncReadExt, AsyncWriteExt};
    let t = test_app(|_| {});
    let path = t._dir.path().join("forum.sock");
    let ln = crate::Listener::bind(&format!("unix:{}", path.display())).unwrap();
    let (stop, stopped) = tokio::sync::oneshot::channel::<()>();
    let server = tokio::spawn(crate::serve(ln, t.r.clone(), async {
        let _ = stopped.await;
    }));

    for (sent, want) in [
        (PROXY_HEALTHZ.to_vec(), "HTTP/1.1 200"),
        // The healthcheck sends no PROXY line.
        (
            b"GET /healthz HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n".to_vec(),
            "HTTP/1.1 200",
        ),
        (format!("PROXY {}", "x".repeat(200)).into_bytes(), ""),
    ] {
        let mut s = tokio::net::UnixStream::connect(&path).await.unwrap();
        s.write_all(&sent).await.unwrap();
        let mut res = String::new();
        s.read_to_string(&mut res).await.unwrap();
        assert!(res.starts_with(want), "{want:?}: {res}");
        if want.is_empty() {
            assert_eq!(res, "", "bad PROXY line answered");
        }
    }

    stop.send(()).unwrap();
    server.await.unwrap();
}

// The circuit is the PROXY line's source address. If the parser took the
// wrong word, every Tor visitor would share one login bucket.
#[tokio::test]
async fn proxy_line_parsing() {
    async fn read(b: &[u8]) -> Result<Option<String>, std::io::ErrorKind> {
        let mut r = b;
        crate::read_proxy_line(&mut r).await.map_err(|e| e.kind())
    }
    assert_eq!(
        read(b"PROXY TCP6 fc00:dead:beef:4dad::0:2a ::1 65535 42\r\nGET /").await,
        Ok(Some("fc00:dead:beef:4dad::0:2a".into()))
    );
    assert_eq!(read(b"GET / HTTP/1.1\r\n").await, Ok(None), "no PROXY line");
    assert_eq!(read(b"PROXY UNKNOWN\r\n").await, Ok(None));
    let long = format!("PROXY {}\r\n", "x".repeat(200));
    assert!(
        read(long.as_bytes()).await.is_err(),
        "line past 107 bytes accepted"
    );
    assert!(
        read(b"PROXY TCP6 a b 1 2\n").await.is_err(),
        "no CR accepted"
    );
}

// Pages read through query_only connections: they cannot change data.
#[tokio::test]
async fn readers_cannot_write() {
    let t = test_app(|_| {});
    let r = t.a.read(|c| c.execute("DELETE FROM boards", [])).await;
    assert!(r.is_err());
    assert_eq!(t.count("SELECT COUNT(*) FROM boards"), 1);
}

// Pages keep loading while the writer is busy.
#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn reads_do_not_wait_for_writer() {
    let t = test_app(|_| {});
    let _busy = t.a.conn(); // holds the writer until the test ends
    let res = tokio::time::timeout(Duration::from_secs(5), async {
        let mut c = t.client();
        c.get("/").await
    })
    .await;
    assert_eq!(res.expect("page waited for the writer").0, 200);
}

// The stylesheet URL changes with its content, so it can be cached for good.
#[tokio::test]
async fn stylesheet_cached() {
    let t = test_app(|_| {});
    let mut c = t.client();
    let (_, page) = c.get("/").await;
    let href = format!("/static/style.css?v={}", crate::web::CSS_VERSION);
    assert!(page.contains(&href), "{page}");
    let res =
        t.r.clone()
            .oneshot(Request::get(href).body(Body::empty()).unwrap())
            .await
            .unwrap();
    assert_eq!(res.status(), 200);
    assert_eq!(
        res.headers()["cache-control"],
        "public, max-age=31536000, immutable"
    );
}

// A few posts in a row go through; past the burst the user waits for one
// interval, and the wait shown is the real one.
#[test]
fn limiter_burst() {
    let l = Limiter::with_burst(Duration::from_secs(15), 3);
    assert!((0..3).all(|_| l.allow("u")), "burst refused");
    let wait = l.take("u").unwrap_err();
    assert!(
        wait > Duration::from_secs(14) && wait <= Duration::from_secs(15),
        "{wait:?}"
    );
    assert!(l.allow("v"), "keys share a bucket");
    // burst 1 is the old "once per interval".
    let one = Limiter::new(Duration::from_secs(60));
    assert!(one.allow("u") && !one.allow("u"));
    let off = Limiter::new(Duration::ZERO);
    assert!((0..10).all(|_| off.allow("u")));
}

// Trying someone's name from one Tor circuit does not lock them out on
// another: login limits follow the circuit, not the name.
#[tokio::test]
async fn login_limit_per_circuit() {
    // A long interval, so slow hashing in a busy test run cannot refill it.
    let t = test_app(|a| a.login_lim = Limiter::new(Duration::from_secs(60)));
    t.client().register("alice").await;
    let mut attacker = t.client();
    attacker.circuit = Some("fc00:dead:beef:4dad::0:1".into());
    assert_eq!(attacker.login("alice", "wrong-password").await.0, 401);
    assert_eq!(
        attacker.login("alice", "wrong-password").await.0,
        429,
        "same circuit not limited"
    );
    let mut alice = t.client();
    alice.circuit = Some("fc00:dead:beef:4dad::0:2".into());
    assert_eq!(
        alice.login("alice", "correct horse battery").await.0,
        200,
        "alice locked out by another circuit"
    );
}

// Sign-ups: one per circuit for a while, then a site-wide cap.
#[tokio::test]
async fn register_limit_per_circuit() {
    let t = test_app(|_| {});
    let mut a = t.client();
    a.circuit = Some("c1".into());
    a.register("ana").await;
    let pw = "correct horse battery";
    let f = [("name", "ana2"), ("password", pw), ("password2", pw)];
    assert_eq!(a.post("/register", &f).await.0, 429, "same circuit again");
    let mut b = t.client();
    b.circuit = Some("c2".into());
    b.register("bruno").await;
}

// Sending "lock" twice (a double click over a slow link) keeps it locked.
#[tokio::test]
async fn lock_is_not_a_toggle() {
    let t = test_app(no_limits);
    let mut admin = t.client();
    admin.register("admin").await;
    t.exec("UPDATE users SET is_admin = 1 WHERE name = 'admin'");
    admin
        .post("/b/geral", &[("title", "tópico"), ("body", "oi")])
        .await;
    let locked = || t.count("SELECT locked FROM threads WHERE id = 1");
    for _ in 0..2 {
        admin
            .post("/admin/threads/1/lock", &[("locked", "1")])
            .await;
    }
    assert_eq!(locked(), 1, "second click unlocked it");
    admin
        .post("/admin/threads/1/lock", &[("locked", "0")])
        .await;
    assert_eq!(locked(), 0);
}

// A session past its expiry no longer logs anyone in, and upkeep removes it.
#[tokio::test]
async fn session_expires() {
    let t = test_app(no_limits);
    let mut c = t.client();
    c.register("rui").await;
    assert!(c.get("/").await.1.contains("rui"), "setup");
    t.exec("UPDATE sessions SET expires_at = 0");
    assert!(!c.get("/").await.1.contains("rui"), "expired session works");
    db::maintain(&t.a.conn(), db::now()).unwrap();
    assert_eq!(t.count("SELECT COUNT(*) FROM sessions"), 0);
}

#[test]
fn pager_window() {
    use crate::web::page_links;
    let show = |page, pages| -> String {
        page_links(page, pages)
            .iter()
            .map(|l| l.map_or("…".into(), |n| n.to_string()))
            .collect::<Vec<_>>()
            .join(" ")
    };
    assert_eq!(show(1, 1), "1");
    assert_eq!(show(1, 4), "1 2 3 4");
    assert_eq!(show(1, 400), "1 2 3 … 400");
    assert_eq!(show(200, 400), "1 … 198 199 200 201 202 … 400");
    assert_eq!(show(400, 400), "1 … 398 399 400");
}

// Many circuits cannot guess one account's password fast: the account's
// wrong tries in a row are capped, and a right password clears them.
#[tokio::test]
async fn login_limit_per_name() {
    let t = test_app(|a| {
        no_limits(a);
        a.login_name_lim = Limiter::with_burst(Duration::from_secs(60), 3);
    });
    t.client().register("alice").await;
    t.client().register("bob").await;
    let on = |n: usize| {
        let mut c = t.client();
        c.circuit = Some(format!("fc00:dead:beef:4dad::0:{n}"));
        c
    };
    for n in 0..3 {
        assert_eq!(on(n).login("alice", "wrong-password").await.0, 401);
    }
    assert_eq!(
        on(9).login("alice", "correct horse battery").await.0,
        429,
        "4th try from a new circuit went through"
    );

    // bob: 2 wrong, then right; the count starts over.
    for n in 0..2 {
        assert_eq!(on(n).login("bob", "wrong-password").await.0, 401);
    }
    assert_eq!(on(2).login("bob", "correct horse battery").await.0, 200);
    for n in 0..3 {
        assert_eq!(
            on(n).login("bob", "wrong-password").await.0,
            401,
            "a right password did not clear the count"
        );
    }
}
