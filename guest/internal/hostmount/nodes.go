// Package hostmount mounts a Windows host's folders in a Linux guest: a FUSE
// mount whose kernel messages it passes to the host and back
// (docs/guest-protocol.md "Mounted shares").
package hostmount

import (
	"bytes"
	"encoding/binary"
	"strings"
)

// FUSE request codes this side looks at.
const (
	opLookup, opForget, opMkdir, opUnlink, opRmdir = 1, 2, 9, 10, 11
	opRename, opInit, opCreate                     = 12, 26, 35
	opInterrupt, opBatchForget                     = 36, 42
	opRestore                                      = 0x676c6f76 // glov's own

	inHeader, outHeader = 40, 16
	maxPath             = 4096
)

// node is a file the kernel holds a number for.
type node struct {
	id, file, uses uint64
	parent         *node // nil once the file was removed
	name           string
}

type child struct {
	dir  uint64
	name string
}

// nodes remembers which path each of the kernel's numbers stands for, from
// the answers that pass by, so that a new connection to the host can be told.
type nodes struct {
	root   *node
	byID   map[uint64]*node
	byName map[child]*node
}

func newNodes() *nodes {
	root := &node{id: 1}
	return &nodes{root: root, byID: map[uint64]*node{1: root}, byName: map[child]*node{}}
}

// call is what must be known of a request to learn from its answer.
type call struct {
	op      uint32
	dir, to uint64
	names   [2]string
}

// parse reads the request msg. Only the kernel writes these.
func parse(msg []byte) call {
	c := call{op: binary.LittleEndian.Uint32(msg[4:]), dir: binary.LittleEndian.Uint64(msg[16:])}
	body, skip, names := msg[inHeader:], 0, 1
	switch c.op {
	case opLookup, opUnlink, opRmdir:
	case opMkdir:
		skip = 8
	case opCreate:
		skip = 16
	case opRename:
		skip, names = 8, 2
	default:
		return c
	}
	if len(body) < skip {
		return call{}
	}
	if c.op == opRename {
		c.to = binary.LittleEndian.Uint64(body)
	}
	body = body[skip:]
	for i := range names {
		n, rest, _ := bytes.Cut(body, []byte{0})
		c.names[i], body = string(n), rest
	}
	return c
}

// answered learns from the host's answer to c, header included.
func (t *nodes) answered(c call, msg []byte) {
	if binary.LittleEndian.Uint32(msg[4:]) != 0 {
		return
	}
	switch c.op {
	case opLookup, opMkdir, opCreate:
		if len(msg) < outHeader+48 {
			return
		}
		id, file := binary.LittleEndian.Uint64(msg[outHeader:]), binary.LittleEndian.Uint64(msg[outHeader+40:])
		dir := t.byID[c.dir]
		if id <= 1 || dir == nil {
			return
		}
		n := t.byID[id]
		if n == nil {
			n = &node{id: id}
			t.byID[id] = n
		}
		n.file = file
		n.uses++
		t.place(n, dir, c.names[0])
	case opUnlink, opRmdir:
		t.lose(child{c.dir, c.names[0]})
	case opRename:
		n, dir := t.byName[child{c.dir, c.names[0]}], t.byID[c.to]
		t.lose(child{c.to, c.names[1]})
		if n != nil && dir != nil {
			t.place(n, dir, c.names[1])
		}
	}
}

// place puts n at name in dir.
func (t *nodes) place(n, dir *node, name string) {
	t.unname(n)
	n.parent, n.name = dir, name
	t.byName[child{dir.id, name}] = n
}

func (t *nodes) unname(n *node) {
	if n.parent == nil {
		return
	}
	if k := (child{n.parent.id, n.name}); t.byName[k] == n {
		delete(t.byName, k)
	}
}

func (t *nodes) lose(k child) {
	if n := t.byName[k]; n != nil {
		delete(t.byName, k)
		n.parent = nil
	}
}

func (t *nodes) forgot(msg []byte) {
	le, body := binary.LittleEndian, msg[inHeader:]
	drop := func(id, times uint64) {
		if n := t.byID[id]; n != nil && id != 1 {
			if n.uses -= min(times, n.uses); n.uses == 0 {
				t.unname(n)
				delete(t.byID, id)
			}
		}
	}
	if le.Uint32(msg[4:]) == opForget {
		if len(body) >= 8 {
			drop(le.Uint64(msg[16:]), le.Uint64(body))
		}
		return
	}
	for len(body) >= 8+16 { // a count and padding, then the pairs
		drop(le.Uint64(body[8:]), le.Uint64(body[16:]))
		body = body[16:]
	}
}

// path is n's below the mount, empty if it has none any more.
func (t *nodes) path(n *node) string {
	var names []string
	size := 0
	for ; n != t.root; n = n.parent {
		if n == nil || size > maxPath {
			return ""
		}
		names = append(names, n.name)
		size += len(n.name) + 1
	}
	var b strings.Builder
	for i := len(names) - 1; i >= 0; i-- {
		b.WriteString(names[i])
		if i > 0 {
			b.WriteByte('/')
		}
	}
	return b.String()
}

// restore is the messages that tell a new connection of every node.
func (t *nodes) restore() []byte {
	le := binary.LittleEndian
	var out []byte
	for id, n := range t.byID {
		p := t.path(n)
		if p == "" || len(p) > maxPath {
			continue
		}
		at := len(out)
		out = append(out, make([]byte, inHeader)...)
		le.PutUint32(out[at:], uint32(inHeader+16+len(p)+1))
		le.PutUint32(out[at+4:], opRestore)
		le.PutUint64(out[at+16:], id)
		out = le.AppendUint64(out, n.file)
		out = le.AppendUint64(out, n.uses)
		out = append(append(out, p...), 0)
	}
	return out
}
