package peer

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/akunzai/glov/guest/internal/mirror"
	"github.com/akunzai/glov/guest/proto"
)

// host stands in for glovd and the Windows VM behind it: it serves the peer
// protocol over a folder of its own.
type host struct {
	t        *testing.T
	m        *mirror.Manager
	root     string
	requests []string
	params   []string
	output   []string
	code     int
	note     string
	refuse   *proto.Error
	failRead int // the sync.read, counted down, that fails
}

func newHost(t *testing.T) *host {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m := mirror.NewManager(filepath.Join(base, "state"), func(d string) error { return os.MkdirAll(d, 0o755) })
	return &host{t: t, m: m, root: filepath.Join(base, "there")}
}

func (h *host) dial() (io.ReadWriteCloser, error) {
	a, b := net.Pipe()
	go h.serve(b)
	return a, nil
}

func (h *host) serve(c net.Conn) {
	defer c.Close()
	send := func(v any) {
		body, _ := json.Marshal(v)
		proto.WriteFrame(c, body)
	}
	for {
		body, err := proto.ReadFrame(c)
		if err != nil {
			return
		}
		var m message
		if json.Unmarshal(body, &m) != nil {
			return
		}
		h.requests = append(h.requests, m.Method)
		h.params = append(h.params, string(m.Params))
		var res any = map[string]any{}
		switch m.Method {
		case "peer.list":
			res = map[string]any{"peers": []map[string]string{{"vm": "win", "state": "running"}}}
		case "peer.exec":
			if h.note != "" {
				res = map[string]string{"note": h.note}
			}
		case "peer.sync":
			res = map[string]any{"path": `C:\glov-peer\box\proj`}
		case "sync.manifest":
			var p mirror.ManifestParams
			json.Unmarshal(m.Params, &p)
			p.ID, p.Root, p.Recorded = "p", h.root, true
			res, err = h.m.Manifest(p)
		case "sync.apply":
			var p mirror.ApplyParams
			json.Unmarshal(m.Params, &p)
			p.ID, p.Root = "p", h.root
			res, err = h.m.Apply(p)
		case "sync.read":
			var p mirror.ReadParams
			json.Unmarshal(m.Params, &p)
			p.ID, p.Root = "p", h.root
			res, err = h.m.Read(p)
			if h.failRead--; h.failRead == 0 {
				return // the connection ends
			}
		}
		if h.refuse != nil {
			err = h.refuse
		}
		if err != nil {
			send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": proto.FromOS(err)})
			continue
		}
		send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": res})
		if m.Method == "peer.exec" {
			for _, o := range h.output {
				send(map[string]any{"jsonrpc": "2.0", "method": "exec.output", "params": map[string]any{"data": []byte(o)}})
			}
			send(map[string]any{"jsonrpc": "2.0", "method": "exec.exit", "params": map[string]any{"code": h.code}})
		}
	}
}

func (h *host) files() map[string]string { return readAll(h.t, h.root) }

func readAll(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			b, _ := os.ReadFile(p)
			rel, _ := filepath.Rel(dir, p)
			out[filepath.ToSlash(rel)] = string(b)
		}
		return nil
	})
	return out
}

func put(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func repo(t *testing.T, files map[string]string) string {
	t.Helper()
	// The developer's own settings, such as core.safecrlf, would apply.
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	dir := filepath.Join(t.TempDir(), "my proj")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	put(t, dir, files)
	gitIn(t, dir, "init", "-q")
	return dir
}

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	args = append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)
	if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

func (h *host) run(dir string, args ...string) (code int, stdout, stderr string) {
	var o, e bytes.Buffer
	code = Main(dir, args, h.dial, &o, &e)
	return code, o.String(), e.String()
}

func (h *host) want(files map[string]string) {
	h.t.Helper()
	if got := h.files(); !maps.Equal(got, files) {
		h.t.Fatalf("there: %v\nwant: %v", got, files)
	}
}

