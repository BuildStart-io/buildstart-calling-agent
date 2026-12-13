package agent

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// wsLink is a WebSocket that connects in the background. Messages sent before it is ready wait in a queue, and Send never
// blocks, so the call's event loop can use it directly. onMessage runs on the link's own goroutine.
type wsLink struct {
	ctx    context.Context
	cancel context.CancelFunc
	born   time.Time

	mu    sync.Mutex
	queue [][]byte
	err   error

	wake  chan struct{}
	ready chan struct{}
	dead  chan struct{}

	readyOnce, deadOnce sync.Once
}

type wsLinkOptions struct {
	dial       func(ctx context.Context) (*websocket.Conn, error)
	first      any  // sent as soon as the socket is open
	waitReady  bool // hold the queue until MarkReady
	keepAlive  any
	aliveEvery time.Duration
	onMessage  func(l *wsLink, data []byte)
}

const wsConnectTimeout = 5 * time.Second

var errLinkClosed = errors.New("closed")

// keyInURL hides an API key that an error message quotes as part of the address.
var keyInURL = regexp.MustCompile(`([?&]key=)[^&\s"]+`)

func redactErr(err error) string {
	if err == nil {
		return ""
	}
	return keyInURL.ReplaceAllString(err.Error(), "${1}***")
}

func openLink(parent context.Context, o wsLinkOptions) *wsLink {
	ctx, cancel := context.WithCancel(parent)
	l := &wsLink{ctx: ctx, cancel: cancel, born: time.Now(), wake: make(chan struct{}, 1), ready: make(chan struct{}), dead: make(chan struct{})}
	go l.run(o)
	return l
}

func (l *wsLink) run(o wsLinkOptions) {
	dctx, dcancel := context.WithTimeout(l.ctx, wsConnectTimeout)
	conn, err := o.dial(dctx)
	dcancel()
	if err != nil {
		l.fail(err)
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 25)
	write := func(b []byte) error {
		wctx, cancel := context.WithTimeout(l.ctx, 5*time.Second)
		defer cancel()
		return conn.Write(wctx, websocket.MessageText, b)
	}
	if o.first != nil {
		b, _ := json.Marshal(o.first)
		if err := write(b); err != nil {
			l.fail(err)
			return
		}
	}
	go func() {
		for {
			_, data, err := conn.Read(l.ctx)
			if err != nil {
				l.fail(err)
				return
			}
			o.onMessage(l, data)
		}
	}()
	if o.waitReady {
		select {
		case <-l.ready:
		case <-l.ctx.Done():
			return
		case <-time.After(wsConnectTimeout):
			l.fail(errors.New("setup timeout"))
			return
		}
	} else {
		l.MarkReady()
	}
	var tick <-chan time.Time
	if o.keepAlive != nil && o.aliveEvery > 0 {
		t := time.NewTicker(o.aliveEvery)
		defer t.Stop()
		tick = t.C
	}
	for {
		l.mu.Lock()
		q := l.queue
		l.queue = nil
		l.mu.Unlock()
		for _, b := range q {
			if err := write(b); err != nil {
				l.fail(err)
				return
			}
		}
		select {
		case <-l.ctx.Done():
			return
		case <-l.wake:
		case <-tick:
			l.Send(o.keepAlive)
		}
	}
}

func (l *wsLink) Send(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	l.mu.Lock()
	l.queue = append(l.queue, b)
	l.mu.Unlock()
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

func (l *wsLink) MarkReady() { l.readyOnce.Do(func() { close(l.ready) }) }

func (l *wsLink) fail(err error) {
	l.deadOnce.Do(func() {
		l.mu.Lock()
		l.err = err
		l.mu.Unlock()
		close(l.dead)
		l.cancel()
	})
}

func (l *wsLink) Err() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.err
}

func (l *wsLink) Dead() bool {
	select {
	case <-l.dead:
		return true
	default:
		return false
	}
}

func (l *wsLink) Close() { l.fail(errLinkClosed) }
