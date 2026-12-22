// Package cdp speaks the Chrome DevTools Protocol to Chromium over --remote-debugging-pipe: Chromium
// reads commands on its fd 3 and writes replies and events on its fd 4, each message JSON ended by a
// NUL byte. A pipe, unlike --remote-debugging-port, is reachable only by the process that started
// Chromium: nothing else on the device can drive the browser, which is signed in to the user's
// accounts.
package cdp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
)

// ErrClosed is returned for calls on a connection whose browser has gone.
var ErrClosed = errors.New("cdp: the browser closed the connection")

// Error is a command Chromium refused.
type Error struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return fmt.Sprintf("cdp: %s (%d)", e.Message, e.Code) }

// Event is a message Chromium sent on its own.
type Event struct {
	Method    string          `json:"method"`
	Params    json.RawMessage `json:"params"`
	SessionID string          `json:"sessionId,omitempty"`
}

type message struct {
	ID        int64           `json:"id,omitempty"`
	Method    string          `json:"method,omitempty"`
	Params    json.RawMessage `json:"params,omitempty"`
	SessionID string          `json:"sessionId,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     *Error          `json:"error,omitempty"`
}

// Conn is one connection to a browser.
type Conn struct {
	w      io.WriteCloser
	wmu    sync.Mutex
	mu     sync.Mutex
	next   int64
	wait   map[int64]chan message
	events chan Event
	done   chan struct{}
}

// New starts reading r (Chromium's fd 4) and writes commands to w (its fd 3).
func New(r io.ReadCloser, w io.WriteCloser) *Conn {
	c := &Conn{w: w, wait: map[int64]chan message{}, events: make(chan Event, 64), done: make(chan struct{})}
	go c.read(r)
	return c
}

// Events are what Chromium sends on its own (once a domain is enabled). They are dropped when nobody
// reads them fast enough.
func (c *Conn) Events() <-chan Event { return c.events }

// Done is closed when the browser has gone.
func (c *Conn) Done() <-chan struct{} { return c.done }

// Close closes the command pipe; Chromium then ends the connection.
func (c *Conn) Close() error { return c.w.Close() }

func (c *Conn) read(r io.ReadCloser) {
	defer r.Close()
	defer c.w.Close() // the browser has gone: its command pipe too
	defer close(c.done)
	defer close(c.events)
	br := bufio.NewReaderSize(r, 64*1024)
	for {
		b, err := br.ReadBytes(0)
		if err != nil {
			c.mu.Lock()
			for id, ch := range c.wait {
				close(ch)
				delete(c.wait, id)
			}
			c.mu.Unlock()
			return
		}
		var m message
		if json.Unmarshal(b[:len(b)-1], &m) != nil {
			continue
		}
		if m.ID != 0 {
			c.mu.Lock()
			ch := c.wait[m.ID]
			delete(c.wait, m.ID)
			c.mu.Unlock()
			if ch != nil {
				ch <- m
			}
			continue
		}
		if m.Method != "" {
			if strings.HasPrefix(m.Method, "Runtime.") {
				// Runtime.enable is only used for Runtime.addBinding; console/context/exception
				// notifications are never consumed and can easily overflow the 64-slot buffer and
				// starve Target events. Keep half the buffer reserved for non-Runtime events even
				// if a page floods the binding callback.
				if m.Method != "Runtime.bindingCalled" || len(c.events) >= cap(c.events)/2 {
					continue
				}
			}
			select {
			case c.events <- Event{Method: m.Method, Params: m.Params, SessionID: m.SessionID}:
			default:
			}
		}
	}
}

// Call sends a command to the browser (session "") or to an attached target's session, and decodes
// the result into result when it is not nil.
func (c *Conn) Call(ctx context.Context, session, method string, params, result any) error {
	var raw json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		raw = b
	}
	ch := make(chan message, 1)
	c.mu.Lock()
	select {
	case <-c.done:
		c.mu.Unlock()
		return ErrClosed
	default:
	}
	c.next++
	id := c.next
	c.wait[id] = ch
	c.mu.Unlock()
	b, err := json.Marshal(message{ID: id, Method: method, Params: raw, SessionID: session})
	if err != nil {
		return err
	}
	c.wmu.Lock()
	_, err = c.w.Write(append(b, 0))
	c.wmu.Unlock()
	if err != nil {
		c.forget(id)
		return ErrClosed
	}
	select {
	case m, ok := <-ch:
		if !ok {
			return ErrClosed
		}
		if m.Error != nil {
			return m.Error
		}
		if result != nil && len(m.Result) > 0 {
			return json.Unmarshal(m.Result, result)
		}
		return nil
	case <-ctx.Done():
		c.forget(id)
		return ctx.Err()
	}
}

func (c *Conn) forget(id int64) {
	c.mu.Lock()
	delete(c.wait, id)
	c.mu.Unlock()
}
