package hostmount

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"syscall"
	"time"
)

const (
	// HostPort is the host's vsock port for mounted shares.
	HostPort = 4027
	// maxData bounds one read or write.
	maxData    = 256 << 10
	maxMessage = inHeader + 4096 + maxData
)

// Conn is a connection to the host (transport.HostConn).
type Conn interface {
	io.ReadWriteCloser
	Abort()
}

type request struct {
	call
	since time.Time
}

// pump passes the kernel's requests to the host and the answers back. The
// mount outlives a connection: while the host is away, new requests wait for
// up to wait, then fail with EIO, as those do whose answer was lost.
type pump struct {
	dev   io.ReadWriter
	hello func() string
	dial  func() (Conn, error)
	// wait bounds a request's wait for a host that is away, and answer that
	// for the answer of one that is there, whose connection then ends.
	wait, answer time.Duration

	mu      sync.Mutex
	host    Conn
	changed chan struct{} // closed when host is set
	waiting map[uint64]request
	nodes   *nodes
}

func newPump(dev io.ReadWriter, hello func() string, dial func() (Conn, error)) *pump {
	return &pump{dev: dev, hello: hello, dial: dial, wait: 5 * time.Second, answer: time.Minute,
		changed: make(chan struct{}), waiting: map[uint64]request{}, nodes: newNodes()}
}

func (p *pump) fail(unique uint64) {
	var b [outHeader]byte
	eio := int32(syscall.EIO)
	binary.LittleEndian.PutUint32(b[:], outHeader)
	binary.LittleEndian.PutUint32(b[4:], uint32(-eio))
	binary.LittleEndian.PutUint64(b[8:], unique)
	p.dev.Write(b[:])
}

// connect keeps a connection to the host until ctx ends.
func (p *pump) connect(ctx context.Context) {
	const first, last = 100 * time.Millisecond, 2 * time.Second
	pause := first
	for ctx.Err() == nil {
		c, err := p.dial()
		if err == nil {
			began := time.Now()
			err = p.session(ctx, c)
			slog.Info("host connection ended", "err", err)
			if time.Since(began) > last {
				pause = first
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(pause):
		}
		pause = min(2*pause, last)
	}
}

// session serves one connection until it ends.
func (p *pump) session(ctx context.Context, c Conn) error {
	ended := make(chan struct{})
	defer close(ended)
	defer c.Close()
	stop := context.AfterFunc(ctx, c.Abort)
	defer stop()
	p.mu.Lock()
	known := p.nodes.restore()
	p.mu.Unlock()
	if _, err := c.Write(append([]byte(p.hello()+"\n"), known...)); err != nil {
		return err
	}
	p.mu.Lock()
	p.host = c
	close(p.changed)
	p.changed = make(chan struct{})
	p.mu.Unlock()
	defer p.lost()
	go func() {
		t := time.NewTicker(p.answer / 10)
		defer t.Stop()
		for {
			select {
			case <-ended:
				return
			case <-t.C:
				if p.overdue() {
					slog.Warn("the host does not answer")
					c.Abort()
				}
			}
		}
	}()
	b := make([]byte, maxMessage)
	for {
		if _, err := io.ReadFull(c, b[:outHeader]); err != nil {
			return err
		}
		n := binary.LittleEndian.Uint32(b)
		if n < outHeader || int(n) > len(b) {
			return errors.New("malformed answer")
		}
		if _, err := io.ReadFull(c, b[outHeader:n]); err != nil {
			return err
		}
		unique := binary.LittleEndian.Uint64(b[8:])
		p.mu.Lock()
		r, ok := p.waiting[unique]
		if ok {
			delete(p.waiting, unique)
			p.nodes.answered(r.call, b[:n]) // before the kernel can use it
		}
		p.mu.Unlock()
		if !ok {
			return errors.New("an answer to no request")
		}
		if _, err := p.dev.Write(b[:n]); errors.Is(err, syscall.EINVAL) {
			p.fail(unique) // not an answer the kernel takes
		}
	}
}

func (p *pump) overdue() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, r := range p.waiting {
		if time.Since(r.since) > p.answer {
			return true
		}
	}
	return false
}

