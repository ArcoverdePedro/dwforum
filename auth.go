package main

// Sessions, CSRF protection, password hashing and rate limits.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const (
	sessionTTL = 30 * 24 * time.Hour
	// 20000 characters of up to 4 UTF-8 bytes each, URL-encoded (x3), fit.
	maxBody = 256 << 10
)

type ctxKey int

const (
	userKey ctxKey = iota
	csrfKey
	circuitKey
	connKey
	buildKey
)

func currentUser(r *http.Request) *User {
	u, _ := r.Context().Value(userKey).(*User)
	return u
}

// csrfToken is the request's CSRF token (the cookie's value); pages get it
// through maskToken.
func csrfToken(r *http.Request) string {
	t, _ := r.Context().Value(csrfKey).(string)
	return t
}

// circuit is the Tor circuit a request came in on, from the PROXY line Tor
// sends first (HiddenServiceExportCircuitID in torrc). A visitor keeps one
// circuit to the site for a while, so it stands in for the client IP that
// onion services do not have. "" without the line: the healthcheck, tests,
// plain TCP.
func circuit(r *http.Request) string {
	c, _ := r.Context().Value(circuitKey).(string)
	return c
}

// randToken returns 32 random bytes as 64 hex characters.
func randToken() string { return hex.EncodeToString(randBytes()) }

func randBytes() []byte {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails: it panics if the system source is broken
	return b
}

// maskToken is the CSRF token as it goes in a page: a fresh random pad, then
// the token XOR that pad. Every response carries a different string, so with
// gzip on, response sizes cannot leak the token (BREACH: guessing a secret
// from how well it compresses next to text an attacker posted).
func maskToken(tok string) string {
	t, _ := hex.DecodeString(tok)
	pad := randBytes()
	out := make([]byte, 64)
	copy(out, pad)
	subtle.XORBytes(out[32:], pad, t)
	return hex.EncodeToString(out)
}

// unmaskToken returns the token inside a masked form value, or "".
func unmaskToken(s string) string {
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 64 {
		return ""
	}
	subtle.XORBytes(b[32:], b[:32], b[32:])
	return hex.EncodeToString(b[32:])
}

// validToken: our own 64 lowercase hex characters. An uppercase one would
// never match its unmasked twin, which comes back lowercase.
func validToken(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == 32 && hex.EncodeToString(b) == s
}

func hashToken(t string) []byte {
	h := sha256.Sum256([]byte(t))
	return h[:]
}

// bcryptCost is lowered by the tests only.
var bcryptCost = 12

func hashPassword(pw string) ([]byte, error) {
	return bcrypt.GenerateFromPassword([]byte(pw), bcryptCost)
}

// verifyPassword counts a wrong or malformed hash as "no match". It accepts
// the $2b$ hashes earlier versions wrote as well as Go's own $2a$.
func verifyPassword(pw string, hash []byte) bool {
	return bcrypt.CompareHashAndPassword(hash, []byte(pw)) == nil
}

// setCookie: maxAge 0 makes a session cookie; below 0 deletes it.
func setCookie(w http.ResponseWriter, name, value string, maxAge int) {
	// #nosec G124 -- no Secure: the site is http-only .onion (Tor encrypts end to end) and
	// has no https twin; Tor Browser's first-party isolation makes SameSite=Lax enough.
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

func cookie(r *http.Request, name string) string {
	c, err := r.Cookie(name)
	if err != nil {
		return ""
	}
	return c.Value
}

// withCSRF is a double-submit cookie CSRF check for every POST, including
// anonymous forms (login, register). It also reads and caps the body and
// puts the parsed form in r.PostForm, first value per key.
func withCSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := cookie(r, "csrf")
		if !validToken(tok) {
			tok = randToken()
			setCookie(w, "csrf", tok, 0)
		}
		form := url.Values{}
		if r.Method == http.MethodPost {
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
			if err != nil {
				if _, tooBig := errors.AsType[*http.MaxBytesError](err); tooBig {
					http.Error(w, "message too large", http.StatusRequestEntityTooLarge)
				} else {
					http.Error(w, "bad request", http.StatusBadRequest)
				}
				return
			}
			if ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); ct == "application/x-www-form-urlencoded" {
				// Lenient like a browser: a bad escape drops that pair only.
				form, _ = url.ParseQuery(string(body))
			}
			if subtle.ConstantTimeCompare([]byte(unmaskToken(form.Get("csrf"))), []byte(tok)) != 1 {
				http.Error(w, "invalid CSRF token — reload the page and try again", http.StatusForbidden)
				return
			}
		}
		r.PostForm, r.Form, r.Body = form, form, http.NoBody
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), csrfKey, tok)))
	})
}

