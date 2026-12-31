<p align="center"><img src="Sources/GlovViewer/Icons/icon.png" alt="glov icon" width="128" height="128"></p>

# glov

glov runs virtual machines for AI agents: Windows and Linux VMs, on an Apple silicon Mac or on a Windows PC
([Windows host](docs/windows-host.md)). Agents use them in two ways:

- **Drive a VM over [MCP](https://modelcontextprotocol.io).** An agent can start and stop a VM, run commands and move
  files in the guest, see the screen and drive the keyboard and pointer, and take and revert snapshots.
- **Run a coding agent inside an isolated VM.** Claude Code, Codex or Antigravity CLI works unattended on a clone of
  your project in a Linux VM with no network device. It reaches only allowlisted hosts through a proxy on the host,
  and never sees the real API key. See [Run a coding agent in an isolated VM](docs/isolated-harness-vms.md).

On a Mac:

- **Windows** guests run on QEMU with Apple's Hypervisor.framework (HVF).
- **Linux** guests run on Apple's Virtualization.framework, inside the daemon.
- **`glovd`** is a long-running daemon that owns the VMs, so a VM keeps running when an MCP client disconnects.
- **`glov`** is the CLI. `glov mcp` serves the MCP tools over stdio.
- `glov view <vm>` opens a window onto a running VM (`--read-only` forwards no input).
- A small **Guest Service** (Go) runs in each guest and talks to the host over virtio-serial (Windows) or vsock (Linux).

On a Windows PC, the same `glov` commands and MCP tools drive Linux guests (Ubuntu or Debian) and Windows 11 guests
through Windows' Host Compute Service, with `glovd` running as the user, a small `glov-broker` service making the HCS calls
that need SYSTEM, and the Guest Service on `hv_sock`. It also has
isolated harness VMs (Linux), disk-only snapshots and `glov view` for Windows VMs, but no live snapshots.

`glov --remote <host> view <vm>` opens that window onto a VM of another computer, over your own SSH, between Macs and
Windows PCs in any direction ([Remote access](docs/remote.md)).

```mermaid
flowchart LR
  client["MCP client"] -- stdio --> mcp["glov mcp"]
  cli["glov CLI"] --> d
  mcp -- "unix socket (Mac)<br/>named pipe (Windows)" --> d["glovd<br/>LaunchAgent / per-user process"]
  d --> q["QEMU + HVF<br/>Windows guest (Mac)"]
  d --> vz["Virtualization.framework<br/>Linux guest (Mac)"]
  d -- "named pipe" --> b["glov-broker<br/>Windows service"]
  b --> hcs["Host Compute Service<br/>Linux or Windows guest (Windows)"]
  q -- virtio-serial --> wa["Guest Service"]
  vz -- vsock --> la["Guest Service"]
  hcs -- hv_sock --> ha["Guest Service"]
```

Status: glov is in early use by its author. Each release has a macOS arm64 and a Windows x64 archive, installed without administrator rights except for the Windows broker, once ([Installation](docs/INSTALL.md)).

## Quick start

On an Apple silicon Mac with macOS 26 or later, this installs the latest release and starts `glovd` now and at login
(it asks whether to install the Homebrew packages Windows guests need):

```sh
curl -fsSL https://raw.githubusercontent.com/akunzai/glov/main/install.sh | bash
```

On an x64 Windows 11 PC, in a normal PowerShell, then follow [Windows host](docs/windows-host.md#first-vm):

```powershell
irm https://raw.githubusercontent.com/akunzai/glov/main/install.ps1 | iex
```

Run the same line again, or `glov host upgrade`, to upgrade; `glov` says when a newer release is out.
[Installation](docs/INSTALL.md) has the requirements, how to uninstall, and how to build from source. Then add the MCP server (or point any
MCP client at `glov mcp`):

```sh
claude mcp add glov -- glov mcp
```

Create a VM and wait until its Guest Service is ready. `--engine vz` runs Linux on Virtualization.framework and
downloads the newest Ubuntu LTS; `win11` is Windows 11 Arm64 on QEMU, installed unattended in 10 to 15 minutes, and
`glov view` opens a window onto it:

```sh
glov vm create ubuntu --engine vz
glov vm start ubuntu
glov vm wait ubuntu guest-ready --timeout 600
glov exec ubuntu -- uname -a

glov vm create win11
glov vm start win11
glov vm wait win11 guest-ready --timeout 3600
glov view win11
```

## Documentation

- [Installation](docs/INSTALL.md): installing, upgrading, uninstalling and building, on a Mac or a Windows PC
- [MCP and the agent skill](docs/mcp.md): connecting a client, and the tools it gets
- [Windows host](docs/windows-host.md): the Windows edition, how it runs, and what it has
- [Windows VMs](docs/windows.md): creating them, SSH, and syncing host folders into the guest
- [Linux VMs](docs/linux.md): Ubuntu and Debian, and live host folder shares
- [Run a coding agent in an isolated VM](docs/isolated-harness-vms.md): the threat model, setup, egress and its limits
- [Let an isolated VM use a Windows VM](docs/peer-vms.md): building and testing on Windows from an agent's Linux VM
- [Networking](docs/networking.md): what each engine's network reaches, isolated VMs, model API keys and port forwards
- [Remote access](docs/remote.md): the VMs of another Mac or Windows PC over SSH
- [The daemon, updates and resource use](docs/operations.md): `glovd`, its logs and disks, updating the Guest Service, and `glov vm stats`
- [Naming](docs/naming.md): the naming contract
- [The Guest Service protocol](docs/guest-protocol.md)
- [Verification](docs/agents/verification.md): building, testing and end-to-end checks
- [AGENTS.md](AGENTS.md): guidelines for AI agents working in this repo

## License

Apache License 2.0; see [LICENSE](LICENSE). Release archives add `THIRD_PARTY_NOTICES.md` for the code their binaries include.
