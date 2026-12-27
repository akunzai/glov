package peer

import (
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"unicode"

	"github.com/akunzai/glov/guest/proto"
)

// Command is the name glov-peer is installed under, a link to the Guest
// Service's binary.
const Command = "glov-peer"

const usage = `usage: glov-peer <command> [--project <name>] ...

Use the Windows VM the owner of this isolated VM allowed (glov peer allow, on the host).

  list                          the VMs this one may use, and whether they run
  sync <vm>                     make the project's folder there a copy of this git working tree,
                                uncommitted changes included; .git and ignored files are neither
                                copied nor deleted, other files that exist only there are deleted
  exec <vm> -- <command> ...    run a command there, in the folder matching this one, as the
                                signed-in user; its output is shown live and its exit code returned
  cp <vm>:<path> <destination>  copy a file or folder back, by its path in the project's folder

The project's folder is C:\glov-peer\<this vm>\<project>; <project> is the name of the git
repository's folder unless --project names it. No shell is involved in exec: write
"exec <vm> -- cmd /c ..." or "-- pwsh -Command ..." for one. It has no standard input.
exec exits with 75 while nobody is signed in there (a minute after a boot), and with 125 when
the command could not be run.
`

const (
	exitNoUser = 75  // as glov exec
	exitNotRun = 125 // exec: glov-peer's own failure, not the command's
)

// usageError asks for the usage text.
type usageError struct{ error }

// printable escapes control characters in text that may come from the other VM,
// which could otherwise drive the terminal.
func printable(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r == '\n' || unicode.IsPrint(r) {
			b.WriteRune(r)
		} else {
			fmt.Fprintf(&b, `\u{%x}`, r)
		}
	}
	return b.String()
}

func asRemote(err error) error {
	if e, ok := errors.AsType[*proto.Error](err); ok {
		return &remoteError{errors.New(e.Message)}
	}
	return err
}

// Main runs glov-peer in dir with args and returns its exit status. dial
// connects to HostPort.
func Main(dir string, args []string, dial func() (io.ReadWriteCloser, error), stdout, stderr io.Writer) int {
	if len(args) == 0 || slices.Contains([]string{"help", "-h", "--help"}, args[0]) {
		fmt.Fprint(stdout, usage)
		return 0
	}
	code, err := run(dir, args[0], args[1:], dial, stdout, stderr)
	if err == nil {
		return code
	}
	if e, ok := errors.AsType[*proto.Error](err); ok {
		fmt.Fprintf(stderr, "glov-peer: %s\n", printable(e.Message))
		if e.Code == proto.CodeNoUser {
			return exitNoUser
		}
	} else {
		fmt.Fprintf(stderr, "glov-peer: %s\n", printable(err.Error()))
	}
	if _, ok := errors.AsType[usageError](err); ok {
		fmt.Fprint(stderr, "\n", usage)
		return 2
	}
	if args[0] == "exec" {
		return exitNotRun
	}
	return 1
}

func run(dir, command string, args []string, dial func() (io.ReadWriteCloser, error), stdout, stderr io.Writer) (int, error) {
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	name := flags.String("project", "", "")
	if err := flags.Parse(args); err != nil {
		return 0, usageError{err}
	}
	args = flags.Args()
	want := map[string]int{"list": 0, "sync": 1, "exec": 1, "cp": 2}
	n, known := want[command]
	if !known {
		return 0, usageError{fmt.Errorf("no command %q", command)}
	}
	if len(args) < n || (command != "exec" && len(args) > n) {
		return 0, usageError{fmt.Errorf("%s takes %d argument(s)", command, n)}
	}
	open := func() (*session, error) {
		c, err := dial()
		if err != nil {
			return nil, fmt.Errorf("no answer from glovd on the host: this VM is not isolated, or glov on the host is older than glov-peer (%w)", err)
		}
		return &session{rwc: c}, nil
	}

	if command == "list" {
		s, err := open()
		if err != nil {
			return 0, err
		}
		defer s.rwc.Close()
		return 0, list(s, stdout)
	}
	p, err := findProject(dir, *name)
	if err != nil {
		return 0, err
	}
	to := target{VM: args[0], Project: p.name}
	switch command {
	case "sync":
		if p.top == "" {
			return 0, errors.New("sync copies a git working tree: run it in the project's repository")
		}
		t, err := readTree(p.top)
		if err != nil {
			return 0, err
		}
		s, err := open()
		if err != nil {
			return 0, err
		}
		defer s.rwc.Close()
		res, err := syncTree(s, t, to)
		if err != nil {
			return 0, err
		}
		return reportSync(res, t, stdout, stderr), nil

	case "exec":
		argv := args[1:]
		if len(argv) > 0 && argv[0] == "--" {
			argv = argv[1:]
		}
		if len(argv) == 0 {
			return 0, usageError{errors.New("give a command after --")}
		}
		s, err := open()
		if err != nil {
			return 0, err
		}
		defer s.rwc.Close()
		return execute(s, to, p.sub, argv, stdout, stderr)

	default: // cp
		vm, from, ok := strings.Cut(args[0], ":")
		if !ok {
			return 0, usageError{errors.New("cp copies from the other VM only (<vm>:<path>); sync brings files there")}
		}
		to.VM = vm
		rel, err := inProject(p.sub, from)
		if err != nil {
			return 0, err
		}
		s, err := open()
		if err != nil {
			return 0, err
		}
		defer s.rwc.Close()
		dest := args[1]
		if !strings.HasPrefix(dest, "/") {
			dest = dir + "/" + dest
		}
		res, err := copyBack(s, to, rel, dest)
		if err != nil {
			return 0, err
		}
		fmt.Fprintf(stdout, "%d files, %d bytes\n", res.files, res.bytes)
		for _, f := range res.failed {
			fmt.Fprintf(stderr, "not copied: %s\n", printable(f))
		}
		return min(len(res.failed), 1), nil
	}
}

