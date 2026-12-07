package sip

import (
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

// Challenge is a parsed WWW-Authenticate / Proxy-Authenticate Digest challenge.
type Challenge struct {
	Realm, Nonce, Opaque, Algorithm, Qop string
}

// ParseChallenge parses `Digest realm="asterisk",nonce="...",qop="auth",algorithm=MD5`.
func ParseChallenge(v string) (Challenge, bool) {
	v = strings.TrimSpace(v)
	if len(v) < 7 || !strings.EqualFold(v[:6], "Digest") {
		return Challenge{}, false
	}
	c := Challenge{Algorithm: "MD5"}
	for _, p := range splitParams(v[6:]) {
		k, val, _ := strings.Cut(p, "=")
		val = strings.Trim(strings.TrimSpace(val), `"`)
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "realm":
			c.Realm = val
		case "nonce":
			c.Nonce = val
		case "opaque":
			c.Opaque = val
		case "algorithm":
			c.Algorithm = strings.ToUpper(val)
		case "qop":
			for _, q := range strings.Split(val, ",") {
				if strings.TrimSpace(q) == "auth" {
					c.Qop = "auth"
				}
			}
		}
	}
	return c, c.Nonce != ""
}

func splitParams(s string) []string {
	var out []string
	quoted, start := false, 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"':
			quoted = !quoted
		case ',':
			if !quoted {
				out = append(out, strings.TrimSpace(s[start:i]))
				start = i + 1
			}
		}
	}
	return append(out, strings.TrimSpace(s[start:]))
}

// Supported reports whether the algorithm can be answered.
func (c Challenge) Supported() bool { return c.Algorithm == "MD5" || c.Algorithm == "SHA-256" }

func (c Challenge) hash(s string) string {
	if c.Algorithm == "SHA-256" {
		h := sha256.Sum256([]byte(s))
		return hex.EncodeToString(h[:])
	}
	h := md5.Sum([]byte(s))
	return hex.EncodeToString(h[:])
}

// Authorization builds the Authorization header value for one request (RFC 2617 / RFC 8760).
func (c Challenge) Authorization(username, password, method, uri, cnonce string, nc uint32) string {
	ha1 := c.hash(username + ":" + c.Realm + ":" + password)
	ha2 := c.hash(method + ":" + uri)
	ncs := fmt.Sprintf("%08x", nc)
	var resp string
	if c.Qop == "auth" {
		resp = c.hash(ha1 + ":" + c.Nonce + ":" + ncs + ":" + cnonce + ":auth:" + ha2)
	} else {
		resp = c.hash(ha1 + ":" + c.Nonce + ":" + ha2)
	}
	out := fmt.Sprintf(`Digest username="%s",realm="%s",nonce="%s",uri="%s",response="%s",algorithm=%s`,
		username, c.Realm, c.Nonce, uri, resp, c.Algorithm)
	if c.Qop == "auth" {
		out += fmt.Sprintf(`,qop=auth,nc=%s,cnonce="%s"`, ncs, cnonce)
	}
	if c.Opaque != "" {
		out += fmt.Sprintf(`,opaque="%s"`, c.Opaque)
	}
	return out
}

// PickChallenge chooses the best supported challenge from a 401/407 (SHA-256 preferred, MD5 otherwise).
func PickChallenge(res *Message) (Challenge, string, bool) {
	hdr, authHdr := "WWW-Authenticate", "Authorization"
	if res.StatusCode == 407 {
		hdr, authHdr = "Proxy-Authenticate", "Proxy-Authorization"
	}
	var best Challenge
	found := false
	for _, v := range res.GetAllRaw(hdr) {
		c, ok := ParseChallenge(v)
		if !ok || !c.Supported() {
			continue
		}
		if !found || (c.Algorithm == "SHA-256" && best.Algorithm != "SHA-256") {
			best, found = c, true
		}
	}
	return best, authHdr, found
}

// GetAllRaw returns every value of a header without list splitting.
func (m *Message) GetAllRaw(name string) []string {
	name = CanonicalName(name)
	var out []string
	for _, h := range m.Headers {
		if h.Name == name {
			out = append(out, h.Value)
		}
	}
	return out
}