func TestSyncCopiesTheWorkingTreeAndLeavesIgnoredFilesAlone(t *testing.T) {
	h := newHost(t)
	dir := repo(t, map[string]string{".gitignore": "bin/\n*.log\n", "a.cs": "1", "src/b.cs": "2", "bin/local.dll": "x", "gone.cs": "3"})
	gitIn(t, dir, "add", "-A")
	gitIn(t, dir, "commit", "-qm", "x")
	put(t, dir, map[string]string{"a.cs": "changed, not committed", "new.cs": "untracked"})
	os.Remove(filepath.Join(dir, "gone.cs"))
	put(t, h.root, map[string]string{"Bin/built.dll": "keep", "src/obj.log": "keep", "old/stale.cs": "drop", "src/B.cs": "2 in other case"})

	code, out, errs := h.run(filepath.Join(dir, "src"), "sync", "win")
	if code != 0 || !strings.HasPrefix(out, `C:\glov-peer\box\proj: 4 written`) {
		t.Fatalf("exit %d: %s%s", code, out, errs)
	}
	if !strings.Contains(h.params[0], `"project":"my-proj"`) {
		t.Fatalf("params = %s", h.params[0])
	}
	got := h.files()
	delete(got, "src/B.cs") // the same file as src/b.cs where names ignore case
	delete(got, "src/b.cs")
	want := map[string]string{".gitignore": "bin/\n*.log\n", "a.cs": "changed, not committed", "new.cs": "untracked", "Bin/built.dll": "keep", "src/obj.log": "keep"}
	if !maps.Equal(got, want) {
		t.Fatalf("there: %v\nwant: %v", got, want)
	}
	if _, err := os.Stat(filepath.Join(h.root, "old")); !os.IsNotExist(err) {
		t.Fatal("the emptied folder is still there")
	}

	put(t, dir, map[string]string{"new.cs": "edited"})
	if _, out, errs = h.run(dir, "sync", "win"); !strings.Contains(out, "1 written (6 bytes), 0 deleted, 3 unchanged") {
		t.Fatalf("second sync: %s%s", out, errs)
	}
}

func TestSyncSendsAChangeMadeThereAgain(t *testing.T) {
	h := newHost(t)
	dir := repo(t, map[string]string{"a.cs": "mine"})
	h.run(dir, "sync", "win")
	put(t, h.root, map[string]string{"a.cs": "edited there"})
	h.run(dir, "sync", "win")
	h.want(map[string]string{"a.cs": "mine"})
}

func TestSyncSplitsALargeFile(t *testing.T) {
	h := newHost(t)
	big := strings.Repeat("0123456789abcdef", 2*applyChunk/16) // ends on a chunk boundary
	dir := repo(t, map[string]string{"big.bin": big, "empty": ""})
	if code, _, errs := h.run(dir, "sync", "win"); code != 0 {
		t.Fatal(errs)
	}
	h.want(map[string]string{"big.bin": big, "empty": ""})
}

func TestSyncSkipsLinksAndNamesWindowsRefuses(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs names and links Windows refuses")
	}
	h := newHost(t)
	dir := repo(t, map[string]string{"ok.txt": "ok", "aux.c": "x", "what?.txt": "x"})
	os.Symlink("/etc", filepath.Join(dir, "etc"))
	put(t, h.root, map[string]string{"etc/there": "left alone"})
	code, _, errs := h.run(dir, "sync", "win")
	if code != 0 || !strings.Contains(errs, "skipped etc: a symbolic link") || !strings.Contains(errs, "skipped aux.c: not a name Windows allows") {
		t.Fatalf("exit %d: %s", code, errs)
	}
	h.want(map[string]string{"ok.txt": "ok", "etc/there": "left alone"})
}

