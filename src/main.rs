//! A small, JavaScript-free discussion forum designed to run as a Tor onion
//! service with no external requests and minimal upkeep.

mod auth;
mod db;
mod web;

#[cfg(test)]
mod tests;

use std::future::Future;
use std::io::{Read, Write};
use std::process::ExitCode;
use std::sync::Arc;
use std::time::Duration;

use hyper::server::conn::http1;
use hyper_util::rt::{TokioIo, TokioTimer};
use hyper_util::server::graceful::GracefulShutdown;
use hyper_util::service::TowerToHyperService;
use tokio::io::{AsyncBufRead, AsyncBufReadExt, AsyncRead, AsyncReadExt, AsyncWrite};

const USAGE: &str = "usage: forum [-healthcheck | -make-admin NAME | -backup PATH]";

fn main() -> ExitCode {
    let args: Vec<String> = std::env::args().skip(1).collect();
    let cfg = web::Config::from_env();
    // Flags keep the Go version's single-dash spelling; --flag also works.
    let flag = args.first().map(|a| a.trim_start_matches('-'));
    match (flag, args.get(1)) {
        (None, _) => serve_main(cfg),
        (Some("healthcheck"), None) => healthcheck(&cfg.addr),
        (Some("make-admin"), Some(name)) if args.len() == 2 => {
            with_db(&cfg, |c| make_admin(c, name))
        }
        (Some("backup"), Some(path)) if args.len() == 2 => with_db(&cfg, |c| {
            db::backup(c, path).map_err(|e| format!("backup: {e}"))?;
            println!("backup written to {path}");
            Ok(())
        }),
        _ => {
            eprintln!("{USAGE}");
            ExitCode::from(2)
        }
    }
}

fn with_db(
    cfg: &web::Config,
    f: impl FnOnce(&rusqlite::Connection) -> Result<(), String>,
) -> ExitCode {
    let r = db::open(&cfg.db_path)
        .map_err(|e| format!("open database: {e}"))
        .and_then(|c| f(&c));
    match r {
        Ok(()) => ExitCode::SUCCESS,
        Err(e) => {
            eprintln!("{e}");
            ExitCode::FAILURE
        }
    }
}

/// Promotes name to admin, creating the account with a random password if
/// it does not exist yet, and prints what it did.
fn make_admin(c: &rusqlite::Connection, name: &str) -> Result<(), String> {
    let pw = make_admin_pw(c, name)?;
    match pw {
        None => println!("{name} is now an admin (existing account, password unchanged)"),
        Some(pw) => println!("admin account created\n  name:     {name}\n  password: {pw}"),
    }
    Ok(())
}

/// Returns the new password when it created the account.
fn make_admin_pw(c: &rusqlite::Connection, name: &str) -> Result<Option<String>, String> {
    if !web::valid_name(name) {
        return Err(format!(
            "make-admin: invalid name {name:?}: {}",
            web::NAME_RULE
        ));
    }
    let pw = auth::rand_token()[..20].to_string();
    let created = db::make_admin(c, name, || auth::hash_password(&pw))
        .map_err(|e| format!("make-admin: {e}"))?;
    Ok(created.then_some(pw))
}

/// What ensure_superuser did.
#[derive(Debug, PartialEq)]
enum Superuser {
    NotSet,
    Created,
    /// An account with that name was there already and was left alone.
    Exists {
        admin: bool,
    },
}

/// Creates the admin account named in SUPERUSER with the password in
/// SUPERPASS (both set in .env), if no account has that name yet. An
/// existing account is left alone: the password is never reset from .env.
fn ensure_superuser(
    c: &rusqlite::Connection,
    name: Option<&str>,
    pw: Option<&str>,
) -> Result<Superuser, String> {
    let (name, pw) = match (name, pw) {
        (None, None) => return Ok(Superuser::NotSet),
        (Some(n), Some(p)) => (n, p),
        _ => return Err("superuser: set both SUPERUSER and SUPERPASS, or neither".into()),
    };
    if !web::valid_name(name) {
        return Err(format!(
            "superuser: invalid SUPERUSER {name:?}: {}",
            web::NAME_RULE
        ));
    }
    if !web::valid_password(pw) {
        return Err("superuser: SUPERPASS must be 10 to 72 bytes".into());
    }
    let r = db::admin_flag(c, name).and_then(|flag| match flag {
        Some(admin) => Ok(Superuser::Exists { admin }),
        None => {
            db::create_user(c, name, &auth::hash_password(pw), true).map(|_| Superuser::Created)
        }
    });
    r.map_err(|e| format!("superuser: {e}"))
}

