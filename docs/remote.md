# Remote VM access

Run the CLI on your computer to operate an existing daemon on another one, over your own SSH. The VM viewer runs
locally; projects, builds, VM disks and guest jobs remain on the remote host. A terminal client running inside an SSH
session cannot implicitly open a window on your laptop.

What works depends on the two computers:

| From | To a Mac | To a Windows PC |
| --- | --- | --- |
| a Mac | [all remote commands](#supported-commands-and-paths) | `view`, `vm list`, `vm status`, `vm screenshot` |
| a Windows PC | `view`, `vm list`, `vm status`, `vm screenshot` | `view`, `vm list`, `vm status`, `vm screenshot` |

Everything here about other commands, `mcp` and copies is between two Macs. With a Windows PC at either end the same four
commands go [through `glov relay`](#through-glov-relay), and the [Windows PC](#a-windows-pc-at-either-end) has a few
needs of its own.

```sh
glov --remote mac-mini vm ls
glov --remote mac-mini view win11 --log-fps
glov --remote mac-mini view ubuntu --read-only
glov --remote mac-mini exec win11 -- powershell.exe -NoProfile -Command 'Get-Date'
glov --remote mac-mini mcp
```

`glov` accepts the same options. Connection options may precede or follow the subcommand, but must precede
`--`; everything after `--` belongs to the guest command.

## Prerequisites

Between two Macs; see [below](#a-windows-pc-at-either-end) for a Windows PC.

- Both clients and the daemon are built from compatible glov sources. Remote access requires the daemon's
  `daemon.info` protocol handshake; an older daemon without it is rejected. Upgrade/install the remote daemon
  separately when it is safe to interrupt its VZ VMs. The remote client never installs, upgrades or restarts it.
- The remote Mac is awake, its user is logged in, and that user's daemon is running. Pre-login recovery, FileVault
  unlocking and automatic recovery after a host reboot are outside this feature.
- System SSH can reach the host. First run `ssh mac-mini true` in your own terminal to establish authentication and
  verify its host key. Host aliases, keys, SSH agents and configured jump hosts use your normal SSH configuration.
  In a noninteractive session (including MCP), authentication must work without a password prompt.
- SSH Unix socket forwarding is permitted on the remote SSH server. glov creates only a private local Unix
  socket; it does not expose a TCP management listener. The remote SSH account is trusted to control its daemon.

A private connection such as Tailscale can provide reachability for ordinary SSH. glov does not manage the
tailnet or require the separate Tailscale SSH feature.

The default remote root is the SSH user's `~/Library/Application Support/glov`, resolved on the remote Mac.
For a daemon with another root, use its absolute path:

```sh
glov --remote mac-mini --remote-home /Volumes/VMs/glov vm ls
```

The laptop's `GLOV_HOME` does not select the remote daemon. `view --home` remains a local-only option; use
`--remote-home` in remote mode. Remote roots cannot contain colons or control characters and must fit the existing
Unix socket path limit (103 UTF-8 bytes including `/glovd.sock`).

## Supported commands and paths

| Command | Remote behavior |
| --- | --- |
| `vm list/ls`, `status`, `start`, `stop`, `wait` | Operate on the selected remote daemon's VMs. |
| `view` | Local native window; its title identifies the VM and SSH host. Keyboard, pointer, scroll and read-only mode use the remote daemon. |
| `screenshot -o PATH` | Capture the remote VM and write `PATH` on the laptop. |
| `exec` | Guest paths, environment and working directory belong to the guest. Output streams locally. Job logs stay on the remote host. |
| `cp` | The host side is an **absolute path on the remote Mac**, still checked against the VM's host-path allowlist. The other side is `vm:guest-path`. |
| `mcp` | MCP stays on local stdio; all tools use the selected remote daemon. Copy-tool host paths refer to the remote Mac and must be absolute. |
| `snapshot` | List/create/revert/delete snapshots on the remote host. |
| `share sync` | Sync an existing remote-host share into its guest. It does not upload laptop files. |
| `share status` | Show the remote VM's running share syncs and the guest file each is on. |
| `guest check/update` | Use the remote daemon's bundled Guest Service. A custom `--guest-service` must be an absolute remote-host path. |

Remote mode rejects `vm create/delete/rm`, `share add/remove/rm/list/ls`, `daemon`, `media` and guest `ssh` commands
before changing local configuration or connecting. Run those commands on the remote Mac. Local CLI operation is
unchanged. No operation silently falls back to a local daemon.

For example, once a file is in an allowlisted remote scratch/share directory:

```sh
glov --remote mac-mini cp /absolute/remote/share/input.txt 'win11:C:\work\input.txt'
glov --remote mac-mini cp 'win11:C:\work\output.txt' /absolute/remote/share/output.txt
```

Use your existing SSH/SCP workflow to move laptop files to/from that remote directory. Relative paths and `~`
are rejected for remote copies rather than being expanded on the wrong Mac. There is no transparent project upload
or synchronization. The daemon's allowlist, symlink checks and read-only-share rules still apply.

## A Windows PC at either end

```powershell
glov --remote other-mac vm ls                        # on a Windows PC
glov --remote other-mac view win11
```

```sh
glov --remote other-pc view win                      # on a Mac
glov --remote other-pc vm screenshot win -o screen.png
```

To reach a Windows PC, that PC needs:

- **OpenSSH Server** (Settings > System > Optional features, or `winget install Microsoft.OpenSSH.Preview`), running, and
  reachable for the account whose VMs you want. Any default shell of its will do.
- **That user signed in** to the desktop, with `glovd` running. A locked or disconnected session is fine. `glov relay`
  starts nothing: if `glovd` is not running, run any `glov` command there, such as `glov vm list`.
- **`glov` on the PATH** that SSH gives a command, from a release that has `glov relay`. If SSH does not find it
  after a first installation, restart the `sshd` service. `ssh other-pc glov version` checks this, and tells of `glovd` too.

To reach a Mac from a Windows PC, its noninteractive SSH PATH needs a `glov` that has `glov relay`, too: `~/.zshenv` sets
that PATH, `~/.zprofile` does not. A Mac reaching another Mac does not need it.

A Windows PC runs the first `ssh` on its PATH. Git for Windows, the optional Windows feature and OpenSSH's own installer
each bring one, and they may read different configuration files and agents; the error about a failed sign-in names the one
that ran. A Mac runs `/usr/bin/ssh`.

`--remote-home` chooses another glov root of a Mac. A Windows PC has one `glovd` per user and refuses it.

Differences from a viewer on the same computer:

- Pictures are compressed, and come as fast as the link carries them, up to about 10 a second; `--log-fps` shows it.
- A VM of a Windows PC takes only what its [screen](windows-host.md#screen-and-input) does: printable US-ASCII, and a drag
  when the button is released.
- After a drop, a Windows PC's viewer signs in again without asking anything, so that needs a key or an agent; with a
  password, open the window again.
- A Mac finds out that a host is a Windows PC by connecting to it. It then refuses `mcp` and any other command than
  the four before it sends anything to `glovd`; a Windows PC refuses them before connecting. Finding out takes a
  sign-in of its own, so a Mac signs in twice when it starts.

## When it does not connect

Each cause has its own message, which names the host. Nothing is installed or started there for any of them.

| Message | What to do |
| --- | --- |
| `cannot connect to <host>: ...` with no `ssh` found | Install OpenSSH Client, or put `ssh` on the PATH |
| `ssh could not connect or sign in to <host>: ...` | ssh's own words follow, with the path of the ssh that ran. Run that `ssh <host>` in a terminal: it settles an unknown host key, a password or a wrong name |
| `no glov on the PATH that <host> gives an SSH command` | Install glov there, or correct the PATH as above |
| `the glov on <host> is too old for this connection` | Upgrade glov there |
| `glov ... on <host> speaks relay protocol N, this glov M` | Install the same release on both |
| `glovd is not running on <host>` | Start it there |
| `<host> printed over 64 KiB before glov relay answered` | Quiet the profile of the shell SSH starts there |
| `no answer from glov relay on <host>` | The host or its shell hangs, or a password was awaited too long: try `ssh <host> glov version` |
| `lost the connection to <host> during ...` | Run it again. For input, `it may have taken effect`: look at the screen first |
| `ssh ended with status N: ...` | None of the above could be told: the output of what ran follows |

Between two Macs the messages are those of the forwarded socket instead, and name the host as well.

## Through `glov relay`

A Mac's daemon listens on a Unix socket, which SSH can forward; a Windows daemon listens on a named pipe, which it
cannot. So with a Windows PC at either end the client runs `glov relay` on the host over SSH and speaks with it on its
stdin and stdout. `glov relay` is internal: it is not in `glov --help`, and only `--remote` runs it. It bridges to the
`glovd` of the user who signed in, opens no port, installs and starts nothing, and ends with its stdin.

A Mac uses it only for a host that shows it is not a Mac: its shell says that it has no `printf`, which every shell of a
Mac has, when asked for the home directory, or, where that or the forwarded socket fails otherwise, it says that it runs
Windows or Linux. A failure alone proves nothing, and once a Mac's `glovd` answered the host stays a Mac.

The remote command is `glov relay` and nothing else, since the host's shell may be sh, zsh, cmd or PowerShell, which
quote differently. The rest goes over stdin and stdout as [JSON-RPC 2.0](https://www.jsonrpc.org/specification), one
UTF-8 object per line:

```text
client  {"jsonrpc":"2.0","method":"relay.open","params":{"protocol":1}}
relay   glov-relay: {"protocol":1,"version":"0.8.0","os":"windows","instanceID":"5f0c..."}
client  {"jsonrpc":"2.0","id":1,"method":"screen.screenshot","params":{"vm":"win","maxWidth":8192,"aside":true}}
client  {"jsonrpc":"2.0","id":2,"method":"input.key","params":{"vm":"win","key":"enter","connectionID":"7/0"}}
relay   {"jsonrpc":"2.0","id":2,"result":{}}
relay   {"jsonrpc":"2.0","id":1,"result":{"png":"iVBO...","width":1280,"height":800,...}}
```

- **Opening.** The client writes `relay.open`, a notification, without waiting. `home` in it names another root of a Mac.
- **Hello.** The relay's first line is the marker `glov-relay: ` and an object with the relay's `protocol`, glov's
  `version`, `os` (`macos` or `windows`) and the `instanceID` of the running `glovd`. A client skips what a login shell
  printed before the marker, up to 64 KiB. With an `error` in it (code -32010: no `glovd` is running) the relay ends.
- **Versions.** Protocol 1 is the only one. If the client's number is another, the relay says its own and ends, and the
  client tells the user. New optional fields do not change it: both ends ignore what they do not know.
- **Requests** may overlap, and answers come in any order, so input does not wait for a picture to be made. The relay
  passes `vm.list`, `vm.status`, `screen.screenshot`, `screen.fit` and `input.click`, `move`, `drag`, `type`, `key` and
  `scroll`; it refuses the rest (-32601).
- **One `glovd`.** The relay holds one connection to it and ends when that does, so one relay never speaks for two.

Results have the shape the macOS daemon gives them, whichever edition answers:

| | Through a relay | What the Windows relay changes |
| --- | --- | --- |
| Framing | one object per line | its pipe has a length before each |
| `vm.list` | `{"vms":[...]}` | a bare array |
| A VM | `name`, `state`, `engine`, `guestService`, `screenFits`, `installFailure`; `os` only as `windows`, for a Windows VM of a Windows PC | leaves out what only it has |
| Which daemon | `instanceID` in the hello | the two number their protocols on their own, so `daemon.info` does not pass |
| Errors | -32000 for a failure, -32001 for no signed-in guest user, -32003 for stale input | its codes 1 to 4 |

**Input** names the frame it was made on: a Windows daemon gives each screenshot a `connectionID`, and input carries that
and the frame's size, so the daemon refuses (-32003) what was meant for a screen that is gone. A macOS daemon gives none;
there the viewer drops input itself when the connection or the daemon changed. In both cases what was
queued before a disconnect is dropped, never sent after it; only the one event already handed to ssh may still arrive.

**Bounds.** The remote host is trusted with its own VMs, not with your computer. A client takes at most 64 MiB in a line,
which is a picture of 48 MiB, and 8192 pixels a side for a screen, checked before the picture is decoded; the relay takes
1 MiB in a request. Control characters and escape sequences are removed from whatever remote text is shown, and the only
file a remote command writes is the one `-o` names.

`windows/internal/relay/testdata/messages.json` holds examples that the tests of both editions read.

## Disconnects and uncertain outcomes

Closing a viewer or MCP client does not stop remote VMs or submitted managed jobs. Remote `exec` prints the job ID
on stderr once submission succeeds; reconnect with the same host/root and use MCP `exec_read` with that ID to read
its status and output. `exec_kill` is an explicit cancellation operation.

The viewer dims the last frame and shows a connection error after detecting a failure. Subsequent frame polls can
establish a fresh SSH tunnel. Input is disabled until a frame is received; queued events and unfinished gestures
from an earlier connection are discarded. A frame also carries a daemon-instance identity, so a replacement daemon
does not inherit old-frame input. Events already accepted by a daemon may have taken effect.

Requests are not automatically replayed. If a connection fails after an operation was sent, the error says its
outcome may be unknown: inspect remote state before resubmitting. A missing daemon, SSH failure or incompatible
protocol never triggers installation, daemon restart or a change of destination.

`--log-fps` reports frame rate, base64 frame-payload MiB/s, frame RPC/decode round-trip time and successful input RPC
round-trip time every few seconds. These are application measurements: payload throughput excludes SSH overhead,
and RPC time is not a measurement of human input-to-display latency. `n/a` means no input samples in that interval.

With a Windows PC at either end this is the same, but for a new `ssh` that runs `glov relay` in place of the tunnel.
`ssh` ends with `glov`, also when `glov` is killed, and the relay ends with `ssh`.

A request that `glovd` leaves unanswered for 30 seconds ends the relay's connection too, so that what waits in it is not
done later.

## Verification

Follow `docs/agents/verification.md` for build, normal tests, strict cooperative-pool tests and isolated VM roots.
The remote transport tests use a boundary fixture for SSH while forwarding real Unix socket RPCs. They cover version
rejection, copies/allowlists, lost replies without replay, job continuity and stale-input rejection. Viewer state
tests cover frame readiness and invalidation across disconnects/replacement connections.

For an optional **same-host** real-SSH integration check, set `GLOV_TEST_SSH_HOST` to an SSH alias that points back
to the current Mac. The test starts its own isolated daemon and Guest Service fixture; do not point it at another Mac,
because its test root exists on the local filesystem:

```sh
GLOV_TEST_SSH_HOST=mac-mini swift test --filter RemoteCLITests
```

This check exercises SSH, CLI, MCP, guest execution and copies. It does not prove two-Mac latency or desktop usability.
Before declaring remote control fully verified, use a laptop and a remote Mac with disposable Windows and Linux guests:

1. Exercise list/status/start/stop, viewer input/read-only mode, screenshot output, copies, and MCP against the selected
   remote root. Use fixture data and `samples/HelloFramework` for the Windows development workflow.
2. Show installation dialogs, forms and development/debugging interactions; record the viewer and its timing output.
3. Interrupt the private-network/SSH connection and reconnect. Confirm a visible disconnected state, no delayed old
   input, the correct host/VM after recovery, and continued VM/job execution after disconnect and viewer close.
4. Check authentication/host-key errors, missing daemon, incompatible protocol and unsupported remote commands.

Capture only controlled guest/viewer contents; never include real credentials, personal data or VM `secrets/`.

With a Windows PC at either end, `docs/agents/verification.md` has the checks (Remote through a relay).
