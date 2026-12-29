// glov is glov's command-line client on Windows. It drives glovd over
// its control pipe; `glov host install` sets glovd up.
package main

import (
	"cmp"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/harness"
	"github.com/akunzai/glov/windows/internal/project"
	"github.com/akunzai/glov/windows/internal/share"
	"github.com/akunzai/glov/windows/internal/vmname"
)

// Exit codes match the macOS glov: 1 for a failed command, 64 (EX_USAGE) for
// a command line it cannot parse.
const (
	exitFailure = 1
	exitUsage   = 64
)

// command is one parsed command line.
type command struct {
	// "help", "version", "service <host verb>" or "vm <verb>".
	name  string
	vm    string
	cache string
	// force is vm stop's and vm delete's --force; yes is vm delete's --yes.
	force, yes bool
	// reviewed is the commit of vm land's --yes=COMMIT.
	reviewed string
	// state and timeout are vm wait's and vm reboot's (seconds, 0 for the
	// default).
	state   string
	timeout float64
	// exec is exec's; VM is set too.
	exec api.ExecParams
	// sshExtra is what glov ssh passes on to ssh.
	sshExtra []string
	// src and dst are cp's.
	src, dst cpPath
	// create holds vm create's options; VM is set too.
	create api.CreateParams
	// share is share add's (HostPath as given) and names the share of
	// share remove and share status.
	share share.Share
	// ref, verify and watch are share sync's and share status's.
	ref           string
	verify, watch bool
	// output and maxWidth are vm screenshot's.
	output   string
	maxWidth int
	// readOnly and logFPS are view's.
	readOnly, logFPS bool
	// noStart is vm create's --no-start.
	noStart bool
	// noSessions is vm create's --no-sessions: with --harness, no
	// conversation records share.
	noSessions bool
	// harnesses and noHostConfig are vm harness install's --harness and
	// --no-host-config (add's too, with the one harness it adds).
	harnesses    []string
	noHostConfig bool
	// with is vm harness install's --with: tools besides the usual ones.
	with []string
	// json is stats' --json; topic is guide's.
	json  bool
	topic string
	// peer is the Windows VM of glov peer allow and remove.
	peer string
	// hosts, denied, lines and on are glov egress's (watch is log's
	// --follow; glov peer log has it and lines too).
	hosts  []string
	denied bool
	lines  int
	on     bool
	// names are glov secret's secret names (one, except for grant and
	// revoke); argv is source's command.
	names []string
	argv  []string
	// private is egress allow's --private; egress is vm configure's
	// --egress (open or restricted); allowPlain is --allow-plain-secrets.
	private    bool
	egress     string
	allowPlain bool
	// file is vm trust add's PEM file; names[0] is its name.
	file string
	// forge is secret set's and source's --forge; repos and repoAction are
	// secret repos' repositories and add, remove or list.
	forge      string
	repos      []string
	repoAction string
	// upgrade is glov host upgrade's; cache is its --cache too.
	upgrade upgradeOptions
	// agent is glov claude's (codex's, agy's); egress and allowPlain are
	// its --egress and --allow-plain-secrets for a new VM.
	agent agentOptions
	// remote is where the command's glovd is, if not on this PC.
	remote remoteOptions
}

type usageError string

func (e usageError) Error() string { return string(e) }

// regrouped maps the grouped spelling a user types to the top-level word parse dispatches on.
// The words on the right are not commands themselves: parse rejects them as typed.
func regrouped(args []string) ([]string, error) {
	if len(args) == 0 {
		return args, nil
	}
	rest := args[1:]
	switch args[0] {
	case "service", "guest", "harness", "stats", "trust":
		return nil, usageError(fmt.Sprintf("unknown command %q", args[0]))
	case "host":
		return append([]string{"service"}, rest...), nil
	case "vm":
		if len(rest) > 0 && (rest[0] == "guest" || rest[0] == "harness" || rest[0] == "stats" || rest[0] == "trust") {
			return rest, nil
		}
	}
	return args, nil
}

func parse(args []string) (command, error) {
	remote, args, err := cutRemote(args)
	if err != nil {
		return command{}, err
	}
	cmd, err := parseLocal(args)
	if err != nil || remote.host == "" || cmd.name == "help" {
		return cmd, err
	}
	if !slices.Contains(remoteCommands, cmd.name) {
		return command{}, usageError(fmt.Sprintf("glov %s is not supported with --remote, only %s: run it on %s", strings.Join(args[:min(2, len(args))], " "), strings.Join(remoteCommands, ", "), remote.host))
	}
	cmd.remote = remote
	return cmd, nil
}

