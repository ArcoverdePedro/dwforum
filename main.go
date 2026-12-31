// Command forum is a small, JavaScript-free discussion forum designed to run
// as a Tor onion service with no external requests and minimal upkeep.
package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

const usage = "usage: forum [-healthcheck | -make-admin NAME | -rename OLD NEW | -totp-off NAME | -backup PATH]"

func main() {
	log.SetFlags(0)
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	cfg, err := loadConfig()
	if err != nil {
		log.Printf("settings: %v", err)
		return 1
	}
	// -flag and --flag both work.
	flag := ""
	if len(args) > 0 {
		flag = strings.TrimLeft(args[0], "-")
	}
	switch {
	case len(args) == 0:
		return serveMain(cfg)
	case flag == "healthcheck" && len(args) == 1:
		return healthcheck(cfg.addr)
	case flag == "make-admin" && len(args) == 2:
		return withDB(cfg, func(ctx context.Context, a *app) error { return makeAdmin(ctx, a, args[1]) })
	case flag == "rename" && len(args) == 3:
		return withDB(cfg, func(ctx context.Context, a *app) error { return rename(ctx, a, args[1], args[2]) })
	case flag == "totp-off" && len(args) == 2:
		return withDB(cfg, func(ctx context.Context, a *app) error { return totpOff(ctx, a, args[1]) })
	case flag == "backup" && len(args) == 2:
		return withDB(cfg, func(ctx context.Context, a *app) error {
			if err := backupDB(ctx, a.writer, args[1]); err != nil {
				return fmt.Errorf("backup: %w", err)
			}
			fmt.Printf("backup written to %s\n", args[1])
			return nil
		})
	}
	fmt.Fprintln(os.Stderr, usage)
	return 2
}

func withDB(cfg config, f func(context.Context, *app) error) int {
	a, err := newApp(cfg)
	if err != nil {
		log.Printf("open database: %v", err)
		return 1
	}
	defer a.close()
	if err := f(context.Background(), a); err != nil {
		log.Print(err)
		return 1
	}
	return 0
}

// makeAdmin promotes name to admin, creating the account with a random
// password if it does not exist yet, and prints what it did.
func makeAdmin(ctx context.Context, a *app, name string) error {
	pw, err := makeAdminPW(ctx, a, name)
	if err != nil {
		return err
	}
	if pw == "" {
		fmt.Printf("%s is now an admin (existing account, password unchanged)\n", name)
	} else {
		fmt.Printf("admin account created\n  name:     %s\n  password: %s\n", name, pw)
	}
	return nil
}

// makeAdminPW returns the new password when it created the account.
func makeAdminPW(ctx context.Context, a *app, name string) (string, error) {
	if !validName(name) {
		return "", fmt.Errorf("make-admin: invalid name %q: %s", name, nameRule)
	}
	pw := randToken()[:20]
	created, err := makeAdminDB(ctx, a.writer, name, func() ([]byte, error) { return hashPassword(pw) })
	if err != nil {
		return "", fmt.Errorf("make-admin: %w", err)
	}
	if !created {
		return "", nil
	}
	return pw, nil
}

