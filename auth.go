package main

import (
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	realm         = "unifi-usb"
	nonceLifetime = time.Hour
	maxClockSkew  = 5 * time.Minute
)

// Auth checks the one configured account, as Digest (HTTP and RTSP) or as an
// ONVIF WS-UsernameToken.
type Auth struct {
	user, pass string
	secret     []byte
}

func NewAuth(user, pass string) *Auth {
	a := &Auth{user: user, pass: pass, secret: make([]byte, 32)}
	rand.Read(a.secret)
	return a
}

func equal(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

func md5hex(s string) string { h := md5.Sum([]byte(s)); return hex.EncodeToString(h[:]) }

// nonce signs its creation time, so no state has to be kept.
func (a *Auth) nonce(t time.Time) string {
	ts := strconv.FormatInt(t.Unix(), 16)
	m := hmac.New(sha256.New, a.secret)
	m.Write([]byte(ts))
	return ts + "-" + hex.EncodeToString(m.Sum(nil)[:16])
}

func (a *Auth) nonceValid(n string) bool {
	ts, _, _ := strings.Cut(n, "-")
	sec, err := strconv.ParseInt(ts, 16, 64)
	if err != nil {
		return false
	}
	t := time.Unix(sec, 0)
	return equal(n, a.nonce(t)) && time.Since(t) < nonceLifetime
}

// Challenge is the WWW-Authenticate value. RTSP clients expect no qop.
func (a *Auth) Challenge(qop bool) string {
	s := fmt.Sprintf(`Digest realm="%s", nonce="%s", algorithm=MD5`, realm, a.nonce(time.Now()))
	if qop {
		s += `, qop="auth"`
	}
	return s
}

var digestField = regexp.MustCompile(`(\w+)=(?:"([^"]*)"|([^\s,]+))`)

// CheckDigest verifies an Authorization header.
func (a *Auth) CheckDigest(method, header string) bool {
	rest, ok := strings.CutPrefix(header, "Digest ")
	if !ok {
		return false
	}
	f := map[string]string{}
	for _, m := range digestField.FindAllStringSubmatch(rest, -1) {
		f[strings.ToLower(m[1])] = m[2] + m[3]
	}
	if !equal(f["username"], a.user) || !a.nonceValid(f["nonce"]) {
		return false
	}
	ha1 := md5hex(a.user + ":" + realm + ":" + a.pass)
	ha2 := md5hex(method + ":" + f["uri"])
	want := md5hex(ha1 + ":" + f["nonce"] + ":" + ha2)
	if f["qop"] != "" {
		want = md5hex(strings.Join([]string{ha1, f["nonce"], f["nc"], f["cnonce"], f["qop"], ha2}, ":"))
	}
	return equal(strings.ToLower(f["response"]), want)
}

// CheckToken verifies a WS-UsernameToken with a digested password.
func (a *Auth) CheckToken(user, digest, nonce, created string) bool {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(nonce))
	if err != nil {
		return false
	}
	created = strings.TrimSpace(created)
	t, err := time.Parse(time.RFC3339, created)
	if err != nil || time.Since(t).Abs() > maxClockSkew {
		return false
	}
	h := sha1.New()
	h.Write(raw)
	h.Write([]byte(created + a.pass))
	return equal(strings.TrimSpace(user), a.user) &&
		equal(strings.TrimSpace(digest), base64.StdEncoding.EncodeToString(h.Sum(nil)))
}
