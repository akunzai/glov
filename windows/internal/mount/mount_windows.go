// Package mount serves a VM's mounted shares: the guest's kernel mounts one
// with FUSE, the Guest Service passes the kernel's messages on over hv_sock
// (docs/guest-protocol.md "Mounted shares"), and Serve answers them from the
// host folder, as the user. The guest is assumed hostile, root included.
package mount

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/akunzai/glov/windows/internal/winname"
)

// FUSE request codes this server answers.
const (
	fLookup, fForget, fGetattr, fSetattr, fReadlink   = 1, 2, 3, 4, 5
	fSymlink, fMknod, fMkdir, fUnlink, fRmdir         = 6, 8, 9, 10, 11
	fRename, fLink, fOpen, fRead, fWrite, fStatfs     = 12, 13, 14, 15, 16, 17
	fRelease, fFsync, fOpendir, fReaddir, fReleasedir = 18, 20, 27, 28, 29
	fCreate, fInterrupt, fBatchForget                 = 35, 36, 42
	// fRestore is glov's own: the Guest Service, on a new connection, names
	// a node an earlier one gave the kernel.
	fRestore = 0x676c6f76

	fInHeader, fOutHeader = 40, 16
)

// What one connection may take.
const (
	maxData     = 256 << 10 // of a read or a write; the guest's INIT answer says the same
	maxRequests = 16        // at once
	maxOpen     = 512       // files and folders
	maxPath     = 4096
	maxNodes    = 1 << 17
	maxNodeText = 32 << 20 // bytes of the nodes' paths
)

var errMalformed = errors.New("malformed message")

// Share is the folder one connection serves.
type Share struct {
	Root *os.Root
	RO   bool
}

type node struct {
	path string
	id   uint64 // the host's file ID, so another file at path is another node
	uses uint64 // lookups the kernel has not forgotten
}

type handle struct {
	mu   sync.Mutex
	node uint64
	f    *os.File
	// A folder's listing: what was read of it and not sent, and the offset of
	// the first of these.
	pending []fs.DirEntry
	next    uint64
}

type conn struct {
	c     io.ReadWriteCloser
	share Share
	owner uint32
	wmu   sync.Mutex
	// tree is held shared by most requests, so that a rename or removal,
	// which changes the nodes' paths, never meets one half done.
	tree sync.RWMutex

	mu      sync.Mutex
	nodes   map[uint64]*node
	byPath  map[string]uint64
	handles map[uint64]*handle
	text    int // bytes of the nodes' paths
	last    uint64
}

// Serve answers one connection of a guest until it ends, and closes it.
// Files show as owner's. The Guest Service answers the kernel's INIT itself
// and keeps the mount when a connection ends; on the next one it restores the
// nodes the kernel knows. A handle, or a node not restored, is unknown there
// (ESTALE).
//
// A malformed or oversized message ends the connection. Nothing the guest
// sends is a path: every name is checked (winname.Valid) and joined to a
// node's, and os.Root keeps the result inside the folder whatever links or
// junctions the host's side holds. The guest can make no link.
func Serve(c io.ReadWriteCloser, sh Share, owner uint32) error {
	defer c.Close()
	var seed [8]byte
	rand.Read(seed[:])
	s := &conn{c: c, share: sh, owner: owner, nodes: map[uint64]*node{}, byPath: map[string]uint64{},
		handles: map[uint64]*handle{}, last: binary.LittleEndian.Uint64(seed[:])>>1 | 1<<40}
	slots := make(chan struct{}, maxRequests)
	var wg sync.WaitGroup
	defer func() {
		c.Close()
		wg.Wait()
		for _, h := range s.handles {
			h.f.Close()
		}
	}()
	r := bufio.NewReaderSize(c, 64<<10)
	for {
		slots <- struct{}{}
		var head [fInHeader]byte
		if _, err := io.ReadFull(r, head[:]); err != nil {
			return err
		}
		size := binary.LittleEndian.Uint32(head[:])
		if size < fInHeader || size > fInHeader+4096+maxData {
			return errMalformed
		}
		body := make([]byte, size-fInHeader)
		if _, err := io.ReadFull(r, body); err != nil {
			return err
		}
		op, unique, id := binary.LittleEndian.Uint32(head[4:]), binary.LittleEndian.Uint64(head[8:]), binary.LittleEndian.Uint64(head[16:])
		d := &decoder{b: body}
		switch op {
		case fForget, fBatchForget:
			s.forget(op, id, d)
			<-slots
			continue
		case fRestore:
			err := s.restore(id, d)
			<-slots
			if err != nil {
				return err
			}
			continue
		case fInterrupt:
			<-slots
			continue
		}
		wg.Go(func() {
			defer func() { <-slots }()
			defer func() {
				// glovd serves other VMs too: a mistake here ends this
				// connection alone.
				if r := recover(); r != nil {
					slog.Error("mounted share", "request", op, "panic", r, "stack", string(debug.Stack()))
					c.Close()
				}
			}()
			e := &encoder{make([]byte, fOutHeader, 256)}
			err := s.handle(op, id, d, e)
			if errors.Is(err, errMalformed) {
				c.Close()
				return
			}
			if err != nil {
				e.b = e.b[:fOutHeader]
				binary.LittleEndian.PutUint32(e.b[4:], -toErrno(err))
			}
			binary.LittleEndian.PutUint32(e.b, uint32(len(e.b)))
			binary.LittleEndian.PutUint64(e.b[8:], unique)
			s.wmu.Lock()
			defer s.wmu.Unlock()
			if _, err := c.Write(e.b); err != nil {
				c.Close()
			}
		})
	}
}

