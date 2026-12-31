package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/harness"
	"github.com/akunzai/glov/windows/internal/project"
	"github.com/akunzai/glov/windows/internal/rpc"
	"github.com/akunzai/glov/windows/internal/service"
	"github.com/akunzai/glov/windows/internal/share"
	"golang.org/x/sys/windows"
)

// agentReady is how long glov claude waits for a VM's Guest Service; the
// first boot takes longest.
const agentReady = 5 * time.Minute

// runAgent is glov claude (codex, agy): the harness on the current project,
// in an isolated VM of the project's own, reached through git or, chosen
// when the VM is made, a live share of the folder.
func runAgent(ctx context.Context, c *rpc.Client, cmd command) error {
	prof, err := harness.Named(cmd.agent.harness)
	if err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	if cwd, err = share.Canonical(cwd); err != nil {
		return err
	}
	root, isGit := project.Root(cwd)
	if !isGit && cmd.agent.sync == api.SyncGit {
		return fmt.Errorf("%s is in no git repository: git init and commit first, or --sync live", cwd)
	}
	vm := project.VMName(root)
	repo := newRepo(root, vm)
	fmt.Fprintf(os.Stderr, "%s: VM %s\n", root, vm)

	// By exact name: vm.status would take a VM whose name starts with it.
	var vms []api.VMInfo
	if err := call(ctx, c, api.MethodVMList, nil, &vms); err != nil {
		return err
	}
	var info api.VMInfo
	// refreshed holds the source secrets whose command ran in this start.
	refreshed := map[string]bool{}
	setup, err := newProjectSetup(c, cmd, vm, root, repo, refreshed)
	if err != nil {
		return err
	}
	exists := slices.ContainsFunc(vms, func(v api.VMInfo) bool { return v.Name == vm })
	if !exists {
		// The install would refuse a bad value once the VM is there.
		if _, err := harness.HostConfigMiB(os.Getenv(harness.HostConfigMiBKey)); err != nil {
			return err
		}
		mode, err := chooseSync(cmd.agent.sync, isGit, root)
		if err != nil {
			return err
		}
		if info, err = createProjectVM(ctx, c, cmd, setup, prof, mode, isGit); err != nil {
			return err
		}
	} else if err := call(ctx, c, api.MethodVMStatus, api.VMParams{VM: vm}, &info); err != nil {
		return err
	} else if info.Project == nil || !strings.EqualFold(info.Project.Path, root) {
		return fmt.Errorf("VM %s is not the VM of %s; delete or rename it to give the project its own", vm, root)
	} else if cmd.agent.sync != "" && cmd.agent.sync != info.Project.Sync {
		return fmt.Errorf("VM %s reaches %s through %s: a VM keeps its mode, so glov vm delete %s first to make it again with --sync %s", vm, root, info.Project.Sync, vm, cmd.agent.sync)
	} else if !isGit && info.Project.Sync == api.SyncGit {
		return fmt.Errorf("%s is in no git repository any more: VM %s reaches it through git", root, vm)
	} else if cmd.egress != "" {
		var e api.Egress
		if err := call(ctx, c, api.MethodEgressList, api.EgressParams{VM: vm}, &e); err != nil {
			return err
		}
		if e.Open != (cmd.egress == "open") {
			return fmt.Errorf("VM %s already exists: change its egress with glov vm configure %s --egress %s", vm, vm, cmd.egress)
		}
	}
	if exists {
		if err := setup.resume(ctx, info); err != nil {
			return err
		}
	}

	if info.State != "running" {
		fmt.Fprintf(os.Stderr, "starting %s\n", vm)
		if err := call(ctx, c, api.MethodVMStart, api.VMParams{VM: vm}, &info); err != nil {
			return err
		}
	}
	if g := info.GuestService; g == nil || g.State != "ready" {
		fmt.Fprintf(os.Stderr, "waiting for %s's Guest Service (up to %d minutes; the first boot takes longest)\n", vm, int(agentReady.Minutes()))
		if err := call(ctx, c, api.MethodVMWait, api.WaitParams{VM: vm, State: api.WaitGuestReady, Timeout: agentReady.Seconds()}, &info); err != nil {
			return err
		}
	}
	ensureShareAgents(ctx, c, vm)
	if !slices.Contains(info.Harnesses, prof.Name) {
		// A project's VM takes each harness the first time it is asked for. The
		// install may fail or be interrupted after the harness is added.
		secrets := project.SecretsStep(prof.Name)
		if err := setup.expect(ctx, secrets); err != nil {
			return err
		}
		if err := runHarnessAdd(ctx, c, vm, prof.Name, false); err != nil {
			return err
		}
		if err := setup.complete(ctx, secrets); err != nil {
			return err
		}
	} else if code, _, err := guestRun(ctx, c, vm, []string{"test", "-x", "/usr/local/bin/" + prof.Command}); err != nil {
		return err
	} else if code != 0 {
		if err := runHarnessInstall(ctx, c, vm, nil, nil, false); err != nil {
			return err
		}
	}
	refreshGranted(ctx, c, vm, refreshed)
	fmt.Fprintln(os.Stderr, "waiting for the console sign-in")
	if err := waitForUser(ctx, c, vm); err != nil {
		return err
	}

	guest, err := share.GuestPath(root)
	if err != nil {
		return err
	}
	live := info.Project.Sync == api.SyncLive
	branch := ""
	if live {
		if err := waitInStep(ctx, c, vm); err != nil {
			return err
		}
		if err := prepareLiveGuest(ctx, c, vm, root, guest, repo); err != nil {
			return err
		}
		if isGit {
			fmt.Fprintf(os.Stderr, "%s is live in %s: do not run git here while the agent works there\n", root, vm)
		}
	} else {
		if err := connectRepo(ctx, c, repo, guest); err != nil {
			return err
		}
		branch = repo.Push(ctx, guest, guestRunner(c, vm))
	}

	if cmd.agent.herdr {
		attached, err := runHerdr(ctx, cmd, vm, root, guest, prof)
		if attached && !live {
			// Whatever the session's end, bring the guest's commits back.
			repo.Fetch(branch)
		}
		if _, ok := errors.AsType[exitCode](err); ok {
			return nil
		}
		return err
	}

	var out bytes.Buffer
	if code, err := runAsUser(ctx, c, vm, []string{"sh", "-c", "command -v tmux >/dev/null && { tmux -L \"$1\" list-sessions -F '#{session_name}' 2>/dev/null || true; }", "sh", prof.Name}, &out); err != nil {
		return err
	} else if code != 0 {
		return fmt.Errorf("%s has no tmux; glov %s runs the harness in a tmux session", vm, prof.Command)
	}
	existing := strings.Fields(out.String())
	session := project.Session(prof.Name, existing, cmd.agent.fresh)
	if slices.Contains(existing, session) {
		if len(cmd.agent.args) > 0 {
			fmt.Fprintf(os.Stderr, "attaching the running session %s; its harness keeps the arguments it started with (--new starts another)\n", session)
		}
		fmt.Fprintf(os.Stderr, "attaching %s\n", session)
	} else {
		fmt.Fprintf(os.Stderr, "starting %s (detach with Ctrl-b d)\n", session)
	}
	tmux := project.TmuxCommand(prof.Name, session, guest, append([]string{prof.Command}, cmd.agent.args...))
	sshErr := runSSH(ctx, c, vm, []string{"-t", tmux})
	if !live {
		// Whatever the session's end, bring the guest's commits back.
		repo.Fetch(branch)
	}
	return sessionEnd(sshErr)
}

