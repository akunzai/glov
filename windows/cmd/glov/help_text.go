package main

// helpCommands are the commands glov help describes, in the order a
// group's page lists them. Each form is a synopsis (after "glov ") and
// its description.
var helpCommands = []helpCommand{
	{path: "host install-broker", summary: "Install or upgrade glov-broker (elevated shell, once)", forms: []helpForm{
		{"host install-broker", `Install or upgrade glov-broker, the service that
starts VMs for every user's glovd (elevated shell,
once); it also removes the old LocalSystem glovd`},
	}},
	{path: "host uninstall-broker", summary: "Remove glov-broker once no VM runs", forms: []helpForm{
		{"host uninstall-broker", `Remove glov-broker once no VM runs (elevated shell)`},
	}},
	{path: "host install", summary: "Install or upgrade glovd for you, started at sign-in", forms: []helpForm{
		{"host install [--cache DIR]", `Install or upgrade glovd for you, in your glov home
(%LOCALAPPDATA%\glov, or GLOV_HOME), started at
sign-in. On a console, Windows asks for administrator
approval when glov-broker is missing or too old; with
Virtual Machine Platform off, it says to turn that on.
--cache moves the image cache
to another local drive, and an upgrade without it
keeps the previous one`},
	}},
	{path: "host uninstall", summary: "Remove your glovd", forms: []helpForm{
		{"host uninstall", `Remove your glovd; VMs and data stay`},
	}},
	{path: "host upgrade", summary: "Upgrade glov from GitHub Releases, or check for a newer one", forms: []helpForm{
		{"host upgrade [--check] [--version TAG] [--force] [--dry-run] [--json] [--yes] [--no-install] [--cache DIR]", `Check GitHub Releases for a newer glov (alias: host
update); --check only reports, exiting 0 either way
(see update_available with --json). Otherwise it
downloads the Windows archive, checks its SHA-256,
unpacks it and runs its glov host install (not with
--no-install), asking first on a console; elsewhere,
or with --json, it needs --yes: glovd restarts,
cutting off running exec jobs and share syncs; VMs
keep running. Routine upgrades need no elevation; it
prints an optional or required elevated glov host
install-broker only when glov-broker is missing or its
protocol or revision changed. --version installs
that tag, --force the same version again, --dry-run
shows the plan. Refused for a development build.
Management commands also check once a day on a
console and print a line when a release is newer, and
glov claude, codex and agy before their session;
GLOV_SKIP_UPDATE_CHECK=1 mutes it`},
	}},
	{path: "vm create", summary: "Create an isolated Linux VM, or a Windows 11 VM", forms: []helpForm{
		{"vm create <vm> [--distro NAME] [--harness NAME]... [--no-sessions] [--egress open|restricted] [--cpus N] [--memory SIZE] [--disk-size SIZE] [--storage DIR]", `Create an isolated Linux VM from the newest build of
ubuntu (26.04 LTS, the default) or debian (13)
(defaults: 2 vCPUs, 4G, 32G; the disk can be at most
64T): it has no network adapter and reaches only the
hosts glov egress allows, through the egress proxy
(--isolated is accepted and changes nothing);
--harness claude, codex or antigravity
(repeatable) sets up that coding
agent: its settings, the hosts it needs, a placeholder
for its API key (glov secret grant gives it the
secret), and the user glov signed in on tty1; --egress
open lets it reach any public host, still only through
the egress proxy; --no-sessions keeps no conversation
records on this host (%LOCALAPPDATA%\glov\sessions\<vm>);
--storage keeps the VM's disk, template and snapshots in
DIR\<vm>, such as on an external drive: DIR is an
existing folder on a local NTFS drive, and the VM must
be stopped before the drive is ejected`},
		{"vm create <vm> --os windows [--language TAG] [--edition Professional|Core] [--time-zone ID] [--cpus N] [--memory SIZE] [--disk-size SIZE] [--storage DIR]", `Install Windows 11 on a new VM, unattended, and wait
until its Guest Service answers (defaults: en-US,
Professional, this PC's time zone, 6 vCPUs, 12G, 200G;
at least 2 vCPUs, 4G and 64G). The first one downloads the
media from Microsoft (about 5 GB) and keeps them; the
install then takes about 10 minutes. It reaches the
internet directly, through NAT, and has no egress
rules, secrets, coding agents, live shares or glov
ssh. An install that fails or is interrupted
(Ctrl+C) is not resumed: delete the VM. Windows is
installed without a licence: activate each VM with
one of your own. --time-zone takes a Windows ID, such
as Taipei Standard Time (tzutil /l lists them).
--storage is as for a Linux VM`},
	}},
	{path: "vm list", summary: "List your VMs and their state", forms: []helpForm{
		{"vm list", `List your VMs and their state (alias: vm ls)`},
	}},
	{path: "vm status", summary: "Show one VM's state", forms: []helpForm{
		{"vm status <vm>", `Show one VM's state; <vm> is a name or unique prefix`},
	}},
	{path: "vm start", summary: "Start a VM", forms: []helpForm{
		{"vm start <vm>", `Start a VM; it keeps running after glov exits`},
	}},
	{path: "vm stop", summary: "Shut a VM down, waiting up to 60 s before turning it off", forms: []helpForm{
		{"vm stop <vm> [--force]", `Shut a VM down, waiting up to 60 s before turning it
off; --force turns it off at once. A project VM
reached through git (glov claude) has its branches
fetched first, unless --force`},
	}},
	{path: "vm reboot", summary: "Restart a VM and wait until its Guest Service answers", forms: []helpForm{
		{"vm reboot <vm> [--timeout SECONDS]", `Restart a VM and wait until its Guest Service answers
(default 600 s)`},
	}},
	{path: "vm reset", summary: "Return a stopped, frozen VM to its template", forms: []helpForm{
		{"vm reset <vm>", `Return a stopped, frozen VM to its template: a
new disk, and the egress settings frozen with it;
shares stay; glov vm start runs it`},
	}},
	{path: "snapshot list", summary: "List a VM's disk-only snapshots", forms: []helpForm{
		{"snapshot list <vm>", `List a VM's disk-only snapshots, oldest first, marking
the one its disk starts from (alias: ls)`},
	}},
	{path: "snapshot create", summary: "Snapshot a stopped VM's disk, with its egress settings", forms: []helpForm{
		{"snapshot create <vm> <name>", `Snapshot a stopped VM's disk, with its egress
settings; NAME is 1 to 64 characters from A-Z a-z 0-9
. _ -. A running VM is refused: this edition takes
disk-only snapshots`},
	}},
	{path: "snapshot revert", summary: "Give a stopped VM a fresh disk on the snapshot, and its egress settings", forms: []helpForm{
		{"snapshot revert <vm> <name>", `Give a stopped VM a fresh disk on the snapshot, and
its egress settings back as vm reset does (what was
revoked or removed since stays so); shares stay`},
	}},
	{path: "snapshot delete", summary: "Delete a snapshot no later one builds on", forms: []helpForm{
		{"snapshot delete <vm> <name>", `Delete a snapshot no later one builds on (alias: rm);
the VM's disk keeps what it holds`},
	}},
	{path: "vm configure", summary: "Change a stopped VM's size, or a VM's egress mode", forms: []helpForm{
		{"vm configure <vm> [--cpus N] [--memory SIZE] [--disk-size SIZE]", `Change a stopped VM (alias: vm config); the disk only
grows, and a Linux guest grows / on its next boot (in
a Windows one, extend C: in Disk Management)`},
		{"vm configure <vm> --egress open|restricted [--allow-plain-secrets]", `Isolated VM, running or not: open lets the guest
reach any public host, still only through the egress
proxy (secrets and the egress log unchanged; private
networks still need egress allow --private);
restricted goes back to the allowlist. Applies to the
next connection. Opening a VM whose harness holds a
secret as a real value in tmpfs needs
--allow-plain-secrets, or a yes on a console`},
	}},
	{path: "vm trust list", summary: "Print the CA certificates an isolated VM trusts", forms: []helpForm{
		{"vm trust list <vm>", `Print the CA certificates an isolated VM trusts`},
	}},
	{path: "vm trust add", summary: "Trust one PEM certificate in the guest and the egress proxy", forms: []helpForm{
		{"vm trust add <vm> <ca.pem> [--name NAME]", `Trust one PEM certificate, such as a private network's
CA, in the guest's system store and in the egress
proxy's checks of the VM's intercepted hosts; NAME
(A-Z a-z 0-9 . _ -) defaults to the file name without
its extension and replaces one of that name. A running
VM is updated at once, a stopped one when it starts`},
	}},
	{path: "vm trust remove", summary: "Stop trusting a certificate", forms: []helpForm{
		{"vm trust remove <vm> <name>", `Stop trusting a certificate (alias: rm)`},
	}},
	{path: "vm delete", summary: "Delete a VM and its disk", forms: []helpForm{
		{"vm delete <vm> [--force] [--yes]", `Delete a VM and its disk (alias: vm rm); <vm> must be
the exact name, and it asks unless --yes or -y.
Refuses a running VM unless --force is passed (asks
before force-stopping and deleting, unless --yes is
also given). A project VM's commits that no local
branch has are listed first, once glov offers to
start it to fetch them (not with --yes, and --force
skips fetching a running VM with a warning), and its
glov-<vm> remote goes with it. So do the tokens glov
secret login stored for the VM, which stay valid at
the provider`},
	}},
	{path: "vm console", summary: "Print the serial console of the VM's current or last boot", forms: []helpForm{
		{"vm console <vm> [--follow]", `Print the serial console of a Linux VM's current or last
boot, from firmware to login, without escape
sequences; --follow (-f) keeps printing until Ctrl+C`},
	}},
	{path: "vm screenshot", summary: "Save a picture of a Windows VM's screen", forms: []helpForm{
		{"vm screenshot <vm> -o <file> [--max-width N]", `Save a running Windows VM's screen as a PNG, also during
Windows Setup, at the sign-in screen and with a UAC
prompt open; scaled down to --max-width (default 1280)`},
	}},
	{path: "vm wait", summary: "Wait until a VM runs, or its Guest Service answers", forms: []helpForm{
		{"vm wait <vm> [running|guest-ready] [--timeout SECONDS]", `Wait until a VM runs, or its Guest Service answers
(default: running, 60 s)`},
	}},
	{path: "exec", summary: "Run a command in the guest, without a shell", forms: []helpForm{
		{"exec <vm> [--cwd DIR] [--as system|user] -- <command> [args...]", `Run a command in the guest, without a shell (write
/bin/sh -c "..." for one), stream its output and exit
when it exits (background programs it started keep
running with later output discarded; redirect their
output to keep it, or on an older Guest Service); --cwd
must exist; Windows guests: cmd.exe /c or
powershell.exe -Command; --as user runs in the signed-in user's
session and exits 75 while nobody is signed in; Ctrl+C
kills the command`},
	}},
	{path: "cp", summary: "Copy a file or directory between the host and a guest", forms: []helpForm{
		{"cp <src> <dst>", `Copy a file or directory between the host and a guest;
write the guest side as <vm>:<path>, such as
dev:/root/proj or win:C:\work (a one-letter prefix is a
drive letter);
a directory's contents land at <dst>; the host side
must lie in one of the VM's shares (a rw one when
copying from the guest) or in
%LOCALAPPDATA%\glov\scratch`},
	}},
	{path: "share add", summary: "Share a host folder with a VM", forms: []helpForm{
		{"share add <vm> <name> <host-folder> [--mount] [--ro|--live] [--exclude PATTERN]...", `Share a host folder with a VM: the guest sees it at
/mnt/<drive>/<path>, such as /mnt/c/src/proj (in a
Windows guest C:\mnt\c\src\proj); --ro
keeps cp from the guest out of it; --live keeps the
folder and the guest copy in step both ways while the
VM runs (a change made on both sides keeps the newer
one), through a glov share agent in the background;
--mount (Linux guests) mounts the folder itself, with no
copy to sync, for small folders both sides write: files
open more slowly than a copy's, and with --ro the guest
cannot write them;
--exclude takes a gitignore pattern a sync leaves
alone (repeatable)`},
	}},
	{path: "share remove", summary: "Remove a share", forms: []helpForm{
		{"share remove <vm> <name>", `Remove a share (alias: share rm); files already in the
guest stay`},
	}},
	{path: "share list", summary: "List a VM's shares", forms: []helpForm{
		{"share list <vm>", `List a VM's shares (alias: share ls)`},
	}},
	{path: "share sync", summary: "Mirror a share's host folder, or one directory of it, into the guest", forms: []helpForm{
		{"share sync <vm> <name>[/<subdir>] [--verify]", `Mirror a share's host folder, or one directory of it,
into the guest: changed files are written, files the
host lacks are deleted, excluded paths are left alone;
--verify rehashes every file on both sides; Ctrl+C
cancels it, in the guest too; for a live share, asks
its agent for a full round, starting the agent if
none runs`},
	}},
	{path: "share status", summary: "Show the running syncs and the live and mounted shares", forms: []helpForm{
		{"share status <vm> [<name>] [--watch]", `Show the running syncs and the file the guest is on,
the live shares with their latest conflicts, and the
mounted shares;
--watch (-w) repeats every 2 s until none runs`},
	}},
	{path: "egress list", summary: "Print an isolated VM's egress allowlist", forms: []helpForm{
		{"egress list <vm>", `Print an isolated VM's egress allowlist (alias: ls);
everything else is denied`},
	}},
	{path: "egress allow", summary: "Allow hosts, *.suffix names or IP addresses", forms: []helpForm{
		{"egress allow <vm> <host>... [--private]", `Allow hosts (alias: add): a name, *.suffix (names
below suffix) or an IP address, for ports 443 and 80,
or with :port for that port only; applies to the next
connection, without a restart. A host must resolve to
a public address; --private (exact names or addresses
only) also lets it resolve to RFC 1918, CGNAT and
unique local ones, for a VPN or self-hosted service;
glov egress list marks it (private)`},
	}},
	{path: "egress remove", summary: "Remove entries from the allowlist", forms: []helpForm{
		{"egress remove <vm> <entry>...", `Remove entries from the allowlist (alias: rm)`},
	}},
	{path: "egress log", summary: "Print the VM's egress connections", forms: []helpForm{
		{"egress log <vm> [--denied] [--follow] [--lines N]", `Print the VM's egress connections (UTC time, decision,
target, bytes in and out, reason), the last 100 or N;
--denied only those refused (deny) or unreachable
(fail); --follow (-f) keeps printing until Ctrl+C`},
	}},
	{path: "egress mcp", summary: "Let MCP clients change the allowlist", forms: []helpForm{
		{"egress mcp <vm> on|off", `Let MCP clients change the allowlist (on), or not
(off, the default); glov mcp has no tool for this`},
	}},
	{path: "peer list", summary: "Print which isolated VM may use which Windows VM", forms: []helpForm{
		{"peer list [<vm>]", `Print which isolated VM may use which Windows VM
(alias: ls), or only <vm>'s`},
	}},
	{path: "peer allow", summary: "Let one isolated VM use one Windows VM", forms: []helpForm{
		{"peer allow <vm> <windows vm> [--yes]", `Let one isolated VM use one Windows VM (alias: add),
until you remove it or delete either VM: in <vm>,
glov-peer sync, exec and cp then work on
C:\glov-peer\<vm>\<project>, as the user signed in
there. Prints what it opens and asks first; without a
terminal it needs --yes (-y). glov mcp has no tool
for this`},
	}},
	{path: "peer remove", summary: "Take the permission back at once", forms: []helpForm{
		{"peer remove <vm> <windows vm>", `Take the permission back at once (alias: rm), stopping
the commands that run through it; what was synced
stays in C:\glov-peer on the Windows VM`},
	}},
	{path: "peer log", summary: "Print what an isolated VM did on other VMs", forms: []helpForm{
		{"peer log <vm> [--follow] [--lines N]", `Print what an isolated VM did, or was refused, on
other VMs (UTC time, VMs, action, project, exit code,
bytes, duration, command, never its output), the last
100 or N (-n); --follow (-f) keeps printing until
Ctrl+C. A command line may hold a secret`},
	}},
	{path: "vm harness install", summary: "Install the VM's harnesses", forms: []helpForm{
		{"vm harness install <vm> [--harness NAME]... [--with docker]... [--no-host-config]", `Install the VM's harnesses (or only the --harness
ones) as the guest user, with the hosts they install
from allowed for the install only; the allowlist ends
as it was, Ctrl+C included. It also installs gh, glab
and mise where missing, and with --with docker Docker
and Compose, which reach only the hosts the VM allows
(allow the image registries you use). Then it copies your
harness config from your user profile into the guest
(instructions, rules, skills, agents and commands, and
all of .agents but its memories; never the harness's
settings, hooks or credentials; one way, links
followed; at most 10,000 files and 256 MiB, or the MiB
in GLOV_HOST_CONFIG_MAX_MIB; --no-host-config copies
none), links the conversation
records to the harness-sessions share,
and stops the VM and freezes it as a template, egress
settings included; a frozen VM is reset first and the
install merged into the template. A project's VM
(glov claude) keeps running and is not frozen`},
	}},
	{path: "vm harness add", summary: "Add a harness to a running isolated VM", forms: []helpForm{
		{"vm harness add <vm> <harness> [--no-host-config]", `Add a harness to a running isolated VM created with
--harness, and install it: its environment, home files
(one already there is kept), secret links and runtime
hosts, as vm create --harness sets them up. Its
secrets still need glov secret grant. Not on a frozen
VM`},
	}},
	{path: "secret set", summary: "Store a secret for isolated VMs, read from stdin", forms: []helpForm{
		{"secret set <name> --host <host>... [--forge github|gitlab]", `Store a secret for isolated VMs, read from stdin
(typed as one * per character on a console, then
confirmed), never from the command line; encrypted
for this machine (DPAPI) in glovd's data directory.
It may be sent only to the --host entries (as glov
egress allow takes them; repeat for more). --forge
makes it a git sign-in: git, gh and glab in a VM
granted it sign in with it, and its requests reach
only the VM's repositories (glov secret repos)`},
	}},
	{path: "secret source", summary: "Take a secret's value from a command's stdout, such as gh auth token", forms: []helpForm{
		{"secret source <name> --host <host>... [--forge github|gitlab] -- <command> [args...]", `Take a secret's value from a command's stdout, such
as gh auth token: glov runs it as you (stdin closed,
stderr discarded, at most 10 s) now, at glov secret
grant, at each glov claude|codex|agy start and at
glov secret refresh, and stores what it prints as
set does`},
	}},
	{path: "secret refresh", summary: "Run a source secret's command again and store its value", forms: []helpForm{
		{"secret refresh <name>", `Run a source secret's command again and store its
value`},
	}},
	{path: "secret list", summary: "Print each secret's name, source and hosts, never a value", forms: []helpForm{
		{"secret list [--json]", `Print each secret's name, source and hosts, never a
value (alias: ls)`},
	}},
	{path: "secret remove", summary: "Delete a secret and every VM's grant of it", forms: []helpForm{
		{"secret remove <name>", `Delete a secret and every VM's grant of it (alias: rm)`},
	}},
	{path: "secret grant", summary: "Let an isolated VM use secrets, and print its grants", forms: []helpForm{
		{"secret grant <vm> <name>... [--allow-plain-secrets]", `Let an isolated VM use secrets, and print its grants.
The guest holds glov-secret:<name>; the egress proxy
puts the value in its place in request headers sent
to the secret's hosts, over TLS it intercepts with
the egress CA the VM trusts. Source secrets are
refreshed first. An open VM gets a secret its harness
holds as a real value in tmpfs only with
--allow-plain-secrets, or a yes on a console. For a
git sign-in whose hosts the VM does not allow yet, asks
whether to allow them (default no); without a console it
only prints the glov egress allow command`},
	}},
	{path: "secret revoke", summary: "Stop an isolated VM using secrets, from its next request", forms: []helpForm{
		{"secret revoke <vm> <name>...", `Stop an isolated VM using secrets, from its next
request, and print its grants`},
	}},
	{path: "secret grants", summary: "Print the secrets an isolated VM may use", forms: []helpForm{
		{"secret grants <vm>", `Print the secrets an isolated VM may use`},
	}},
	{path: "secret repos", summary: "Change or print the repositories an isolated VM may reach", forms: []helpForm{
		{"secret repos <vm> [add|remove|list] [<repo>...]", `Change or print the repositories an isolated VM may
reach with its git secrets: on their hosts, git, REST
and GraphQL requests that sign in must name one of
them, else 403 and an egress.log line. Give
<host>/<owner>/<repo>, or <host>/<group>/* for every
repository under a group; requests naming no
repository may only read. With none, the VM reaches
none`},
	}},
	{path: "secret login", summary: "Sign a harness in an isolated VM in to your subscription instead of an API key", forms: []helpForm{
		{"secret login <vm> <harness>", `Sign a harness in an isolated VM in to your
subscription instead of an API key. The tokens stay
on this host as secrets <vm>.<harness>.<name>,
granted to the VM; the guest holds placeholders.
claude: run claude setup-token anywhere and paste the
token it prints. codex and antigravity: the sign-in
runs in the VM in this terminal, and the egress proxy
keeps the tokens of each sign-in and refresh. The
harness is switched to the subscription now if the
VM runs, else when it next starts`},
	}},
	{path: "secret logout", summary: "Sign a harness out of your subscription and back to its API key", forms: []helpForm{
		{"secret logout <vm> <harness>", `Sign a harness out of your subscription and back to
its API key: signs out in the guest first when the VM
runs, then removes the tokens and the VM's grants`},
	}},
	{path: "claude|codex|agy", summary: "Open the harness on the current project in an isolated VM", forms: []helpForm{
		{"claude|codex|agy [--new] [--sync git|live] [--allow-remotes] [--egress open|restricted] [--allow-plain-secrets] [--herdr [--yes]] [harness arguments...]", `Open the harness on the current project (its git
root) in an isolated VM of the project's own,
creating it on the first run with the harness, the
secrets of it you stored, and, once you confirm, the
repositories of the project's remotes
(--allow-remotes without a terminal; on a later run of
a live project, not for remotes new to it). A step that
failed or was interrupted, or a question nobody
answered, is left for the next run; what you removed
stays removed. The project
reaches the VM through git: each run pushes the
current branch to the guest's own repository at
/mnt/<drive>/<path>, and fetches the guest's
branches back as refs/remotes/glov-<vm>/* when it
starts and when you leave; nothing in the guest runs
on Windows until you merge it. --sync live (or live
at the first run's question) shares the folder
instead, kept in step both ways, .git included,
which a folder outside git needs: what the guest
writes there, hooks and git config too, takes effect
on Windows at once, and git must not run here while
the agent works. A VM keeps its mode; delete it to
change it. The harness runs in
a tmux session: detach with Ctrl-b d, run the same
command to attach; --new starts another session.
--herdr runs it in herdr-core instead: in herdr-app,
in a space of the VM's machine; elsewhere attached
here with hc (detach with ctrl+\). It makes the VM a
herdr-core machine, which herdr-core trusts: glov
prints what that lets a hostile guest do, and asks
the first time (--yes without a terminal). hc
reaches it through glov ssh <vm> --.
Arguments glov does not take go to the harness
(after -- when one is also glov's). Also glov agent
<harness>`},
	}},
	{path: "vm fetch", summary: "Fetch a project VM's branches into its project", forms: []helpForm{
		{"vm fetch <vm>", `Fetch a project VM's branches (glov claude) into its
project as refs/remotes/glov-<vm>/*, as glov claude
does when it starts and when you leave`},
	}},
	{path: "vm land", summary: "Land a project VM's new commits on your checked-out branch", forms: []helpForm{
		{"vm land <vm> [<branch>] [--yes=COMMIT]", `Make a project VM's new commits on the checked-out
branch (the guest's branch of that name) again on it
as your commits, signed as you sign, once you
reviewed them, and give the guest the branch back,
so the agent may push it and open a pull request.
Without a terminal it prints the --yes=COMMIT to run
once you did; that lands only while the guest's
branch is still at COMMIT. On a conflict it stops for
you to finish the cherry-pick; run it again after`},
	}},
	{path: "ssh", summary: "Sign in to the guest as glov, or run a command there", forms: []helpForm{
		{"ssh <vm> [-- <ssh options> <command> [args...]]", `Sign in to the guest as glov (sudo without a
password) with Windows' ssh, or run
a command there;
the key and known_hosts live in vms\<vm>
in the glov home`},
	}},
	{path: "vm guest check", summary: "Compare the VM's Guest Service with glovd's by SHA-256, without changing the VM", forms: []helpForm{
		{"vm guest check <vm>", `Compare the VM's Guest Service with glovd's by
SHA-256, without changing the VM`},
	}},
	{path: "vm guest update", summary: "Install glovd's Guest Service on a running VM and wait until it answers", forms: []helpForm{
		{"vm guest update <vm> [--force] [--timeout SECONDS]", `Install glovd's Guest Service on a running VM and
wait until it answers (default 120 s), without a
reboot; nothing changes when the SHA-256 matches; it
is refused while exec jobs or a share sync run, which
--force cuts off, and while live shares are kept in
step, which go on after an update with --force`},
	}},
	{path: "vm stats", summary: "Show the host's memory and each running VM's resource use", forms: []helpForm{
		{"vm stats [<vm>] [--watch] [--json]", `Show the host's memory and each running VM's CPU use
on the host (100% is one host core), memory held on
the host, disk file size, and the guest's own memory,
disk and load; --watch (-w) refreshes every 2 s`},
	}},
	{path: "guide", summary: "Print the agent skill built into glov, or one of its references", forms: []helpForm{
		{"guide [troubleshooting]", `Print the agent skill built into glov, or one of its
references`},
	}},
	{path: "view", summary: "Watch and control a VM in a window", forms: []helpForm{
		{"view <vm> [--read-only] [--log-fps]", `Watch and control a running Windows VM in a window. It
is a plain client of glovd: closing it, or Ctrl+C here,
leaves the VM running, and it waits for a VM or glovd
that is away. The guest's screen follows the window.
Ctrl+Alt+Enter enters and leaves full screen; the Input
menu sends Ctrl+Alt+Delete and turns input off and on.
--read-only starts with input off; --log-fps prints
frame rate, payload bandwidth and frame and input RPC
timing every few seconds. A Linux VM has no screen: glov
vm console. With --remote <host>, here and with vm list,
vm status and vm screenshot, the VM is one of another
Mac or Windows PC, reached with ssh; --remote-home names
another glov root on that Mac`},
	}},
	{path: "mcp", summary: "Serve the VM tools to an MCP client over stdio", forms: []helpForm{
		{"mcp", `Serve the VM tools to an MCP client
over stdio (talks to glovd)`},
	}},
}

func init() {
	helpCommands = append(helpCommands, helpCommand{path: "version", summary: "Print glov's and glovd's versions", forms: []helpForm{
		{"version", "Print glov's version and protocol, then glovd's and whether the two\nwork together (alias: -v, --version)"},
	}})
}
