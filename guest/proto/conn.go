package proto

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
)

// Conn is one framed connection. Writes are serialised by a mutex, so frames
// from concurrent goroutines never interleave on the wire.
type Conn struct {
	rwc io.ReadWriteCloser
	wmu sync.Mutex
	max int // of a frame sent
}

// NewConn wraps a byte stream.
func NewConn(rwc io.ReadWriteCloser) *Conn { return NewConnMax(rwc, MaxFrame) }

// NewConnMax is NewConn for a peer that reads frames of up to maxSent bytes.
// The frames it reads stay within MaxFrame.
func NewConnMax(rwc io.ReadWriteCloser, maxSent int) *Conn { return &Conn{rwc: rwc, max: maxSent} }

// Close closes the underlying stream, which unblocks a pending read or write.
func (c *Conn) Close() error { return c.rwc.Close() }

// ErrUnsendable reports a message that no connection could carry: it does not
// encode as JSON (text that is not UTF-8) or is over the frame limit. The
// connection is unharmed.
var ErrUnsendable = errors.New("proto: message cannot be sent")

func (c *Conn) send(v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnsendable, err)
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if err := writeFrame(c.rwc, body, c.max); errors.Is(err, ErrFrameTooLarge) {
		return fmt.Errorf("%w: %d bytes: %w", ErrUnsendable, len(body), err)
	} else if err != nil {
		return fmt.Errorf("sending a %d-byte frame: %w", len(body), err)
	}
	return nil
}

type notification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

// Notify sends a notification (a request without an id).
func (c *Conn) Notify(method string, params any) error {
	return c.send(notification{"2.0", method, params})
}

type response struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      jsontext.Value `json:"id"`
	Result  any            `json:"result,omitzero"`
	Error   *Error         `json:"error,omitzero"`
}

func (c *Conn) respond(id jsontext.Value, result any, perr *Error) error {
	err := c.send(response{"2.0", id, result, perr})
	if errors.Is(err, ErrFrameTooLarge) {
		err = c.send(response{"2.0", id, nil, Errorf(CodeOS, "response larger than %d MiB", (c.max+1)>>20)})
	} else if errors.Is(err, ErrUnsendable) {
		slog.Error("reply not encoded", "id", string(id), "err", err)
		err = c.send(response{"2.0", id, nil, Errorf(CodeOS, "the response cannot be sent as JSON")})
	}
	return err
}
