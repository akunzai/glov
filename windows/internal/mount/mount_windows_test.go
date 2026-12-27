package mount

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/akunzai/glov/windows/internal/share"
)

type client struct {
	t *testing.T
	c net.Conn
}

// outside is a folder to share, and one beside it that nothing may reach.
func outside(t *testing.T) (root *os.Root, dir, secret string) {
	t.Helper()
	top := t.TempDir()
	dir, secret = filepath.Join(top, "share"), filepath.Join(top, "secret")
	for _, d := range []string{dir, secret, filepath.Join(dir, "sub")} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(secret, "key"), []byte("top"), 0o600)
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello"), 0o600)
	os.WriteFile(filepath.Join(dir, "a.txt:hidden"), []byte("stream"), 0o600)
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	return root, dir, secret
}

func serve(t *testing.T, sh Share) *client {
	t.Helper()
	a, b := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		Serve(b, sh, 1500)
	}()
	t.Cleanup(func() { a.Close(); <-done })
	return &client{t, a}
}

func message(op uint32, node uint64, fields ...any) []byte {
	b := make([]byte, fInHeader)
	for _, f := range fields {
		switch v := f.(type) {
		case string:
			b = append(append(b, v...), 0)
		case uint32:
			b = binary.LittleEndian.AppendUint32(b, v)
		case uint64:
			b = binary.LittleEndian.AppendUint64(b, v)
		}
	}
	binary.LittleEndian.PutUint32(b, uint32(len(b)))
	binary.LittleEndian.PutUint32(b[4:], op)
	binary.LittleEndian.PutUint64(b[8:], 7)
	binary.LittleEndian.PutUint64(b[16:], node)
	return b
}

func (c *client) call(op uint32, node uint64, fields ...any) (uint32, *decoder) {
	c.t.Helper()
	return c.raw(message(op, node, fields...))
}

// raw sends one message and returns the answer's error and body.
func (c *client) raw(m []byte) (uint32, *decoder) {
	c.t.Helper()
	c.c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.c.Write(m); err != nil {
		c.t.Fatal(err)
	}
	h := make([]byte, fOutHeader)
	if _, err := io.ReadFull(c.c, h); err != nil {
		c.t.Fatal(err)
	}
	b := make([]byte, binary.LittleEndian.Uint32(h)-fOutHeader)
	io.ReadFull(c.c, b)
	return -binary.LittleEndian.Uint32(h[4:]), &decoder{b: b}
}

func TestNamesThatLeaveTheShareAreRefused(t *testing.T) {
	root, dir, secret := outside(t)
	exec.Command("cmd", "/c", "mklink", "/J", filepath.Join(dir, "junc"), secret).Run()
	links := os.Symlink(filepath.Join("..", "secret"), filepath.Join(dir, "link")) == nil
	c := serve(t, Share{Root: root})
	for _, n := range []string{"..", ".", "", "/", `..\secret\key`, "../secret/key", secret, `C:`, `\\?\C:\Windows`, `\\localhost\c$`,
		"a.txt:hidden", "a.txt::$DATA", "NUL", "nul.txt", "CON", "com1", "COM¹", "a.txt.", "a.txt ", "*", `junc\key`} {
		for what, m := range map[string][]any{
			"lookup": {uint32(fLookup), n},
			"create": {uint32(fCreate), uint32(0o102), uint32(0o644), uint32(0), uint32(0), n},
			"mkdir":  {uint32(fMkdir), uint32(0o755), uint32(0), n},
			"unlink": {uint32(fUnlink), n},
			"rename": {uint32(fRename), uint64(1), "a.txt", n},
		} {
			if e, _ := c.call(m[0].(uint32), 1, m[1:]...); e == 0 {
				t.Errorf("%s %q succeeded", what, n)
			}
		}
	}
	if e, _ := c.call(fLookup, 1, "junc"); e != enoent {
		t.Error("the junction shows", e)
	}
	if links {
		e, d := c.call(fLookup, 1, "link")
		if e != 0 {
			t.Fatal("link", e)
		}
		id := d.u64()
		if e, _ := c.call(fLookup, id, "key"); e == 0 {
			t.Error("looked through a link")
		}
		if e, _ := c.call(fOpendir, id, uint32(0), uint32(0)); e == 0 {
			t.Error("opened a link")
		}
		if e, _ := c.call(fMkdir, id, uint32(0o755), uint32(0), "made"); e == 0 {
			t.Error("made a folder through a link")
		}
	}
	for _, op := range []uint32{fSymlink, fMknod, fLink} {
		if e, _ := c.call(op, 1, "x", secret); e != eperm {
			t.Error("op", op, e)
		}
	}
	if e, _ := c.call(fGetattr, 12345, uint32(0), uint32(0), uint64(0)); e != estale {
		t.Error("unknown node", e)
	}
	got, _ := os.ReadDir(secret)
	if b, _ := os.ReadFile(filepath.Join(dir, "a.txt")); len(got) != 1 || string(b) != "hello" {
		t.Errorf("secret holds %v; a.txt %q", got, b)
	}
}

