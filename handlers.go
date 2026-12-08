package main

import (
	"bytes"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

//go:embed templates/*.html static/*
var assets embed.FS

var (
	nameRe = regexp.MustCompile(`^[A-Za-z0-9_-]{3,24}$`)
	slugRe = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)
)

type app struct {
	db        *sql.DB
	cfg       config
	pages     map[string]*template.Template
	dummyHash []byte
	regLimit  *limiter
	loginLim  *limiter
	postLim   *limiter
	pwSlots   chan struct{}
}

func newApp(db *sql.DB, cfg config) (*app, error) {
	funcs := template.FuncMap{
		"date": func(ts int64) string { return time.Unix(ts, 0).UTC().Format("2006-01-02 15:04 UTC") },
		"seq": func(n int) []int {
			out := make([]int, n)
			for i := range out {
				out[i] = i + 1
			}
			return out
		},
	}
	pages := map[string]*template.Template{}
	names, err := fs.Glob(assets, "templates/*.html")
	if err != nil {
		return nil, err
	}
	for _, n := range names {
		if n == "templates/layout.html" {
			continue
		}
		t, err := template.New("layout.html").Funcs(funcs).ParseFS(assets, "templates/layout.html", n)
		if err != nil {
			return nil, err
		}
		pages[strings.TrimSuffix(strings.TrimPrefix(n, "templates/"), ".html")] = t
	}
	dummy, err := hashPassword("dummy-password-for-timing")
	if err != nil {
		return nil, err
	}
	return &app{
		db:        db,
		cfg:       cfg,
		pages:     pages,
		dummyHash: dummy,
		regLimit:  newLimiter(10 * time.Second),
		loginLim:  newLimiter(2 * time.Second),
		postLim:   newLimiter(cfg.postCooldown),
		pwSlots:   make(chan struct{}, 2),
	}, nil
}

func (a *app) routes() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(assets, "static")
	// Only files, no directory listing, and the app's own 404 page: Go's
	// default pages and listing would tell visitors what the server runs.
	mux.HandleFunc("GET /static/{file}", func(w http.ResponseWriter, r *http.Request) {
		b, err := fs.ReadFile(static, r.PathValue("file"))
		if err != nil {
			a.notFound(w, r)
			return
		}
		http.ServeContent(w, r, r.PathValue("file"), time.Time{}, bytes.NewReader(b))
	})
	mux.HandleFunc("/", a.notFound)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok")) })

	mux.HandleFunc("GET /{$}", a.index)
	mux.HandleFunc("GET /b/{slug}", a.board)
	mux.HandleFunc("POST /b/{slug}", a.requireUser(a.newThread))
	mux.HandleFunc("GET /t/{id}", a.thread)
	mux.HandleFunc("POST /t/{id}", a.requireUser(a.reply))

	mux.HandleFunc("GET /register", a.registerForm)
	mux.HandleFunc("POST /register", a.register)
	mux.HandleFunc("GET /login", a.loginForm)
	mux.HandleFunc("POST /login", a.login)
	mux.HandleFunc("POST /logout", a.logout)

	mux.HandleFunc("GET /admin", a.requireAdmin(a.adminPage))
	mux.HandleFunc("POST /admin/boards", a.requireAdmin(a.adminCreateBoard))
	mux.HandleFunc("POST /admin/boards/{id}/delete", a.requireAdmin(a.adminDeleteBoard))
	mux.HandleFunc("POST /admin/posts/{id}/delete", a.requireAdmin(a.adminDeletePost))
	mux.HandleFunc("POST /admin/threads/{id}/lock", a.requireAdmin(a.adminToggleLock))
	mux.HandleFunc("POST /admin/ban", a.requireAdmin(a.adminBan))
	mux.HandleFunc("POST /admin/users/{id}/unban", a.requireAdmin(a.adminUnban))
	mux.HandleFunc("POST /admin/users/{id}/password", a.requireAdmin(a.adminResetPassword))
	mux.HandleFunc("POST /admin/users/{id}/delete", a.requireAdmin(a.adminDeleteUser))

	return securityHeaders(a.withCSRF(a.withUser(mux)))
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		// No JavaScript at all, no third-party resources, no framing.
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; img-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Permissions-Policy", "interest-cohort=(), camera=(), microphone=(), geolocation=()")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		// Go adds a Date header by default. Its seconds-precise server clock
		// lets an observer match clock skew against candidate servers.
		h["Date"] = nil
		if !strings.HasPrefix(r.URL.Path, "/static/") {
			h.Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

func (a *app) requireUser(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if currentUser(r) == nil {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		h(w, r)
	}
}

func (a *app) requireAdmin(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if u := currentUser(r); u == nil || !u.IsAdmin {
			a.fail(w, r, http.StatusNotFound, "Página não encontrada.")
			return
		}
		h(w, r)
	}
}