// name takes a NUL-terminated name.
func (d *decoder) name() string {
	i := bytes.IndexByte(d.b, 0)
	if d.bad || i < 0 || !utf8.Valid(d.b[:i]) {
		d.bad = true
		return ""
	}
	n := string(d.b[:i])
	d.b = d.b[i+1:]
	return n
}

func (s *conn) forget(op uint32, id uint64, d *decoder) {
	s.mu.Lock()
	defer s.mu.Unlock()
	drop := func(id, times uint64) {
		if n := s.nodes[id]; n != nil {
			if n.uses -= min(times, n.uses); n.uses == 0 {
				s.drop(id)
			}
		}
	}
	if op == fForget {
		drop(id, d.u64())
		return
	}
	n := d.u32()
	d.u32()
	for range n {
		id, times := d.u64(), d.u64()
		if d.bad {
			return
		}
		drop(id, times)
	}
}

// drop removes a node; s.mu is held.
func (s *conn) drop(id uint64) {
	n := s.nodes[id]
	if s.byPath[n.path] == id {
		delete(s.byPath, n.path)
	}
	s.text -= len(n.path)
	delete(s.nodes, id)
}

// add puts a node at p, making room for it: a node the kernel still uses and
// that is gone here is only looked up again. s.mu is held.
func (s *conn) add(id uint64, p string, file, uses uint64) {
	for old := range s.nodes {
		if len(s.nodes) < maxNodes && s.text < maxNodeText {
			break
		}
		s.drop(old)
	}
	s.nodes[id] = &node{p, file, uses}
	s.byPath[p] = id
	s.text += len(p)
}