// sessionEnd drops the harness's own exit code from what runSSH returned, but
// not ssh's for a failure of its own, such as to sign in.
func sessionEnd(err error) error {
	const sshFailed = 255
	if code, ok := errors.AsType[exitCode](err); ok && code != sshFailed {
		return nil
	}
	return err
}

// runProjectFetch is glov vm fetch: the guest's branches of a project's VM
// into its project.
func runProjectFetch(ctx context.Context, c caller, vm string) error {
	var info api.VMInfo
	if err := call(ctx, c, api.MethodVMStatus, api.VMParams{VM: vm}, &info); err != nil {
		return err
	}
	if info.Project == nil || info.Project.Sync != api.SyncGit {
		return fmt.Errorf("VM %s is not a project's VM reached through git (glov claude)", info.Name)
	}
	if info.State != "running" {
		return fmt.Errorf("VM %s is %s: glov vm start %s", info.Name, info.State, info.Name)
	}
	if err := projectFetch(ctx, c, info); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "fetched %s's branches into %s as refs/remotes/%s/*\n", info.Name, info.Project.Path, project.Remote(info.Name))
	return nil
}

// fetchBeforeStop fetches the guest's branches of a running project VM
// reached through git before glov vm stop stops it: glov vm delete, which
// needs the VM stopped, can then list the guest's commits no local branch
// has, even those made after the session that started them returned (a
// herdr-app space never returns). A failure only warns: the VM still
// stops.
func fetchBeforeStop(ctx context.Context, c caller, vm string) {
	var info api.VMInfo
	if err := call(ctx, c, api.MethodVMStatus, api.VMParams{VM: vm}, &info); err != nil ||
		info.Project == nil || info.Project.Sync != api.SyncGit || info.State != "running" {
		return
	}
	err := fmt.Errorf("%s's Guest Service is not ready, so its branches were not fetched", info.Name)
	if g := info.GuestService; g != nil && g.State == "ready" {
		err = projectFetch(ctx, c, info)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: %v; the guest's commits since the last fetch are not in %s: glov vm start %s, then glov vm fetch %s\n",
			err, info.Project.Path, info.Name, info.Name)
		return
	}
	fmt.Fprintf(os.Stderr, "fetched %s's branches into %s\n", info.Name, info.Project.Path)
}

