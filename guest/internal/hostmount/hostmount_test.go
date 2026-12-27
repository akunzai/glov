package hostmount

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"syscall"
	"testing"
	"time"
)

var le = binary.LittleEndian

func msg(op uint32, unique, node uint64, body ...any) []byte {
	b := make([]byte, inHeader)
	for _, f := range body {
		switch v := f.(type) {
		case string:
			b = append(append(b, v...), 0)
		case uint32:
			b = le.AppendUint32(b, v)
		case uint64:
			b = le.AppendUint64(b, v)
		}
	}
	le.PutUint32(b, uint32(len(b)))
	le.PutUint32(b[4:], op)
	le.PutUint64(b[8:], unique)
	le.PutUint64(b[16:], node)
	return b
}

// entry is the host's answer to a lookup.
func entry(unique, id, file uint64) []byte {
	b := make([]byte, outHeader+128)
	le.PutUint32(b, uint32(len(b)))
	le.PutUint64(b[8:], unique)
	le.PutUint64(b[outHeader:], id)
	le.PutUint64(b[outHeader+40:], file)
	return b
}

func ok(unique uint64) []byte {
	b := make([]byte, outHeader)
	le.PutUint32(b, outHeader)
	le.PutUint64(b[8:], unique)
	return b
}

func TestNodesFollowWhatTheKernelDoes(t *testing.T) {
	n := newNodes()
	do := func(m, answer []byte) { n.answered(parse(m), answer) }
	do(msg(opLookup, 1, 1, "a"), entry(1, 10, 100))
	do(msg(opMkdir, 1, 10, uint64(0), "b"), entry(1, 11, 101))
	do(msg(opCreate, 1, 11, uint64(0), uint64(0), "c.md"), entry(1, 12, 102))
	do(msg(opLookup, 1, 1, "z"), entry(1, 13, 103))
	paths := func() map[uint64]string {
		got := map[uint64]string{}
		for b := n.restore(); len(b) > 0; b = b[le.Uint32(b):] {
			if le.Uint32(b[4:]) != opRestore {
				t.Fatal("op", le.Uint32(b[4:]))
			}
			got[le.Uint64(b[16:])] = string(b[inHeader+16 : le.Uint32(b)-1])
		}
		return got
	}
	want := func(id uint64, p string) {
		t.Helper()
		if got := paths()[id]; got != p {
			t.Errorf("%d is %q, want %q", id, got, p)
		}
	}
	want(12, "a/b/c.md")
	do(msg(opRename, 1, 1, uint64(1), "a", "z"), ok(1)) // over another
	want(12, "z/b/c.md")
	want(13, "")
	failed := ok(1)
	le.PutUint32(failed[4:], 0xfffffff3)
	do(msg(opRename, 1, 1, uint64(1), "z", "q"), failed)
	want(12, "z/b/c.md")
	do(msg(opUnlink, 1, 11, "c.md"), ok(1))
	want(12, "")
	do(msg(opLookup, 1, 10, "b"), entry(1, 11, 101))
	n.forgot(msg(opForget, 0, 11, uint64(1)))
	want(11, "z/b") // looked up twice
	n.forgot(msg(opBatchForget, 0, 0, uint32(1), uint32(0), uint64(11), uint64(1)))
	want(11, "")
}

type pipeConn struct{ net.Conn }

func (c pipeConn) Abort() { c.Close() }

// kernel is a pump's /dev/fuse: one message per read and write.
type kernel struct{ in, out chan []byte }

func (k kernel) Read(b []byte) (int, error) {
	m, open := <-k.in
	if !open {
		return 0, syscall.ENODEV
	}
	return copy(b, m), nil
}

func (k kernel) Write(b []byte) (int, error) {
	k.out <- append([]byte(nil), b...)
	return len(b), nil
}

func (k kernel) answer(t *testing.T, unique uint64) int32 {
	t.Helper()
	select {
	case m := <-k.out:
		if got := le.Uint64(m[8:]); got != unique {
			t.Fatalf("an answer to %d, want %d", got, unique)
		}
		return int32(le.Uint32(m[4:]))
	case <-time.After(10 * time.Second):
		t.Fatal("no answer")
	}
	return 0
}