// rename gives an account another name, everywhere it shows.
func rename(ctx context.Context, a *app, from, to string) error {
	if !validName(to) {
		return fmt.Errorf("rename: invalid name %q: %s", to, nameRule)
	}
	res, err := a.writer.ExecContext(ctx, `UPDATE users SET name = ? WHERE name = ?`, to, from)
	if isUniqueViolation(err) {
		return fmt.Errorf("rename: %q is already taken", to)
	}
	if err != nil {
		return fmt.Errorf("rename: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("rename: %w", err)
	} else if n == 0 {
		return fmt.Errorf("rename: no account named %q", from)
	}
	fmt.Printf("%s is now %s\n", from, to)
	return nil
}

// superuser is what ensureSuperuser did.
type superuser int

const (
	suNotSet superuser = iota
	suCreated
	// An account with that name was there already and was left alone.
	suExistsAdmin
	suExistsMember
)

// examplePasswords are the ones README.md shows.
var examplePasswords = []string{"change-me-now", "change-this-password"}

// ensureSuperuser creates the admin account named in SUPERUSER with the
// password in SUPERPASS (both set in .env), if no account has that name yet.
// An existing account is left alone: the password is never reset from .env.
func ensureSuperuser(ctx context.Context, a *app, name, pw string) (superuser, error) {
	switch {
	case name == "" && pw == "":
		return suNotSet, nil
	case name == "" || pw == "":
		return 0, errors.New("superuser: set both SUPERUSER and SUPERPASS, or neither")
	case !validName(name):
		return 0, fmt.Errorf("superuser: invalid SUPERUSER %q: %s", name, nameRule)
	case !validPassword(pw):
		return 0, errors.New("superuser: SUPERPASS must be 10 to 72 bytes")
	}
	admin, found, err := adminFlag(ctx, a.writer, name)
	if err != nil {
		return 0, fmt.Errorf("superuser: %w", err)
	}
	if found {
		if admin {
			return suExistsAdmin, nil
		}
		return suExistsMember, nil
	}
	// Only for a new account: a forum already running keeps starting.
	if slices.Contains(examplePasswords, pw) {
		return 0, errors.New("superuser: SUPERPASS is still the example from the README, which everybody knows: change it")
	}
	hash, err := hashPassword(pw)
	if err == nil {
		_, err = createUser(ctx, a.writer, name, hash, true)
	}
	if err != nil {
		return 0, fmt.Errorf("superuser: %w", err)
	}
	return suCreated, nil
}

// signupWarning is said at the start when anybody can create accounts in
// bulk; "" when not. Only a warning: forums already running like this must
// keep starting after an update.
func signupWarning(cfg config) string {
	if !cfg.regOpen || cfg.regCode != "" {
		return ""
	}
	return "warning: sign-ups are open to anybody: accounts made in bulk can fill the database. Set FORUM_REGISTRATION_CODE, or FORUM_REGISTRATION_OPEN=false"
}

func serveMain(cfg config) int {
	a, err := newApp(cfg)
	if err != nil {
		log.Printf("open database: %v", err)
		return 1
	}
	defer a.close()
	name := os.Getenv("SUPERUSER")
	su, err := ensureSuperuser(context.Background(), a, name, os.Getenv("SUPERPASS"))
	switch {
	case err != nil:
		// Stop instead of starting without the admin the .env asks for.
		log.Print(err)
		return 1
	case su == suCreated:
		log.Printf("superuser: admin account %q created", name) // #nosec G706 -- %q escapes newlines
	case su == suExistsAdmin || su == suExistsMember:
		// Said out loud: otherwise a SUPERPASS that does not work is a mystery.
		yes := map[bool]string{true: "yes", false: "no"}[su == suExistsAdmin]
		log.Printf("superuser: account %q already exists, left unchanged (admin: %s); SUPERPASS is not used", name, yes) // #nosec G706 -- %q escapes newlines
	}

	ln, trustProxy, err := listen(cfg.addr)
	if err != nil {
		log.Printf("listen %s: %v", cfg.addr, err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go a.cleanupLoop(ctx)
	if w := signupWarning(cfg); w != "" {
		log.Print(w)
	}
	log.Printf("listening on %s", cfg.addr)
	if err := serve(ctx, ln, trustProxy, a.routes(), maxConns); err != nil {
		log.Print(err)
		return 1
	}
	return 0
}

func (a *app) cleanupLoop(ctx context.Context) {
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if err := maintain(ctx, a.writer, now()); err != nil && ctx.Err() == nil {
			log.Printf("maintenance: %v", err)
		}
	}
}

// listen accepts "host:port", ":port" or "unix:/path/to.sock". A Unix socket
// lets the forum container run with no network at all, reachable only by
// Tor, which is why trustProxy is true for it only.
func listen(addr string) (ln net.Listener, trustProxy bool, err error) {
	path, ok := strings.CutPrefix(addr, "unix:")
	if !ok {
		ln, err = net.Listen("tcp", addr)
		return ln, false, err
	}
	_ = os.Remove(path) // stale socket from a previous run
	if ln, err = net.Listen("unix", path); err != nil {
		return nil, false, err
	}
	// The Tor container runs as a different user and must be able to connect.
	if err := os.Chmod(path, 0o666); err != nil { // #nosec G302 -- socket sits in a volume shared only with the Tor container (other uid)
		_ = ln.Close()
		return nil, false, err
	}
	return ln, true, nil
}

// maxConns is the most connections served at once. Past it, an idle
// keep-alive connection is closed to make room; if none is idle, new ones
// wait (one accepted, the rest in the kernel's accept queue). A flood slows the site down instead of
// exhausting memory or file descriptors, and connections left idle on
// purpose cannot lock visitors out.
const maxConns = 1024

// serve serves HTTP/1.1 until ctx is done, then gives open requests up to 10
// seconds to finish. It serves at most limit connections at once.
func serve(ctx context.Context, ln net.Listener, trustProxy bool, h http.Handler, limit int) error {
	lim := newLimitListener(ln, limit)
	ln = lim
	if trustProxy {
		// Only Tor can reach the Unix socket. On TCP anyone could send a
		// PROXY line with a made-up circuit for each connection and slip
		// past every rate limit.
		ln = proxyListener{ln}
	}
	srv := &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		// The whole request, body included. The biggest post (~120 KB
		// encoded) arrives in seconds even on a slow circuit; a short limit
		// keeps a body sent one byte at a time from holding a slot long.
		ReadTimeout:  20 * time.Second,
		WriteTimeout: 70 * time.Second,
		// Long, because over Tor a new connection costs several slow round
		// trips; lim closes idle connections early when it needs the room.
		IdleTimeout:    120 * time.Second,
		MaxHeaderBytes: 16 << 10,
		// Behind Tor every peer is the local Tor daemon; never log addresses.
		ErrorLog:  log.New(os.Stderr, "", 0),
		ConnState: lim.track,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			if pc, ok := c.(*proxyConn); ok {
				return context.WithValue(ctx, connKey, pc)
			}
			return ctx
		},
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	err := srv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		<-done // in-flight requests finish before the database is closed
		return nil
	}
	return err
}

