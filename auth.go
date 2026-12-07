package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const sessionTTL = 30 * 24 * time.Hour

type ctxKey int

const (
	userKey ctxKey = iota
	csrfKey
)

type User struct {
	ID      int64
	Name    string
	IsAdmin bool
}

func currentUser(r *http.Request) *User {
	u, _ := r.Context().Value(userKey).(*User)
	return u
}

func csrfToken(r *http.Request) string {
	t, _ := r.Context().Value(csrfKey).(string)
	return t
}

func randToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func hashToken(t string) []byte {
	h := sha256.Sum256([]byte(t))
	return h[:]
}

func (a *app) setCookie(w http.ResponseWriter, name, value string, maxAge int) {
	// #nosec G124 -- no Secure: the site is http-only .onion (Tor encrypts end to end) and
	// has no https twin; Tor Browser's first-party isolation already makes SameSite=Lax enough.
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

// withCSRF implements the double-submit cookie pattern for every POST,
// including anonymous forms (login, register). It also caps body size:
// 20000 characters of up to 4 UTF-8 bytes each, URL-encoded (x3), fit.
func (a *app) withCSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := ""
		if c, err := r.Cookie("csrf"); err == nil && len(c.Value) == 43 {
			tok = c.Value
		}
		if tok == "" {
			tok = randToken()
			a.setCookie(w, "csrf", tok, 0)
		}
		if r.Method == http.MethodPost {
			r.Body = http.MaxBytesReader(w, r.Body, 256<<10)
			if err := r.ParseForm(); err != nil {
				if _, tooBig := errors.AsType[*http.MaxBytesError](err); tooBig {
					http.Error(w, "mensagem grande demais", http.StatusRequestEntityTooLarge)
					return
				}
				http.Error(w, "requisição inválida", http.StatusBadRequest)
				return
			}
			if subtle.ConstantTimeCompare([]byte(r.PostForm.Get("csrf")), []byte(tok)) != 1 {
				http.Error(w, "token CSRF inválido — recarregue a página e tente de novo", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), csrfKey, tok)))
	})
}

func (a *app) withUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie("sid"); err == nil {
			var u User
			err := a.db.QueryRowContext(r.Context(), `
				SELECT u.id, u.name, u.is_admin FROM sessions s JOIN users u ON u.id = s.user_id
				WHERE s.token_hash = ? AND s.expires_at > ? AND u.banned = 0`,
				hashToken(c.Value), now()).Scan(&u.ID, &u.Name, &u.IsAdmin)
			if err == nil {
				r = r.WithContext(context.WithValue(r.Context(), userKey, &u))
			} else if !errors.Is(err, sql.ErrNoRows) {
				a.serverError(w, r, err)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (a *app) startSession(w http.ResponseWriter, r *http.Request, userID int64) error {
	tok := randToken()
	_, err := a.db.ExecContext(r.Context(), `INSERT INTO sessions (token_hash, user_id, expires_at) VALUES (?, ?, ?)`,
		hashToken(tok), userID, time.Now().Add(sessionTTL).Unix())
	if err != nil {
		return err
	}
	a.setCookie(w, "sid", tok, int(sessionTTL.Seconds()))
	return nil
}

// tryPasswordSlot limits how many bcrypt hashes run at once, so a flood of
// logins with random names cannot take every CPU and stall the whole site.
// Call releasePasswordSlot when it returns true.
func (a *app) tryPasswordSlot() bool {
	select {
	case a.pwSlots <- struct{}{}:
		return true
	default:
		return false
	}
}

func (a *app) releasePasswordSlot() { <-a.pwSlots }

func hashPassword(pw string) ([]byte, error) {
	return bcrypt.GenerateFromPassword([]byte(pw), 12)
}

// checkLogin verifies credentials in roughly constant time whether or not
// the user exists, so response timing does not reveal registered names.
func (a *app) checkLogin(ctx context.Context, name, pw string) (int64, error) {
	var (
		id     int64
		hash   []byte
		banned bool
	)
	err := a.db.QueryRowContext(ctx, `SELECT id, pass_hash, banned FROM users WHERE name = ?`, name).
		Scan(&id, &hash, &banned)
	if errors.Is(err, sql.ErrNoRows) {
		_ = bcrypt.CompareHashAndPassword(a.dummyHash, []byte(pw))
		return 0, nil
	} else if err != nil {
		return 0, err
	}
	if bcrypt.CompareHashAndPassword(hash, []byte(pw)) != nil || banned {
		return 0, nil
	}
	return id, nil
}

// limiter allows one event per key per interval. In-memory on purpose:
// behind Tor there are no client IPs, so limits are per account or global.
type limiter struct {
	mu    sync.Mutex
	every time.Duration
	last  map[string]time.Time
}

func newLimiter(every time.Duration) *limiter {
	return &limiter{every: every, last: map[string]time.Time{}}
}

func (l *limiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	t := time.Now()
	if len(l.last) > 10000 {
		for k, v := range l.last {
			if t.Sub(v) > l.every {
				delete(l.last, k)
			}
		}
	}
	if prev, ok := l.last[key]; ok && t.Sub(prev) < l.every {
		return false
	}
	l.last[key] = t
	return true
}

func (a *app) cleanupLoop(ctx context.Context) {
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	for {
		_, _ = a.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, now())
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
