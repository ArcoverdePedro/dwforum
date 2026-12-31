package main

import (
	"context"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The vectors of RFC 6238 (SHA-1), cut to 6 digits.
func TestTOTPVectors(t *testing.T) {
	secret := totpBase32.EncodeToString([]byte("12345678901234567890")) // the RFC's own
	for ts, want := range map[int64]string{59: "287082", 1111111109: "081804", 1111111111: "050471", 20000000000: "353130"} {
		if got := totpCode(secret, ts/totpPeriod); got != want {
			t.Errorf("T=%d: got %q, want %q", ts, got, want)
		}
		for off, ok := range map[int64]bool{-60: false, -30: true, 0: true, 30: true, 60: false} {
			if ts+off < 0 {
				continue
			}
			step, got := totpStep(secret, want, ts+off)
			if got != ok || (ok && step != ts/totpPeriod) {
				t.Errorf("T=%d checked %d s off: step %d, %v", ts, off, step, got)
			}
		}
	}
	for _, code := range []string{"", "28708", "0287082", "28708x"} {
		if _, ok := totpStep(secret, code, 59); ok {
			t.Errorf("accepted %q", code)
		}
	}
	if _, ok := totpStep(secret, " 287 082 ", 59); !ok {
		t.Error("refused a code with spaces, as apps show it")
	}
}

func TestTOTPSecretsAreRandom(t *testing.T) {
	a, b := newTOTPSecret(), newTOTPSecret()
	if a == b || !validTOTPSecret(a) || len(a) != 32 {
		t.Errorf("%q, %q", a, b)
	}
	for _, s := range []string{"", "GEZDGNBV", strings.ToLower(a), a + "=", a[:31] + "1"} {
		if validTOTPSecret(s) {
			t.Errorf("valid: %q", s)
		}
	}
}

// code is an unused code of the account's, n steps from now.
func (ta *testApp) code(name string, n int64) string {
	ta.t.Helper()
	var secret string
	if err := ta.a.writer.QueryRow(`SELECT totp_secret FROM users WHERE name = ?`, name).Scan(&secret); err != nil || secret == "" {
		ta.t.Fatalf("no secret for %s (%v)", name, err)
	}
	return totpCode(secret, now()/totpPeriod+n)
}

// adminTOTP is an admin with two-step login on, through the page.
func (ta *testApp) adminTOTP(name string) *client {
	ta.t.Helper()
	c := ta.admin(name)
	_, body := c.get("/account/totp")
	m := regexp.MustCompile(`name="secret" value="([A-Z2-7]{32})"`).FindStringSubmatch(body)
	if m == nil {
		ta.t.Fatalf("no secret on the page: %s", body)
	}
	has(ta.t, body, "otpauth://totp/", "address for the app")
	code, body := c.post("/account/totp", "secret", m[1], "current", goodPW, "code", totpCode(m[1], now()/totpPeriod))
	if code != http.StatusOK {
		ta.t.Fatalf("turn on: %d %s", code, body)
	}
	return c
}

func (c *client) loginCode(name, pw, code string) (int, string) {
	return c.post("/login", "name", name, "password", pw, "code", code)
}

func TestTOTPLogin(t *testing.T) {
	ta := newTestApp(t, noLimits)
	used := now() / totpPeriod
	ta.adminTOTP("boss")
	var last int64
	if err := ta.a.writer.QueryRow(`SELECT totp_last FROM users`).Scan(&last); err != nil || last < used {
		t.Errorf("the code that turned it on can be used again: %d (%v)", last, err)
	}
	c := ta.client()
	good := ta.code("boss", 1)
	bad := "000000"
	if bad == good {
		bad = "111111"
	}
	_, wrongPW := c.loginCode("boss", "wrong password!", good)
	has(t, wrongPW, "Wrong name, password or code.", "message")
	for what, try := range map[string][3]string{
		"no code":      {"boss", goodPW, ""},
		"wrong code":   {"boss", goodPW, bad},
		"no account":   {"nobody", goodPW, good},
		"invalid name": {"x", goodPW, good},
	} {
		code, body := c.loginCode(try[0], try[1], try[2])
		wantCode(t, code, http.StatusUnauthorized, what)
		if body != wrongPW {
			t.Errorf("%s: not the same answer as a wrong password:\n%s", what, body)
		}
	}
	code, body := c.loginCode("boss", goodPW, good)
	wantCode(t, code, http.StatusOK, "right code")
	has(t, body, "/admin", "logged in")
	code, body = ta.client().loginCode("boss", goodPW, good)
	if code != http.StatusUnauthorized || body != wrongPW {
		t.Errorf("code used again: %d", code)
	}
}

func TestTOTPCodeWorksOnceInParallel(t *testing.T) {
	ta := newTestApp(t, noLimits)
	ta.adminTOTP("boss")
	good := ta.code("boss", 1)
	var (
		in atomic.Int32
		wg sync.WaitGroup
	)
	for range 5 { // as many as the limit on codes lets through at once
		c := ta.client()
		c.csrf()
		wg.Go(func() {
			if code, _ := c.loginCode("boss", goodPW, good); code == http.StatusOK {
				in.Add(1)
			}
		})
	}
	wg.Wait()
	if in.Load() != 1 {
		t.Errorf("%d logins with one code, want 1", in.Load())
	}
}

// Past the limit even the right code fails, with the same answer: a 429 would
// tell that the password is right. Wrong passwords do not use the limit up.
func TestTOTPLimit(t *testing.T) {
	ta := newTestApp(t, noLimits)
	ta.adminTOTP("boss")
	ta.a.totpLim = newLimiter(time.Hour, 5)
	c := ta.client()
	good := ta.code("boss", 1)
	var wrongPW string
	for range 10 {
		_, wrongPW = c.loginCode("boss", "wrong password!", good)
	}
	for range 5 {
		c.loginCode("boss", goodPW, "x")
	}
	code, body := c.loginCode("boss", goodPW, good)
	wantCode(t, code, http.StatusUnauthorized, "past the limit")
	if body != wrongPW {
		t.Errorf("past the limit: another answer:\n%s", body)
	}
	ta.a.totpLim = newLimiter(time.Hour, 5)
	code, _ = c.loginCode("boss", goodPW, good)
	wantCode(t, code, http.StatusOK, "with the limit clear: the refused code was not spent")
}

// A right password alone must not clear the count of wrong ones.
func TestTOTPKeepsPasswordCount(t *testing.T) {
	ta := newTestApp(t, noLimits)
	ta.adminTOTP("boss")
	ta.a.loginNameLim = newLimiter(time.Hour, 3)
	c := ta.client()
	for range 3 {
		code, _ := c.loginCode("boss", goodPW, "x")
		wantCode(t, code, http.StatusUnauthorized, "wrong code")
	}
	code, _ := c.loginCode("boss", goodPW, ta.code("boss", 1))
	wantCode(t, code, http.StatusTooManyRequests, "fourth try")
}

func TestTOTPOnAndOff(t *testing.T) {
	ta := newTestApp(t, noLimits)
	c := ta.admin("boss")
	elsewhere := ta.client()
	elsewhere.login("boss", goodPW)
	secret := newTOTPSecret()
	good := totpCode(secret, now()/totpPeriod)
	for what, f := range map[string][3]string{
		"wrong password": {secret, "wrong password!", good},
		"wrong code":     {secret, goodPW, "x"},
	} {
		code, body := c.post("/account/totp", "secret", f[0], "current", f[1], "code", f[2])
		wantCode(t, code, http.StatusForbidden, what)
		has(t, body, `value="`+secret+`"`, what+": the same secret again, already in the app")
	}
	code, _ := c.post("/account/totp", "secret", "GEZDGNBV", "current", goodPW, "code", totpCode("GEZDGNBV", now()/totpPeriod))
	wantCode(t, code, http.StatusBadRequest, "weak secret")
	if n := ta.count(`SELECT COUNT(*) FROM users WHERE totp_secret != ''`); n != 0 {
		t.Fatal("turned on by a refused form")
	}
	code, _ = c.post("/account/totp", "secret", secret, "current", goodPW, "code", good)
	wantCode(t, code, http.StatusOK, "turn on")
	has(t, ta.text(c, "/"), "/admin", "still logged in here")
	hasNot(t, ta.text(elsewhere, "/"), "/admin", "logged out elsewhere")
	hasNot(t, ta.text(c, "/account/totp"), secret, "the secret is shown only once")
	code, _ = c.post("/account/totp", "secret", newTOTPSecret(), "current", goodPW, "code", "x")
	wantCode(t, code, http.StatusConflict, "turn on again")

	next := ta.code("boss", 1)
	for what, f := range map[string][2]string{
		"wrong password": {"wrong password!", next}, "wrong code": {goodPW, "x"}, "used code": {goodPW, good},
	} {
		code, _ := c.post("/account/totp/off", "current", f[0], "code", f[1])
		wantCode(t, code, http.StatusForbidden, "turn off with "+what)
	}
	code, _ = c.post("/account/totp/off", "current", goodPW, "code", next)
	wantCode(t, code, http.StatusOK, "turn off")
	code, _ = ta.client().login("boss", goodPW)
	wantCode(t, code, http.StatusOK, "login without a code")
}

func TestTOTPForAdminsOnly(t *testing.T) {
	ta := newTestApp(t, noLimits)
	c := ta.member("anna")
	hasNot(t, ta.text(c, "/account"), "/account/totp", "link for members")
	code, _ := c.get("/account/totp")
	wantCode(t, code, http.StatusNotFound, "page for members")
	code, _ = c.post("/account/totp", "secret", newTOTPSecret())
	wantCode(t, code, http.StatusNotFound, "form for members")
	has(t, ta.text(ta.admin("boss"), "/account"), "/account/totp", "link for admins")
	// The field is there for everybody and means nothing without a secret.
	has(t, ta.text(ta.client(), "/login"), `name="code"`, "field")
	code, _ = ta.client().loginCode("anna", goodPW, "123456")
	wantCode(t, code, http.StatusOK, "member who fills it in")
}

// A login checked before two-step login was turned on must not end after it.
func TestTOTPTurnedOnDuringLogin(t *testing.T) {
	ta := newTestApp(t, noLimits)
	ta.adminTOTP("boss")
	ctx := context.Background()
	row, err := loginRow(ctx, ta.a.readers, "boss")
	if err != nil {
		t.Fatal(err)
	}
	for secret, want := range map[string]bool{"": false, row.totp: true} {
		ok, err := createSession(ctx, ta.a.writer, hashToken(randToken()), row.id, row.hash, secret, now()+60)
		if err != nil || ok != want {
			t.Errorf("secret %q: session %v (%v), want %v", secret, ok, err, want)
		}
	}
}

func TestTOTPOffCommand(t *testing.T) {
	ta := newTestApp(t, noLimits)
	ta.adminTOTP("boss")
	ta.member("anna")
	ctx := context.Background()
	for _, name := range []string{"nobody", "anna"} {
		if err := totpOff(ctx, ta.a, name); err == nil {
			t.Errorf("no error for %s, who does not have it on", name)
		}
	}
	if err := totpOff(ctx, ta.a, "Boss"); err != nil {
		t.Fatal(err)
	}
	code, _ := ta.client().login("boss", goodPW)
	wantCode(t, code, http.StatusOK, "login without a code")
	if !strings.Contains(usage, "-totp-off NAME") {
		t.Error("not in the usage text")
	}
}

func TestTOTPColumnsAdded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "forum.db")
	v1(t, path)
	db, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var secret string
	var last int64
	if err := db.QueryRow(`SELECT totp_secret, totp_last FROM users WHERE name = 'oldtimer'`).Scan(&secret, &last); err != nil || secret != "" || last != 0 {
		t.Errorf("%q, %d (%v)", secret, last, err)
	}
}