// withUser puts the logged-in user, if any, in the request context.
func (a *app) withUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if tok := cookie(r, "sid"); tok != "" {
			u, err := sessionUser(r.Context(), a.readers, hashToken(tok), now())
			if err != nil {
				a.serverError(w, r, err)
				return
			}
			if u != nil {
				r = r.WithContext(context.WithValue(r.Context(), userKey, u))
			}
		}
		next.ServeHTTP(w, r)
	})
}

// startSession creates a session and sets its cookie. It returns false if
// the password or the two-step login's secret is no longer the one given.
func (a *app) startSession(w http.ResponseWriter, r *http.Request, userID int64, passHash []byte, totp string) (bool, error) {
	tok := randToken()
	expires := time.Now().Add(sessionTTL).Unix()
	created, err := createSession(r.Context(), a.writer, hashToken(tok), userID, passHash, totp, expires)
	if created {
		setCookie(w, "sid", tok, int(sessionTTL.Seconds()))
	}
	return created, err
}

// errBusy: no bcrypt slot freed up in time.
var errBusy = errors.New("bcrypt slots busy")

// bcrypt runs f once one of the few bcrypt slots is free, so a flood of
// logins with random names cannot take every CPU and stall the whole site.
// It gives up with errBusy after 5 seconds: waiting a little, instead of at
// once, lets real logins through between a flood's requests.
func (a *app) bcrypt(ctx context.Context, f func()) error {
	t := time.NewTimer(5 * time.Second)
	defer t.Stop()
	select {
	case a.pwSlots <- struct{}{}:
	case <-t.C:
		return errBusy
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-a.pwSlots }()
	f()
	return nil
}

// limiter is a rate limit per key: up to burst events at once, then one more
// per every (GCRA, a token bucket that stores one instant per key). With
// burst 1 it is a plain "once per interval". In memory on purpose: behind Tor
// there are no client IPs, so limits are per circuit, per account or global.
type limiter struct {
	mu    sync.Mutex
	every time.Duration
	burst int
	// When each key's bucket is full again.
	fullAt map[string]time.Time
}

func newLimiter(every time.Duration, burst int) *limiter {
	return &limiter{every: every, burst: max(burst, 1), fullAt: map[string]time.Time{}}
}

// reset forgets key, so its bucket is full again.
func (l *limiter) reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.fullAt, key)
}

func (l *limiter) allow(key string) bool {
	_, ok := l.take(key)
	return ok
}

// take takes one event for key, or returns how long until the next is
// allowed. The mutex makes check and record one step, so parallel calls
// cannot slip by.
func (l *limiter) take(key string) (wait time.Duration, ok bool) { return l.takeN(key, 1) }

// takeN takes n events at once; more than burst never fit.
func (l *limiter) takeN(key string, n int) (wait time.Duration, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	t := time.Now()
	if len(l.fullAt) > 10000 {
		for k, v := range l.fullAt {
			if !v.After(t) { // full buckets need no entry
				delete(l.fullAt, k)
			}
		}
	}
	full := t
	if v, ok := l.fullAt[key]; ok && v.After(t) {
		full = v
	}
	slack := l.every * time.Duration(l.burst-n)
	if full.After(t.Add(slack)) {
		return full.Sub(t) - slack, false
	}
	l.fullAt[key] = full.Add(l.every * time.Duration(n))
	return 0, true
}