// ---- rendering ----

func (a *app) render(w http.ResponseWriter, r *http.Request, status int, page string, data map[string]any) {
	if data == nil {
		data = map[string]any{}
	}
	data["Site"] = a.cfg.title
	data["User"] = currentUser(r)
	data["CSRF"] = csrfToken(r)
	data["RegOpen"] = a.cfg.regOpen
	var buf bytes.Buffer
	if err := a.pages[page].Execute(&buf, data); err != nil {
		a.serverError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = buf.WriteTo(w) // client went away; nothing left to do
}

func (a *app) fail(w http.ResponseWriter, r *http.Request, status int, msg string) {
	a.render(w, r, status, "error", map[string]any{"Status": status, "Message": msg})
}

func (a *app) notFound(w http.ResponseWriter, r *http.Request) {
	a.fail(w, r, http.StatusNotFound, "Página não encontrada.")
}

func (a *app) serverError(w http.ResponseWriter, r *http.Request, err error) {
	log.Printf("error: %s %q: %v", r.Method, r.URL.Path, err) // #nosec G706 -- %q escapes newlines, so a path cannot forge log lines
	http.Error(w, "erro interno", http.StatusInternalServerError)
}

func pageParam(r *http.Request) int {
	p, err := strconv.Atoi(r.URL.Query().Get("p"))
	if err != nil || p < 1 {
		return 1
	}
	return p
}

func pageCount(total int) int {
	if total <= 0 {
		return 1
	}
	return (total + perPage - 1) / perPage
}

func idParam(r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return id, err == nil && id > 0
}

func cleanText(s string, minLen, maxLen int) (string, bool) {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
	n := utf8.RuneCountInString(s)
	return s, utf8.ValidString(s) && n >= minLen && n <= maxLen
}

// ---- public pages ----

func (a *app) index(w http.ResponseWriter, r *http.Request) {
	boards, err := a.listBoards(r.Context())
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	a.render(w, r, http.StatusOK, "index", map[string]any{"Boards": boards})
}

func (a *app) board(w http.ResponseWriter, r *http.Request) {
	b, err := a.boardBySlug(r.Context(), r.PathValue("slug"))
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	if b == nil {
		a.fail(w, r, http.StatusNotFound, "Seção não encontrada.")
		return
	}
	page := pageParam(r)
	threads, total, err := a.listThreads(r.Context(), b.ID, page)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	a.render(w, r, http.StatusOK, "board", map[string]any{
		"Board": b, "Threads": threads, "Page": page, "Pages": pageCount(total), "Base": "/b/" + b.Slug,
	})
}

func (a *app) thread(w http.ResponseWriter, r *http.Request) {
	id, ok := idParam(r)
	if !ok {
		a.fail(w, r, http.StatusNotFound, "Tópico não encontrado.")
		return
	}
	t, err := a.threadByID(r.Context(), id)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	if t == nil {
		a.fail(w, r, http.StatusNotFound, "Tópico não encontrado.")
		return
	}
	b, err := a.boardByID(r.Context(), t.BoardID)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	total, err := a.countPosts(r.Context(), id)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	page := pageParam(r)
	posts, err := a.listPosts(r.Context(), id, page)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	a.render(w, r, http.StatusOK, "thread", map[string]any{
		"Board": b, "Thread": t, "Posts": posts, "Page": page, "Pages": pageCount(total), "Base": fmt.Sprintf("/t/%d", id),
	})
}

// ---- posting ----

// checkCooldown enforces the minimum time between posts. The limiter's
// mutex makes check and record one step, so parallel posts cannot slip by.
// shortcut: in memory, so the wait resets when the app restarts.
func (a *app) checkCooldown(w http.ResponseWriter, r *http.Request, u *User) bool {
	if u.IsAdmin || a.postLim.allow(strconv.FormatInt(u.ID, 10)) {
		return true
	}
	a.fail(w, r, http.StatusTooManyRequests, fmt.Sprintf("Aguarde %d segundos entre um post e outro.", int(a.cfg.postCooldown.Seconds())))
	return false
}

func (a *app) newThread(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	b, err := a.boardBySlug(r.Context(), r.PathValue("slug"))
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	if b == nil {
		a.fail(w, r, http.StatusNotFound, "Seção não encontrada.")
		return
	}
	title, ok1 := cleanText(r.PostForm.Get("title"), 3, 120)
	body, ok2 := cleanText(r.PostForm.Get("body"), 1, 20000)
	if !ok1 || !ok2 {
		a.fail(w, r, http.StatusBadRequest, "Título deve ter de 3 a 120 caracteres e a mensagem de 1 a 20000.")
		return
	}
	if !a.checkCooldown(w, r, u) {
		return
	}
	id, err := a.createThread(r.Context(), b.ID, u.ID, title, body)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/t/%d", id), http.StatusSeeOther)
}

func (a *app) reply(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	id, ok := idParam(r)
	if !ok {
		a.fail(w, r, http.StatusNotFound, "Tópico não encontrado.")
		return
	}
	t, err := a.threadByID(r.Context(), id)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	if t == nil {
		a.fail(w, r, http.StatusNotFound, "Tópico não encontrado.")
		return
	}
	if t.Locked && !u.IsAdmin {
		a.fail(w, r, http.StatusForbidden, "Este tópico está trancado.")
		return
	}
	body, ok := cleanText(r.PostForm.Get("body"), 1, 20000)
	if !ok {
		a.fail(w, r, http.StatusBadRequest, "A mensagem deve ter de 1 a 20000 caracteres.")
		return
	}
	if !a.checkCooldown(w, r, u) {
		return
	}
	postID, err := a.createPost(r.Context(), id, u.ID, body)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	total, err := a.countPosts(r.Context(), id)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/t/%d?p=%d#p%d", id, pageCount(total), postID), http.StatusSeeOther)
}

// ---- accounts ----

func (a *app) registerForm(w http.ResponseWriter, r *http.Request) {
	if !a.cfg.regOpen {
		a.fail(w, r, http.StatusForbidden, "Cadastros estão fechados.")
		return
	}
	a.render(w, r, http.StatusOK, "register", nil)
}

func (a *app) register(w http.ResponseWriter, r *http.Request) {
	if !a.cfg.regOpen {
		a.fail(w, r, http.StatusForbidden, "Cadastros estão fechados.")
		return
	}
	name := strings.TrimSpace(r.PostForm.Get("name"))
	pw := r.PostForm.Get("password")
	if !nameRe.MatchString(name) {
		a.fail(w, r, http.StatusBadRequest, "Nome deve ter de 3 a 24 caracteres: letras, números, _ ou -.")
		return
	}
	if len(pw) < 10 || len(pw) > 72 {
		a.fail(w, r, http.StatusBadRequest, "Senha deve ter de 10 a 72 bytes.")
		return
	}
	if pw != r.PostForm.Get("password2") {
		a.fail(w, r, http.StatusBadRequest, "As senhas não conferem.")
		return
	}
	if !a.regLimit.allow("global") {
		a.fail(w, r, http.StatusTooManyRequests, "Muitos cadastros agora. Tente de novo em alguns segundos.")
		return
	}
	if !a.tryPasswordSlot() {
		a.fail(w, r, http.StatusTooManyRequests, "Servidor ocupado. Tente de novo em alguns segundos.")
		return
	}
	hash, err := hashPassword(pw)
	a.releasePasswordSlot()
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	res, err := a.db.ExecContext(r.Context(), `INSERT INTO users (name, pass_hash, created_at) VALUES (?, ?, ?)`, name, hash, now())
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			a.fail(w, r, http.StatusConflict, "Esse nome já está em uso.")
			return
		}
		a.serverError(w, r, err)
		return
	}
	id, _ := res.LastInsertId()
	if err := a.startSession(w, r, id); err != nil {
		a.serverError(w, r, err)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (a *app) loginForm(w http.ResponseWriter, r *http.Request) {
	a.render(w, r, http.StatusOK, "login", nil)
}

func (a *app) login(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.PostForm.Get("name"))
	pw := r.PostForm.Get("password")
	// No account can have any other name; checking first also keeps the
	// limiter's keys short, so huge random names cannot fill memory.
	if !nameRe.MatchString(name) {
		a.fail(w, r, http.StatusUnauthorized, "Nome ou senha incorretos.")
		return
	}
	if !a.loginLim.allow(strings.ToLower(name)) {
		a.fail(w, r, http.StatusTooManyRequests, "Muitas tentativas. Aguarde alguns segundos.")
		return
	}
	if len(pw) > 72 {
		a.fail(w, r, http.StatusUnauthorized, "Nome ou senha incorretos.")
		return
	}
	if !a.tryPasswordSlot() {
		a.fail(w, r, http.StatusTooManyRequests, "Servidor ocupado. Tente de novo em alguns segundos.")
		return
	}
	id, err := a.checkLogin(r.Context(), name, pw)
	a.releasePasswordSlot()
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	if id == 0 {
		a.fail(w, r, http.StatusUnauthorized, "Nome ou senha incorretos.")
		return
	}
	if err := a.startSession(w, r, id); err != nil {
		a.serverError(w, r, err)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (a *app) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie("sid"); err == nil {
		if _, err := a.db.ExecContext(r.Context(), `DELETE FROM sessions WHERE token_hash = ?`, hashToken(c.Value)); err != nil {
			a.serverError(w, r, err)
			return
		}
	}
	a.setCookie(w, "sid", "", -1)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// ---- moderation ----

func (a *app) adminPage(w http.ResponseWriter, r *http.Request) {
	boards, err := a.listBoards(r.Context())
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	page := pageParam(r)
	users, total, err := a.listUsers(r.Context(), page)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	a.render(w, r, http.StatusOK, "admin", map[string]any{
		"Boards": boards, "Users": users, "Page": page, "Pages": pageCount(total), "Base": "/admin",
	})
}

func (a *app) adminCreateBoard(w http.ResponseWriter, r *http.Request) {
	slug := strings.TrimSpace(r.PostForm.Get("slug"))
	name, ok1 := cleanText(r.PostForm.Get("name"), 1, 60)
	desc, ok2 := cleanText(r.PostForm.Get("description"), 0, 200)
	if !slugRe.MatchString(slug) || !ok1 || !ok2 {
		a.fail(w, r, http.StatusBadRequest, "Slug: a-z, 0-9 e -, até 32. Nome até 60. Descrição até 200.")
		return
	}
	if _, err := a.db.ExecContext(r.Context(), `INSERT INTO boards (slug, name, description) VALUES (?, ?, ?)`, slug, name, desc); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			a.fail(w, r, http.StatusConflict, "Já existe uma seção com esse slug.")
			return
		}
		a.serverError(w, r, err)
		return
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (a *app) adminDeleteBoard(w http.ResponseWriter, r *http.Request) {
	id, ok := idParam(r)
	if !ok || r.PostForm.Get("confirm") != "yes" {
		a.fail(w, r, http.StatusBadRequest, "Marque a confirmação para apagar a seção.")
		return
	}
	if _, err := a.db.ExecContext(r.Context(), `DELETE FROM boards WHERE id = ?`, id); err != nil {
		a.serverError(w, r, err)
		return
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (a *app) adminDeletePost(w http.ResponseWriter, r *http.Request) {
	id, ok := idParam(r)
	if !ok {
		a.fail(w, r, http.StatusNotFound, "Post não encontrado.")
		return
	}
	threadID, gone, err := a.deletePost(r.Context(), id)
	if errors.Is(err, sql.ErrNoRows) {
		a.fail(w, r, http.StatusNotFound, "Post não encontrado.")
		return
	} else if err != nil {
		a.serverError(w, r, err)
		return
	}
	if gone {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/t/%d", threadID), http.StatusSeeOther)
}

func (a *app) adminToggleLock(w http.ResponseWriter, r *http.Request) {
	id, ok := idParam(r)
	if !ok {
		a.fail(w, r, http.StatusNotFound, "Tópico não encontrado.")
		return
	}
	if _, err := a.db.ExecContext(r.Context(), `UPDATE threads SET locked = 1 - locked WHERE id = ?`, id); err != nil {
		a.serverError(w, r, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/t/%d", id), http.StatusSeeOther)
}

func (a *app) adminBan(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.PostForm.Get("name"))
	found, err := a.banUser(r.Context(), name, r.PostForm.Get("purge") == "yes")
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	if !found {
		a.fail(w, r, http.StatusNotFound, "Usuário não encontrado (ou é admin).")
		return
	}
	a.render(w, r, http.StatusOK, "error", map[string]any{"Status": "OK", "Message": "Usuário " + name + " banido."})
}

func (a *app) adminUnban(w http.ResponseWriter, r *http.Request) {
	id, ok := idParam(r)
	if !ok {
		a.notFound(w, r)
		return
	}
	if err := a.unbanUser(r.Context(), id); err != nil {
		a.serverError(w, r, err)
		return
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

// adminResetPassword gives the user a new random password, shown once to
// the admin, who passes it on. There is no e-mail to recover accounts.
func (a *app) adminResetPassword(w http.ResponseWriter, r *http.Request) {
	id, ok := idParam(r)
	if !ok {
		a.notFound(w, r)
		return
	}
	pw := randToken()[:20]
	if !a.tryPasswordSlot() {
		a.fail(w, r, http.StatusTooManyRequests, "Servidor ocupado. Tente de novo em alguns segundos.")
		return
	}
	hash, err := hashPassword(pw)
	a.releasePasswordSlot()
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	name, err := a.setPassword(r.Context(), id, hash)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	if name == "" {
		a.fail(w, r, http.StatusNotFound, "Usuário não encontrado (ou é admin).")
		return
	}
	a.render(w, r, http.StatusOK, "error", map[string]any{"Status": "OK",
		"Message": "Nova senha de " + name + ": " + pw + " (anote agora: ela não aparece de novo)"})
}

func (a *app) adminDeleteUser(w http.ResponseWriter, r *http.Request) {
	id, ok := idParam(r)
	if !ok || r.PostForm.Get("confirm") != "yes" {
		a.fail(w, r, http.StatusBadRequest, "Marque a confirmação para apagar a conta.")
		return
	}
	found, err := a.deleteUser(r.Context(), id)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	if !found {
		a.fail(w, r, http.StatusNotFound, "Usuário não encontrado (ou é admin).")
		return
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}