fn serve_main(cfg: web::Config) -> ExitCode {
    let env = |k| std::env::var(k).ok().filter(|v| !v.is_empty());
    let (name, pw) = (env("SUPERUSER"), env("SUPERPASS"));
    let r = db::open(&cfg.db_path)
        .map_err(|e| format!("open database: {e}"))
        .and_then(|c| ensure_superuser(&c, name.as_deref(), pw.as_deref()));
    let name = name.unwrap_or_default();
    match r {
        Ok(Superuser::NotSet) => {}
        Ok(Superuser::Created) => eprintln!("superuser: admin account {name:?} created"),
        // Said out loud: otherwise a SUPERPASS that does not work is a mystery.
        Ok(Superuser::Exists { admin }) => eprintln!(
            "superuser: account {name:?} already exists, left unchanged (admin: {}); \
             SUPERPASS is not used",
            if admin { "yes" } else { "no" }
        ),
        Err(e) => {
            // Stop instead of starting without the admin the .env asks for.
            eprintln!("{e}");
            return ExitCode::FAILURE;
        }
    }
    let addr = cfg.addr.clone();
    let a = match web::App::new(&cfg.db_path.clone(), cfg) {
        Ok(a) => Arc::new(a),
        Err(e) => {
            eprintln!("open database: {e}");
            return ExitCode::FAILURE;
        }
    };
    let rt = tokio::runtime::Runtime::new().expect("tokio runtime");
    rt.block_on(async {
        let ln = match Listener::bind(&addr) {
            Ok(l) => l,
            Err(e) => {
                eprintln!("listen {addr}: {e}");
                return ExitCode::FAILURE;
            }
        };
        tokio::spawn(cleanup_loop(a.clone()));
        eprintln!("listening on {addr}");
        serve(ln, web::routes(a), shutdown_signal()).await;
        ExitCode::SUCCESS
    })
}

async fn cleanup_loop(a: Arc<web::App>) {
    let mut tick = tokio::time::interval(Duration::from_secs(3600));
    loop {
        tick.tick().await;
        if let Err(e) = a.db(|c| db::maintain(c, db::now())).await {
            eprintln!("maintenance: {}", e.0);
        }
    }
}

async fn shutdown_signal() {
    use tokio::signal::unix::{SignalKind, signal};
    let mut term = signal(SignalKind::terminate()).expect("SIGTERM handler");
    tokio::select! {
        _ = tokio::signal::ctrl_c() => {}
        _ = term.recv() => {}
    }
}

trait Io: AsyncRead + AsyncWrite + Unpin + Send + 'static {}
impl<T: AsyncRead + AsyncWrite + Unpin + Send + 'static> Io for T {}

/// "host:port", ":port" or "unix:/path/to.sock". A Unix socket lets the
/// forum container run with no network at all, reachable only by Tor.
enum Listener {
    Tcp(tokio::net::TcpListener),
    Unix(tokio::net::UnixListener),
}

impl Listener {
    fn bind(addr: &str) -> std::io::Result<Self> {
        if let Some(path) = addr.strip_prefix("unix:") {
            let _ = std::fs::remove_file(path); // stale socket from a previous run
            let ln = tokio::net::UnixListener::bind(path)?;
            // The Tor container runs as a different user and must be able to
            // connect; the socket sits in a volume shared only with it.
            use std::os::unix::fs::PermissionsExt;
            std::fs::set_permissions(path, std::fs::Permissions::from_mode(0o666))?;
            return Ok(Listener::Unix(ln));
        }
        let addr = if addr.starts_with(':') {
            format!("0.0.0.0{addr}")
        } else {
            addr.to_string()
        };
        let std_ln = std::net::TcpListener::bind(addr)?;
        std_ln.set_nonblocking(true)?;
        Ok(Listener::Tcp(tokio::net::TcpListener::from_std(std_ln)?))
    }

    async fn accept(&self) -> std::io::Result<Box<dyn Io>> {
        Ok(match self {
            Listener::Tcp(l) => Box::new(l.accept().await?.0),
            Listener::Unix(l) => Box::new(l.accept().await?.0),
        })
    }
}

/// Most connections served at once. Past it, new ones wait in the kernel's
/// accept queue: a flood slows the site down instead of exhausting memory
/// or file descriptors.
const MAX_CONNS: usize = 1024;

