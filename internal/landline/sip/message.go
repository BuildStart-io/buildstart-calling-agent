// Package sip is a minimal SIP user agent over secure WebSocket (RFC 3261 + RFC 7118) for the landline module.
// It supports only what one PBX extension needs: REGISTER with digest auth, inbound and outbound INVITE,
// ACK, BYE, CANCEL and OPTIONS. It has no dependency on the WhatsApp code.
package sip

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Header is one SIP header line; the name keeps its canonical form.
type Header struct{ Name, Value string }

// Message is a SIP request or response.
type Message struct {
	Method     string // request only
	RequestURI string // request only
	StatusCode int    // response only
	Reason     string // response only
	Headers    []Header
	Body       []byte
}

func (m *Message) IsRequest() bool { return m.Method != "" }

var compact = map[string]string{
	"v": "Via", "f": "From", "t": "To", "i": "Call-ID", "m": "Contact", "l": "Content-Length",
	"c": "Content-Type", "k": "Supported", "s": "Subject", "e": "Content-Encoding",
}

var canonical = map[string]string{
	"call-id": "Call-ID", "cseq": "CSeq", "www-authenticate": "WWW-Authenticate", "content-type": "Content-Type",
	"content-length": "Content-Length", "max-forwards": "Max-Forwards", "user-agent": "User-Agent",
	"record-route": "Record-Route", "proxy-authenticate": "Proxy-Authenticate", "proxy-authorization": "Proxy-Authorization",
	"p-asserted-identity": "P-Asserted-Identity", "rseq": "RSeq", "rack": "RAck",
}

