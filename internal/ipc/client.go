package ipc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"
)

// Client talks to an orbit supervisor over its socket.
type Client struct {
	conn    net.Conn
	writeMu sync.Mutex

	mu      sync.Mutex
	nextID  int
	pending map[int]chan Message
	closed  bool

	notifyMu     sync.Mutex
	onNotify     func(Message)
	closeOnce    sync.Once
	notifyClosed bool
	onClose      []func()
	done         chan struct{}
}

// Connect dials a socket; it fails when nobody is listening.
func Connect(path string, timeout time.Duration) (*Client, error) {
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	conn, err := dial(path, timeout)
	if err != nil {
		return nil, err
	}
	c := &Client{conn: conn, nextID: 1, pending: map[int]chan Message{}, done: make(chan struct{})}
	go c.readLoop()
	return c, nil
}

func (c *Client) readLoop() {
	readMessages(c.conn, func(m Message) {
		if m.IsResponse() {
			c.mu.Lock()
			ch := c.pending[*m.ID]
			delete(c.pending, *m.ID)
			c.mu.Unlock()
			if ch != nil {
				ch <- m
			}
			return
		}
		if m.Method != "" {
			c.notifyMu.Lock()
			fn := c.onNotify
			c.notifyMu.Unlock()
			if fn != nil {
				fn(m)
			}
		}
	}, nil)
	c.shutdown()
}

func (c *Client) shutdown() {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		pending := c.pending
		c.pending = map[int]chan Message{}
		c.mu.Unlock()
		for _, ch := range pending {
			close(ch)
		}
		c.conn.Close()
		close(c.done)
		c.notifyMu.Lock()
		c.notifyClosed = true
		fns := c.onClose
		c.onClose = nil
		c.notifyMu.Unlock()
		for _, f := range fns {
			f()
		}
	})
}

// OnNotification sets the function called with every notification (it runs on the reader goroutine, in order).
func (c *Client) OnNotification(fn func(Message)) {
	c.notifyMu.Lock()
	c.onNotify = fn
	c.notifyMu.Unlock()
}

// OnClose registers a function called once when the connection ends. If it already ended, fn runs immediately.
func (c *Client) OnClose(fn func()) {
	c.notifyMu.Lock()
	already := c.notifyClosed
	if !already {
		c.onClose = append(c.onClose, fn)
	}
	c.notifyMu.Unlock()
	if already {
		fn()
	}
}

// Closed reports whether the connection has ended.
func (c *Client) Closed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// Done is closed when the connection ends.
func (c *Client) Done() <-chan struct{} { return c.done }

// Hello performs the handshake and checks that the peer speaks the same protocol version and returned a config.
func (c *Client) Hello(timeout time.Duration) (Hello, error) {
	var hello Hello
	if err := c.CallWithin(timeout, MethodHello, nil, &hello); err != nil {
		return Hello{}, err
	}
	if hello.Protocol != Protocol {
		return Hello{}, fmt.Errorf("the running orbit (v%s) speaks protocol %d, this one speaks %d: run `orbit down` and try again",
			hello.Version, hello.Protocol, Protocol)
	}
	if hello.Config == nil {
		return Hello{}, errors.New("orbit returned an empty config in hello")
	}
	return hello, nil
}

// Call sends a request and decodes its result into out (nil to ignore it).
func (c *Client) Call(method string, params any, out any) error {
	return c.CallWithin(0, method, params, out)
}

// CallWithin is Call that gives up when there is no answer after d (0: wait for as long as it takes). It is for
// asking an orbit that may be hung, such as when probing every orbit that runs.
func (c *Client) CallWithin(d time.Duration, method string, params any, out any) error {
	if d <= 0 {
		return c.CallContext(context.Background(), method, params, out)
	}
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	err := c.CallContext(ctx, method, params, out)
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.New("orbit does not answer")
	}
	return err
}

// CallContext sends a request and cancels waiting when ctx is done.
func (c *Client) CallContext(ctx context.Context, method string, params any, out any) error {
	var raw json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		raw = b
	}
	ch := make(chan Message, 1)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return errors.New("not connected to orbit")
	}
	id := c.nextID
	c.nextID++
	c.pending[id] = ch
	c.mu.Unlock()
	frame := encode(Message{ID: &id, Method: method, Params: raw})
	c.writeMu.Lock()
	_, err := c.conn.Write(frame)
	c.writeMu.Unlock()
	if err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return err
	}
	var m Message
	var ok bool
	select {
	case m, ok = <-ch:
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return ctx.Err()
	}
	if !ok {
		return errors.New("connection to orbit closed")
	}
	if m.Error != nil {
		return errors.New(m.Error.Message)
	}
	if out != nil && m.Result != nil {
		return json.Unmarshal(m.Result, out)
	}
	return nil
}

// Close hangs up.
func (c *Client) Close() { c.shutdown() }