// parseLocal parses a command line without the options of remoteOptions.
func parseLocal(args []string) (command, error) {
	if page, ok, err := helpRequest(args); err != nil || ok {
		cmd := command{name: "help"}
		if page != "" {
			cmd.names = []string{page}
		}
		return cmd, err
	}
	args, err := regrouped(args)
	if err != nil {
		return command{}, err
	}
	switch args[0] {
	case "version", "-v", "--version":
		return command{name: "version"}, nil
	case "mcp":
		if len(args) > 1 {
			return command{}, usageError("usage: glov mcp")
		}
		return command{name: "mcp"}, nil
	case "relay":
		if len(args) > 1 {
			return command{}, usageError("usage: glov relay")
		}
		return command{name: "relay"}, nil
	case "view":
		rest, readOnly := flag(args[1:], "read-only")
		rest, logFPS := flag(rest, "log-fps")
		if len(rest) != 1 || rest[0] == "" || strings.HasPrefix(rest[0], "-") {
			return command{}, usageError("usage: glov view <vm> [--read-only] [--log-fps]")
		}
		return command{name: "view", vm: rest[0], readOnly: readOnly, logFPS: logFPS}, nil
	case "service":
		if len(args) >= 2 && (args[1] == "upgrade" || args[1] == "update") {
			return parseUpgrade(args[2:])
		}
		if len(args) < 2 || !slices.Contains([]string{"install", "uninstall", "install-broker", "uninstall-broker"}, args[1]) {
			return command{}, usageError("usage: glov host install|uninstall|install-broker|uninstall-broker|upgrade")
		}
		cmd := command{name: "service " + args[1]}
		if args[1] != "install" {
			if len(args) > 2 {
				return command{}, usageError("usage: glov host " + args[1])
			}
			return cmd, nil
		}
		pos, err := options(args[2:], map[string]func(string) error{
			"cache": func(v string) error { cmd.cache = v; return nil },
		})
		if err != nil || len(pos) > 0 {
			return command{}, usageError("usage: glov host install [--cache DIR]")
		}
		return cmd, nil
	case "vm":
		if len(args) < 2 {
			return command{}, usageError("usage: glov vm create|list|status")
		}
		switch args[1] {
		case "create", "configure", "config":
			verb := map[string]string{"create": "create", "configure": "configure", "config": "configure"}[args[1]]
			cmd := command{name: "vm " + verb}
			opts := sizeOptions(&cmd.create)
			opts["egress"] = func(v string) error {
				if v != "open" && v != "restricted" {
					return fmt.Errorf("--egress %s: want open or restricted", v)
				}
				cmd.egress = v
				return nil
			}
			synopsis := "<vm> [--cpus N] [--memory SIZE] [--disk-size SIZE] | <vm> --egress open|restricted [--allow-plain-secrets]"
			rest := args[2:]
			if verb == "configure" {
				rest, cmd.allowPlain = flag(rest, "allow-plain-secrets")
			}
			if verb == "create" {
				// glovd makes every VM isolated; --isolated stays accepted.
				rest, cmd.create.Isolated = flag(rest, "isolated")
				rest, cmd.noStart = flag(rest, "no-start")
				rest, cmd.noSessions = flag(rest, "no-sessions")
				var err error
				if rest, cmd.create.Harnesses, err = repeated(rest, "harness"); err != nil {
					return command{}, err
				}
				for _, h := range cmd.create.Harnesses {
					if _, err := harness.Named(h); err != nil {
						return command{}, usageError("--harness " + err.Error())
					}
				}
				opts["distro"] = func(v string) error {
					if !slices.Contains(api.Distros, v) {
						return fmt.Errorf("--distro %s: want one of %s", v, strings.Join(api.Distros, ", "))
					}
					cmd.create.Distro = v
					return nil
				}
				opts["os"] = func(v string) error {
					switch v {
					case api.Windows:
						cmd.create.OS = v
					case "linux":
					default:
						return fmt.Errorf("--os %s: want linux or windows", v)
					}
					return nil
				}
				for name, to := range map[string]*string{"language": &cmd.create.Language, "edition": &cmd.create.Edition, "time-zone": &cmd.create.TimeZone} {
					opts[name] = func(v string) error { *to = v; return nil }
				}
				opts["storage"] = func(v string) error { cmd.create.Storage = v; return nil }
				synopsis = "<vm> [--distro " + strings.Join(api.Distros, "|") + "] [--harness <name>]... [--egress open|restricted] [--no-start] [--no-sessions] [--cpus N] [--memory SIZE] [--disk-size SIZE] [--storage DIR], or <vm> --os windows [--language TAG] [--edition Professional|Core] [--time-zone ID] [--no-start] [--cpus N] [--memory SIZE] [--disk-size SIZE] [--storage DIR]"
			}
			pos, err := options(rest, opts)
			if err != nil {
				return command{}, usageError(err.Error())
			}
			if len(pos) != 1 {
				return command{}, usageError("usage: glov vm " + verb + " " + synopsis)
			}
			sized := cmd.create.CPUs != 0 || cmd.create.MemoryMiB != 0 || cmd.create.DiskGiB != 0
			switch {
			case verb == "create":
				c := &cmd.create
				c.Open = cmd.egress == "open"
				if c.OS == api.Windows && (c.Distro != "" || c.Isolated || cmd.egress != "" || len(c.Harnesses) > 0 || cmd.noSessions) {
					return command{}, usageError("glov vm create: --distro, --isolated, --egress, --harness and --no-sessions are for a Linux VM; a Windows VM (--os windows) reaches the internet directly")
				}
				if c.OS != api.Windows && (c.Language != "" || c.Edition != "" || c.TimeZone != "") {
					return command{}, usageError("glov vm create: --language, --edition and --time-zone go with --os windows")
				}
			case !sized && cmd.egress == "":
				return command{}, usageError("glov vm configure: pass at least one of --cpus, --memory, --disk-size or --egress")
			case sized && cmd.egress != "":
				return command{}, usageError("glov vm configure: pass --egress on its own: it applies to a running VM, the other options need it stopped")
			case cmd.allowPlain && cmd.egress != "open":
				return command{}, usageError("--allow-plain-secrets goes with --egress open")
			}
			cmd.vm, cmd.create.VM = pos[0], pos[0]
			return cmd, nil
		case "delete", "rm":
			rest, yes := flag(args[2:], "yes")
			rest, y := flag(rest, "y")
			rest, force := flag(rest, "force")
			if len(rest) != 1 || strings.HasPrefix(rest[0], "-") {
				return command{}, usageError("usage: glov vm delete <vm> [--force] [--yes]")
			}
			return command{name: "vm delete", vm: rest[0], yes: yes || y, force: force}, nil
		case "console":
			rest, follow := flag(args[2:], "follow")
			rest, f := flag(rest, "f")
			if len(rest) != 1 || rest[0] == "" || strings.HasPrefix(rest[0], "-") {
				return command{}, usageError("usage: glov vm console <vm> [--follow]")
			}
			return command{name: "vm console", vm: rest[0], watch: follow || f}, nil
		case "screenshot":
			rest := slices.Clone(args[2:])
			if i := slices.Index(rest, "-o"); i >= 0 {
				rest[i] = "--output"
			}
			cmd := command{name: "vm screenshot"}
			pos, err := options(rest, map[string]func(string) error{
				"output": func(v string) error { cmd.output = v; return nil },
				"max-width": func(v string) (err error) {
					if cmd.maxWidth, err = strconv.Atoi(v); err != nil || cmd.maxWidth < 1 {
						return fmt.Errorf("--max-width %s: want a positive number", v)
					}
					return nil
				},
			})
			if err != nil {
				return command{}, usageError("glov vm screenshot: " + err.Error())
			}
			if len(pos) != 1 || pos[0] == "" || cmd.output == "" {
				return command{}, usageError("usage: glov vm screenshot <vm> -o <file> [--max-width N]")
			}
			cmd.vm = pos[0]
			return cmd, nil
		case "land":
			reviewed := ""
			rest, err := options(args[2:], map[string]func(string) error{"yes": func(v string) error {
				if reviewed = strings.ToLower(v); !project.FullCommit(reviewed) {
					return fmt.Errorf("--yes takes a full commit hash, not %q", v)
				}
				return nil
			}})
			if err != nil {
				return command{}, usageError(err.Error() + "\nusage: glov vm land <vm> [<branch>] [--yes=COMMIT], with the guest's commit you reviewed: run it without --yes to see it")
			}
			if len(rest) < 1 || len(rest) > 2 || rest[0] == "" || strings.HasPrefix(rest[0], "-") || (len(rest) == 2 && strings.HasPrefix(rest[1], "-")) {
				return command{}, usageError("usage: glov vm land <vm> [<branch>] [--yes=COMMIT]")
			}
			cmd := command{name: "vm land", vm: rest[0], reviewed: reviewed}
			if len(rest) == 2 {
				cmd.ref = rest[1]
			}
			return cmd, nil
		case "fetch":
			if len(args) != 3 || args[2] == "" || strings.HasPrefix(args[2], "-") {
				return command{}, usageError("usage: glov vm fetch <vm>")
			}
			return command{name: "vm fetch", vm: args[2]}, nil
		case "list", "ls":
			if len(args) == 2 {
				return command{name: "vm list"}, nil
			}
			return command{}, usageError("usage: glov vm list")
		case "status", "start", "reset":
			if len(args) == 3 && args[2] != "" && !strings.HasPrefix(args[2], "-") {
				return command{name: "vm " + args[1], vm: args[2]}, nil
			}
			return command{}, usageError("usage: glov vm " + args[1] + " <vm>")
		case "stop":
			rest, force := flag(args[2:], "force")
			if len(rest) != 1 || strings.HasPrefix(rest[0], "-") {
				return command{}, usageError("usage: glov vm stop <vm> [--force]")
			}
			return command{name: "vm stop", vm: rest[0], force: force}, nil
		case "reboot", "wait":
			cmd := command{name: "vm " + args[1]}
			pos, err := options(args[2:], map[string]func(string) error{
				"timeout": func(v string) error {
					t, err := strconv.ParseFloat(v, 64)
					if err != nil || t <= 0 {
						return fmt.Errorf("--timeout %s: want a positive number of seconds", v)
					}
					cmd.timeout = t
					return nil
				},
			})
			if err != nil {
				return command{}, usageError(err.Error())
			}
			if args[1] == "wait" && len(pos) == 2 && (pos[1] == api.WaitRunning || pos[1] == api.WaitGuestReady) {
				cmd.state, pos = pos[1], pos[:1]
			}
			if len(pos) != 1 {
				if args[1] == "wait" {
					return command{}, usageError("usage: glov vm wait <vm> [running|guest-ready] [--timeout SECONDS]")
				}
				return command{}, usageError("usage: glov vm reboot <vm> [--timeout SECONDS]")
			}
			cmd.vm = pos[0]
			return cmd, nil
		}
		return command{}, usageError(fmt.Sprintf("unknown vm command %q", args[1]))
	}
	if args[0] == "exec" {
		return parseExec(args[1:])
	}
	if args[0] == "guest" {
		return parseGuest(args[1:])
	}
	if args[0] == "trust" {
		return parseTrust(args[1:])
	}
	if args[0] == "harness" {
		return parseHarness(args[1:])
	}
	if args[0] == "snapshot" {
		return parseSnapshot(args[1:])
	}
	if args[0] == "stats" {
		cmd := command{name: "stats"}
		rest, watch := flag(args[1:], "watch")
		rest, w := flag(rest, "w")
		rest, cmd.json = flag(rest, "json")
		cmd.watch = watch || w
		if len(rest) > 1 || (len(rest) == 1 && (rest[0] == "" || strings.HasPrefix(rest[0], "-"))) {
			return command{}, usageError("usage: glov vm stats [<vm>] [--watch] [--json]")
		}
		if len(rest) == 1 {
			cmd.vm = rest[0]
		}
		return cmd, nil
	}
	if args[0] == "guide" {
		if len(args) > 2 || (len(args) == 2 && args[1] != "troubleshooting") {
			return command{}, usageError("usage: glov guide [troubleshooting]")
		}
		cmd := command{name: "guide"}
		if len(args) == 2 {
			cmd.topic = args[1]
		}
		return cmd, nil
	}
	if args[0] == "share" {
		return parseShare(args[1:])
	}
	if args[0] == "egress" {
		return parseEgress(args[1:])
	}
	if args[0] == "peer" {
		return parsePeer(args[1:])
	}
	if args[0] == "secret" {
		return parseSecret(args[1:])
	}
	if args[0] == "agent" {
		if len(args) < 2 {
			return command{}, usageError(agentUse)
		}
		return parseAgent(args[1], args[2:])
	}
	if slices.Contains(agentCommands(), args[0]) {
		return parseAgent(args[0], args[1:])
	}
	if args[0] == "ssh" || args[0] == "ssh-relay" {
		// ssh-relay is ssh's ProxyCommand, which glov ssh sets.
		use := "usage: glov ssh <vm> [-- <ssh options> <command> [args...]]"
		if args[0] == "ssh-relay" {
			use = "usage: glov ssh-relay <vm>"
		}
		if len(args) < 2 || args[1] == "" || strings.HasPrefix(args[1], "-") {
			return command{}, usageError(use)
		}
		cmd := command{name: args[0], vm: args[1]}
		switch {
		case len(args) == 2:
		case args[0] == "ssh" && args[2] == "--":
			cmd.sshExtra = args[3:]
		default:
			return command{}, usageError(use)
		}
		return cmd, nil
	}
	if args[0] == "cp" {
		if len(args) != 3 {
			return command{}, usageError("usage: glov cp <src> <dst>, with <vm>:<path> on one side")
		}
		src, dst := parseCpPath(args[1]), parseCpPath(args[2])
		if (src.vm == "") == (dst.vm == "") {
			return command{}, usageError("glov cp: write exactly one side as <vm>:<path>")
		}
		if src.path == "" || dst.path == "" {
			return command{}, usageError("glov cp: a path is empty")
		}
		return command{name: "cp", src: src, dst: dst}, nil
	}
	return command{}, usageError(fmt.Sprintf("unknown command %q", args[0]))
}