// limitListener holds a slot per open connection and knows which ones are
// idle between requests.
type limitListener struct {
	net.Listener
	slots chan struct{}
	// Gets a token whenever a connection turns idle.
	idleNow   chan struct{}
	closed    chan struct{}
	closeOnce sync.Once
	mu        sync.Mutex
	idle      map[net.Conn]bool
}

func newLimitListener(ln net.Listener, limit int) *limitListener {
	return &limitListener{
		Listener: ln,
		slots:    make(chan struct{}, limit),
		idleNow:  make(chan struct{}, 1),
		closed:   make(chan struct{}),
		idle:     map[net.Conn]bool{},
	}
}

// Accept takes the next connection, then a slot for it. With every slot
// taken it closes an idle connection to make room, or waits until one
// turns idle or closes.
func (l *limitListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	for {
		select {
		case l.slots <- struct{}{}:
			return &limitConn{Conn: c, release: func() { <-l.slots }}, nil
		default:
		}
		if l.closeIdle() {
			continue // its Close gave the slot back
		}
		select {
		case l.slots <- struct{}{}:
			return &limitConn{Conn: c, release: func() { <-l.slots }}, nil
		case <-l.idleNow:
		case <-l.closed:
			_ = c.Close()
			return nil, net.ErrClosed
		}
	}
}

func (l *limitListener) Close() error {
	l.closeOnce.Do(func() { close(l.closed) })
	return l.Listener.Close()
}