func TestLimitsAndReadOnly(t *testing.T) {
	root, _, _ := outside(t)
	c := serve(t, Share{Root: root})
	_, d := c.call(fLookup, 1, "a.txt")
	id, opened := d.u64(), 0
	for range maxOpen + 5 {
		if e, _ := c.call(fOpen, id, uint32(0), uint32(0)); e == 0 {
			opened++
		}
	}
	if opened != maxOpen {
		t.Errorf("%d open", opened)
	}
	ro := serve(t, Share{Root: root, RO: true})
	_, d = ro.call(fLookup, 1, "a.txt")
	id = d.u64()
	for _, flags := range []uint32{1, 2, 0o1000} {
		if e, _ := ro.call(fOpen, id, flags, uint32(0)); e != erofs {
			t.Error("open for writing", flags, e)
		}
	}
	for op, m := range map[uint32][]any{fUnlink: {"a.txt"}, fRename: {uint64(1), "a.txt", "b"}, fMkdir: {uint64(0), "d"}, fSetattr: {"x"}, fCreate: {"x"}} {
		if e, _ := ro.call(op, 1, m...); e != erofs {
			t.Error("op", op, e)
		}
	}
	for name, b := range map[string][]byte{"huge": {0xff, 0xff, 0xff, 0x7f}, "tiny": {1, 0, 0, 0}, "no name end": message(fLookup, 1, uint32(0x61616161)), "short rename": message(fRename, 1, uint32(1))} {
		c := serve(t, Share{Root: root})
		c.c.SetDeadline(time.Now().Add(3 * time.Second))
		go c.c.Write(append(b, make([]byte, max(0, fInHeader-len(b)))...))
		if _, err := c.c.Read(make([]byte, 1)); err != io.EOF && err != io.ErrClosedPipe {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func FuzzServe(f *testing.F) {
	f.Add(uint32(fLookup), uint64(1), []byte("a.txt\x00"))
	f.Add(uint32(fRename), uint64(1), []byte("\x01\x00\x00\x00\x00\x00\x00\x00a.txt\x00b\x00"))
	f.Fuzz(func(t *testing.T, op uint32, node uint64, b []byte) {
		root, _, secret := outside(t)
		c := serve(t, Share{Root: root})
		go io.Copy(io.Discard, c.c)
		c.c.SetDeadline(time.Now().Add(2 * time.Second))
		m := message(op%64, node%4, b)
		m = append(m[:fInHeader], b...)
		binary.LittleEndian.PutUint32(m, uint32(len(m)))
		c.c.Write(m)
		if got, _ := os.ReadDir(secret); len(got) != 1 {
			t.Fatal("reached outside")
		}
	})
}

func (c *client) lookup(dir uint64, name string) uint64 {
	c.t.Helper()
	e, d := c.call(fLookup, dir, name)
	if e != 0 {
		c.t.Fatalf("lookup %q: %d", name, e)
	}
	return d.u64()
}

func (c *client) open(id uint64, flags uint32) uint64 {
	c.t.Helper()
	e, d := c.call(fOpen, id, flags, uint32(0))
	if e != 0 {
		c.t.Fatalf("open: %d", e)
	}
	return d.u64()
}

func (c *client) write(fh, off uint64, flags uint32, s string) uint32 {
	m := message(fWrite, 0, fh, off, uint32(len(s)), uint32(0), uint64(0), flags, uint32(0))
	m = append(m, s...)
	binary.LittleEndian.PutUint32(m, uint32(len(m)))
	e, _ := c.raw(m)
	return e
}

func TestReadWriteRenameAndRemove(t *testing.T) {
	root, dir, _ := outside(t)
	c := serve(t, Share{Root: root})
	sub := c.lookup(1, "sub")
	e, d := c.call(fCreate, sub, uint32(2), uint32(0o644), uint32(0), uint32(0), "new.md")
	if e != 0 {
		t.Fatal("create", e)
	}
	file := d.u64()
	d.take(120)
	fh := d.u64()
	reading := c.open(file, 0)
	if e, _ := c.call(fFsync, file, reading, uint64(0)); e != 0 {
		t.Error("fsync of a file open for reading", e)
	}
	c.call(fRelease, file, reading, uint64(0), uint64(0))
	if e := c.write(fh, 0, 2, "hello"); e != 0 {
		t.Fatal("write", e)
	}
	// A renamed folder takes the nodes in it along. Windows renames none that
	// holds an open file.
	c.call(fRelease, file, fh, uint64(0), uint64(0))
	if e, _ := c.call(fRename, 1, uint64(1), "sub", "moved"); e != 0 {
		t.Fatal("rename", e)
	}
	fh = c.open(file, 0)
	if e, d := c.call(fRead, file, fh, uint64(1), uint32(100), uint32(0), uint64(0), uint32(0), uint32(0)); e != 0 || string(d.b) != "ello" {
		t.Errorf("read %d %q", e, d.b)
	}
	c.call(fRelease, file, fh, uint64(0), uint64(0))
	if b, _ := os.ReadFile(filepath.Join(dir, "moved", "new.md")); string(b) != "hello" {
		t.Errorf("the host has %q", b)
	}
	if e, _ := c.call(fRmdir, 1, "moved"); e != enotempty {
		t.Error("rmdir of a full folder", e)
	}
	if e, _ := c.call(fUnlink, sub, "new.md"); e != 0 {
		t.Error("unlink", e)
	}
	if e, _ := c.call(fRmdir, 1, "moved"); e != 0 {
		t.Error("rmdir", e)
	}
	if e, _ := c.call(fLookup, 1, "moved"); e != enoent {
		t.Error("still there", e)
	}
}

// The guest's kernel sends the offset it takes for the end, which the host's
// own writes may have moved.
func TestAnAppendLandsAfterWhatTheHostWrote(t *testing.T) {
	root, dir, _ := outside(t)
	c := serve(t, Share{Root: root})
	fh := c.open(c.lookup(1, "a.txt"), 1|oAppend)
	f, err := os.OpenFile(filepath.Join(dir, "a.txt"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(" host")
	f.Close()
	if e := c.write(fh, 5, 1|oAppend, " guest"); e != 0 {
		t.Fatal(e)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "a.txt")); string(b) != "hello host guest" {
		t.Errorf("%q", b)
	}
}

func TestANewConnectionKnowsOnlyRestoredNodes(t *testing.T) {
	root, _, secret := outside(t)
	old := serve(t, Share{Root: root})
	sub := old.lookup(1, "sub")
	fh := old.open(old.lookup(1, "a.txt"), 0)
	old.c.Close()

	c := serve(t, Share{Root: root})
	if e, _ := c.call(fOpendir, sub, uint32(0), uint32(0)); e != estale {
		t.Error("an unknown node", e)
	}
	if e, _ := c.call(fRead, 0, fh, uint64(0), uint32(9), uint32(0), uint64(0), uint32(0), uint32(0)); e != estale {
		t.Error("an old handle", e)
	}
	c.c.Write(message(fRestore, sub, uint64(1), uint64(1), "sub"))
	if e, _ := c.call(fOpendir, sub, uint32(0), uint32(0)); e != 0 {
		t.Error("a restored node", e)
	}
	// Forgotten as often as it was looked up, it is gone.
	c.c.Write(message(fForget, sub, uint64(1)))
	if e, _ := c.call(fOpendir, sub, uint32(0), uint32(0)); e != estale {
		t.Error("a forgotten node", e)
	}
	// A created file counts as looked up once, too.
	_, d := c.call(fCreate, 1, uint32(1), uint32(0o644), uint32(0), uint32(0), "once")
	made := d.u64()
	c.c.Write(message(fForget, made, uint64(1)))
	if e, _ := c.call(fOpen, made, uint32(0), uint32(0)); e != estale {
		t.Error("a created node stays after it was forgotten", e)
	}
	for _, p := range []string{"..", "../secret", "sub/../../secret", secret, "/", "", "sub//x", "NUL", "a.txt:hidden"} {
		c := serve(t, Share{Root: root})
		c.c.SetDeadline(time.Now().Add(3 * time.Second))
		c.c.Write(message(fRestore, 99, uint64(1), uint64(1), p))
		if _, err := c.c.Read(make([]byte, 1)); err == nil || os.IsTimeout(err) {
			t.Errorf("restore %q: %v", p, err)
		}
	}
}

func TestNodesAreBounded(t *testing.T) {
	s := &conn{nodes: map[uint64]*node{}, byPath: map[string]uint64{}}
	for i := range uint64(maxNodes + 10) {
		s.node(fmt.Sprint("f", i), attr{id: i})
	}
	if len(s.nodes) > maxNodes || len(s.byPath) > maxNodes {
		t.Error(len(s.nodes), len(s.byPath))
	}
	long := string(make([]byte, 4000))
	for i := range uint64(maxNodeText/4000 + 10) {
		s.node(fmt.Sprint(long, i), attr{id: i})
	}
	if s.text > maxNodeText+5000 {
		t.Error(s.text)
	}
}

func TestAFolderReplacedByALinkIsNotServed(t *testing.T) {
	_, dir, secret := outside(t)
	host, err := share.Canonical(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir, dir+"-old"); err != nil {
		t.Skip(err)
	}
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", dir, secret).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	a, b := net.Pipe()
	defer a.Close()
	if err := ServeShare(b, share.Share{Name: "s", HostPath: host, Mode: share.RW, Mount: true}, 0); err == nil || err == io.EOF {
		t.Error("served", err)
	}
}