func parseGuest(args []string) (command, error) {
	const use = "usage: glov vm guest check <vm> | glov vm guest update <vm> [--force] [--timeout SECONDS]"
	if len(args) == 0 || (args[0] != "check" && args[0] != "update") {
		return command{}, usageError(use)
	}
	cmd := command{name: "guest " + args[0]}
	rest := args[1:]
	if args[0] == "update" {
		rest, cmd.force = flag(rest, "force")
		var err error
		rest, err = options(rest, map[string]func(string) error{
			"timeout": func(v string) error {
				t, err := strconv.ParseFloat(v, 64)
				if err != nil || t <= 0 || t > api.MaxGuestUpdateTimeout {
					return fmt.Errorf("--timeout %s: want seconds, more than 0 and at most %d", v, api.MaxGuestUpdateTimeout)
				}
				cmd.timeout = t
				return nil
			},
		})
		if err != nil {
			return command{}, usageError(err.Error())
		}
	}
	if len(rest) != 1 || rest[0] == "" || strings.HasPrefix(rest[0], "-") {
		return command{}, usageError(use)
	}
	cmd.vm = rest[0]
	return cmd, nil
}

func parseExec(args []string) (command, error) {
	const use = "usage: glov exec <vm> [--cwd DIR] [--as system|user] -- <command> [args...]"
	cmd := command{name: "exec"}
	i := slices.Index(args, "--")
	if i < 0 || i == len(args)-1 {
		return command{}, usageError(use)
	}
	cmd.exec.Argv = args[i+1:]
	pos, err := options(args[:i], map[string]func(string) error{
		"cwd": func(v string) error { cmd.exec.Cwd = v; return nil },
		"as": func(v string) error {
			if v != "system" && v != "user" {
				return fmt.Errorf("--as %s: want system or user", v)
			}
			cmd.exec.As = v
			return nil
		},
	})
	if err != nil {
		return command{}, usageError(err.Error())
	}
	if len(pos) != 1 {
		return command{}, usageError(use)
	}
	cmd.vm, cmd.exec.VM = pos[0], pos[0]
	return cmd, nil
}

