// Package rpc is the calling side of glov's framed JSON-RPC 2.0 (docs/guest-protocol.md),
// used by the host towards a Guest Service and by glov towards glovd.
// A Client sends requests over one connection and delivers the peer's notifications.
package rpc

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/akunzai/glov/guest/proto"
)

// ErrClosed reports a call on a connection that has ended.
var ErrClosed = errors.New("rpc: connection closed")

// NotifyFunc receives a notification from the peer. It runs on the read loop,
// so notifications arrive in wire order; it must return quickly.
type NotifyFunc func(method string, params jsontext.Value)

// Client is one connection to a peer. Calls may run concurrently.
type Client struct {
	rwc    io.ReadWriteCloser
	notify NotifyFunc
	strict bool

	// writing holds the one turn to write: frames go out whole.
	writing chan struct{}

	mu      sync.Mutex
	nextID  int64
	pending map[int64]chan reply
	err     error // set once the read loop ends

	done chan struct{}
}

type reply struct {
	result jsontext.Value
	err    error
}

// New starts reading rwc. notify may be nil.
func New(rwc io.ReadWriteCloser, notify NotifyFunc) *Client {
	return NewMax(rwc, notify, proto.MaxFrame)
}

// NewMax is New for a peer that sends frames of up to maxRead bytes.
func NewMax(rwc io.ReadWriteCloser, notify NotifyFunc, maxRead int) *Client {
	if notify == nil {
		notify = func(string, jsontext.Value) {}
	}
	c := &Client{rwc: rwc, notify: notify, writing: make(chan struct{}, 1), pending: map[int64]chan reply{}, done: make(chan struct{})}
	go c.readLoop(maxRead)
	return c
}

// NewStrict is NewMax for a peer that is not trusted: a frame that is no answer
// to a call ends the connection, and nothing the peer sends is logged.
func NewStrict(rwc io.ReadWriteCloser, maxRead int) *Client {
	c := &Client{rwc: rwc, strict: true, writing: make(chan struct{}, 1), pending: map[int64]chan reply{}, done: make(chan struct{})}
	go c.readLoop(maxRead)
	return c
}

// errNoAnswer ends a strict connection.
var errNoAnswer = errors.New("the peer sent something else than an answer")

// Close ends the connection; pending calls fail with ErrClosed.
func (c *Client) Close() error { return c.rwc.Close() }

// Done is closed when the connection has ended; Err then says why.
func (c *Client) Done() <-chan struct{} { return c.done }

// Err returns the error that ended the connection, or nil while it is up.
func (c *Client) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

type request struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitzero"`
}

// Call sends method with params (nil for none) and decodes the result into
// result (nil to discard it). A peer error is returned as *proto.Error.
// If ctx ends first the call returns ctx.Err(); a late answer is logged and dropped.
func (c *Client) Call(ctx context.Context, method string, params, result any) error {
	ch := make(chan reply, 1)
	c.mu.Lock()
	if c.err != nil {
		c.mu.Unlock()
		return fmt.Errorf("%w: %w", ErrClosed, c.err)
	}
	c.nextID++
	id := c.nextID
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()

	body, err := json.Marshal(request{"2.0", id, method, params})
	if err != nil {
		return err
	}
	sent, err := c.write(ctx, body)
	if !sent {
		return err
	}
	if err != nil {
		if errors.Is(err, proto.ErrFrameTooLarge) {
			return fmt.Errorf("%s: %w", method, err)
		}
		// The peer is gone, or got part of the request; only a new connection
		// recovers. It may take the reads a while to notice.
		c.Close()
		return fmt.Errorf("%s: %w: %w", method, ErrClosed, err)
	}

	select {
	case r := <-ch:
		if r.err != nil {
			return r.err
		}
		if result == nil {
			return nil
		}
		if err := json.Unmarshal(r.result, result); err != nil {
			return fmt.Errorf("%s result: %w", method, err)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// writeGrace is how long a write goes on once its call has ended: closing in
// the middle of a frame ends the connection for every other call too.
var writeGrace = 5 * time.Second

// write sends body when it is its turn. sent is false, with ctx's error, when
// ctx ended before that. A peer that stops reading fills the connection, and
// the write of a call that ended then ends the connection.
func (c *Client) write(ctx context.Context, body []byte) (sent bool, err error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	select {
	case c.writing <- struct{}{}:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	defer func() { <-c.writing }()
	written := make(chan struct{})
	defer close(written)
	defer context.AfterFunc(ctx, func() {
		select {
		case <-written:
		case <-time.After(writeGrace):
			c.Close()
		}
	})()
	return true, proto.WriteFrame(c.rwc, body)
}

// message is any frame the peer sends: a response or a notification.
type message struct {
	ID     jsontext.Value `json:"id"`
	Method string         `json:"method"`
	Params jsontext.Value `json:"params"`
	Result jsontext.Value `json:"result"`
	Error  *proto.Error   `json:"error"`
}

func (c *Client) readLoop(maxRead int) {
	var err error
	for {
		var body []byte
		if body, err = proto.ReadFrameMax(c.rwc, maxRead); err != nil {
			break
		}
		var m message
		if jerr := json.Unmarshal(body, &m); jerr != nil {
			if c.strict {
				err = errNoAnswer
				break
			}
			slog.Warn("rpc frame is not JSON", "size", len(body), "err", jerr)
			continue
		}
		if !c.strict && m.Method != "" && len(m.ID) == 0 {
			c.notify(m.Method, m.Params)
			continue
		}
		var id int64
		if jerr := json.Unmarshal(m.ID, &id); jerr != nil {
			if c.strict {
				err = errNoAnswer
				break
			}
			slog.Warn("rpc response has no usable id", "id", string(m.ID), "error", m.Error)
			continue
		}
		// Take the entry out before delivering: each id gets at most one reply,
		// so the 1-slot channel never blocks, even if the peer answers twice.
		c.mu.Lock()
		ch, ok := c.pending[id]
		delete(c.pending, id)
		c.mu.Unlock()
		if !ok {
			if !c.strict {
				slog.Info("rpc answer for a request that no longer waits", "id", id)
			}
			continue
		}
		r := reply{result: m.Result}
		if m.Error != nil {
			r.err = m.Error
		}
		ch <- r
	}
	if errors.Is(err, io.ErrClosedPipe) || errors.Is(err, io.EOF) {
		err = ErrClosed
	}
	c.mu.Lock()
	c.err = err
	for id, ch := range c.pending { // still pending, so nothing was delivered yet
		ch <- reply{err: fmt.Errorf("%w: %w", ErrClosed, err)}
		delete(c.pending, id)
	}
	c.mu.Unlock()
	c.rwc.Close()
	close(c.done)
}