// CanonicalName normalises header names (compact forms, case).
func CanonicalName(n string) string {
	n = strings.TrimSpace(n)
	if c, ok := compact[strings.ToLower(n)]; ok && len(n) == 1 {
		return c
	}
	if c, ok := canonical[strings.ToLower(n)]; ok {
		return c
	}
	parts := strings.Split(strings.ToLower(n), "-")
	for i, p := range parts {
		if p != "" {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
	}
	return strings.Join(parts, "-")
}

// Get returns the first value of a header.
func (m *Message) Get(name string) string {
	name = CanonicalName(name)
	for _, h := range m.Headers {
		if h.Name == name {
			return h.Value
		}
	}
	return ""
}

// GetAll returns every value of a header, splitting comma-separated lists for Via, Route and Record-Route.
func (m *Message) GetAll(name string) []string {
	name = CanonicalName(name)
	var out []string
	for _, h := range m.Headers {
		if h.Name != name {
			continue
		}
		if name == "Via" || name == "Route" || name == "Record-Route" || name == "Contact" {
			out = append(out, splitList(h.Value)...)
		} else {
			out = append(out, h.Value)
		}
	}
	return out
}

func (m *Message) Add(name, value string) {
	m.Headers = append(m.Headers, Header{CanonicalName(name), value})
}

func (m *Message) Set(name, value string) {
	m.Del(name)
	m.Add(name, value)
}

func (m *Message) Del(name string) {
	name = CanonicalName(name)
	out := m.Headers[:0]
	for _, h := range m.Headers {
		if h.Name != name {
			out = append(out, h)
		}
	}
	m.Headers = out
}

// splitList splits a header value on commas that are outside quotes and angle brackets.
func splitList(v string) []string {
	var out []string
	depth, quoted, start := 0, false, 0
	for i := 0; i < len(v); i++ {
		switch v[i] {
		case '"':
			quoted = !quoted
		case '<':
			if !quoted {
				depth++
			}
		case '>':
			if !quoted && depth > 0 {
				depth--
			}
		case ',':
			if !quoted && depth == 0 {
				out = append(out, strings.TrimSpace(v[start:i]))
				start = i + 1
			}
		}
	}
	if s := strings.TrimSpace(v[start:]); s != "" {
		out = append(out, s)
	}
	return out
}

// Parse decodes one SIP message (a single WebSocket frame carries exactly one message, RFC 7118).
func Parse(data []byte) (*Message, error) {
	head, body, found := bytes.Cut(data, []byte("\r\n\r\n"))
	if !found {
		head, body, found = bytes.Cut(data, []byte("\n\n"))
		if !found {
			return nil, errors.New("sip: no header terminator")
		}
	}
	lines := strings.Split(strings.ReplaceAll(string(head), "\r\n", "\n"), "\n")
	if len(lines) == 0 || lines[0] == "" {
		return nil, errors.New("sip: empty start line")
	}
	m := &Message{}
	start := lines[0]
	if strings.HasPrefix(start, "SIP/2.0 ") {
		rest := strings.TrimPrefix(start, "SIP/2.0 ")
		codeStr, reason, _ := strings.Cut(rest, " ")
		code, err := strconv.Atoi(codeStr)
		if err != nil || code < 100 || code > 699 {
			return nil, fmt.Errorf("sip: bad status line %q", start)
		}
		m.StatusCode, m.Reason = code, reason
	} else {
		f := strings.Fields(start)
		if len(f) != 3 || f[2] != "SIP/2.0" {
			return nil, fmt.Errorf("sip: bad request line %q", start)
		}
		m.Method, m.RequestURI = strings.ToUpper(f[0]), f[1]
	}
	for _, ln := range lines[1:] {
		if ln == "" {
			continue
		}
		if (ln[0] == ' ' || ln[0] == '\t') && len(m.Headers) > 0 { // folded line
			m.Headers[len(m.Headers)-1].Value += " " + strings.TrimSpace(ln)
			continue
		}
		name, val, ok := strings.Cut(ln, ":")
		if !ok {
			return nil, fmt.Errorf("sip: bad header line %q", ln)
		}
		m.Headers = append(m.Headers, Header{CanonicalName(name), strings.TrimSpace(val)})
	}
	if cl := m.Get("Content-Length"); cl != "" {
		n, err := strconv.Atoi(strings.TrimSpace(cl))
		if err != nil || n < 0 {
			return nil, errors.New("sip: bad Content-Length")
		}
		if n < len(body) {
			body = body[:n]
		}
	}
	m.Body = append([]byte(nil), body...)
	return m, nil
}

// Bytes encodes the message, always writing a correct Content-Length.
func (m *Message) Bytes() []byte {
	var b bytes.Buffer
	if m.IsRequest() {
		fmt.Fprintf(&b, "%s %s SIP/2.0\r\n", m.Method, m.RequestURI)
	} else {
		fmt.Fprintf(&b, "SIP/2.0 %d %s\r\n", m.StatusCode, m.Reason)
	}
	for _, h := range m.Headers {
		if h.Name == "Content-Length" {
			continue
		}
		fmt.Fprintf(&b, "%s: %s\r\n", h.Name, h.Value)
	}
	fmt.Fprintf(&b, "Content-Length: %d\r\n\r\n", len(m.Body))
	b.Write(m.Body)
	return b.Bytes()
}

// CSeq returns the sequence number and method.
func (m *Message) CSeq() (uint32, string) {
	num, method, _ := strings.Cut(strings.TrimSpace(m.Get("CSeq")), " ")
	n, _ := strconv.ParseUint(num, 10, 32)
	return uint32(n), strings.TrimSpace(method)
}

// Param returns a ;name=value parameter from a header value (outside the <...> URI part).
func Param(value, name string) string {
	if i := strings.LastIndex(value, ">"); i >= 0 {
		value = value[i+1:]
	}
	for _, p := range strings.Split(value, ";")[1:] {
		k, v, _ := strings.Cut(strings.TrimSpace(p), "=")
		if strings.EqualFold(k, name) {
			return strings.Trim(v, `"`)
		}
	}
	return ""
}

// URIParam returns a ;name=value parameter of the first Via-style value (no angle brackets), e.g. Via branch.
func URIParam(value, name string) string {
	for _, p := range strings.Split(value, ";")[1:] {
		k, v, _ := strings.Cut(strings.TrimSpace(p), "=")
		if strings.EqualFold(k, name) {
			return strings.Trim(v, `"`)
		}
	}
	return ""
}

// AddrURI extracts the URI from a name-addr ("Name" <sip:x@y>;tag=1) or addr-spec (sip:x@y;tag=1).
func AddrURI(v string) string {
	if i := strings.Index(v, "<"); i >= 0 {
		if j := strings.Index(v[i:], ">"); j > 0 {
			return v[i+1 : i+j]
		}
	}
	v = strings.TrimSpace(v)
	if i := strings.Index(v, ";"); i >= 0 {
		return v[:i]
	}
	return v
}

// URIUser returns the user part of sip:user@host.
func URIUser(uri string) string {
	u := uri
	if i := strings.Index(u, ":"); i >= 0 {
		u = u[i+1:]
	}
	if i := strings.Index(u, "@"); i >= 0 {
		return u[:i]
	}
	return ""
}

// Branch returns the top Via branch.
func (m *Message) Branch() string {
	vias := m.GetAll("Via")
	if len(vias) == 0 {
		return ""
	}
	return URIParam(vias[0], "branch")
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// NewBranch returns an RFC 3261 magic-cookie branch.
func NewBranch() string { return "z9hG4bK" + randHex(8) }

// NewTag returns a random From/To tag.
func NewTag() string { return randHex(6) }

// NewCallID returns a random Call-ID.
func NewCallID() string { return randHex(12) }

// NewResponse builds a response to req, copying Via, From, To, Call-ID and CSeq.
// toTag is added to To when it has no tag yet (for dialog-creating responses and final responses).
func NewResponse(req *Message, code int, reason, toTag string) *Message {
	r := &Message{StatusCode: code, Reason: reason}
	for _, h := range req.Headers {
		switch h.Name {
		case "Via", "From", "Call-ID", "CSeq":
			r.Headers = append(r.Headers, h)
		case "To":
			v := h.Value
			if toTag != "" && Param(v, "tag") == "" {
				v += ";tag=" + toTag
			}
			r.Headers = append(r.Headers, Header{"To", v})
		case "Record-Route":
			if code >= 180 && code < 300 {
				r.Headers = append(r.Headers, h)
			}
		}
	}
	return r
}