func parseShare(args []string) (command, error) {
	const use = "usage: glov share add|remove|list|sync|status <vm> ..."
	if len(args) == 0 {
		return command{}, usageError(use)
	}
	verb := map[string]string{"add": "add", "remove": "remove", "rm": "remove", "list": "list", "ls": "list", "sync": "sync", "status": "status", "agent": "agent"}[args[0]]
	cmd := command{name: "share " + verb}
	var pos []string
	for i := 1; i < len(args); i++ {
		a := args[i]
		switch {
		case verb == "add" && (a == "--ro" || a == "--live"):
			if cmd.share.Mode != "" {
				return command{}, usageError("--ro and --live do not go together: a live share is written both ways")
			}
			cmd.share.Mode = map[string]share.Mode{"--ro": share.RO, "--live": share.Live}[a]
		case verb == "add" && a == "--mount":
			cmd.share.Mount = true
		case verb == "sync" && a == "--verify":
			cmd.verify = true
		case verb == "status" && (a == "--watch" || a == "-w"):
			cmd.watch = true
		case verb == "add" && (a == "--exclude" || strings.HasPrefix(a, "--exclude=")):
			p, ok := strings.CutPrefix(a, "--exclude=")
			if !ok {
				if i+1 == len(args) {
					return command{}, usageError("--exclude needs a pattern")
				}
				i++
				p = args[i]
			}
			if p == "" {
				return command{}, usageError("--exclude needs a pattern")
			}
			cmd.share.Exclude = append(cmd.share.Exclude, p)
		case strings.HasPrefix(a, "-") && a != "-":
			return command{}, usageError("unknown option " + a)
		default:
			pos = append(pos, a)
		}
	}
	switch {
	case verb == "add" && len(pos) == 3:
		cmd.vm, cmd.share.Name, cmd.share.HostPath = pos[0], pos[1], pos[2]
	case (verb == "remove" || verb == "agent") && len(pos) == 2:
		cmd.vm, cmd.share.Name = pos[0], pos[1]
	case verb == "list" && len(pos) == 1:
		cmd.vm = pos[0]
	case verb == "sync" && len(pos) == 2:
		cmd.vm, cmd.ref = pos[0], pos[1]
	case verb == "status" && (len(pos) == 1 || len(pos) == 2):
		cmd.vm = pos[0]
		if len(pos) == 2 {
			cmd.share.Name = pos[1]
		}
	case verb == "add":
		return command{}, usageError("usage: glov share add <vm> <name> <host-folder> [--mount] [--ro|--live] [--exclude PATTERN]...")
	case verb == "remove":
		return command{}, usageError("usage: glov share remove <vm> <name>")
	case verb == "agent":
		return command{}, usageError("usage: glov share agent <vm> <name>")
	case verb == "list":
		return command{}, usageError("usage: glov share list <vm>")
	case verb == "sync":
		return command{}, usageError("usage: glov share sync <vm> <name>[/<subdir>] [--verify]")
	case verb == "status":
		return command{}, usageError("usage: glov share status <vm> [<name>] [--watch]")
	default:
		return command{}, usageError(use)
	}
	return cmd, nil
}