// projectFetch fetches the guest's branches of running project VM info
// into its project as refs/remotes/glov-<vm>/*. It sets SSH up in the
// guest again first, as glov ssh does: a VM turned off right after it was
// set up may have lost the key.
func projectFetch(ctx context.Context, c caller, info api.VMInfo) error {
	repo := newRepo(info.Project.Path, info.Name)
	if _, err := sshHost(ctx, c, info.Name); err != nil {
		return err
	}
	if err := useSSH(repo); err != nil {
		return err
	}
	if !repo.Fetch(repo.Branch()) {
		return fmt.Errorf("fetching from %s failed", info.Name)
	}
	return nil
}

// newProjectSetup is the setup of project root's VM, asked about on the
// console. refreshed takes the source secrets whose command it ran.
func newProjectSetup(c caller, cmd command, vm, root string, repo *project.Repo, refreshed map[string]bool) (*projectSetup, error) {
	dir, err := glovUserDir()
	if err != nil {
		return nil, err
	}
	return &projectSetup{
		c: c, vm: vm, root: root, repo: repo, remotes: project.Remotes{Path: filepath.Join(dir, "project-remotes.json")},
		allowPlain: cmd.allowPlain, allowRemotes: cmd.agent.allowRemotes, terminal: isConsole(os.Stdin), ask: askLine, log: os.Stderr,
		refresh: func(ctx context.Context, s api.Secret) error {
			if err := refresh(ctx, c, s); err != nil {
				return err
			}
			refreshed[s.Name] = true
			return nil
		},
	}, nil
}

// createProjectVM creates the project's isolated VM with the harness and its
// shares (the conversation records', and a live project's), then does its
// setup steps.
func createProjectVM(ctx context.Context, c caller, cmd command, setup *projectSetup, prof harness.Profile, mode string, isGit bool) (api.VMInfo, error) {
	var info api.VMInfo
	sessions, err := sessionsShare(setup.vm)
	if err != nil {
		return info, err
	}
	shares := []share.Share{sessions}
	if mode == api.SyncLive {
		live, err := projectShares(setup.root)
		if err != nil {
			return info, err
		}
		shares = append(shares, live...)
	}
	p := api.CreateParams{VM: setup.vm, Isolated: true, Harnesses: []string{prof.Name}, Open: cmd.egress == "open",
		Project: &api.Project{Path: setup.root, Sync: mode}, Shares: shares}
	if err := setup.create(ctx, p, project.SetupSteps(prof.Name, isGit)); err != nil {
		return info, err
	}
	err = call(ctx, c, api.MethodVMStatus, api.VMParams{VM: setup.vm}, &info)
	return info, err
}