/// Serves HTTP/1.1 until shutdown resolves, then gives open requests up to
/// 10 seconds to finish.
async fn serve(ln: Listener, router: axum::Router, shutdown: impl Future<Output = ()>) {
    let trust_proxy = matches!(ln, Listener::Unix(_));
    let graceful = GracefulShutdown::new();
    let slots = Arc::new(tokio::sync::Semaphore::new(MAX_CONNS));
    let mut shutdown = std::pin::pin!(shutdown);
    loop {
        let next = async {
            let slot = slots.clone().acquire_owned().await;
            (slot, ln.accept().await)
        };
        tokio::select! {
            (slot, r) = next => match r {
                Ok(io) => {
                    let (router, watcher) = (router.clone(), graceful.watcher());
                    tokio::spawn(async move {
                        // Small buffer: past the PROXY line, reads go straight
                        // to the socket.
                        let mut io = tokio::io::BufReader::with_capacity(256, io);
                        // Only Tor can reach the Unix socket. On TCP anyone could
                        // send a PROXY line with a made-up circuit for each
                        // connection and slip past every rate limit.
                        let circuit = if trust_proxy {
                            let line = read_proxy_line(&mut io);
                            match tokio::time::timeout(Duration::from_secs(10), line).await {
                                Ok(Ok(c)) => c,
                                _ => return, // malformed or too slow: drop it
                            }
                        } else {
                            None
                        };
                        let svc = tower::ServiceExt::map_request(router, move |mut req: axum::extract::Request<hyper::body::Incoming>| {
                            req.extensions_mut().insert(auth::Circuit(circuit.clone()));
                            req
                        });
                        let conn = http1::Builder::new()
                            .timer(TokioTimer::new())
                            .header_read_timeout(Duration::from_secs(10))
                            .max_buf_size(16 << 10)
                            // The Date header's seconds-precise server clock lets an
                            // observer match clock skew against candidate servers.
                            .auto_date_header(false)
                            .serve_connection(TokioIo::new(io), TowerToHyperService::new(svc));
                        let _ = watcher.watch(conn).await;
                        drop(slot);
                    });
                }
                Err(e) => {
                    // Out of file descriptors and the like: wait, do not die.
                    eprintln!("accept: {e}");
                    tokio::time::sleep(Duration::from_millis(100)).await;
                }
            },
            _ = &mut shutdown => break,
        }
    }
    tokio::select! {
        _ = graceful.shutdown() => {}
        _ = tokio::time::sleep(Duration::from_secs(10)) => {}
    }
}

/// Reads the PROXY line Tor writes before each connection when
/// HiddenServiceExportCircuitID is on, such as
/// "PROXY TCP6 fc00:dead:beef:4dad::0:2a ::1 65535 42\r\n", and returns its
/// source address, which carries the circuit ID. A connection that does not
/// start with "PROXY " (the healthcheck) gives None. Read on the Unix socket
/// only, which nobody but Tor can reach.
async fn read_proxy_line(io: &mut (impl AsyncBufRead + Unpin)) -> std::io::Result<Option<String>> {
    if !io.fill_buf().await?.starts_with(b"PROXY ") {
        return Ok(None);
    }
    let bad = || std::io::Error::new(std::io::ErrorKind::InvalidData, "bad PROXY line");
    let mut line = Vec::new();
    io.take(107).read_until(b'\n', &mut line).await?; // the protocol's maximum
    let line = std::str::from_utf8(&line).map_err(|_| bad())?;
    let line = line.strip_suffix("\r\n").ok_or_else(bad)?;
    // "PROXY UNKNOWN" carries no address.
    Ok(line.split(' ').nth(2).map(str::to_string))
}

/// Asks the local server for /healthz; exit 0 when it answers 200.
fn healthcheck(addr: &str) -> ExitCode {
    fn ask(mut s: impl Read + Write) -> std::io::Result<bool> {
        s.write_all(b"GET /healthz HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n")?;
        let mut buf = [0u8; 64];
        let n = s.read(&mut buf)?;
        Ok(buf[..n].starts_with(b"HTTP/1.1 200 "))
    }
    let t = Some(Duration::from_secs(3));
    let ok = if let Some(path) = addr.strip_prefix("unix:") {
        std::os::unix::net::UnixStream::connect(path).and_then(|s| {
            s.set_read_timeout(t)?;
            s.set_write_timeout(t)?;
            ask(s)
        })
    } else {
        let host = if addr.starts_with(':') {
            format!("127.0.0.1{addr}")
        } else {
            addr.to_string()
        };
        std::net::TcpStream::connect(host).and_then(|s| {
            s.set_read_timeout(t)?;
            s.set_write_timeout(t)?;
            ask(s)
        })
    };
    if matches!(ok, Ok(true)) {
        ExitCode::SUCCESS
    } else {
        ExitCode::FAILURE
    }
}