func parsePeer(args []string) (command, error) {
	if len(args) == 0 {
		return command{}, usageError("usage: glov peer list|allow|remove|log ...")
	}
	verb := map[string]string{"list": "list", "ls": "list", "allow": "allow", "add": "allow", "remove": "remove", "rm": "remove", "log": "log"}[args[0]]
	cmd := command{name: "peer " + verb}
	rest := args[1:]
	set := map[string]func(string) error{}
	switch verb {
	case "allow":
		var yes, y bool
		rest, yes = flag(rest, "yes")
		rest, y = flag(rest, "y")
		cmd.yes = yes || y
	case "log":
		rest = logOptions(&cmd, rest, set)
	}
	pos, err := options(rest, set)
	if err != nil {
		return command{}, usageError(err.Error())
	}
	if len(pos) > 0 {
		cmd.vm = pos[0]
	}
	if len(pos) > 1 {
		cmd.peer = pos[1]
	}
	use := map[string]string{"list": "list [<vm>]", "allow": "allow <vm> <windows vm> [--yes]", "remove": "remove <vm> <windows vm>", "log": "log <vm> [--follow] [--lines N]"}[verb]
	switch n := len(pos); {
	case slices.Contains(pos, ""):
	case verb == "list" && n < 2, verb == "log" && n == 1, (verb == "allow" || verb == "remove") && n == 2:
		return cmd, nil
	}
	return command{}, usageError("usage: glov peer " + cmp.Or(use, "list|allow|remove|log ..."))
}

// logOptions takes a log command's --follow out of args, and puts its --lines
// in set.
func logOptions(cmd *command, args []string, set map[string]func(string) error) []string {
	var follow, f bool
	args, follow = flag(args, "follow")
	args, f = flag(args, "f")
	cmd.watch = follow || f
	set["lines"] = func(v string) error {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > api.MaxEgressLogLimit {
			return fmt.Errorf("--lines %s: want 1 to %d", v, api.MaxEgressLogLimit)
		}
		cmd.lines = n
		return nil
	}
	for i, a := range args {
		if a == "-n" {
			args[i] = "--lines"
		}
	}
	return args
}