// refreshGranted runs again the command of every source secret vm holds
// that has not run in this start, so a token granted earlier is not stale.
// A command that fails is a warning: the old value stays and the harness
// starts.
func refreshGranted(ctx context.Context, c caller, vm string, refreshed map[string]bool) {
	var grants api.SecretGrants
	if err := call(ctx, c, api.MethodSecretGrants, api.SecretGrantParams{VM: vm}, &grants); err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not list %s's secrets to refresh: %v\n", vm, err)
		return
	}
	list, err := secretList(ctx, c)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not list the secrets to refresh: %v\n", err)
		return
	}
	for _, s := range sourcesToRefresh(list, grants.Names, refreshed) {
		if err := refresh(ctx, c, s); err != nil {
			fmt.Fprintf(os.Stderr, "warning: %v; %s keeps its old value\n", err, s.Name)
		}
		refreshed[s.Name] = true
	}
}

// ask prints question on stderr and reads a line.
func ask(question string) string {
	line, _ := askLine(question)
	return line
}

// askLine is ask, and whether a whole line was read: Ctrl+C and the end of
// the input end the read without one.
func askLine(question string) (string, bool) {
	fmt.Fprint(os.Stderr, question)
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	return line, err == nil
}

// glovUserDir is %LOCALAPPDATA%\glov, made if missing.
func glovUserDir() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(base, "glov")
	return dir, os.MkdirAll(dir, 0o700)
}

// newRepo is VM vm's project repository at dir on Windows.
func newRepo(dir, vm string) *project.Repo {
	return &project.Repo{Dir: dir, VM: vm, Log: func(line string) { fmt.Fprintln(os.Stderr, line) }}
}

// guestRunner runs a project repository's commands in vm's guest.
func guestRunner(c caller, vm string) project.GuestRun {
	return func(ctx context.Context, as string, argv []string) (int, string, error) {
		if as == "user" {
			var out bytes.Buffer
			code, err := runAsUser(ctx, c, vm, argv, &out)
			return code, out.String(), err
		}
		code, out, err := guestRun(ctx, c, vm, argv)
		return code, string(out), err
	}
}

// connectRepo sets up SSH to repo's guest (glov's ssh_config, and an Include
// in ~/.ssh/config once the owner agrees) and the repositories on both sides.
func connectRepo(ctx context.Context, c caller, repo *project.Repo, guest string) error {
	path, err := sshHost(ctx, c, repo.VM)
	if err != nil {
		return err
	}
	includeSSHConfig(path)
	if err := useSSH(repo); err != nil {
		return err
	}
	return repo.Connect(ctx, guest, guestRunner(c, repo.VM))
}

// useSSH makes repo's git reach the guest with Windows' ssh and glov's
// ssh_config, whatever the user's ssh setup; it must hold the VM's host
// (connectRepo writes it).
func useSSH(repo *project.Repo) error {
	vm := repo.VM
	config := sshConfigPath()
	if text, _ := os.ReadFile(config); !strings.Contains(string(text), "Host "+project.Host(vm)+"\n") {
		return fmt.Errorf("%s has no host %s: run glov claude (or codex, agy) in the project first", config, project.Host(vm))
	}
	ssh, err := openSSHTool("ssh")
	if err != nil {
		return err
	}
	repo.SSH = `"` + filepath.ToSlash(ssh) + `" -F "` + filepath.ToSlash(config) + `"`
	return nil
}

// sshConfigPath is glov's ssh_config, in the glov home.
func sshConfigPath() string { return filepath.Join(service.Home(), "ssh_config") }

// writeSSHConfig puts VM vm's Host block in glov's ssh_config, and returns
// that file's path.
func writeSSHConfig(vm string, files sshFiles) (string, error) {
	path := sshConfigPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	// The installed glov, which upgrades keep in place, rather than
	// whichever copy runs now.
	glov := filepath.Join(service.BinDir(), "glov.exe")
	if _, err := os.Stat(glov); err != nil {
		if glov, err = os.Executable(); err != nil {
			return "", err
		}
	}
	host := project.SSHHost{VM: vm, Key: files.key(), KnownHosts: files.knownHosts(),
		Relay: sshRelayCommand(filepath.ToSlash(glov), vm)}
	return path, editSSHConfig(path, func(text string) string { return project.WithSSHHost(text, host) })
}