func list(s *session, stdout io.Writer) error {
	var res struct {
		Peers []struct {
			VM    string `json:"vm"`
			State string `json:"state"`
		} `json:"peers"`
	}
	if err := s.call("peer.list", struct{}{}, &res); err != nil {
		return err
	}
	if len(res.Peers) == 0 {
		fmt.Fprintln(stdout, "no VM is allowed: the owner runs glov peer allow on the host")
	}
	for _, p := range res.Peers {
		fmt.Fprintf(stdout, "%s  %s\n", p.VM, p.State)
	}
	return nil
}

const listLimit = 20

func reportSync(res *syncResult, t *tree, stdout, stderr io.Writer) int {
	fmt.Fprintf(stdout, "%s: %d written (%d bytes), %d deleted, %d unchanged\n", res.path, res.written, res.bytes, res.deleted, res.unchanged)
	for i, p := range slices.Sorted(maps.Keys(t.skipped)) {
		if i == listLimit {
			fmt.Fprintf(stderr, "... and %d more skipped\n", len(t.skipped)-i)
			break
		}
		fmt.Fprintf(stderr, "skipped %s: %s\n", printable(p), t.skipped[p])
	}
	for i, f := range res.failures {
		if i == listLimit {
			fmt.Fprintf(stderr, "... and %d more failed\n", len(res.failures)-i)
			break
		}
		hint := ""
		if f.Locked {
			hint = " (a program there may hold it: close it, then sync again)"
		}
		fmt.Fprintf(stderr, "failed %s: %s%s\n", printable(f.Path), printable(f.Message), hint)
	}
	return min(len(res.failures), 1)
}

// execute runs argv and copies its output until it exits. Ending this process
// (Ctrl+C) closes the connection, upon which glovd stops the command.
func execute(s *session, to target, cwd string, argv []string, stdout, stderr io.Writer) (int, error) {
	var started struct {
		Note string `json:"note"`
	}
	err := s.call("peer.exec", struct {
		target
		Cwd  string   `json:"cwd"`
		Argv []string `json:"argv"`
	}{to, cwd, argv}, &started)
	if err != nil {
		return 0, err
	}
	if started.Note != "" {
		fmt.Fprintf(stderr, "glov-peer: %s\n", printable(started.Note))
	}
	for {
		m, err := s.read()
		if err != nil {
			return 0, err
		}
		var p struct {
			Data  []byte `json:"data"`
			Code  int    `json:"code"`
			Error string `json:"error"`
		}
		if err := json.Unmarshal(m.Params, &p); err != nil {
			return 0, err
		}
		switch m.Method {
		case "exec.output":
			if _, err := stdout.Write(p.Data); err != nil {
				return 0, err
			}
		case "exec.exit":
			if p.Error != "" {
				return 0, errors.New(p.Error)
			}
			// Only the low 8 bits reach the caller: a failure stays one.
			if p.Code != 0 && p.Code&0xff == 0 {
				return 1, nil
			}
			return p.Code & 0xff, nil
		}
	}
}

// Getwd is the directory glov-peer runs in, for Main.
func Getwd() string {
	d, err := os.Getwd()
	if err != nil {
		return "."
	}
	return d
}