// lost fails the requests an ended connection leaves unanswered.
func (p *pump) lost() {
	p.mu.Lock()
	p.host = nil
	left := p.waiting
	p.waiting = map[uint64]request{}
	p.mu.Unlock()
	for unique := range left {
		p.fail(unique)
	}
}

// send passes on one request, or fails it. The kernel wants no answer to
// some.
func (p *pump) send(msg []byte) {
	unique, c := binary.LittleEndian.Uint64(msg[8:]), parse(msg)
	quiet := c.op == opForget || c.op == opBatchForget || c.op == opInterrupt
	deadline := time.NewTimer(p.wait)
	defer deadline.Stop()
	if c.op == opForget || c.op == opBatchForget {
		p.mu.Lock()
		p.nodes.forgot(msg)
		p.mu.Unlock()
	}
	for {
		p.mu.Lock()
		h, changed := p.host, p.changed
		key := unique
		if quiet {
			key = ^unique // no request's; it bounds the write alone
		}
		if h != nil {
			p.waiting[key] = request{c, time.Now()}
		}
		p.mu.Unlock()
		if h != nil {
			if _, err := h.Write(msg); err != nil {
				h.Abort() // which fails the request
			}
			if quiet {
				p.mu.Lock()
				delete(p.waiting, key)
				p.mu.Unlock()
			}
			return
		}
		if quiet {
			return
		}
		select {
		case <-changed:
		case <-deadline.C:
			p.fail(unique)
			return
		}
	}
}

// serve reads the kernel's requests until the mount is gone.
func (p *pump) serve() error {
	buf := make([]byte, maxMessage)
	for {
		n, err := p.dev.Read(buf)
		if errors.Is(err, syscall.EINTR) || errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.EAGAIN) {
			continue
		}
		if err != nil {
			return err
		}
		if n < inHeader {
			return fmt.Errorf("a request of %d bytes", n)
		}
		if binary.LittleEndian.Uint32(buf[4:]) == opInit {
			if err := p.init(buf[:n]); err != nil {
				return err
			}
			continue
		}
		msg := append([]byte(nil), buf[:n]...)
		p.mu.Lock()
		up := p.host != nil
		p.mu.Unlock()
		if up {
			p.send(msg)
		} else {
			go p.send(msg) // it may wait, and others need not
		}
	}
}

// init answers the kernel's first message. It asks for no writeback cache, so
// a write that fails says so, and the host's file is the only one.
func (p *pump) init(msg []byte) error {
	const (
		asyncRead, atomicTrunc, bigWrites       = 1 << 0, 1 << 3, 1 << 5
		autoInvalData, parallelDirops, maxPages = 1 << 12, 1 << 18, 1 << 22
	)
	le := binary.LittleEndian
	if len(msg) < inHeader+16 {
		return errors.New("a short INIT")
	}
	if major, minor := le.Uint32(msg[inHeader:]), le.Uint32(msg[inHeader+4:]); major != 7 || minor < 28 {
		return fmt.Errorf("the kernel speaks FUSE %d.%d; 7.28 or later is needed", major, minor)
	}
	out := make([]byte, outHeader+64)
	le.PutUint32(out, uint32(len(out)))
	copy(out[8:], msg[8:16])
	b := out[outHeader:]
	le.PutUint32(b, 7)
	le.PutUint32(b[4:], min(le.Uint32(msg[inHeader+4:]), 38))
	le.PutUint32(b[8:], 128<<10) // read ahead
	le.PutUint32(b[12:], le.Uint32(msg[inHeader+12:])&(asyncRead|atomicTrunc|bigWrites|autoInvalData|parallelDirops|maxPages))
	le.PutUint16(b[16:], 16) // background requests
	le.PutUint16(b[18:], 12) // of those, when it counts as congested
	le.PutUint32(b[20:], maxData)
	le.PutUint32(b[24:], 1) // nanosecond times
	le.PutUint16(b[28:], maxData/4096)
	_, err := p.dev.Write(out)
	return err
}