func parseEgress(args []string) (command, error) {
	const use = "usage: glov egress list|allow|remove|log|mcp <vm> ..."
	if len(args) == 0 {
		return command{}, usageError(use)
	}
	verb := map[string]string{"list": "list", "ls": "list", "allow": "allow", "add": "allow", "remove": "remove", "rm": "remove", "log": "log", "mcp": "mcp"}[args[0]]
	cmd := command{name: "egress " + verb}
	rest := args[1:]
	set := map[string]func(string) error{}
	if verb == "allow" {
		rest, cmd.private = flag(rest, "private")
	}
	if verb == "log" {
		rest, cmd.denied = flag(rest, "denied")
		rest = logOptions(&cmd, rest, set)
	}
	pos, err := options(rest, set)
	if err != nil {
		return command{}, usageError(err.Error())
	}
	if len(pos) > 0 {
		cmd.vm = pos[0]
	}
	switch {
	case cmd.vm == "":
	case (verb == "list" || verb == "log") && len(pos) == 1:
		return cmd, nil
	case (verb == "allow" || verb == "remove") && len(pos) > 1:
		cmd.hosts = pos[1:]
		return cmd, nil
	case verb == "mcp" && len(pos) == 2 && (pos[1] == "on" || pos[1] == "off"):
		cmd.on = pos[1] == "on"
		return cmd, nil
	}
	switch verb {
	case "list":
		return command{}, usageError("usage: glov egress list <vm>")
	case "allow":
		return command{}, usageError("usage: glov egress allow <vm> <host>... [--private]")
	case "remove":
		return command{}, usageError("usage: glov egress remove <vm> <entry>...")
	case "log":
		return command{}, usageError("usage: glov egress log <vm> [--denied] [--follow] [--lines N]")
	case "mcp":
		return command{}, usageError("usage: glov egress mcp <vm> on|off")
	}
	return command{}, usageError(use)
}

// repeated takes every --name VALUE and --name=VALUE out of args, which
// options does not allow to repeat.
func repeated(args []string, name string) (rest, values []string, err error) {
	for i := 0; i < len(args); i++ {
		n, value, eq := strings.Cut(args[i], "=")
		if n != "--"+name {
			rest = append(rest, args[i])
			continue
		}
		if !eq {
			if i+1 == len(args) {
				return nil, nil, usageError("--" + name + " needs a value")
			}
			i++
			value = args[i]
		}
		if value == "" {
			return nil, nil, usageError("--" + name + " needs a value")
		}
		values = append(values, value)
	}
	return rest, values, nil
}

func parseSecret(args []string) (command, error) {
	const use = "usage: glov secret set|source|refresh|list|remove|grant|revoke|grants|repos|login|logout ..."
	if len(args) == 0 {
		return command{}, usageError(use)
	}
	verb := map[string]string{"set": "set", "source": "source", "refresh": "refresh", "list": "list", "ls": "list", "remove": "remove", "rm": "remove",
		"grant": "grant", "revoke": "revoke", "grants": "grants", "repos": "repos", "login": "login", "logout": "logout"}[args[0]]
	cmd := command{name: "secret " + verb}
	rest := args[1:]
	if verb == "source" {
		if i := slices.Index(rest, "--"); i >= 0 {
			rest, cmd.argv = rest[:i], rest[i+1:]
		}
	}
	var err error
	if verb == "set" || verb == "source" {
		if rest, cmd.hosts, err = repeated(rest, "host"); err != nil {
			return command{}, err
		}
	}
	if verb == "list" {
		rest, cmd.json = flag(rest, "json")
	}
	if verb == "grant" {
		rest, cmd.allowPlain = flag(rest, "allow-plain-secrets")
	}
	var set map[string]func(string) error
	if verb == "set" || verb == "source" {
		set = map[string]func(string) error{"forge": func(v string) error { cmd.forge = v; return nil }}
	}
	pos, err := options(rest, set)
	if err != nil {
		return command{}, usageError(err.Error())
	}
	named := len(pos) > 0 && pos[0] != ""
	if verb == "repos" && named {
		cmd.vm, cmd.repoAction = pos[0], "list"
		if len(pos) > 1 {
			cmd.repoAction = map[string]string{"add": "add", "remove": "remove", "rm": "remove", "list": "list", "ls": "list"}[pos[1]]
		}
		if len(pos) > 2 {
			cmd.repos = pos[2:]
		}
		switch {
		case cmd.repoAction == "":
			return command{}, usageError("give add, remove or list, then the repositories")
		case cmd.repoAction == "list" && len(cmd.repos) > 0:
			return command{}, usageError("list takes no repositories")
		case cmd.repoAction != "list" && len(cmd.repos) == 0:
			return command{}, usageError("name at least one repository")
		}
		return cmd, nil
	}
	switch {
	case verb == "list" && len(pos) == 0:
		return cmd, nil
	case (verb == "set" || verb == "source") && named && len(pos) == 1 && len(cmd.hosts) > 0 && (verb == "set" || len(cmd.argv) > 0):
		cmd.names = pos
		return cmd, nil
	case (verb == "refresh" || verb == "remove") && named && len(pos) == 1:
		cmd.names = pos
		return cmd, nil
	case (verb == "grant" || verb == "revoke") && named && len(pos) > 1:
		cmd.vm, cmd.names = pos[0], pos[1:]
		return cmd, nil
	case verb == "grants" && named && len(pos) == 1:
		cmd.vm = pos[0]
		return cmd, nil
	case (verb == "login" || verb == "logout") && named && len(pos) == 2 && pos[1] != "":
		cmd.vm, cmd.names = pos[0], pos[1:]
		return cmd, nil
	}
	switch verb {
	case "set":
		return command{}, usageError("usage: glov secret set <name> --host <host>... [--forge github|gitlab] (the value is read from stdin, never from the command line)")
	case "source":
		return command{}, usageError("usage: glov secret source <name> --host <host>... [--forge github|gitlab] -- <command> [args...]")
	case "refresh":
		return command{}, usageError("usage: glov secret refresh <name>")
	case "list":
		return command{}, usageError("usage: glov secret list [--json]")
	case "remove":
		return command{}, usageError("usage: glov secret remove <name>")
	case "grant":
		return command{}, usageError("usage: glov secret grant <vm> <name>... [--allow-plain-secrets]")
	case "revoke":
		return command{}, usageError("usage: glov secret revoke <vm> <name>...")
	case "grants":
		return command{}, usageError("usage: glov secret grants <vm>")
	case "repos":
		return command{}, usageError("usage: glov secret repos <vm> [add|remove|list] [<host>/<owner>/<repo>|<host>/<group>/*...]")
	case "login":
		return command{}, usageError("usage: glov secret login <vm> <harness>")
	case "logout":
		return command{}, usageError("usage: glov secret logout <vm> <harness>")
	}
	return command{}, usageError(use)
}