// editSSHConfig rewrites glov's ssh_config at path with change, holding
// ssh_config.lock: glov runs for two projects at once would otherwise each
// write back what they read, dropping the other's VM.
func editSSHConfig(path string, change func(string) string) error {
	lock, err := os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close() // closing releases the lock
	if err := windows.LockFileEx(windows.Handle(lock.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, new(windows.Overlapped)); err != nil {
		return fmt.Errorf("locking %s.lock: %w", path, err)
	}
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if text := change(string(old)); text != string(old) {
		return os.WriteFile(path, []byte(text), 0o600)
	}
	return nil
}

// sshHost makes VM vm reachable over SSH as the host glov-<vm>: its key,
// sshUser in the guest, and its block in glov's ssh_config, whose path it
// returns.
func sshHost(ctx context.Context, c caller, vm string) (string, error) {
	files, err := sshFilesFor(vm)
	if err != nil {
		return "", err
	}
	pub, err := ensureKey(files, vm)
	if err != nil {
		return "", err
	}
	if code, out, err := guestRun(ctx, c, vm, []string{"/bin/sh", "-c", sshSetup, "sh", pub}); err != nil {
		return "", err
	} else if code != 0 {
		return "", fmt.Errorf("setting up SSH in the guest exited %d: %s", code, strings.TrimSpace(string(out)))
	}
	return writeSSHConfig(vm, files)
}

// userSSHConfig is ~/.ssh/config as it stands, for the Include of glov's
// ssh_config.
type userSSHConfig struct {
	// path is glov's ssh_config; file is ~/.ssh/config, in home.
	path, file, home, text string
}

// readUserSSHConfig reads ~/.ssh/config, missing or not.
func readUserSSHConfig(path string) (userSSHConfig, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return userSSHConfig{}, err
	}
	u := userSSHConfig{path: path, file: filepath.Join(home, ".ssh", "config"), home: home}
	b, err := os.ReadFile(u.file)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return u, err
	}
	u.text = string(b)
	return u, nil
}

func (u userSSHConfig) included() bool { return project.HasInclude(u.text, u.path, u.home) }
func (u userSSHConfig) line() string   { return project.IncludeLine(u.path, u.home) }

// add puts the Include first in ~/.ssh/config.
func (u userSSHConfig) add() error {
	if err := os.MkdirAll(filepath.Dir(u.file), 0o700); err != nil {
		return err
	}
	return os.WriteFile(u.file, []byte(project.WithInclude(u.text, u.path, u.home)), 0o600)
}

// includeSSHConfig asks once (glov remembers a no in ssh_config.declined)
// to include glov's ssh_config from ~/.ssh/config.
func includeSSHConfig(path string) {
	u, err := readUserSSHConfig(path)
	if err != nil || u.included() || !isConsole(os.Stdin) {
		return
	}
	declined := path + ".declined"
	if _, err := os.Stat(declined); err == nil {
		return
	}
	fmt.Fprintf(os.Stderr, "git fetch %s works by hand once %s has the line\n  %s\n", project.Remote("<vm>"), u.file, u.line())
	if a := strings.ToLower(strings.TrimSpace(ask("add it at the top? [Y/n] "))); a != "" && a != "y" && a != "yes" {
		os.WriteFile(declined, nil, 0o600)
		fmt.Fprintln(os.Stderr, "not added; glov still pushes and fetches itself")
		return
	}
	if err := u.add(); err != nil {
		fmt.Fprintf(os.Stderr, "warning: %v\n", err)
	}
}

// removeSSHHost drops deleted VM vm's block from glov's ssh_config, but not
// that of a VM glovd did not delete (see removeSSHFiles).
func removeSSHHost(vm string) {
	if vmRemains(vm) {
		return
	}
	editSSHConfig(sshConfigPath(), func(text string) string { return project.WithoutSSHHost(text, vm) })
}