func TestSyncIncludesNestedRepositories(t *testing.T) {
	h := newHost(t)
	dir := repo(t, map[string]string{"a": "a"})
	put(t, dir, map[string]string{"lib/.gitignore": "obj/\n", "lib/x.cs": "x", "lib/obj/o": "o"})
	gitIn(t, filepath.Join(dir, "lib"), "init", "-q")
	put(t, h.root, map[string]string{"lib/obj/built": "keep", "lib/old.cs": "drop"})
	if code, _, errs := h.run(dir, "sync", "win"); code != 0 {
		t.Fatal(errs)
	}
	h.want(map[string]string{"a": "a", "lib/.gitignore": "obj/\n", "lib/x.cs": "x", "lib/obj/built": "keep"})
}

func TestSyncLeavesASubmoduleThatIsNotCheckedOutAlone(t *testing.T) {
	h := newHost(t)
	dir := repo(t, map[string]string{"a": "a"})
	sub := repo(t, map[string]string{"x": "x"})
	gitIn(t, sub, "add", ".")
	gitIn(t, sub, "commit", "-q", "-m", "x")
	gitIn(t, dir, "-c", "protocol.file.allow=always", "submodule", "--quiet", "add", sub, "sub")
	gitIn(t, dir, "submodule", "--quiet", "deinit", "-f", "sub")
	put(t, h.root, map[string]string{"sub/x": "x", "old": "drop"})
	for range 2 {
		if code, _, errs := h.run(dir, "sync", "win"); code != 0 {
			t.Fatal(errs)
		}
		if got := readAll(t, h.root); got["sub/x"] != "x" || got["a"] != "a" || got["old"] != "" {
			t.Fatalf("there: %v", got)
		}
		os.Remove(filepath.Join(dir, "sub")) // now not even its folder is here
	}
}

func TestSyncDeletesBelowAFolderThatWasAFile(t *testing.T) {
	h := newHost(t)
	dir := repo(t, map[string]string{"foo": "file"})
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "commit", "-q", "-m", "x")
	os.Remove(filepath.Join(dir, "foo"))
	put(t, dir, map[string]string{"foo/a": "a"})
	put(t, h.root, map[string]string{"foo/a": "a", "foo/b": "stale"})
	if code, _, errs := h.run(dir, "sync", "win"); code != 0 {
		t.Fatal(errs)
	}
	h.want(map[string]string{"foo/a": "a"})
}

func TestSyncNeedsARepository(t *testing.T) {
	h := newHost(t)
	for _, args := range [][]string{{"sync", "win"}, {"sync", "--project", "p", "win"}} {
		if code, _, errs := h.run(t.TempDir(), args...); code != 1 || !strings.Contains(errs, "repository") || len(h.requests) != 0 {
			t.Fatalf("%v: exit %d: %s", args, code, errs)
		}
	}
}

func TestExecStreamsOutputAndReturnsTheExitCode(t *testing.T) {
	h := newHost(t)
	h.output, h.code = []string{"one\r\n", "two"}, 3
	dir := repo(t, map[string]string{"src/a": "a"})
	code, out, errs := h.run(filepath.Join(dir, "src"), "exec", "win", "--", "dotnet", "test", "--no-build")
	if code != 3 || out != "one\r\ntwo" || errs != "" {
		t.Fatalf("exit %d, %q, %q", code, out, errs)
	}
	var p struct {
		VM   string   `json:"vm"`
		Cwd  string   `json:"cwd"`
		Argv []string `json:"argv"`
	}
	json.Unmarshal(jsontext.Value(h.params[0]), &p)
	if p.VM != "win" || p.Cwd != "src" || !slices.Equal(p.Argv, []string{"dotnet", "test", "--no-build"}) {
		t.Fatalf("params = %+v", p)
	}
	h.note = "an old\x1b[2J service"
	if code, _, errs := h.run(dir, "exec", "win", "--", "x"); code != 3 || !strings.HasPrefix(errs, "glov-peer: an old") || strings.Contains(errs, "\x1b") {
		t.Fatalf("exit %d with a note: %q", code, errs)
	}
	h.note, h.code = "", 0x100
	if code, _, _ := h.run(dir, "exec", "win", "--", "x"); code != 1 {
		t.Fatalf("exit %d for a code whose low byte is 0", code)
	}
}

