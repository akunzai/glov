# Installation

glov runs on an Apple silicon Mac or an x64 Windows 11 PC. Each [release](https://github.com/akunzai/glov/releases/latest)
has an archive for either, with a SHA-256 file.

- [macOS](#macos)
- [Windows](#windows)
- [Upgrade](#upgrade)
- [Uninstall](#uninstall)
- [Build from source](#build-from-source)

Then create a VM ([on a Mac](../README.md#quick-start), [on a Windows PC](windows-host.md#first-vm)) or
[connect an MCP client](mcp.md).

## macOS

```sh
curl -fsSL https://raw.githubusercontent.com/akunzai/glov/main/install.sh | bash
```

The script downloads the latest release, checks its SHA-256, puts it in `~/.local/opt/glov` with a link in
`~/.local/bin`, and runs `glov host install`. Nothing asks for `sudo` or needs `gh`. On a terminal it asks whether you will
run Windows guests, and if so installs what is missing of `glov-qemu`, `swtpm` and `wimlib` with Homebrew, or points to
[brew.sh](https://brew.sh) when there is no Homebrew. Options go after `bash -s --`: `--version <tag>` picks a release,
and `--windows-guests` or `--no-windows-guests` answers the question beforehand. Running it again upgrades, asking first if that
interrupts running VMs or work (`--yes` skips that, and is needed without a terminal).

### Requirements on a Mac

- An Apple silicon Mac on macOS 26 or later
- Nothing else to install a release: no administrator rights, `gh`, Xcode, Command Line Tools, Go or Homebrew.
- `brew install akunzai/tap/glov-qemu swtpm wimlib`, for Windows guests: QEMU and its UEFI firmware, a software TPM, and
  `wimlib-imagex` to build the install ISO. `glov-qemu` is a QEMU build whose virtio-balloon gives the memory a guest
  hands over back to macOS, for `glov vm balloon`, and which lets Windows restart after a live snapshot
  ([windows.md](windows.md#restarting-after-a-live-snapshot)); Homebrew's `qemu` does neither, but works otherwise.
  `glov-qemu` is keg-only, so it stays off `PATH` and leaves `qemu` alone. With both installed, `glovd` uses `glov-qemu`
  with the firmware that ships with it. A live snapshot reverts only under the QEMU it was taken with, so on a Mac that
  has `qemu` the install script asks before it adds `glov-qemu`; a VM made before then
  needs [a change too](windows.md#give-memory-back-to-macos) to give memory back
- Nothing from Homebrew for Linux guests: `glov-image`, shipped and installed with glov, converts the cloud image and
  checks Ubuntu's signature
- Disk space: a Windows VM disk grows to tens of GiB. Install media and cloud images add several GiB more.

### By hand on a Mac

Take the macOS arm64 archive with `glov`, `glovd`, `glov-image` and the Guest Services, and its SHA-256 file.
`~/.local/bin` must be on your `PATH`:

```sh
cd "$(mktemp -d)"
gh release download -R akunzai/glov -p 'glov-*-macos-arm64.tar.gz*'
shasum -a 256 -c glov-*-macos-arm64.tar.gz.sha256
mkdir -p ~/.local/opt/glov ~/.local/bin
tar -xzf glov-*-macos-arm64.tar.gz -C ~/.local/opt/glov --strip-components 1
ln -sf ~/.local/opt/glov/glov ~/.local/bin/glov
glov host install
```

`gh release download` and `curl` leave no quarantine attribute on the archive, so Gatekeeper does not check the
binaries. An archive fetched with a browser carries one; clear it before unpacking with
`xattr -d com.apple.quarantine glov-*-macos-arm64.tar.gz`.

## Windows

In a normal PowerShell, not an elevated one:

```powershell
irm https://raw.githubusercontent.com/akunzai/glov/main/install.ps1 | iex
```

The script downloads the latest release, checks its SHA-256 and runs its `glov host install`. When glov-broker is
missing or too old, `glov host install` on a console has Windows ask for administrator approval and installs it. If
Virtual Machine Platform is off, it asks nothing and says to turn that on first. Without a console, or when you decline, it prints the command to run from an elevated PowerShell. Running the script again upgrades, asking first
if `glovd` is running. To pass options (`-Version <tag>`, or `-Yes` to skip that question):

```powershell
& ([scriptblock]::Create((irm https://raw.githubusercontent.com/akunzai/glov/main/install.ps1))) -Version <tag>
```

### Requirements on a Windows PC

- An x64 PC on Windows 11 with the feature **Virtual Machine Platform** on, as WSL 2 also needs it. To turn it on,
  run `optionalfeatures`, tick it, restart Windows, and run the install line again. Windows downloads the feature through
  Windows Update. If neither glov's VMs nor WSL finish starting after that, install the latest cumulative update again and
  restart: the feature's files may be older than the rest of Windows. The Hyper-V feature itself is not needed.
  Verified on Windows 11 Pro x64.
- An administrator account, once, to install glov-broker. Everything else, `glov host install` included, runs from a
  normal, non-elevated shell.
- Disk space: about 2 GiB in the cache for Ubuntu, 1 GiB for Debian and 10 GiB for Windows 11, and each VM's disk
  grows to what its guest writes (a Windows guest starts at about 18 GiB).
- For Windows VMs, a Windows licence for each: glov installs without one and does not activate it.

### By hand on a Windows PC

Take the Windows x64 archive with `glov.exe`, `glovd.exe`, `glov-broker.exe` and the Guest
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

The download folder can be deleted afterwards: `glov host install` copies what it needs, `glov-broker.exe` included, so
the installed `glov host install-broker` works later.

## Upgrade

Run the install line again, or:

```sh
glov host upgrade --check   # ask GitHub Releases, change nothing
glov host upgrade           # download, check the SHA-256, and run the new release's glov host install
```

`--version <tag>` picks a release other than the latest, `--dry-run` shows the plan and `--json` prints the result for scripts
(`--check` exits 0 either way; read `update_available`).
It needs no `gh`: `GITHUB_TOKEN` or `GH_TOKEN`, if set, goes only to `api.github.com`, never to the asset downloads.
Upgrading by hand is installing by hand again; name a tag (`gh release download <tag> -R akunzai/glov ...`) for a release
other than the latest.

glov says when a newer release is out. Management commands check at most once a day on a terminal and print one line to
stderr; `glov claude`, `codex` and `agy` print it before the session, from the last check, and check again in the
background. `GLOV_SKIP_UPDATE_CHECK=1` mutes it.

After an upgrade, `glov vm guest update <vm>` updates the Guest Service of a VM that `glov vm status <vm>` marks
`update available` ([Updates](operations.md#update-the-guest-service)).
On Windows, live shares of running VMs go on under the new release by themselves.

### On a Mac

The upgrade installs the new `glovd` first and then swaps `~/.local/opt/glov`, so when `glovd` cannot be installed, or you
decline, the old release stays whole. It exits with the codes of
[`glov host install`](operations.md#the-daemon-on-a-mac): 0 when all went well, 3 when glov was upgraded but a VM that was
running is not back (`--json` then has a `warning`), and 1 when the upgrade is not done. Two failures leave the new `glovd`
beside the old `glov`: when the swap fails, and when the new `glovd` does not answer within 10 minutes. The message then
says so and names the command that finishes the upgrade without installing `glovd` again.

Reloading `glovd` powers off running Linux VMs, which it starts again, and cuts off
running jobs, so it asks first when there are any. Windows VMs keep running.

### On a Windows PC

On a console it asks first, and elsewhere (a script, an agent, `--json`) it
refuses without `--yes`: glovd restarts, which cuts off running `exec` jobs and share syncs, while VMs keep running.
`--no-install` only unpacks the release and prints where. Routine releases that leave glov-broker unchanged need no
elevation. When glov-broker is missing or its protocol is older than the release requires, `glov host upgrade` has
Windows ask for administrator approval on a console, and elsewhere, or when that fails, flags a required
`host install-broker` step (`broker_update: "required"` in `--json`); when only a newer non-breaking broker
revision is available, `glovd` still upgrades cleanly and prints a non-blocking optional note (`broker_update: "optional"`),
omitting `broker_update` when nothing changed. A development build (`dev`, `-dirty`, or run from `.build`) is never replaced;
`mise run windows:install` installs those.

VMs keep running, but every connection a VM has open through the egress proxy breaks while `glovd` restarts, so let
downloads, pushes and harness turns in the VMs finish first.

## Uninstall

VMs and their data stay. To delete them too, run `glov vm delete <vm>` for each before you uninstall.

### From a Mac

```sh
glov host uninstall   # stops glovd and removes its LaunchAgent; Linux VMs are shut down, Windows VMs keep running
rm ~/.local/bin/glov
rm -r ~/.local/opt/glov ~/Library/Application\ Support/glov/bin
```

`~/Library/Application Support/glov` still holds the VMs, secrets and settings, and `~/Library/Caches/glov` the downloaded
media. `brew uninstall glov-qemu swtpm wimlib` removes the packages for Windows guests, if nothing else uses them.

### From a Windows PC

Stop every VM, then remove glov-broker from an elevated PowerShell:

```powershell
& "$env:LOCALAPPDATA\glov\bin\glov.exe" host uninstall-broker
```

and `glovd`, with its `PATH` entry and sign-in start, from a normal one:

```powershell
glov host uninstall
```

`%LOCALAPPDATA%\glov` still holds the VMs, secrets, settings and downloads. Virtual Machine Platform stays on, since WSL 2
uses it too.

## Build from source

### On macOS

With Xcode or the Command Line Tools with Swift 6.2 or later, and Go 1.27 or later (for the Guest Service and
`glov-image`, the helper that converts and checks Linux cloud images):

```sh
tools/build.sh
```

The build includes Windows and Linux arm64 Guest Services, with version and SHA-256 manifests, next to the host binaries. Python 3 writes the manifests. Use `tools/build.sh debug` for a debug build; plain `swift build` only builds the host, without the Guest Services or `glov-image`, which Linux guests need. `tools/package.sh` builds the release archive and its SHA-256 file into `.build/dist/`, as the release workflow does for a `v<VERSION>` tag.

Both builds produce `glov` next to `glovd`. A symbolic link keeps it pointing at the latest build (it replaces the link to a release, if any); `~/.local/bin` must
be on your `PATH`:

```sh
mkdir -p ~/.local/bin && ln -sf "$PWD/.build/release/glov" ~/.local/bin/glov
```

Then `glov host install`. A `glovd` you start by hand instead needs `tools/linux-vm/sign-daemon.sh` after every build.

### On Windows

With Git and [mise](https://mise.jdx.dev), which installs the Go version in `mise.toml`, in PowerShell or Git Bash:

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