// cpPath is one side of glov cp: a guest path when vm is set.
type cpPath struct{ vm, path string }

// parseCpPath reads <vm>:<path>. A one-letter prefix is a drive letter
// (C:\work), so a host path; VM names are lowercase and longer in practice.
func parseCpPath(s string) cpPath {
	vm, path, ok := strings.Cut(s, ":")
	if !ok || len(vm) < 2 || vmname.Valid(vm) != nil {
		return cpPath{path: s}
	}
	return cpPath{vm: vm, path: path}
}

// sizeOptions are vm create's and vm configure's options, which set p.
func sizeOptions(p *api.CreateParams) map[string]func(string) error {
	return map[string]func(string) error{
		"cpus": func(v string) error {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return fmt.Errorf("--cpus %s: want a positive number", v)
			}
			p.CPUs = n
			return nil
		},
		"memory": func(v string) error {
			mib, err := sizeMiB(v, 1)
			if err != nil {
				return fmt.Errorf("--memory %s: %v", v, err)
			}
			p.MemoryMiB = mib
			return nil
		},
		"disk-size": func(v string) error {
			gib, err := parseDiskGiB(v)
			if err != nil {
				return fmt.Errorf("--disk-size %s: %v", v, err)
			}
			p.DiskGiB = gib
			return nil
		},
	}
}

// flag removes every --name (or -name for a one-letter name) from args and reports whether there was one.
func flag(args []string, name string) ([]string, bool) {
	var rest []string
	found := false
	dashes := "--"
	if len(name) == 1 {
		dashes = "-"
	}
	for _, a := range args {
		if a == dashes+name {
			found = true
		} else {
			rest = append(rest, a)
		}
	}
	return rest, found
}

// options parses --name VALUE and --name=VALUE options with the given
// setters and returns the other arguments. Each option may appear once.
func options(args []string, set map[string]func(string) error) ([]string, error) {
	var pos []string
	seen := map[string]bool{}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") || a == "-" {
			pos = append(pos, a)
			continue
		}
		name, value, hasValue := strings.Cut(strings.TrimPrefix(a, "--"), "=")
		fn, ok := set[name]
		if !ok || !strings.HasPrefix(a, "--") {
			return nil, fmt.Errorf("unknown option %s", a)
		}
		if seen[name] {
			return nil, fmt.Errorf("--%s given twice", name)
		}
		seen[name] = true
		if !hasValue {
			if i+1 == len(args) {
				return nil, fmt.Errorf("--%s needs a value", name)
			}
			i++
			value = args[i]
		}
		if value == "" {
			return nil, fmt.Errorf("--%s needs a value", name)
		}
		if err := fn(value); err != nil {
			return nil, err
		}
	}
	return pos, nil
}

// parseDiskGiB parses a disk size for glovd, which takes whole GiB: the
// CLI's --disk-size and MCP's diskSize alike. It needs a unit.
func parseDiskGiB(s string) (int, error) {
	mib, err := sizeMiB(s, 0)
	if err == nil && mib%1024 != 0 {
		err = fmt.Errorf("want whole gigabytes")
	}
	return mib / 1024, err
}

// sizeMiB parses a size such as 512M, 4G or 1T (binary units; a trailing B
// or iB is allowed) into MiB. A bare number is taken as bareUnit MiB, as
// QEMU's -m reads it; bareUnit 0 requires a unit.
func sizeMiB(s string, bareUnit int) (int, error) {
	t := strings.ToUpper(s)
	t = strings.TrimSuffix(strings.TrimSuffix(t, "B"), "I")
	unit := bareUnit
	if n := len(t); n > 0 {
		switch t[n-1] {
		case 'M':
			unit, t = 1, t[:n-1]
		case 'G':
			unit, t = 1024, t[:n-1]
		case 'T':
			unit, t = 1024*1024, t[:n-1]
		}
	}
	n, err := strconv.Atoi(t)
	switch {
	case unit == 0:
		return 0, fmt.Errorf("want a unit, such as 64G")
	case err != nil || n < 1:
		return 0, fmt.Errorf("want a size such as 4G or 4096M")
	case n > (1<<31-1)/unit:
		return 0, fmt.Errorf("too large")
	}
	return n * unit, nil
}