func TestExecTellsItsOwnFailuresFromTheCommands(t *testing.T) {
	h := newHost(t)
	dir := repo(t, nil)
	h.refuse = proto.Errorf(proto.CodeOS, "no grant")
	if code, _, errs := h.run(dir, "exec", "win", "--", "x"); code != exitNotRun || errs != "glov-peer: no grant\n" {
		t.Fatalf("exit %d: %s", code, errs)
	}
	h.refuse = proto.Errorf(proto.CodeNoUser, "nobody")
	if code, _, _ := h.run(dir, "exec", "win", "--", "x"); code != exitNoUser {
		t.Fatalf("exit %d with nobody signed in", code)
	}
	if code, _, _ := h.run(dir, "exec", "win"); code != 2 {
		t.Fatalf("exit %d without a command", code)
	}
}

func TestCpBringsFilesAndFoldersBack(t *testing.T) {
	h := newHost(t)
	big := strings.Repeat("x", 1<<20)
	put(t, h.root, map[string]string{"src/TestResults/r.trx": "r", "src/TestResults/in/big": big, "src/other": "o"})
	dir := repo(t, map[string]string{"src/a": "a"})
	src := filepath.Join(dir, "src")

	if code, out, errs := h.run(src, "cp", "win:TestResults", "./"); code != 0 || !strings.HasPrefix(out, "2 files, ") {
		t.Fatalf("exit %d: %s%s", code, out, errs)
	}
	if code, _, errs := h.run(src, "cp", `win:TestResults\r.trx`, "new.trx"); code != 0 {
		t.Fatal(errs)
	}
	if code, _, errs := h.run(dir, "cp", "win:src/other", "src"); code != 0 {
		t.Fatal(errs)
	}
	want := map[string]string{"a": "a", "TestResults/r.trx": "r", "TestResults/in/big": big, "new.trx": "r", "other": "o"}
	if got := readAll(t, src); !maps.Equal(got, want) {
		t.Fatalf("copied %v", slices.Sorted(maps.Keys(got)))
	}
	if code, _, _ := h.run(dir, "cp", "win:nothing", "."); code != 1 {
		t.Fatalf("exit %d for a missing file", code)
	}
}

func TestCpCutShortKeepsTheOldFile(t *testing.T) {
	h := newHost(t)
	put(t, h.root, map[string]string{"f": strings.Repeat("x", 2<<20)})
	dir := repo(t, map[string]string{"f": "old"})
	if err := os.Chmod(filepath.Join(dir, "f"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.failRead = 2
	if code, _, _ := h.run(dir, "cp", "win:f", "."); code == 0 {
		t.Fatal("no failure")
	}
	got := readAll(t, dir)
	maps.DeleteFunc(got, func(p, _ string) bool { return strings.HasPrefix(p, ".git/") })
	if got["f"] != "old" || len(got) != 1 {
		t.Fatalf("left %v", slices.Sorted(maps.Keys(got)))
	}
	h.failRead = 0
	if code, _, errs := h.run(dir, "cp", "win:f", "."); code != 0 {
		t.Fatal(errs)
	}
	fi, err := os.Stat(filepath.Join(dir, "f"))
	if err != nil || fi.Size() != 2<<20 || runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("%v, %v", fi, err)
	}
	if err := os.Symlink("g", filepath.Join(dir, "link")); err != nil {
		t.Skip(err)
	}
	put(t, dir, map[string]string{"g": "old"})
	put(t, h.root, map[string]string{"link": "new"})
	h.run(dir, "cp", "win:link", ".")
	if b, _ := os.ReadFile(filepath.Join(dir, "g")); string(b) != "new" {
		t.Fatalf("written through the link: %q", b)
	}
}

func TestCpNeverLeavesEitherFolder(t *testing.T) {
	h := newHost(t)
	dir := repo(t, map[string]string{"src/a": "a"})
	for _, p := range []string{"win:../../x", `win:..\..\x`, `win:C:\Windows\win.ini`, "win:/etc/passwd"} {
		if code, _, errs := h.run(filepath.Join(dir, "src"), "cp", p, "."); code != 1 || !strings.Contains(errs, "outside the project's folder") {
			t.Errorf("%s: exit %d: %s", p, code, errs)
		}
	}
	if len(h.requests) != 0 {
		t.Fatalf("requests = %v", h.requests)
	}
	// A link here cannot lead a name from there out of the destination.
	outside := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "out", "d"), 0o755)
	if err := os.Symlink(outside, filepath.Join(dir, "out", "d", "evil")); err != nil {
		t.Skip(err)
	}
	put(t, h.root, map[string]string{"d/evil/x": "x"})
	h.run(dir, "cp", "win:d", "out")
	if got := readAll(t, outside); len(got) != 0 {
		t.Fatalf("written outside: %v", got)
	}
}

