// Package jsc implements a client for Bun's JavaScriptCore (WebKit) Inspector
// Protocol over WebSocket (ws://, wss://, and ws+unix://) plus a Bun process
// launcher using BUN_INSPECT / BUN_INSPECT_NOTIFY.
package jsc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// MaxFrameSize caps incoming JSC WebSocket messages (16 MiB).
const MaxFrameSize = 16 << 20

// ErrClosed is returned when a JSC inspector WebSocket connection closes before
// completing a call.
var ErrClosed = errors.New("jsc: connection closed")

// Error represents a JSON-RPC error returned by Bun's JSC inspector.
type Error struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string {
	return fmt.Sprintf("jsc error %d: %s", e.Code, e.Message)
}

type outgoingRequest struct {
	ID     int64  `json:"id"`
	Method string `json:"method"`
	Params any    `json:"params,omitempty"`
}

type incomingMessage struct {
	ID     int64           `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *Error          `json:"error,omitempty"`
}

type callResult struct {
	result json.RawMessage
	err    error
}

// EventHandler receives asynchronous JSC inspector events (e.g. Debugger.paused).
type EventHandler func(method string, params json.RawMessage)

// Client maintains a single WebSocket session to Bun's JSC inspector.
type Client struct {
	conn    *websocket.Conn
	onEvent EventHandler
	onClose func(error)

	nextID atomic.Int64

	writeMu sync.Mutex

	mu      sync.Mutex
	pending map[int64]chan callResult
	closed  bool

	pumpCtx    context.Context
	pumpCancel context.CancelFunc
	done       chan struct{}
}

// Dial connects to a Bun JSC inspector endpoint. Supported schemes are ws://,
// wss://, and ws+unix:///absolute/path.sock. It always sends the
// `Ref-Event-Loop: 0` header so Bun exits cleanly when execution finishes.
func Dial(ctx context.Context, rawURL string, onEvent EventHandler, onClose func(error)) (*Client, error) {
	dialURL, httpClient, err := prepareDial(rawURL)
	if err != nil {
		return nil, err
	}
	opts := &websocket.DialOptions{
		HTTPClient: httpClient,
		HTTPHeader: http.Header{
			"Ref-Event-Loop": {"0"},
		},
	}
	conn, resp, err := websocket.Dial(ctx, dialURL, opts)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return nil, fmt.Errorf("jsc: dial %s: %w", rawURL, err)
	}
	conn.SetReadLimit(MaxFrameSize)

	pumpCtx, pumpCancel := context.WithCancel(context.Background())
	c := &Client{
		conn:       conn,
		onEvent:    onEvent,
		onClose:    onClose,
		pending:    make(map[int64]chan callResult),
		pumpCtx:    pumpCtx,
		pumpCancel: pumpCancel,
		done:       make(chan struct{}),
	}
	go c.readPump()
	return c, nil
}

func prepareDial(rawURL string) (string, *http.Client, error) {
	rawURL = strings.TrimSpace(rawURL)
	if strings.HasPrefix(rawURL, "ws+unix://") {
		rest := strings.TrimPrefix(rawURL, "ws+unix://")
		sockPath, _, _ := strings.Cut(rest, "?")
		if sockPath == "" {
			return "", nil, errors.New("jsc: empty unix socket path in ws+unix:// URL")
		}
		d := &net.Dialer{Timeout: 5 * time.Second}
		tr := &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return d.DialContext(ctx, "unix", sockPath)
			},
		}
		return "ws://localhost/", &http.Client{Transport: tr}, nil
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", nil, fmt.Errorf("jsc: parse inspector URL %q: %w", rawURL, err)
	}
	if u.Scheme != "ws" && u.Scheme != "wss" {
		return "", nil, fmt.Errorf("jsc: unsupported inspector scheme %q (want ws, wss, or ws+unix)", u.Scheme)
	}
	return rawURL, nil, nil
}

func (c *Client) readPump() {
	defer close(c.done)
	var closeErr error
	for {
		msgType, data, err := c.conn.Read(c.pumpCtx)
		if err != nil {
			closeErr = err
			break
		}
		if msgType != websocket.MessageText {
			continue
		}
		var msg incomingMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}
		if msg.ID != 0 {
			c.mu.Lock()
			ch, ok := c.pending[msg.ID]
			if ok {
				delete(c.pending, msg.ID)
			}
			c.mu.Unlock()
			if ok {
				var callErr error
				if msg.Error != nil {
					callErr = msg.Error
				}
				ch <- callResult{result: msg.Result, err: callErr}
			}
			continue
		}
		if msg.Method != "" && c.onEvent != nil {
			c.onEvent(msg.Method, msg.Params)
		}
	}
	c.failPending(closeErr)
	if c.onClose != nil {
		c.onClose(closeErr)
	}
}

func (c *Client) failPending(err error) {
	switch {
	case err == nil:
		err = ErrClosed
	case !errors.Is(err, ErrClosed):
		err = fmt.Errorf("%w: %w", ErrClosed, err)
	}
	c.mu.Lock()
	c.closed = true
	pending := c.pending
	c.pending = make(map[int64]chan callResult)
	c.mu.Unlock()
	for _, ch := range pending {
		ch <- callResult{err: err}
	}
}

// IsClosed reports whether the underlying WebSocket connection has closed.
func (c *Client) IsClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// Call invokes a JSC inspector command and unmarshals its result into out if non-nil.
func (c *Client) Call(ctx context.Context, method string, params any, out any) error {
	id := c.nextID.Add(1)
	ch := make(chan callResult, 1)

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ErrClosed
	}
	c.pending[id] = ch
	c.mu.Unlock()

	payload, err := json.Marshal(outgoingRequest{
		ID:     id,
		Method: method,
		Params: params,
	})
	if err != nil {
		c.removePending(id)
		return fmt.Errorf("jsc: marshal %s: %w", method, err)
	}

	c.writeMu.Lock()
	werr := c.conn.Write(ctx, websocket.MessageText, payload)
	c.writeMu.Unlock()
	if werr != nil {
		c.removePending(id)
		return fmt.Errorf("jsc: send %s: %w", method, werr)
	}

	select {
	case res := <-ch:
		if res.err != nil {
			return res.err
		}
		if out != nil && len(res.result) > 0 {
			if err := json.Unmarshal(res.result, out); err != nil {
				return fmt.Errorf("jsc: unmarshal %s result: %w", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		c.removePending(id)
		return ctx.Err()
	}
}

func (c *Client) removePending(id int64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

// Close closes the underlying WebSocket connection and stops the read pump.
func (c *Client) Close() error {
	c.pumpCancel()
	err := c.conn.Close(websocket.StatusNormalClosure, "bye")
	<-c.done
	return err
}
