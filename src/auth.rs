//! Sessions, CSRF protection, password hashing and rate limits.

use std::collections::HashMap;
use std::sync::{Arc, Mutex, PoisonError};
use std::time::{Duration, Instant};

use axum::body::{Body, to_bytes};
use axum::extract::{Request, State};
use axum::http::{HeaderMap, HeaderValue, Method, StatusCode, header};
use axum::middleware::Next;
use axum::response::{IntoResponse, Response};
use sha2::{Digest, Sha256};
use subtle::ConstantTimeEq;

use crate::db;
use crate::web::App;

pub const SESSION_TTL: Duration = Duration::from_secs(30 * 24 * 3600);
/// 20000 characters of up to 4 UTF-8 bytes each, URL-encoded (x3), fit.
pub const MAX_BODY: usize = 256 << 10;

/// 32 random bytes as 64 hex characters.
pub fn rand_token() -> String {
    let mut b = [0u8; 32];
    getrandom::fill(&mut b).expect("system random source");
    b.iter().map(|x| format!("{x:02x}")).collect()
}

pub fn hash_token(t: &str) -> Vec<u8> {
    Sha256::digest(t.as_bytes()).to_vec()
}

pub fn hash_password(pw: &str) -> String {
    bcrypt::hash(pw, 12).expect("bcrypt with a valid cost")
}

/// A wrong or malformed hash both count as "no match".
pub fn verify_password(pw: &str, hash: &str) -> bool {
    bcrypt::verify(pw, hash).unwrap_or(false)
}

pub fn cookie(h: &HeaderMap, name: &str) -> Option<String> {
    h.get_all(header::COOKIE)
        .iter()
        .filter_map(|v| v.to_str().ok())
        .flat_map(|v| v.split(';'))
        .filter_map(|kv| kv.trim().split_once('='))
        .find(|(k, _)| *k == name)
        .map(|(_, v)| v.to_string())
}

/// A Set-Cookie value. max_age 0 makes a session cookie; below 0 deletes it.
/// No Secure: the site is http-only .onion (Tor encrypts end to end) and has
/// no https twin; Tor Browser's first-party isolation makes SameSite=Lax enough.
pub fn set_cookie(name: &str, value: &str, max_age: i64) -> HeaderValue {
    let age = match max_age {
        0 => String::new(),
        n => format!("; Max-Age={}", n.max(0)),
    };
    HeaderValue::from_str(&format!(
        "{name}={value}; Path=/{age}; HttpOnly; SameSite=Lax"
    ))
    .expect("cookie values are hex")
}

pub fn add_cookie(mut res: Response, cookie: HeaderValue) -> Response {
    res.headers_mut().append(header::SET_COOKIE, cookie);
    res
}

/// The Tor circuit a request came in on, from the PROXY line Tor sends
/// first (HiddenServiceExportCircuitID in torrc). A visitor keeps one
/// circuit to the site for a while, so it stands in for the client IP that
/// onion services do not have. None without the line: the healthcheck,
/// tests, plain TCP.
#[derive(Clone)]
pub struct Circuit(pub Option<String>);

/// The CSRF token of this request, for forms.
#[derive(Clone)]
pub struct Csrf(pub String);

/// The urlencoded body of a POST, first value per key.
#[derive(Clone, Default)]
pub struct PostForm(HashMap<String, String>);

impl PostForm {
    pub fn get(&self, k: &str) -> &str {
        self.0.get(k).map_or("", String::as_str)
    }
}

