# Let an isolated VM use a Windows VM

A coding agent in an isolated Linux VM can build and test on a Windows VM of the same Mac or Windows PC, such as a .NET
Framework project: it copies its working tree there, runs commands, sees their output live, and copies results back.
Nothing is possible until you allow that one pair of VMs.

```sh
# on the host (the Mac or the Windows PC), by you
glov peer allow <isolated vm> win-test

# in the isolated VM, by the agent or you, in the project's git repository
glov-peer sync win-test
glov-peer exec win-test -- dotnet test
glov-peer cp win-test:TestResults ./
```

`glov-peer help` lists the commands, `glov-peer list` the VMs this one may use. Tell the agent about it, for example in
the project's `AGENTS.md`: "To build and test on Windows, use `glov-peer` (see `glov-peer help`) with the VM `win-test`."

## What a grant opens

Allow a Windows VM you **keep for tests**, not one you work in. Every program in the isolated VM may then run any command
on the Windows VM as its signed-in user, and so reaches, whatever its own egress allowlist says:

- the network of the Windows VM: the internet, and services on your Mac at `10.0.2.2`, those listening on `127.0.0.1`
  included ([networking.md](networking.md)); on a Windows PC, the PC's LAN and VPN and the services on it that Windows
  Firewall lets in ([networking.md](networking.md#windows-vms-on-a-windows-host)). On a Mac you can
  [isolate the Windows VM](windows.md#limit-a-vm-to-an-allowlist-of-hosts), which is recommended: then only the hosts
  of its own allowlist;
- everything stored or signed in on the Windows VM.

Commands never run as SYSTEM, but that is no security boundary: glov's own `glov` user is an administrator of the Windows
VM. A project's folder is no boundary for a command either; it limits only what `sync` and `cp` reach.

What stays with you: starting and stopping VMs, snapshots, screenshots, input, and every grant. The agent is told the
command to ask you for. `glov mcp` has no tool for grants.

`glov peer allow` says this and asks first; without a terminal it needs `--yes`. A grant has no expiry. It ends when you
delete either VM or run `glov peer remove <isolated vm> <windows vm>`, which stops the commands running through it at once.
What was synced stays in `C:\glov-peer` on the Windows VM. `glov peer list` shows the grants.

## In the isolated VM

- **`glov-peer sync <vm>`** makes `C:\glov-peer\<isolated vm>\<project>` a copy of the git working tree, uncommitted and
  untracked files included, sending only what changed. `.git` and what `.gitignore` excludes are neither copied nor
  deleted, so `bin\` and `obj\` survive there; any other file that exists only on the Windows side is deleted. Symbolic
  links and names Windows cannot hold are skipped and listed. Files arrive byte for byte, so with the line endings they
  have in the Linux working tree. A sync goes one way: copy a change made on Windows back with `cp`.
- **`glov-peer exec <vm> -- <command> ...`** runs in the folder that matches the current directory, streams its output and
  returns its exit code; Ctrl+C stops it. No shell is involved: name one (`-- pwsh -Command "..."`). A program given by a relative path is looked up from that folder. It has no
  standard input. It exits with 75 while nobody is signed in to Windows, which takes up to a minute after a boot, and with 125 when
  the command could not be run at all. At most 8 commands per isolated VM run at once, and one that writes more than
  512 MiB of output is stopped. When `glovd` or either VM's Guest Service restarts, the command is lost and `glov-peer`
  exits with 125; the command is stopped on Windows, with everything it started, so it can simply be run again. If
  `glovd` does not come back, that takes a minute.
- **`glov-peer cp <vm>:<path> <destination>`** copies a file or folder back, by its path from the folder that matches the
  current directory. It cannot leave the project's folder, and never brings back a git repository (`.git`, or any folder
  with a `HEAD` file): its config could make git in the isolated VM run a program.
- `<project>` is the name of the repository's folder; `--project <name>` picks another. One sync or copy of a project runs at a time.

`glov-peer` comes with the Guest Service. In a VM made by an older glov, and to `cp` from an older Windows VM, run
`glov vm guest update <vm>` on the host once.

## The log

`glov peer log <isolated vm>` (`--follow`) prints what was done or refused: time, both VMs, action, project, exit code,
bytes, duration and the command, never its output. It is kept on the host, in `<vm>/peer.log`, where no guest can read
it; the oldest actions go once it holds 16 MiB, so a VM that means to
can push them out by doing much more. A command line may hold a secret, so read it before you share it.