// restore takes a node back as an earlier connection named it: the file's ID,
// how often the kernel looked it up, and its path, whose names are checked as
// those of a lookup are.
func (s *conn) restore(id uint64, d *decoder) error {
	file, uses, names := d.u64(), d.u64(), d.name()
	if d.bad || id <= 1 {
		return errMalformed
	}
	p := ""
	for n := range strings.SplitSeq(names, "/") {
		var err error
		if p, err = join(p, n); err != nil {
			return errMalformed
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.nodes[id] != nil {
		return errMalformed
	}
	s.add(id, p, file, uses)
	return nil
}

func (s *conn) path(id uint64) (string, error) {
	if id == 1 {
		return "", nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if n := s.nodes[id]; n != nil {
		return n.path, nil
	}
	return "", errno(estale)
}

func (s *conn) node(p string, a attr) uint64 {
	if p == "" {
		return 1
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if id, ok := s.byPath[p]; ok && s.nodes[id].id == a.id {
		s.nodes[id].uses++
		return id
	}
	s.last++
	s.add(s.last, p, a.id, 1)
	return s.last
}

func (s *conn) open(id uint64, p string, mode int) (uint64, *handle, error) {
	s.mu.Lock()
	full := len(s.handles) >= maxOpen
	s.mu.Unlock()
	if full { // maxRequests may pass at once
		return 0, nil, errno(emfile)
	}
	f, err := s.share.Root.OpenFile(native(p), mode, 0o644)
	if err != nil {
		return 0, nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last++
	h := &handle{node: id, f: f}
	s.handles[s.last] = h
	return s.last, h, nil
}

func (s *conn) attr(e *encoder, a attr) {
	e.u64(a.id)
	e.u64(a.size)
	e.u64((a.size + 511) / 512)
	for _, t := range []time.Time{a.atime, a.mtime, a.ctim} {
		e.u64(uint64(t.Unix()))
	}
	for _, t := range []time.Time{a.atime, a.mtime, a.ctim} {
		e.u32(uint32(t.Nanosecond()))
	}
	e.u32(a.mode)
	e.u32(a.nlink)
	e.u32(s.owner)
	e.u32(s.owner)
	e.u32(0)
	e.u32(4096)
	e.u32(0)
}

// entry describes p; its zero lifetimes make the guest ask again each time,
// so it sees what the host changed.
func (s *conn) entry(e *encoder, p string, a attr) (node uint64) {
	node = s.node(p, a)
	e.u64(node)
	e.b = append(e.b, make([]byte, 32)...)
	s.attr(e, a)
	return node
}

func (s *conn) handle(op uint32, id uint64, d *decoder, e *encoder) error {
	switch op {
	case fSymlink, fMknod, fLink:
		return errno(eperm)
	case fUnlink, fRmdir, fRename:
		s.tree.Lock()
		defer s.tree.Unlock()
	default:
		s.tree.RLock()
		defer s.tree.RUnlock()
	}
	root := s.share.Root
	if s.share.RO {
		switch op {
		case fSetattr, fMkdir, fUnlink, fRmdir, fRename, fWrite, fCreate:
			return errno(erofs)
		}
	}
	// Those that name a handle do not need the node's path.
	switch op {
	case fRead, fReaddir, fWrite, fFsync, fRelease, fReleasedir:
		return s.withHandle(op, d, e)
	}
	p, err := s.path(id)
	if err != nil {
		return err
	}
	switch op {
	case fLookup:
		// A name Windows cannot hold is not there; making one is an error.
		if n, _, _ := bytes.Cut(d.b, []byte{0}); !winname.Valid(string(n)) {
			return errno(enoent)
		}
		return s.child(e, p, d, func(string) error { return nil })
	case fMkdir:
		d.u64()
		return s.child(e, p, d, func(c string) error { return root.Mkdir(native(c), 0o755) })
	case fGetattr:
		flags, _, fh := d.u32(), d.u32(), d.u64()
		if d.bad {
			return errMalformed
		}
		a, err := stat(root, p)
		if err != nil { // deleted, but still open
			s.mu.Lock()
			h := s.handles[fh]
			if flags&1 == 0 || h == nil {
				h = nil
				for _, o := range s.handles {
					if o.node == id {
						h = o
					}
				}
			}
			s.mu.Unlock()
			if h == nil {
				return err
			}
			h.mu.Lock()
			a, err = statFile(h.f)
			h.mu.Unlock()
			if err != nil {
				return err
			}
		}
		e.u64(0)
		e.u64(0)
		s.attr(e, a)
		return nil
	case fSetattr:
		if err := s.setattr(p, d); err != nil {
			return err
		}
		a, err := stat(root, p)
		e.u64(0)
		e.u64(0)
		s.attr(e, a)
		return err
	case fReadlink:
		t, err := root.Readlink(native(p))
		e.b = append(e.b, strings.ReplaceAll(t, `\`, "/")...)
		return err
	case fUnlink, fRmdir:
		n := d.name()
		if d.bad {
			return errMalformed
		}
		c, err := join(p, n)
		if err != nil {
			return err
		}
		fi, err := root.Lstat(native(c))
		if err != nil {
			return err
		}
		if op == fUnlink && fi.IsDir() {
			return errno(eisdir)
		}
		if op == fRmdir && !fi.IsDir() {
			return errno(enotdir)
		}
		return root.Remove(native(c))
	case fRename:
		dir := d.u64()
		from, to := d.name(), d.name()
		if d.bad {
			return errMalformed
		}
		np, err := s.path(dir)
		if err != nil {
			return err
		}
		if from, err = join(p, from); err != nil {
			return err
		}
		if to, err = join(np, to); err != nil {
			return err
		}
		if err := root.Rename(native(from), native(to)); err != nil {
			return err
		}
		s.moved(from, to)
		return nil
	case fOpen, fOpendir:
		flags := d.u32()
		if d.bad {
			return errMalformed
		}
		mode, err := openMode(flags, s.share.RO)
		if err != nil {
			return err
		}
		fh, _, err := s.open(id, p, mode)
		e.u64(fh)
		e.u64(0)
		return err
	case fCreate:
		flags, _, _, _, name := d.u32(), d.u32(), d.u32(), d.u32(), d.name()
		if d.bad {
			return errMalformed
		}
		c, err := join(p, name)
		if err != nil {
			return err
		}
		mode, err := openMode(flags, false)
		if err != nil {
			return err
		}
		mode |= os.O_CREATE
		if flags&oExcl != 0 {
			mode |= os.O_EXCL
		}
		fh, h, err := s.open(0, c, mode)
		if err != nil {
			return err
		}
		h.mu.Lock()
		a, err := statFile(h.f)
		h.mu.Unlock()
		if err != nil {
			return err
		}
		n := s.entry(e, c, a)
		s.mu.Lock()
		h.node = n
		s.mu.Unlock()
		e.u64(fh)
		e.u64(0)
		return nil
	case fStatfs:
		total, free := freeSpace(root)
		for _, v := range []uint64{total / 4096, free / 4096, free / 4096, 0, 0} {
			e.u64(v)
		}
		e.u32(4096)
		e.u32(255)
		e.u32(4096)
		e.b = append(e.b, make([]byte, 28)...)
		return nil
	}
	return errno(enosys) // the kernel stops asking, or does it itself
}

// child runs do on the child of p that d names, then describes it.
func (s *conn) child(e *encoder, p string, d *decoder, do func(string) error) error {
	n := d.name()
	if d.bad {
		return errMalformed
	}
	c, err := join(p, n)
	if err != nil {
		return err
	}
	if err := do(c); err != nil {
		return err
	}
	a, err := stat(s.share.Root, c)
	if err != nil {
		return err
	}
	s.entry(e, c, a)
	return nil
}

// setattr changes a file's size and times. Modes are taken and not kept: a
// Windows folder has none.
func (s *conn) setattr(p string, d *decoder) error {
	const uid, gid, size, atime, mtime, fh, atimeNow, mtimeNow = 1 << 1, 1 << 2, 1 << 3, 1 << 4, 1 << 5, 1 << 6, 1 << 7, 1 << 8
	valid, _, handle, newSize, _ := d.u32(), d.u32(), d.u64(), d.u64(), d.u64()
	asec, msec, _ := d.u64(), d.u64(), d.u64()
	ansec, mnsec, _, _, _ := d.u32(), d.u32(), d.u32(), d.u32(), d.u32()
	newUID, newGID, _ := d.u32(), d.u32(), d.u32()
	if d.bad {
		return errMalformed
	}
	if valid&uid != 0 && newUID != s.owner || valid&gid != 0 && newGID != s.owner {
		return errno(eperm)
	}
	if valid&size != 0 {
		if newSize > 1<<62 {
			return errno(einval)
		}
		var f *os.File
		if valid&fh != 0 {
			s.mu.Lock()
			if h := s.handles[handle]; h != nil {
				f = h.f
			}
			s.mu.Unlock()
			if f == nil {
				return errno(estale)
			}
		} else {
			w, err := s.share.Root.OpenFile(native(p), os.O_WRONLY, 0)
			if err != nil {
				return err
			}
			defer w.Close()
			f = w
		}
		if err := f.Truncate(int64(newSize)); err != nil {
			return err
		}
	}
	if valid&(atime|mtime) == 0 {
		return nil
	}
	pick := func(on, now uint32, sec uint64, nsec uint32) time.Time {
		switch {
		case valid&on == 0:
			return time.Time{} // unchanged
		case valid&now != 0:
			return time.Now()
		}
		return time.Unix(int64(sec), int64(nsec%1e9))
	}
	return s.share.Root.Chtimes(native(p), pick(atime, atimeNow, asec, ansec), pick(mtime, mtimeNow, msec, mnsec))
}

func (s *conn) moved(from, to string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, n := range s.nodes {
		if rest, ok := strings.CutPrefix(n.path, from); ok && (rest == "" || rest[0] == '/') {
			if s.byPath[n.path] == id {
				delete(s.byPath, n.path)
			}
			s.text += len(to) - len(from)
			n.path = to + rest
			s.byPath[n.path] = id
		}
	}
}

func (s *conn) withHandle(op uint32, d *decoder, e *encoder) error {
	fh := d.u64()
	s.mu.Lock()
	h := s.handles[fh]
	if op == fRelease || op == fReleasedir {
		delete(s.handles, fh)
	}
	s.mu.Unlock()
	if h == nil {
		return errno(estale) // of an earlier connection
	}
	switch op {
	case fRelease, fReleasedir:
		h.mu.Lock()
		defer h.mu.Unlock()
		h.f.Close()
		return nil
	case fFsync:
		// Windows flushes no file open for reading alone, and need not.
		if err := h.f.Sync(); !errors.Is(err, fs.ErrPermission) {
			return err
		}
		return nil
	}
	off, n, how, _, flags, _ := d.u64(), d.u32(), d.u32(), d.u64(), d.u32(), d.u32()
	if d.bad {
		return errMalformed
	}
	if off > 1<<62 {
		return errno(einval)
	}
	n = min(n, maxData)
	switch op {
	case fRead:
		e.b = append(e.b, make([]byte, n)...)
		got, err := h.f.ReadAt(e.b[fOutHeader:], int64(off))
		e.b = e.b[:fOutHeader+got]
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	case fWrite:
		b := d.take(int(n))
		if d.bad {
			return errMalformed
		}
		if flags&oAppend != 0 && how&1 == 0 { // not of the page cache
			// The guest's idea of the end may be older than the host's writes.
			h.mu.Lock()
			defer h.mu.Unlock()
			end, err := h.f.Seek(0, io.SeekEnd)
			if err != nil {
				return err
			}
			off = uint64(end)
		}
		got, err := h.f.WriteAt(b, int64(off))
		e.u32(uint32(got))
		e.u32(0)
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if off != h.next {
		if _, err := h.f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		h.pending, h.next = nil, 0
	}
	for {
		if len(h.pending) == 0 {
			var err error
			if h.pending, err = h.f.ReadDir(256); err != nil && !errors.Is(err, io.EOF) {
				return err
			}
			if len(h.pending) == 0 {
				return nil
			}
		}
		name, t, kind := h.pending[0].Name(), h.pending[0].Type(), uint32(0)
		switch {
		case t.IsDir():
			kind = 4
		case t.IsRegular():
			kind = 8
		case t&fs.ModeSymlink != 0:
			kind = 10
		}
		if h.next >= off && kind != 0 && winname.Valid(name) {
			size := (24 + len(name) + 7) &^ 7
			if len(e.b)-fOutHeader+size > int(n) {
				return nil
			}
			at := len(e.b)
			e.u64(nameID(path.Join(strconv.FormatUint(h.node, 10), name)))
			e.u64(h.next + 1)
			e.u32(uint32(len(name)))
			e.u32(kind)
			e.b = append(e.b, name...)
			e.b = append(e.b, make([]byte, at+size-len(e.b))...)
		}
		h.pending = h.pending[1:]
		h.next++
	}
}

// Linux open flags.
const (
	oExcl   = 0o200
	oTrunc  = 0o1000
	oAppend = 0o2000
)

func openMode(linux uint32, ro bool) (int, error) {
	mode := os.O_RDONLY
	switch linux & 3 {
	case 1:
		mode = os.O_WRONLY
	case 2:
		mode = os.O_RDWR
	case 3:
		return 0, errno(einval)
	}
	if linux&oTrunc != 0 {
		if mode == os.O_RDONLY {
			mode = os.O_RDWR
		}
		mode |= os.O_TRUNC
	}
	if ro && mode != os.O_RDONLY {
		return 0, errno(erofs)
	}
	return mode, nil
}

func join(dir, name string) (string, error) {
	if !winname.Valid(name) {
		return "", errno(einval)
	}
	p := path.Join(dir, name)
	if len(name) > 255 || len(p) > maxPath {
		return "", errno(enametoolong)
	}
	return p, nil
}

// decoder reads a message's fields. After the first bad one every read
// returns a zero value and bad stays set.
type decoder struct {
	b   []byte
	bad bool
}

func (d *decoder) take(n int) []byte {
	if d.bad || n < 0 || n > len(d.b) {
		d.bad = true
		return nil
	}
	p := d.b[:n]
	d.b = d.b[n:]
	return p
}

func (d *decoder) u32() uint32 {
	if p := d.take(4); p != nil {
		return binary.LittleEndian.Uint32(p)
	}
	return 0
}

func (d *decoder) u64() uint64 {
	if p := d.take(8); p != nil {
		return binary.LittleEndian.Uint64(p)
	}
	return 0
}

// encoder appends a reply's fields.
type encoder struct{ b []byte }

func (e *encoder) u32(v uint32) { e.b = binary.LittleEndian.AppendUint32(e.b, v) }
func (e *encoder) u64(v uint64) { e.b = binary.LittleEndian.AppendUint64(e.b, v) }