func TestCpBringsNoRepositoryBack(t *testing.T) {
	h := newHost(t)
	dir := repo(t, map[string]string{"a": "a"})
	before := readAll(t, dir)
	put(t, h.root, map[string]string{"out/.GIT/config": "evil", "out/x/.git": "gitdir: evil", "out/r": "r", ".git/config": "evil",
		"out/bare/HEAD": "ref: x", "out/bare/config": "evil", "out/bare/commondir": "../c"})
	code, _, errs := h.run(dir, "cp", "win:out", ".")
	if code != 1 || strings.Count(errs, "a git repository is never copied") != 3 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	h.run(dir, "cp", "--project", filepath.Base(dir), "win:.", "..")
	for _, p := range []string{"win:.git/config", "win:out/bare"} {
		if code, _, _ := h.run(dir, "cp", p, "."); code != 1 {
			t.Fatalf("%s: exit %d", p, code)
		}
	}
	got := readAll(t, dir)
	for _, p := range []string{"out/r"} {
		if got[p] != "r" {
			t.Fatalf("copied %v", got)
		}
		delete(got, p)
	}
	if !maps.Equal(got, before) {
		t.Fatalf("copied %v", slices.Sorted(maps.Keys(got)))
	}
}

func TestSyncRunsNoProgramANestedRepositoryNames(t *testing.T) {
	h := newHost(t)
	dir := repo(t, map[string]string{"a": "a"})
	put(t, repoAt(t, filepath.Join(dir, "sub")), map[string]string{"b": "b"})
	marker := filepath.Join(t.TempDir(), "ran")
	gitIn(t, filepath.Join(dir, "sub"), "config", "core.fsmonitor", "touch '"+marker+"'; false")
	if code, _, errs := h.run(dir, "sync", "win"); code != 0 {
		t.Fatal(errs)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("ran the program named by core.fsmonitor")
	}
}

func repoAt(t *testing.T, dir string) string {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, dir, "init", "-q")
	return dir
}

func TestMessagesCannotDriveTheTerminal(t *testing.T) {
	h := newHost(t)
	h.refuse = &proto.Error{Code: 1, Message: "\x1b]52;c;eA==\a"}
	if _, _, errs := h.run(repo(t, map[string]string{"a": "a"}), "sync", "win"); strings.ContainsAny(errs, "\x1b\a") {
		t.Fatalf("%q", errs)
	}
}

func TestList(t *testing.T) {
	if code, out, _ := newHost(t).run(t.TempDir(), "list"); code != 0 || out != "win  running\n" {
		t.Fatalf("exit %d: %q", code, out)
	}
}

func TestWindowsPath(t *testing.T) {
	for p, want := range map[string]bool{
		"a/b.txt": true, "console.log": true, "com10": true, ".env": true,
		"a/CON": false, "nul.txt": false, "com1": false, "a.": false, "a /b": false, "a:b": false, `a\b`: false, "a\tb": false,
	} {
		if windowsPath(p) != want {
			t.Errorf("windowsPath(%q) = %v", p, !want)
		}
	}
}
