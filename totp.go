package main

// Two-step login for admins: a code from an app besides the password
// (TOTP, RFC 6238). Optional, and off until the admin turns it on.

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" // #nosec G505 -- what RFC 6238 and every app use; HMAC does not need collision resistance
	"crypto/subtle"
	"database/sql"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// totpPeriod is how many seconds each code lasts.
const totpPeriod = 30

var totpBase32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// newTOTPSecret returns 20 random bytes as 32 base32 characters.
func newTOTPSecret() string {
	b := make([]byte, 20)
	_, _ = rand.Read(b) // never fails: see randBytes
	return totpBase32.EncodeToString(b)
}

func validTOTPSecret(s string) bool {
	b, err := totpBase32.DecodeString(s)
	return err == nil && len(b) == 20 && totpBase32.EncodeToString(b) == s
}

// totpCode is the code of a step, the number of periods since 1970.
func totpCode(secret string, step int64) string {
	key, _ := totpBase32.DecodeString(secret) // checked when it was saved
	mac := hmac.New(sha1.New, key)
	_ = binary.Write(mac, binary.BigEndian, step)
	sum := mac.Sum(nil)
	n := binary.BigEndian.Uint32(sum[sum[len(sum)-1]&15:]) & 0x7fffffff
	return fmt.Sprintf("%06d", n%1000000)
}

// totpStep finds the step code belongs to: the current one, or one on each
// side for clocks a little off.
func totpStep(secret, code string, now int64) (step int64, ok bool) {
	code = strings.ReplaceAll(code, " ", "") // apps show "123 456"
	for s := now/totpPeriod - 1; s <= now/totpPeriod+1; s++ {
		if subtle.ConstantTimeCompare([]byte(totpCode(secret, s)), []byte(code)) == 1 {
			step, ok = s, true
		}
	}
	return step, ok
}

// useCode checks a code against the account's secret and spends it: neither
// it nor an earlier one works again, even in two logins at the same moment.
// Only for a request that has shown the right password. Past the limit every
// code is wrong, without another word: that would tell the password is right.
func (a *app) useCode(ctx context.Context, c *credentials, code string) (bool, error) {
	if !a.totpLim.allow(strconv.FormatInt(c.id, 10)) {
		return false, nil
	}
	step, ok := totpStep(c.totp, code, now())
	if !ok {
		return false, nil
	}
	res, err := a.writer.ExecContext(ctx, `UPDATE users SET totp_last = ? WHERE id = ? AND totp_secret = ? AND totp_last < ?`,
		step, c.id, c.totp, step)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// turnOnTOTP saves the secret, with the code of step already spent, and ends
// the account's sessions other than keep. It returns false if the password
// changed or two-step login was turned on in the meantime.
func turnOnTOTP(ctx context.Context, db *sql.DB, c *credentials, secret string, step int64, keep []byte) (on bool, err error) {
	err = inTx(ctx, db, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE users SET totp_secret = ?, totp_last = ?
			WHERE id = ? AND totp_secret = '' AND CAST(pass_hash AS BLOB) = ?`, secret, step, c.id, c.hash)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
		on = true
		_, err = tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ? AND token_hash != ?`, c.id, keep)
		return err
	})
	return on, err
}

// showTOTP shows the form to turn two-step login on with secret, or the one
// to turn it off if secret is "".
func (a *app) showTOTP(w http.ResponseWriter, r *http.Request, status int, secret, msg string) {
	v := view{TOTPSecret: secret, Message: msg}
	if secret != "" {
		esc := func(s string) string { return strings.ReplaceAll(url.QueryEscape(s), "+", "%20") }
		v.TOTPURI = fmt.Sprintf("otpauth://totp/%s:%s?secret=%s&issuer=%s",
			esc(a.cfg.title), esc(currentUser(r).Name), secret, esc(a.cfg.title))
	}
	a.render(w, r, status, "totp", v)
}

func (a *app) totpForm(w http.ResponseWriter, r *http.Request) {
	c, err := loginRow(r.Context(), a.readers, currentUser(r).Name)
	switch {
	case err != nil:
		a.serverError(w, r, err)
	case c == nil:
		a.notFound(w, r) // renamed just now
	case c.totp != "":
		a.showTOTP(w, r, http.StatusOK, "", "")
	default:
		a.showTOTP(w, r, http.StatusOK, newTOTPSecret(), "")
	}
}

const badCode = "Wrong password or code. Each code works only once: wait for the next one."

// totpOn gets the secret back from the form: nothing is saved until a code
// proves that the app has it.
func (a *app) totpOn(w http.ResponseWriter, r *http.Request) {
	secret := r.PostForm.Get("secret")
	if !validTOTPSecret(secret) {
		a.fail(w, r, http.StatusBadRequest, "Open the page again: the form is not complete.")
		return
	}
	// The same secret again: it is already in the app.
	bad := func() { a.showTOTP(w, r, http.StatusForbidden, secret, badCode) }
	c := a.passwordAgain(w, r, bad)
	if c == nil {
		return
	}
	already := func() { a.fail(w, r, http.StatusConflict, "Two-step login is already on.") }
	if c.totp != "" {
		already()
		return
	}
	step, ok := totpStep(secret, r.PostForm.Get("code"), now())
	if !ok {
		bad()
		return
	}
	on, err := turnOnTOTP(r.Context(), a.writer, c, secret, step, hashToken(cookie(r, "sid")))
	switch {
	case err != nil:
		a.serverError(w, r, err)
	case !on:
		already()
	default:
		a.loginNameLim.reset(strings.ToLower(currentUser(r).Name))
		a.done(w, r, "Two-step login is on. This account's other sessions were logged out.")
	}
}

func (a *app) totpOffForm(w http.ResponseWriter, r *http.Request) {
	bad := func() { a.showTOTP(w, r, http.StatusForbidden, "", badCode) }
	c := a.passwordAgain(w, r, bad)
	if c == nil {
		return
	}
	if c.totp == "" {
		a.fail(w, r, http.StatusConflict, "Two-step login is already off.")
		return
	}
	ok, err := a.useCode(r.Context(), c, r.PostForm.Get("code"))
	if err == nil && ok {
		_, err = a.writer.ExecContext(r.Context(), `UPDATE users SET totp_secret = '', totp_last = 0 WHERE id = ? AND totp_secret = ?`, c.id, c.totp)
	}
	switch {
	case err != nil:
		a.serverError(w, r, err)
	case !ok:
		bad()
	default:
		a.loginNameLim.reset(strings.ToLower(currentUser(r).Name))
		a.totpLim.reset(strconv.FormatInt(c.id, 10))
		a.done(w, r, "Two-step login is off.")
	}
}

// totpOff is the way back in for an admin who lost the app.
func totpOff(ctx context.Context, a *app, name string) error {
	res, err := a.writer.ExecContext(ctx, `UPDATE users SET totp_secret = '', totp_last = 0 WHERE name = ? AND totp_secret != ''`, name)
	if err != nil {
		return fmt.Errorf("totp-off: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("totp-off: %w", err)
	} else if n == 0 {
		return fmt.Errorf("totp-off: no account named %q with two-step login on", name)
	}
	fmt.Printf("two-step login of %s is off: the password alone logs in\n", name)
	return nil
}
