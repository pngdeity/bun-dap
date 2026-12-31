// Package dapwire implements Content-Length framing and DAP message envelopes.
package dapwire

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// MaxMessageSize caps incoming and outgoing DAP message payloads (16 MiB).
const MaxMessageSize = 16 << 20

// ErrMessageTooLarge is returned when a Content-Length header exceeds MaxMessageSize.
var ErrMessageTooLarge = errors.New("dapwire: message exceeds maximum size")

// BaseMessage holds fields common to all DAP requests, responses, and events.
type BaseMessage struct {
	Seq  int    `json:"seq"`
	Type string `json:"type"`
}

// Request is a DAP request envelope.
type Request struct {
	BaseMessage
	Command   string          `json:"command"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

// Response is a DAP response envelope.
type Response struct {
	BaseMessage
	RequestSeq int    `json:"request_seq"`
	Success    bool   `json:"success"`
	Command    string `json:"command"`
	Message    string `json:"message,omitempty"`
	Body       any    `json:"body,omitempty"`
}

// Event is a DAP event envelope.
type Event struct {
	BaseMessage
	Event string `json:"event"`
	Body  any    `json:"body,omitempty"`
}

// Conn wraps an io.ReadWriteCloser with thread-safe DAP Content-Length framing.
type Conn struct {
	r   *bufio.Reader
	w   io.Writer
	c   io.Closer
	mu  sync.Mutex
	seq atomic.Int64
}

// NewConn constructs a DAP framed connection over rwc.
func NewConn(rwc io.ReadWriteCloser) *Conn {
	return &Conn{
		r: bufio.NewReaderSize(rwc, 64*1024),
		w: rwc,
		c: rwc,
	}
}

// Close closes the underlying stream.
func (c *Conn) Close() error {
	if c.c == nil {
		return nil
	}
	return c.c.Close()
}

// NextSeq returns the next monotonically increasing sequence number.
func (c *Conn) NextSeq() int {
	return int(c.seq.Add(1))
}

// ReadRequest reads and decodes the next Content-Length framed DAP request.
func (c *Conn) ReadRequest() (*Request, error) {
	body, err := ReadMessage(c.r)
	if err != nil {
		return nil, err
	}
	var req Request
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("dapwire: unmarshal request: %w", err)
	}
	return &req, nil
}

// ReadRaw reads the next Content-Length framed DAP message body.
func (c *Conn) ReadRaw() ([]byte, error) {
	return ReadMessage(c.r)
}

// SendResponse writes a DAP response frame.
func (c *Conn) SendResponse(req *Request, success bool, msg string, body any) error {
	resp := Response{
		BaseMessage: BaseMessage{
			Seq:  c.NextSeq(),
			Type: "response",
		},
		RequestSeq: req.Seq,
		Success:    success,
		Command:    req.Command,
		Message:    msg,
		Body:       body,
	}
	return c.WriteJSON(resp)
}

// SendEvent writes a DAP event frame.
func (c *Conn) SendEvent(name string, body any) error {
	ev := Event{
		BaseMessage: BaseMessage{
			Seq:  c.NextSeq(),
			Type: "event",
		},
		Event: name,
		Body:  body,
	}
	return c.WriteJSON(ev)
}

// WriteJSON marshals v and writes it as a single Content-Length framed message.
func (c *Conn) WriteJSON(v any) error {
	payload, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("dapwire: marshal message: %w", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return WriteMessage(c.w, payload)
}

// ReadMessage reads a single Content-Length framed JSON message from r.
func ReadMessage(r *bufio.Reader) ([]byte, error) {
	contentLength := -1
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(k), "Content-Length") {
			n, perr := strconv.Atoi(strings.TrimSpace(v))
			if perr != nil || n < 0 {
				return nil, fmt.Errorf("dapwire: invalid Content-Length %q", v)
			}
			if n > MaxMessageSize {
				return nil, ErrMessageTooLarge
			}
			contentLength = n
		}
	}
	if contentLength < 0 {
		return nil, errors.New("dapwire: missing Content-Length header")
	}
	buf := make([]byte, contentLength)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

// WriteMessage writes a Content-Length framed message to w.
func WriteMessage(w io.Writer, payload []byte) error {
	if len(payload) > MaxMessageSize {
		return ErrMessageTooLarge
	}
	header := fmt.Sprintf("Content-Length: %d\r\n\r\n", len(payload))
	if _, err := io.WriteString(w, header); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}
