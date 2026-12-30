# Windows host

The Windows edition of glov runs Linux and Windows 11 VMs on a Windows PC, through the Host Compute Service that WSL 2 and
Windows containers also use. It is a separate Go implementation (`windows/`) of the same `glov` commands, MCP tools and
Guest Service protocol, for the features it has:

- Linux VMs: Ubuntu 26.04 LTS (the default) or Debian 13, from the distros' x86_64 cloud images.
- [Windows 11 VMs](#windows-vms): Professional or Home, installed unattended from Microsoft's own media.
- `glov exec`, `glov cp`, `glov ssh`, `glov vm console`, and [shares](#shares): `glov share sync` copies a host
  folder into the guest, a live share keeps the two in step both ways, and a mounted share shows a Linux guest the
  folder itself.
- Every Linux VM is isolated: no network adapter, its only way out an egress allowlist proxy in `glovd` (`--egress open`
  for any public host); for coding-agent harnesses, model-API keys kept on the host and a template that
  `glov vm reset` returns each task to.
- `glov claude`, `codex` and `agy` on a project, which reaches its VM [through git](isolated-harness-vms.md#on-a-windows-host).
- `glov peer allow` lets an isolated VM [build and test in a Windows VM](peer-vms.md) of yours.
- `glov snapshot list|create|revert|delete`: named snapshots of a stopped VM's disk, with its egress settings.
- `glov vm screenshot` of a Windows VM, and the MCP tools that click, type and scroll in it
  ([Screen and input](#screen-and-input)).
- `glov view`: a window onto a running Windows VM ([A window onto a VM](#a-window-onto-a-vm)).
- `glov --remote <host> view|vm list|vm status|vm screenshot`: the VMs of another Mac or Windows PC, over SSH
  ([Remote access](remote.md#a-windows-pc-at-either-end)). A Mac or PC reaches the VMs of this one the same way.
- `glov mcp`, serving the matching MCP tools.

It has no live snapshots: a snapshot holds the disk of a stopped VM, never its memory.
`glov snapshot delete` refuses a snapshot that a later one builds on (delete the later one first), and `glov vm harness install` refuses a VM that has snapshots. A revert through `glov mcp` restores the
snapshot's egress settings without giving back hosts, private hosts or MCP edits the VM lacks now.

## Requirements

- An x64 PC on Windows 11 with the feature **Virtual Machine Platform** on: run `optionalfeatures`,
  tick it and restart Windows. The Hyper-V feature itself is not needed. Verified on Windows 11 Pro x64.
- Nothing else to install a release; to build from source instead,
  [mise](https://mise.jdx.dev), which installs the Go version in `mise.toml`, and Git. PowerShell or Git Bash both
  work.
- An administrator account, once, to install glov-broker. Everything else, `glov host install` included, runs from a
  normal, non-elevated shell.
- Disk space: about 2 GiB in the cache for Ubuntu, 1 GiB for Debian and 10 GiB for Windows 11, and each VM's disk
  grows to what its guest writes (a Windows guest starts at about 18 GiB).
- For Windows VMs, a Windows licence for each: glov installs without one and does not activate it.

## Install a release

In a normal PowerShell, not an elevated one:

```powershell
irm https://raw.githubusercontent.com/akunzai/glov/main/install.ps1 | iex
```

The script downloads the latest release, checks its SHA-256 and runs its `glov host install`. When glov-broker is
missing or too old, `glov host install` on a console has Windows ask for administrator approval and installs it. If
Virtual Machine Platform is off, it asks nothing and says to turn that on first.
Without a console, or when you decline, it prints the command to run from an elevated PowerShell. Running the script again upgrades, asking first
if `glovd` is running. To pass options (`-Version <tag>`, or `-Yes` to skip that question):

```powershell
& ([scriptblock]::Create((irm https://raw.githubusercontent.com/akunzai/glov/main/install.ps1))) -Version <tag>
```

To install by hand instead, take the Windows x64 archive with `glov.exe`, `glovd.exe`, `glov-broker.exe` and the Guest
Services, and its SHA-256 file:

```powershell
$dir = New-Item -ItemType Directory -Force "$env:TEMP\glov-release"; Set-Location $dir
Remove-Item glov-*-windows-x64* -Recurse -ErrorAction SilentlyContinue
gh release download -R akunzai/glov -p 'glov-*-windows-x64.zip*'
$zip = Get-Item glov-*-windows-x64.zip
(Get-FileHash $zip).Hash -eq (Get-Content "$zip.sha256").Split(' ')[0]   # must print True
Expand-Archive $zip .
& (Resolve-Path glov-*-windows-x64\glov.exe).Path host install
```

To upgrade, in a normal PowerShell:

```powershell
glov host upgrade --check   # ask GitHub Releases, change nothing
glov host upgrade           # download, check the SHA-256, unpack, and run its glov host install
```

`glov host upgrade` fetches releases over HTTPS without `gh` (`GITHUB_TOKEN` or `GH_TOKEN`, if set, goes only to
`api.github.com`, never to the asset downloads). On a console it asks first, and elsewhere (a script, an agent, `--json`) it
refuses without `--yes`: glovd restarts, which cuts off running `exec` jobs and share syncs, while VMs keep running. `--version <tag>` picks another release, `--dry-run` shows the
plan, `--json` prints the result for scripts (`--check` exits 0 either way; read `update_available`), and
`--no-install` only unpacks the release and prints where. Routine releases that leave glov-broker unchanged need no
elevation. When glov-broker is missing or its protocol is older than the release requires, `glov host upgrade` has
Windows ask for administrator approval on a console, and elsewhere, or when that fails, flags a required
`host install-broker` step (`broker_update: "required"` in `--json`); when only a newer non-breaking broker
revision is available, `glovd` still upgrades cleanly and prints a non-blocking optional note (`broker_update: "optional"`),
omitting `broker_update` when nothing changed. A development build (`dev`, `-dirty`, or run from `.build`) is never replaced;
`mise run windows:install` installs those. Management commands also check at most once a day on a console and print
one line to stderr when a newer release exists; `glov claude`, `codex` and `agy` print it before the session, from the
last check, and check again in the background. `GLOV_SKIP_UPDATE_CHECK=1` mutes it.

You can also upgrade by hand: run the steps above with the newer release. Name a tag (`gh release download v0.2.0 -R akunzai/glov ...`) to pick a
release other than the latest. The download folder can be deleted afterwards: `glov host install` copies what it
needs, `glov-broker.exe` included, so the installed `glov host install-broker` works later.

glov runs in two parts:

- **glov-broker**, a Windows service running as SYSTEM, makes the Host Compute Service calls a user cannot: it
  creates, starts and stops the VMs, and makes the [networks](networking.md#windows-vms-on-a-windows-host) Windows VMs
  are on. It builds each VM from a narrow request (CPUs, memory, disk and install media paths), opens those
  files as the caller, takes a disk outside the glov home only from an NTFS volume, refuses one under a link or junction or owned by someone else, and ties each VM to the user
  who made it, so no other user sees or drives it. `glov host install-broker` copies it to
  `%ProgramFiles%\glov\broker` and starts it; it also removes the `glovd` service that earlier builds installed,
  leaving that service's data in `%ProgramData%\glov`. It also makes the
  [certificate](#screen-and-input) Windows VMs' screens need. `glov host uninstall-broker` removes it, with that
  certificate, once no VM runs.
- **glovd** runs as you. `glov host install` copies `glov.exe`, `glovd.exe` and the Guest Service to
  `%LOCALAPPDATA%\glov\bin`, puts that folder on your `PATH`, has Windows start `glovd` at each sign-in and starts it
  now; `glov` also starts it when it is not running. It keeps your VMs, secrets and egress proxies in your glov home,
  `%LOCALAPPDATA%\glov` (`GLOV_HOME`, set as a user environment variable, moves it).

On an upgrade VMs keep running, but every connection a VM has open through the egress proxy breaks while `glovd`
restarts, so let downloads, pushes and harness turns in the VMs finish first. After an upgrade, `glov vm status <vm>`
ends in `update available` until `glov vm guest update <vm>` installs the new Guest Service
([Updates](operations.md#update-the-guest-service)). `glov host install --cache D:\glov-cache` keeps the image cache
elsewhere (Windows' media stay in the glov home), and `glov host uninstall` removes your `glovd`, keeping VMs and data.
`glov` names `glov host install-broker` when glov-broker is missing or too old for it.

Signing out of Windows ends `glovd`, and glov-broker shuts your VMs down unless you are still signed in to another
session (a disconnected Remote Desktop one counts), where `glov` starts `glovd` again. Windows shutting down stops
every user's VMs. Sign in and `glov vm start` them again.

While any VM runs and the PC is on AC power, `glovd` keeps it from idle-sleeping: `powercfg /requests` (elevated) lists
`glov: VM running on AC power` under `SYSTEM` from `glovd.exe`. The display still turns off, closing the lid, the
power button and Start > Sleep still sleep the PC, and on battery nothing is held. `glovd` checks every 30 seconds, so
plugging in, unplugging or the last VM stopping takes effect within that time. The request is `glovd`'s, so while
`glovd` is not running (ended, or after `glov host uninstall`) VMs keep running without it until a `glov` command
starts `glovd` again. `GLOV_KEEP_AWAKE=0 glov host install` turns it off, kept across upgrades as `--no-keep-awake` in
the sign-in command; `GLOV_KEEP_AWAKE=1 glov host install` turns it back on.

Earlier builds ran `glovd` as a SYSTEM service with its data in `%ProgramData%\glov`. Nothing is migrated: copy out
what the old VMs hold, run `glov host install-broker` (which removes that service), create the VMs again and store
the secrets again. Delete `%ProgramData%\glov` from an elevated shell once you no longer need it.

## Build from source

For development, build the same files from a clone and install them the same way:

```powershell
mise trust; mise install
mise run windows:build                        # glov.exe, glovd.exe, glov-broker.exe and the Guest Services in .build\windows
# once, in an elevated shell:
.build\windows\glov.exe host install-broker   # or: mise run windows:install-broker
# then, in a normal shell:
.build\windows\glov.exe host install          # or: mise run windows:install
```

`tools/package-windows.ps1` (pwsh) builds the release archive and its SHA-256 file into `.build\dist\`, as the
release workflow does for a `v<VERSION>` tag.

## First VM

```powershell
glov vm create ubuntu                         # downloads the cloud image once, provisions the VM, starts it and waits for its Guest Service
glov exec ubuntu -- uname -a
claude mcp add glov -- glov mcp           # or point any MCP client at `glov mcp`
```

`--no-start` leaves the new VM stopped. `glov help` lists the command groups and common commands; `glov help <group>` lists a group's commands and
`glov help <group> <command>` shows one command's options, as does `--help` after it. `glov guide` prints the agent skill, which covers the Windows edition's pitfalls.

## Disks on another drive

```powershell
glov vm create build --storage E:\glov         # disk, template and snapshots go in E:\glov\build
```

`--storage <DIR>`, for a Linux or Windows VM, keeps what grows (the VM's disk, template and snapshots) in `<DIR>\<vm>`,
such as on an external drive. `vm.json`, secrets, SSH keys and logs stay in the glov home, and a Linux VM still reads its
base image from the cache there. It is chosen when the VM is created; without it nothing leaves the glov home.

- `<DIR>` is an existing folder on a local NTFS drive. A USB drive is fine, with a note that it may be slow. Other file
  systems, network drives and folders that are, or are reached through, links or junctions are refused with the reason.
- `glov` finds the drive by its volume, not its letter: the VM works on after the letter changes, and another drive under
  the old letter is not mistaken for it.
- While the folder is missing, `glov vm list` and `glov vm status` show `storage unavailable`, and starting, configuring,
  snapshotting or deleting the VM fails and names the folder. Connect the drive and try again.
- **Stop the VM before you eject the drive.** If the drive goes away under a running VM, `glovd` turns the VM off within
  seconds, as if its power had been cut; start it again once the drive is back.
- The folder is checked before each use, since the drive may have been elsewhere: one that others can open, that holds
  links, or whose disks are not as glov left them is refused with the reason.
- `glov vm delete` removes the VM's disks and `<DIR>\<vm>`, or keeps that folder if it holds other files. If the drive is lost for good, stop `glovd` and delete the VM's folder
  `vms\<vm>` in the glov home by hand.
- No share may hold a VM's folder in `<DIR>`, or lie inside one. While a VM's `vm.json` cannot be read, glov does not
  know where its disks are, so no VM's shares sync, stay live or mount; the error names that VM.
- It needs the glov-broker of 0.11.0 or later: run `glov host install-broker` in an elevated shell. VMs without
  `--storage` do not need that.

## Windows VMs

```powershell
glov vm create win11 --os windows             # downloads the media once, installs Windows and waits until it is ready
glov exec win11 -- pwsh -NoProfile -Command '$PSVersionTable.PSVersion'
glov exec win11 --as user -- cmd.exe /c whoami
```

`vm create --os windows` installs Windows 11 x64 unattended: an empty dynamic disk of 200G, 6 vCPUs and 12G of memory
(`--disk-size`, `--cpus`, `--memory`; at least 64G, 2 and 4G), from the media of `--language` and `--edition` (default
en-US Professional; also `Core`, and the languages of Microsoft's catalog, such as `--language zh-TW`). The time zone is
the PC's, or `--time-zone "Taipei Standard Time"` (`tzutil /l` lists the IDs). Setup signs in an Administrators account
`glov` with a random password that never expires, kept in `vms\<vm>\secrets\`, and installs the Guest Service and
PowerShell 7. The command prints each phase and returns when Windows is ready, about ten minutes after the download;
`--no-start` leaves the installed VM stopped. An install that fails, is interrupted (Ctrl+C, `glovd` ending) or is not
done within 60 minutes is not resumed: `glov vm status` says `install-failed` with the reason, `vm start` refuses the
VM, and `glov vm delete` makes room to create it again.

The first Windows VM downloads about 5 GB: Windows' own media, which `glovd` finds in Microsoft's Media Creation Tool
catalog and checks against the SHA-1 there, the PowerShell 7 installer from its GitHub release, and wimlib from
wimlib.net, which unpacks the media; the last two are pinned by SHA-256. They stay in `cache\windows\`, with a
bootable image per edition, for the next VM. Nothing removes them: delete that folder to get the space back.

What differs from a Linux VM:

- It is not isolated: it has a network adapter behind NAT and reaches the internet directly, and your LAN
  ([Networking](networking.md#windows-vms-on-a-windows-host)). `glov egress`, `secret grant`, `vm trust`, coding agents,
  `vm reset` and live shares refuse it.
- `glov ssh` and `vm console` refuse it too; use `glov exec`.
- A share is copied to `C:\mnt\<drive>\<path>`: `C:\src\proj` becomes `C:\mnt\c\src\proj` in the guest.
- `vm configure --disk-size` grows the disk but not C:. Extend it in the guest; the recovery partition behind C: is in
  the way and has to be removed or moved first.
- It boots with Secure Boot and no TPM, so Setup's TPM check is skipped, and BitLocker has no TPM to keep its key in.
- It needs a glov-broker that knows Windows VMs. An older one keeps running your Linux VMs, and `vm create` names
  `glov host install-broker` before it downloads anything.

### Screen and input

```powershell
glov vm screenshot win11 -o screen.png        # --max-width N scales it down (default 1280)
```

This works from the VM's first second, without the Guest Service: during Windows Setup, at the sign-in and lock screens,
and with a UAC prompt on the secure desktop. No window opens and nothing needs elevation. Clicks, keys and scrolling go
through the MCP tools `click`, `move`, `drag`, `type`, `key` and `scroll` ([MCP](install.md)), whose coordinates are
pixels of the latest screenshot of that VM, whoever took it. A new VM's screen is 1280x800; screenshots show whatever
size the guest sets it to, and an open `glov view` window sets it to its own. They show the guest's pointer in its
current shape, where glov last moved it; one that a program in the guest moved by itself still shows there.
After `glovd` connected anew it is an arrow until its shape next changes.

`type` and `key` press the keys of a US keyboard. Characters outside printable US-ASCII, newline and tab are refused
before anything is typed, and a guest set to another keyboard layout or input method types what that makes of those
keys: add the US layout to the guest, or bring the text in as a file with `glov cp`. Typing runs at about
10 characters a second, since some apps lose keys that come faster, so a file is also the way for long text.

Windows serves the screen over RDP on a named pipe that only you can open, and lets one client in at a time. `glovd`
keeps one connection per VM for all callers, closes it after 10 minutes without use and connects again when it dropped;
another program of yours that opens the pipe takes the screen over until the next call. A new connection puts the
guest's pointer in the middle of the screen, and releases what a lost one left pressed: every button, and
every key but Menu, whose release would open a menu.

The VM's process serves the screen only when the PC has a certificate for it, which Windows makes with the Hyper-V
feature on. Without one, glov-broker makes its own when a Windows VM starts (`glov VM display` under Personal in the
computer's certificates, `certlm.msc`): self-signed, trusted by nothing, its private key not exportable. It is replaced
before it expires and once the PC was renamed. The connection's safety is the pipe's access list, not this certificate.

### A window onto a VM

```powershell
glov view win11                # --read-only forwards no input, --log-fps prints frame rate and timing
```

The window shows the VM's screen about 10 times a second and sends it your keyboard, pointer and wheel. It needs no
elevation and is a plain client of `glovd`: closing it, or Ctrl+C in its terminal, leaves the VM running. A Linux VM has no
screen, so use `glov vm console` for it.

- **Keys.** While input is forwarded, Alt, F10, Alt+F4 and Ctrl+C go to the guest; in read-only mode the first three
  work the window. To end the viewer with Ctrl+C, press it in the terminal.
  Shortcuts with the Windows key and Ctrl+Alt+Delete stay with this PC: Input > Send Ctrl+Alt+Delete sends the latter.
  Only printable US-ASCII can be typed, and the guest needs a US keyboard layout ([above](#screen-and-input)); the
  window turns your input method off for itself. A click or drag reaches the guest when you release the button.
- **Full screen.** Ctrl+Alt+Enter, or View > Full Screen, enters it, and Ctrl+Alt+Enter leaves it.
- **Pointer.** Over a Windows VM on a Mac (`--remote`) that leaves its pointer to the host
  ([the pointer](windows.md#the-pointer)), this PC's pointer takes the guest's shape. Where Windows draws a pointer into
  its screen itself, such as over text, that one shows beside this PC's.
- **When the VM or `glovd` is away**, the last picture stays, dimmed, with the reason above it, and the window recovers by
  itself. What you typed before or meanwhile is dropped, never sent to the VM that comes back. An open window does not
  start `glovd`; the next `glov` command does.
- **Screen size.** The guest takes the largest of its screen modes that fits in the window: 640x480, 800x600, 1024x768,
  1152x864, 1280x720, 1280x800, 1280x1024, 1366x768, 1440x900, 1600x900, 1600x1200, 1680x1050, 1920x1080 or 2560x1600.
  Once you let go of its edge, the window shrinks to the guest's picture; maximized, snapped to a side or in full
  screen it keeps its size, and black bars fill the rest. This needs somebody signed in to the guest, and a VM started by a glov-broker that offers
  these modes; an older one offers 1280x800 alone, which the window then scales. Run `glov host install-broker`
  elevated, then `glov vm stop` and `glov vm start` the VM. An existing VM still starts at 1280x800 after that, as it does
  each time, whatever size a window gave it before.
- **Read-only** leaves the guest's screen as it is, too, and the window scales it; turning input on fits it.

An agent can work in the VM meanwhile: the coordinates it clicks at stay those of its own latest screenshot, not of the
window's pictures. Its input and yours do not mix within one call, but take turns.

## Shares

`glov share add <vm> <name> <folder>` names a host folder, which the guest sees at `/mnt/<drive>/<path>` (a Windows
guest at `C:\mnt\<drive>\<path>`), in one of three ways:

| Use | For | The guest has |
| --- | --- | --- |
| `glov share sync` | one-way input, such as a checkout to build | a copy, as of the last sync |
| `--live` (Linux guests) | a project both sides edit | a copy at disk speed, kept in step |
| `--mount` (Linux guests) | a small folder both sides write, such as notes shared with a VM | the host folder itself |

- `glov share sync <vm> <name>` mirrors the host folder into the guest once: changed files are written, and files the
  host lacks are deleted. Run it again after host edits.
- `glov share add <vm> <name> <folder> --live` (Linux guests) keeps the folder and the guest's copy in step both ways
  while the VM runs. A background `glov share agent` started by `share add`, `vm start` and `share sync` copies each
  change within a fraction of a second, and runs a full comparison at its start and every few minutes. A file changed on
  both sides since they last matched keeps the newer one; the other is lost, and `glov share status <vm>` lists the
  path. `glov share sync` on a live share asks its agent for a full comparison at once. The agent exits, letting go of
  the folder, within seconds of the VM stopping or being deleted or of `share remove`.
- `glov share add <vm> <name> <folder> --mount [--ro]` (Linux guests) mounts the folder: at once on a running VM, and
  by itself whenever the VM starts. There is nothing to sync and no conflict to lose an edit to. See
  [Mounted shares](#mounted-shares).

A live share's guest copy is ext4, so `git status` and builds in the guest run at disk speed. Some limits:

- Symbolic links and junctions in the folder are not copied either way and are not followed; neither are the
  `--exclude` paths, on either side: the host refuses a guest change at or below one, and the agent's log lists it.
  On the host a pattern matches names in any case, as Windows finds them (`secret/` also keeps out `SECRET`).
- A guest file whose name a Windows folder cannot hold as itself is not copied to the host: a name ending in a dot or
  a space, a device name such as `NUL`, `CON` or `COM1` (with any extension), or one holding `\ : * ? " < > |` or a
  control character. The agent's log lists them.
- With `core.autocrlf=true` on Windows, the checkout has CRLF line endings and git in the guest shows those files as
  modified. Pin `eol=lf` in `.gitattributes`, or check the repository out with `core.autocrlf=false`.
- The agent runs as you: it stops when you sign out of Windows or the VM stops, and the next `glov vm start` or
  `glov share sync` starts it again, copying what changed meanwhile. It waits out a glovd restart, such as an
  upgrade. Its log is in `%LOCALAPPDATA%\glov\vms\<vm>\sync\`.
- The guest watches the copy with inotify, one watch per directory. A tree with more directories than the guest's
  `fs.inotify.max_user_watches` stops the agent with that error in its log; raise the limit with `sysctl` in the
  guest.

### Mounted shares

`glovd` reads and writes the folder as you, for the guest it belongs to alone; what each side writes is what the other
reads next. Every file access goes to the host and back, so use it for small folders and `--live` for a whole project.

- A folder given as a link is resolved, and `share add` prints the real folder; the guest path follows that one.
- `--ro` is enforced on the host, so root in the guest cannot write either.
- Every user and process in the VM can use the share, whatever modes and owner its files show.
- `glov share list` and `glov share status` show `mounting`, `mounted` or `failed` with the reason. A guest folder that
  already holds files, such as the copy of an earlier share, is not hidden: the mount fails. Move them in the guest, then
  remove the share and add it again.
- While `glovd` is away, as during `glov host install`, file access in the guest waits up to 5 s and then fails with an
  I/O error. It works again by itself once `glovd` is back. A working directory stays valid; files that were open
  must be opened again.

What it does not do:

- No change notifications: a program in the guest that watches the folder (inotify) hears nothing of the host's
  edits, and one on the host's side does hear of the guest's. A program that polls works.
- File modes are not kept: every file shows as `0755`, so scripts run, and `chmod` succeeds without effect.
- The guest cannot make symbolic links, hard links or special files there. A symbolic link made on Windows shows as a
  link and leads where its target says within the guest; a junction does not show at all.
- Names follow Windows: no difference between upper and lower case, and none of the names listed above for a live share.
- Windows' rules for open files hold: a folder with an open file in it cannot be renamed, and a file a Windows
  program holds open without sharing cannot be opened.
- File locks work between programs in the guest, not between guest and host.

## Where things are

| Path | What |
| --- | --- |
| `%ProgramFiles%\glov\broker` | `glov-broker.exe` |
| `%ProgramData%\glov-broker` | glov-broker's log and which user owns each VM ID |
| `%LOCALAPPDATA%\glov\bin` | `glov.exe`, `glovd.exe` and the Guest Service it installs into guests |
| `%LOCALAPPDATA%\glov\vms\<vm>\` | `vm.json`, the VM's disks, `console.log`, `egress.log`, `secrets\` (SSH keys, a Windows VM's password), and each live share's state (`sync\`); only you, SYSTEM and administrators can open it |
| `<DIR>\<vm>\` | The disk, template and snapshots of a VM created with [`--storage <DIR>`](#disks-on-another-drive) |
| `%LOCALAPPDATA%\glov\cache\` | Cloud images converted to VHDX, shared by the VMs as their base disks. After `vm create` and `vm delete`, builds no VM uses are removed, except the newest of each distro, and both commands print what they removed |
| `%LOCALAPPDATA%\glov\cache\windows\` | Windows 11's media as downloaded and as a bootable image per edition, the PowerShell 7 installer and wimlib; kept until you delete the folder |
| `%LOCALAPPDATA%\glov\secrets\` | `glov secret` values, DPAPI-encrypted for you, and `secrets.json` (names, sources, hosts) |
| `%LOCALAPPDATA%\glov\egress-ca\` | The egress CA that isolated VMs trust and that signs the hosts the proxy intercepts |
| `%LOCALAPPDATA%\glov\glovd.log` | `glovd`'s log |
| `%LOCALAPPDATA%\glov\scratch` | Where `glov cp` may write besides a VM's shares |
| `%LOCALAPPDATA%\glov\sessions\<vm>\` | A harness VM's conversation records, per harness; kept after `glov vm delete` |
| `%LOCALAPPDATA%\glov\ssh_config` | The `glov-<vm>` SSH hosts git reaches project VMs through (`glov claude`); `ssh_config.declined` remembers a no to the `Include` |
| `%LOCALAPPDATA%\glov\project-remotes.json` | The repositories of project remotes you let a project's VM reach |

Read a Linux VM's boot with `glov vm console <vm>`, without elevation.

## More

- Networking on a Windows host, of [Linux](networking.md#linux-vms-on-a-windows-host) and
  [Windows](networking.md#windows-vms-on-a-windows-host) VMs, and
  [isolated VMs](networking.md#isolated-vms-on-a-windows-host) with model-API keys and harnesses.
- [MCP on a Windows host](install.md#connect-an-mcp-client): the tools that differ from macOS.
- From Git Bash, set `MSYS_NO_PATHCONV=1` for `glov exec` and `glov cp`. Otherwise guest paths such as `/bin/sh` turn
  into Windows paths.