// printList prints vm list's table, as on macOS: name, engine, state.
func printList(w io.Writer, vms []vmRow, empty string) {
	if len(vms) == 0 {
		fmt.Fprintln(w, empty)
		return
	}
	rows := make([][]string, len(vms))
	for i, v := range vms {
		rows[i] = []string{v.name, v.engine, v.state}
	}
	for _, line := range tableLines(rows) {
		fmt.Fprintln(w, line)
	}
}

// tableLines lays rows of equal length out in columns as wide as their longest cell, two spaces apart. Cells are never
// cut, so a VM name can be copied from the output.
func tableLines(rows [][]string) []string {
	var widths []int
	for _, r := range rows {
		for i, cell := range r {
			if i == len(widths) {
				widths = append(widths, 0)
			}
			widths[i] = max(widths[i], len(cell))
		}
	}
	lines := make([]string, len(rows))
	for i, r := range rows {
		var b strings.Builder
		for j, cell := range r {
			if j == len(r)-1 {
				b.WriteString(cell)
			} else {
				fmt.Fprintf(&b, "%-*s  ", widths[j], cell)
			}
		}
		lines[i] = b.String()
	}
	return lines
}

type vmRow struct{ name, engine, state string }

// parseHarness parses vm harness install and vm harness add.
func parseHarness(args []string) (command, error) {
	const usage = "usage: glov vm harness install <vm> [--harness NAME]... [--with docker]... [--no-host-config], or glov vm harness add <vm> <harness> [--no-host-config]"
	if len(args) == 0 || (args[0] != "install" && args[0] != "add") {
		return command{}, usageError(usage)
	}
	cmd := command{name: "harness " + args[0]}
	rest, noHostConfig := flag(args[1:], "no-host-config")
	cmd.noHostConfig = noHostConfig
	var err error
	if args[0] == "install" {
		if rest, cmd.harnesses, err = repeated(rest, "harness"); err != nil {
			return command{}, err
		}
		if rest, cmd.with, err = repeated(rest, "with"); err != nil {
			return command{}, err
		}
		if _, err := harness.SelectTools(cmd.with); err != nil {
			return command{}, usageError(err.Error())
		}
	}
	want := 1
	if args[0] == "add" {
		want = 2
	}
	if len(rest) != want || slices.ContainsFunc(rest, func(a string) bool { return a == "" || strings.HasPrefix(a, "-") }) {
		return command{}, usageError(usage)
	}
	cmd.vm = rest[0]
	if args[0] == "add" {
		cmd.harnesses = []string{rest[1]}
	}
	return cmd, nil
}

// upgradeOptions are glov host upgrade's.
type upgradeOptions struct {
	check, force, dryRun, json, yes, noInstall bool
	// version is --version: a release tag, v optional.
	version string
}

func parseUpgrade(args []string) (command, error) {
	const use = "usage: glov host upgrade [--check] [--version TAG] [--force] [--dry-run] [--json] [--yes] [--no-install] [--cache DIR]"
	cmd := command{name: "service upgrade"}
	o := &cmd.upgrade
	rest, y := flag(args, "y")
	rest, o.yes = flag(rest, "yes")
	o.yes = o.yes || y
	rest, o.check = flag(rest, "check")
	rest, o.force = flag(rest, "force")
	rest, o.dryRun = flag(rest, "dry-run")
	rest, o.json = flag(rest, "json")
	rest, o.noInstall = flag(rest, "no-install")
	pos, err := options(rest, map[string]func(string) error{
		"version": func(v string) error { o.version = v; return nil },
		"cache":   func(v string) error { cmd.cache = v; return nil },
	})
	if err != nil {
		return command{}, usageError(err.Error() + "; " + use)
	}
	if len(pos) > 0 {
		return command{}, usageError(use)
	}
	if o.check && (o.force || o.dryRun || o.noInstall || cmd.cache != "") {
		return command{}, usageError("--check only reports: it takes --version and --json")
	}
	if o.noInstall && cmd.cache != "" {
		return command{}, usageError("--cache goes to glov host install, which --no-install skips")
	}
	return cmd, nil
}

// parseSnapshot parses snapshot list, create, revert and delete.
func parseSnapshot(args []string) (command, error) {
	const use = "usage: glov snapshot list <vm> | glov snapshot create|revert|delete <vm> <name>"
	if len(args) == 0 {
		return command{}, usageError(use)
	}
	verb := map[string]string{"list": "list", "ls": "list", "create": "create", "revert": "revert", "delete": "delete", "rm": "delete"}[args[0]]
	rest := args[1:]
	want := 2
	if verb == "list" {
		want = 1
	}
	if verb == "" || len(rest) != want || slices.ContainsFunc(rest, func(a string) bool { return a == "" || strings.HasPrefix(a, "-") }) {
		return command{}, usageError(use)
	}
	cmd := command{name: "snapshot " + verb, vm: rest[0]}
	if verb != "list" {
		cmd.names = rest[1:]
	}
	return cmd, nil
}