// closeIdle closes one idle connection, which frees its slot, and reports
// whether there was one. A browser reopens a closed keep-alive connection
// by itself.
func (l *limitListener) closeIdle() bool {
	l.mu.Lock()
	var victim net.Conn
	for c := range l.idle {
		victim = c
		delete(l.idle, c)
		break
	}
	l.mu.Unlock()
	if victim == nil {
		return false
	}
	_ = victim.Close()
	return true
}

// track is the server's ConnState hook.
func (l *limitListener) track(c net.Conn, s http.ConnState) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if s != http.StateIdle {
		delete(l.idle, c)
		return
	}
	l.idle[c] = true
	select {
	case l.idleNow <- struct{}{}:
	default:
	}
}

type limitConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *limitConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)
	return err
}

type proxyListener struct{ net.Listener }

func (l proxyListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	// Small buffer: past the PROXY line, reads go straight to the socket.
	return &proxyConn{Conn: c, r: bufio.NewReaderSize(c, 256)}, nil
}

// proxyConn reads the PROXY line, if any, on its first Read: in the
// connection's own goroutine and under the server's header timeout, so a
// slow client never holds up the accept loop.
type proxyConn struct {
	net.Conn
	r    *bufio.Reader
	once sync.Once
	circ string
	err  error
}

func (c *proxyConn) init() {
	c.once.Do(func() { c.circ, c.err = readProxyLine(c.r) })
}

func (c *proxyConn) Read(p []byte) (int, error) {
	c.init()
	if c.err != nil {
		// Malformed: drop it. io.EOF makes the server close the connection
		// without answering.
		_ = c.Close()
		return 0, io.EOF
	}
	return c.r.Read(p)
}

// circuit is the circuit from the PROXY line; the request has been read by
// the time a handler asks, so the line has too.
func (c *proxyConn) circuit() string {
	c.init()
	return c.circ
}

// readProxyLine reads the PROXY line Tor writes before each connection when
// HiddenServiceExportCircuitID is on, such as
// "PROXY TCP6 fc00:dead:beef:4dad::0:2a ::1 65535 42\r\n", and returns its
// source address, which carries the circuit ID. A connection that does not
// start with "PROXY " (the healthcheck) gives "". Read on the Unix socket
// only, which nobody but Tor can reach.
func readProxyLine(r *bufio.Reader) (string, error) {
	head, err := r.Peek(6)
	if !bytes.Equal(head, []byte("PROXY ")) {
		if len(head) > 0 {
			err = nil // not a PROXY line: plain HTTP
		}
		return "", err
	}
	var line []byte
	for len(line) < 107 { // the protocol's maximum
		b, err := r.ReadByte()
		if err != nil {
			return "", err
		}
		line = append(line, b)
		if b == '\n' {
			break
		}
	}
	s, ok := strings.CutSuffix(string(line), "\r\n")
	if !ok {
		return "", errors.New("bad PROXY line")
	}
	// "PROXY UNKNOWN" carries no address.
	if f := strings.Split(s, " "); len(f) > 2 {
		return f[2], nil
	}
	return "", nil
}

// healthcheck asks the local server for /healthz: 0 when it answers 200.
func healthcheck(addr string) int {
	network, host := "tcp", addr
	if path, ok := strings.CutPrefix(addr, "unix:"); ok {
		network, host = "unix", path
	} else if strings.HasPrefix(addr, ":") {
		host = "127.0.0.1" + addr
	}
	c, err := net.DialTimeout(network, host, 3*time.Second)
	if err != nil {
		return 1
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.WriteString(c, "GET /healthz HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n"); err != nil {
		return 1
	}
	buf := make([]byte, 64)
	n, _ := io.ReadAtLeast(c, buf, len("HTTP/1.1 200 "))
	if !bytes.HasPrefix(buf[:n], []byte("HTTP/1.1 200 ")) {
		return 1
	}
	return 0
}