type host struct {
	net.Conn
	r *bufio.Reader
}

func (h host) read(t *testing.T) []byte {
	t.Helper()
	h.SetReadDeadline(time.Now().Add(10 * time.Second))
	b := make([]byte, inHeader)
	if _, err := io.ReadFull(h.r, b); err != nil {
		t.Fatal(err)
	}
	b = append(b, make([]byte, le.Uint32(b)-inHeader)...)
	if _, err := io.ReadFull(h.r, b[inHeader:]); err != nil {
		t.Fatal(err)
	}
	return b
}

func TestTheMountOutlivesItsConnections(t *testing.T) {
	k := kernel{make(chan []byte), make(chan []byte, 8)}
	conns := make(chan net.Conn)
	p := newPump(k, func() string { return "hi" }, func() (Conn, error) {
		select {
		case c := <-conns:
			return pipeConn{c}, nil
		default:
			return nil, errors.New("away")
		}
	})
	p.wait, p.answer = 2*time.Second, 500*time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go p.connect(ctx)
	served := make(chan error, 1)
	go func() { served <- p.serve() }()
	connect := func() host {
		t.Helper()
		a, b := net.Pipe()
		t.Cleanup(func() { a.Close() })
		select {
		case conns <- b:
		case <-time.After(10 * time.Second):
			t.Fatal("no dial")
		}
		h := host{a, bufio.NewReader(a)}
		a.SetReadDeadline(time.Now().Add(10 * time.Second))
		if line, _ := h.r.ReadString('\n'); line != "hi\n" {
			t.Fatalf("hello %q", line)
		}
		return h
	}

	// The host is away: INIT is answered all the same, others wait.
	k.in <- msg(opInit, 1, 0, uint32(7), uint32(41), uint32(0), uint32(0xffffffff))
	if e := k.answer(t, 1); e != 0 {
		t.Fatal("init", e)
	}
	k.in <- msg(opLookup, 2, 1, "dir")
	h := connect()
	if m := h.read(t); le.Uint64(m[8:]) != 2 {
		t.Fatal("not the request that waited")
	}
	h.Write(entry(2, 10, 100))
	if e := k.answer(t, 2); e != 0 {
		t.Fatal("lookup", e)
	}

	// One whose connection ends is failed, and the next connection is told
	// of the folder.
	k.in <- msg(opLookup, 3, 10, "x")
	h.read(t)
	h.Close()
	if e := k.answer(t, 3); e != -int32(syscall.EIO) {
		t.Fatal("the lost request", e)
	}
	h = connect()
	if m := h.read(t); le.Uint32(m[4:]) != opRestore || le.Uint64(m[16:]) != 10 || string(m[inHeader+16:]) != "dir\x00" {
		t.Fatalf("not restored: %q", m)
	}

	// A host that does not answer is given up.
	k.in <- msg(opLookup, 4, 10, "y")
	h.read(t)
	if e := k.answer(t, 4); e != -int32(syscall.EIO) {
		t.Fatal("the unanswered request", e)
	}
	// So is one that stays away.
	start := time.Now()
	k.in <- msg(opLookup, 5, 10, "z")
	if e := k.answer(t, 5); e != -int32(syscall.EIO) || time.Since(start) < time.Second {
		t.Fatal("the request without a host", e, time.Since(start))
	}
	close(k.in)
	if err := <-served; !errors.Is(err, syscall.ENODEV) {
		t.Error(err)
	}
}

func TestOnlyOurMountOnTopIsFound(t *testing.T) {
	info := `30 1 8:1 / / rw - ext4 /dev/sda1 rw
40 30 0:50 / /mnt/c/my\040notes rw,nosuid shared:5 - fuse glov:notes rw,user_id=0
41 30 0:51 / /mnt/x rw - fuse glov:x rw
42 41 0:52 / /mnt/x rw - tmpfs tmpfs rw
43 30 0:53 / /mnt/y rw - fuse sshfs rw
`
	for dir, want := range map[string]string{"/mnt/c/my notes": "glov:notes", "/mnt/x": "", "/mnt/y": "", "/": "", "/mnt": ""} {
		if got := findMount(info, dir); got != want {
			t.Errorf("%s: %q", dir, got)
		}
	}
}
