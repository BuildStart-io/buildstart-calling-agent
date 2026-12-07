package sip

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// Conn is one SIP-over-WebSocket connection (subprotocol "sip", one message per text frame).
type Conn struct {
	ws     *websocket.Conn
	mu     sync.Mutex
	closed chan struct{}
	once   sync.Once
}

// Dial opens a WSS connection to the PBX. TLS certificates are verified normally.
func Dial(ctx context.Context, url string) (*Conn, error) {
	dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(dctx, url, &websocket.DialOptions{
		Subprotocols: []string{"sip"},
		HTTPClient: &http.Client{Transport: &http.Transport{
			TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
			TLSHandshakeTimeout: 10 * time.Second,
		}},
	})
	if err != nil {
		return nil, err
	}
	if ws.Subprotocol() != "sip" {
		ws.Close(websocket.StatusProtocolError, "sip subprotocol required")
		return nil, errors.New("sip: server did not accept the sip subprotocol")
	}
	ws.SetReadLimit(64 * 1024)
	return &Conn{ws: ws, closed: make(chan struct{})}, nil
}

// NewConn wraps an accepted server-side WebSocket (used by tests).
func NewConn(ws *websocket.Conn) *Conn {
	ws.SetReadLimit(64 * 1024)
	return &Conn{ws: ws, closed: make(chan struct{})}
}

// Send writes one message.
func (c *Conn) Send(ctx context.Context, m *Message) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return c.ws.Write(wctx, websocket.MessageText, m.Bytes())
}

// Read blocks for the next message. Keep-alive frames (CRLF) are skipped.
func (c *Conn) Read(ctx context.Context) (*Message, error) {
	for {
		_, data, err := c.ws.Read(ctx)
		if err != nil {
			c.markClosed()
			return nil, err
		}
		if len(data) <= 4 && (string(data) == "\r\n" || string(data) == "\r\n\r\n") {
			continue
		}
		m, err := Parse(data)
		if err != nil {
			continue // malformed frames are dropped (RFC 3261 §16.3 style tolerance)
		}
		return m, nil
	}
}

// Ping sends a WebSocket ping and waits for the pong.
func (c *Conn) Ping(ctx context.Context) error {
	pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return c.ws.Ping(pctx)
}

func (c *Conn) markClosed() { c.once.Do(func() { close(c.closed) }) }

// Done is closed when the connection is gone.
func (c *Conn) Done() <-chan struct{} { return c.closed }

func (c *Conn) Close() error {
	c.markClosed()
	return c.ws.Close(websocket.StatusNormalClosure, "")
}
