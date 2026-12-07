// Command forum is a small, JavaScript-free discussion forum designed to run
// as a Tor onion service with no external requests and minimal upkeep.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type config struct {
	addr         string
	dbPath       string
	title        string
	regOpen      bool
	postCooldown time.Duration
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func loadConfig() config {
	cooldown, err := strconv.Atoi(env("FORUM_POST_COOLDOWN", "20"))
	if err != nil || cooldown < 0 {
		cooldown = 20
	}
	return config{
		addr:         env("FORUM_ADDR", ":8080"),
		dbPath:       env("FORUM_DB", "/data/forum.db"),
		title:        env("FORUM_TITLE", "Fórum"),
		regOpen:      env("FORUM_REGISTRATION_OPEN", "true") == "true",
		postCooldown: time.Duration(cooldown) * time.Second,
	}
}

func main() {
	healthcheck := flag.Bool("healthcheck", false, "check that the local server answers and exit")
	adminName := flag.String("make-admin", "", "make this user an admin (creating the account if needed) and exit")
	backup := flag.String("backup", "", "write a consistent copy of the database to this path and exit")
	flag.Parse()
	cfg := loadConfig()

	if *healthcheck {
		os.Exit(runHealthcheck(cfg.addr))
	}

	db, err := openDB(cfg.dbPath)
	if err != nil {
		log.Fatalf("open database: %v", err)
	}
	defer db.Close()

	if *backup != "" {
		if err := backupDB(db, *backup); err != nil {
			log.Fatalf("backup: %v", err)
		}
		fmt.Printf("backup written to %s\n", *backup)
		return
	}

	if *adminName != "" {
		pw, err := makeAdmin(db, *adminName)
		if err != nil {
			log.Fatalf("make-admin: %v", err)
		}
		if pw == "" {
			fmt.Printf("%s is now an admin (existing account, password unchanged)\n", *adminName)
		} else {
			fmt.Printf("admin account created\n  name:     %s\n  password: %s\n", *adminName, pw)
		}
		return
	}

	a, err := newApp(db, cfg)
	if err != nil {
		log.Fatal(err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go a.cleanupLoop(ctx)

	srv := &http.Server{
		Addr:              cfg.addr,
		Handler:           a.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    16 << 10,
		// Behind Tor every peer is the local Tor daemon; never log addresses.
		ErrorLog: log.New(os.Stderr, "", 0),
	}
	// Serve returns as soon as Shutdown starts; main waits on done so
	// in-flight requests finish before the database is closed.
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	ln, err := listen(cfg.addr)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("listening on %s", cfg.addr)
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	<-done
}

// makeAdmin promotes name to admin. If the account does not exist it creates
// it with a random password and returns that password; otherwise it returns "".
func makeAdmin(db *sql.DB, name string) (string, error) {
	if !nameRe.MatchString(name) {
		return "", fmt.Errorf("invalid name %q: use 3 to 24 of A-Z a-z 0-9 _ -", name)
	}
	res, err := db.Exec(`UPDATE users SET is_admin = 1, banned = 0 WHERE name = ?`, name)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return "", nil
	}
	pw := randToken()[:20]
	hash, err := hashPassword(pw)
	if err != nil {
		return "", err
	}
	_, err = db.Exec(`INSERT INTO users (name, pass_hash, is_admin, created_at) VALUES (?, ?, 1, ?)`, name, hash, now())
	return pw, err
}

// backupDB writes a consistent copy of the database to path. It writes to a
// temporary file first, so a failed run never leaves a half-written backup.
func backupDB(db *sql.DB, path string) error {
	tmp := path + ".tmp"
	_ = os.Remove(tmp)
	if _, err := db.Exec(`VACUUM INTO ?`, tmp); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// listen accepts "host:port" or "unix:/path/to.sock". A Unix socket lets the
// forum container run with no network at all, reachable only by Tor.
func listen(addr string) (net.Listener, error) {
	path, ok := strings.CutPrefix(addr, "unix:")
	if !ok {
		return net.Listen("tcp", addr)
	}
	_ = os.Remove(path) // stale socket from a previous run
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	// The Tor container runs as a different user and must be able to connect.
	return ln, os.Chmod(path, 0o666) // #nosec G302 -- socket sits in a volume shared only with the Tor container (other uid)
}

func runHealthcheck(addr string) int {
	tr := &http.Transport{}
	host := addr
	if path, ok := strings.CutPrefix(addr, "unix:"); ok {
		host = "localhost"
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		}
	} else if strings.HasPrefix(addr, ":") {
		host = "127.0.0.1" + addr
	}
	c := http.Client{Timeout: 3 * time.Second, Transport: tr}
	resp, err := c.Get("http://" + host + "/healthz")
	if err != nil {
		return 1
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}