/// Double-submit cookie CSRF check for every POST, including anonymous forms
/// (login, register). It also reads and caps the body, so handlers get the
/// parsed form as a PostForm extension.
pub async fn with_csrf(req: Request, next: Next) -> Response {
    let old = cookie(req.headers(), "csrf").filter(|v| v.len() == 64);
    let tok = old.clone().unwrap_or_else(rand_token);
    let (mut parts, body) = req.into_parts();
    let mut form = PostForm::default();
    if parts.method == Method::POST {
        let bytes = match to_bytes(body, MAX_BODY).await {
            Ok(b) => b,
            Err(e) => {
                return if e.into_inner().is::<http_body_util::LengthLimitError>() {
                    (StatusCode::PAYLOAD_TOO_LARGE, "mensagem grande demais").into_response()
                } else {
                    (StatusCode::BAD_REQUEST, "requisição inválida").into_response()
                };
            }
        };
        let urlencoded = parts
            .headers
            .get(header::CONTENT_TYPE)
            .and_then(|v| v.to_str().ok())
            .is_some_and(|v| v.starts_with("application/x-www-form-urlencoded"));
        if urlencoded {
            for (k, v) in form_urlencoded::parse(&bytes) {
                form.0
                    .entry(k.into_owned())
                    .or_insert_with(|| v.into_owned());
            }
        }
        if !bool::from(form.get("csrf").as_bytes().ct_eq(tok.as_bytes())) {
            return (
                StatusCode::FORBIDDEN,
                "token CSRF inválido — recarregue a página e tente de novo",
            )
                .into_response();
        }
    }
    parts.extensions.insert(Csrf(tok.clone()));
    parts.extensions.insert(form);
    let res = next.run(Request::from_parts(parts, Body::empty())).await;
    if old.is_none() {
        return add_cookie(res, set_cookie("csrf", &tok, 0));
    }
    res
}

/// Puts the logged-in user, if any, in the request as a db::User extension.
pub async fn with_user(State(a): State<Arc<App>>, mut req: Request, next: Next) -> Response {
    if let Some(tok) = cookie(req.headers(), "sid") {
        let h = hash_token(&tok);
        match a.read(move |c| db::session_user(c, &h, db::now())).await {
            Ok(Some(u)) => {
                req.extensions_mut().insert(u);
            }
            Ok(None) => {}
            Err(e) => return e.into_response(),
        }
    }
    next.run(req).await
}

/// Creates a session and returns the Set-Cookie value for it.
pub async fn start_session(a: &Arc<App>, user_id: i64) -> Result<HeaderValue, crate::web::AppErr> {
    let tok = rand_token();
    let h = hash_token(&tok);
    let expires = db::now() + SESSION_TTL.as_secs() as i64;
    a.db(move |c| db::create_session(c, &h, user_id, expires))
        .await?;
    Ok(set_cookie("sid", &tok, SESSION_TTL.as_secs() as i64))
}

/// Rate limit per key: up to `burst` events at once, then one more per
/// `every` (GCRA, a token bucket that stores one instant per key). With
/// burst 1 it is a plain "once per interval". In memory on purpose: behind
/// Tor there are no client IPs, so limits are per account or global.
pub struct Limiter {
    every: Duration,
    burst: u32,
    /// When each key's bucket is full again.
    pub(crate) full_at: Mutex<HashMap<String, Instant>>,
}

impl Limiter {
    pub fn new(every: Duration) -> Self {
        Self::with_burst(every, 1)
    }

    pub fn with_burst(every: Duration, burst: u32) -> Self {
        Self {
            every,
            burst: burst.max(1),
            full_at: Mutex::new(HashMap::new()),
        }
    }

    /// Forgets key, so its bucket is full again.
    pub fn reset(&self, key: &str) {
        let mut full_at = self.full_at.lock().unwrap_or_else(PoisonError::into_inner);
        full_at.remove(key);
    }

    pub fn allow(&self, key: &str) -> bool {
        self.take(key).is_ok()
    }

    /// Takes one event for key, or returns how long until the next is allowed.
    /// The mutex makes check and record one step, so parallel calls cannot
    /// slip by.
    pub fn take(&self, key: &str) -> Result<(), Duration> {
        let mut full_at = self.full_at.lock().unwrap_or_else(PoisonError::into_inner);
        let now = Instant::now();
        if full_at.len() > 10_000 {
            full_at.retain(|_, t| *t > now); // full buckets need no entry
        }
        let full = full_at
            .get(key)
            .copied()
            .filter(|t| *t > now)
            .unwrap_or(now);
        let slack = self.every * (self.burst - 1);
        if full > now + slack {
            return Err(full - now - slack);
        }
        full_at.insert(key.to_string(), full + self.every);
        Ok(())
    }
}
