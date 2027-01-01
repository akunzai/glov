# The daemon, updates and resource use

## The daemon on a Mac

`glov host install` installs a LaunchAgent that starts `glovd` now and at login:

```sh
glov host install
glov vm list
```

`glov host install` copies the bundled Guest Services into `bin/guest-services/` and `glovd` to `~/Library/Application Support/glov/bin/` and signs the copy ad hoc with the
`com.apple.security.virtualization` entitlement Linux guests need (`swift build` drops it; no Apple Developer account is
needed). The LaunchAgent runs that copy, so rebuilding or unpacking a new release does not touch the running daemon:
run `glov host install` again to switch to it.

A new `glovd` that does not run within 30 s gives way to the previous one; the reason is in the message and in
`glovd.log`. One that runs but does not answer yet, as while it attaches to running Windows VMs, is waited for up to 10
minutes and then left in place. An install you interrupt is made good by the next one;
only one runs at a time. `glov host install` exits with

| Code | Meaning | What to do |
| --- | --- | --- |
| 0 | `glovd` runs, and every VM is back (with `--no-restart`, Linux VMs stay stopped) | Nothing |
| 3 | `glovd` was replaced and runs, but a VM that was running does not run again, or its Guest Service update failed | The output names it: `glov vm status <vm>`, then `glov vm start <vm>` or `glov vm guest update <vm>` |
| 1 | `glovd` was not installed or does not answer, or you declined | Solve what the message says, start the VMs it names, and run it again |

VMs live under `~/Library/Application Support/glov/<name>/`. Set `GLOV_HOME` to use another root, and keep it
short: unix socket paths are limited to 104 bytes.

Logs stay bounded:

| Log | Kept |
| --- | --- |
| `<root>/glovd.log` (the daemon) | Past 4 MiB it becomes `glovd.log.1`, replacing the previous one; checked at start and every 5 minutes |
| `<root>/<vm>/jobs/j*.log` (`exec` output) | The last 50 finished jobs per VM, counting those of earlier daemon runs |
| `<root>/<vm>/qemu.log`, `console.log` | Started afresh each time the VM starts; a VZ VM's last non-empty `console.log` becomes `console.previous.log`. A VZ VM's holds the first 64 MiB of a boot |
| `%LOCALAPPDATA%\glov\glovd.log` (the daemon on a Windows PC) | Past 16 MiB it is copied to `glovd.log.1`, replacing the previous one, and starts afresh |
| `C:\ProgramData\glov\guest-service.log` (Windows Guest Service) | Past 1 MiB it becomes `guest-service.log.1`, replacing the previous one; the Linux Guest Service logs to journald |

On a Windows PC, see [How it runs](windows-host.md#how-it-runs).

## Downloads on a Mac

Windows install media, virtio-win and PowerShell 7 need no manual download: `glov vm create` (or `glov host media`) fetches them from Microsoft, the
[Fedora virtio-win archive](https://fedorapeople.org/groups/virt/virtio-win/direct-downloads/archive-virtio/virtio-win-0.1.302-1/)
and [PowerShell's GitHub releases](https://github.com/PowerShell/PowerShell/releases),
verifies them and caches them under `~/Library/Caches/glov/windows/` (about 11 GiB). Set `GLOV_CACHE` to put
the cache on another disk.

Linux guests need no manual download either: `glov vm create --engine vz` fetches the newest build of the selected
`--distro` (`ubuntu` by default, or `debian`), checks its published checksums and signatures, and caches it under
`~/Library/Caches/glov/<distro>/` (or `$GLOV_CACHE/<distro>`).

## Keep a VM's disk on another drive

```sh
mkdir -p /Volumes/SSD/glov
glov vm create win11 --storage /Volumes/SSD/glov
```

The VM's disk and snapshots are then in `/Volumes/SSD/glov/win11`; its settings, password, SSH key, TPM state and logs stay in
`<root>/win11`. `GLOV_CACHE` moves the downloaded media.

- The folder must exist, on an APFS volume, and lie outside every VM's shares.
- Whoever has the drive can read the guest's disk, and the memory of a running Linux VM's snapshots. macOS also ignores file
  ownership on external drives by default, so every user of the Mac can. Use an encrypted APFS volume.
- Stop the VM before you eject the drive. While the drive is away, `glov vm list` shows the VM as `storage unavailable`,
  and starting, configuring, snapshotting or deleting it fails; nothing is written to the internal drive. A VM still running
  when its drive goes is force-stopped within seconds, losing what its guest had not saved; start it again once the drive is back.
- macOS may ask whether `glovd` may access files on a removable volume; allow it.

To move an existing VM's disk, stop the VM, and for a Linux VM delete its snapshots first (`glov snapshot delete`): each is a
clone of the disk that would take its full size on the other drive. A Windows VM keeps its snapshots inside
`disk.qcow2`; a Linux VM's disk is `disk.img`.

```sh
glov vm stop win11
cd ~/Library/Application\ Support/glov/win11 &&
mkdir -m 700 /Volumes/SSD/glov/win11 &&
mv disk.qcow2 /Volumes/SSD/glov/win11/ &&
plutil -replace disk -string /Volumes/SSD/glov/win11/disk.qcow2 vm.json &&
plutil -replace storage -string /Volumes/SSD/glov/win11 vm.json &&
glov vm start win11
```

If a drive is gone for good, delete the VM's directory in the root by hand.

On a Windows PC, see [Disks on another drive](windows-host.md#disks-on-another-drive).

## Update the Guest Service

A VM keeps its installed Guest Service until you explicitly update it. After each Guest Service connection, the daemon compares the installed
file's SHA-256 with its bundled build in the background. `glov vm status <vm>` and MCP `vm_status` show `guestService.update`:
`up-to-date`, `update-available`, or `unknown` with a reason. A heartbeat does not repeat the check. Nothing is downloaded or installed automatically.

```sh
glov vm guest check win11          # fresh, read-only comparison
glov vm guest update win11         # use the running daemon's bundled Windows arm64 build
glov vm guest update win11 --force # allow interruption of running managed jobs
```

The target is the build shipped with the running daemon, not the newest online release. After rebuilding, run
`glov host install` again to refresh that distribution, or run `glov host upgrade` on a release installation ([Upgrade](INSTALL.md#upgrade)). Missing bundles, stopped VMs and unavailable Guest Services produce an
`unknown` result, never `up-to-date`. Checks do not copy or run the target binary in the guest.

Updates require a running VM and a ready Guest Service. Running managed jobs block an update and their IDs are listed; wait for them,
terminate them, or explicitly use `--force`, which also cancels a share sync in progress. An exec start or share mount already
in progress must finish first, even with `--force`. During the update, new exec starts and share syncs are refused. This protection covers glov-managed work,
not every process in the guest. The daemon serializes updates with VM start/stop and snapshot operations.

Both commands accept `--guest-service <path>` for a custom Windows/Linux arm64 binary. A custom binary's target version is unknown
until installation, but its contents are still compared by SHA-256. Matching files are left alone; after an update the
command verifies the restarted Guest Service's version and the installed file's SHA-256. Build custom binaries with
`-ldflags "-X main.version=..."` for readable version labels.

## Watch VM resource use

```sh
glov vm stats            # every running VM, and the Mac's memory pressure and swap
glov vm stats win11 --watch
glov vm stats --json
```

Each row shows the VM's CPU use on the Mac (100% is one core), its configured memory, what a Windows guest with a balloon has
now and its `glov vm balloon` mode (`4.7G auto`; `-` without one), how much of it is in Mac RAM and how much compressed or
swapped out, and its disk image's allocated and maximum size; then, from its Guest Service, guest memory used (without what the
balloon holds, which the guest itself counts as used) and available, the system volume's used and total size, and the load. A VM whose Guest Service is not ready still shows the Mac's
numbers, with the reason the guest's are missing. `glov vm start` warns when the VMs would reserve more
than 2/3 of the Mac's memory or the Mac is already under memory pressure; a guest that stops answering under memory pressure
says so in `vm status`. A VM's Guest Service needs updating (`glov vm guest update`) before it reports the guest's numbers.

## Keep the Mac awake while VMs run

While any VM runs and the Mac is on AC power, `glovd` keeps the Mac from idle-sleeping, like `caffeinate -i`. A loaded Mac
that idle-sleeps hot can loop in Thermal Emergency Sleep, each network dark wake resuming the VMs at full load before it has
cooled. The display still sleeps, closing the lid still sleeps the Mac, and on battery nothing is held. `glovd` checks every
30 seconds, so plugging in, unplugging or the last VM stopping takes effect within that time.

```sh
pmset -g assertions | grep glov   # PreventUserIdleSystemSleep named: "glov: VM running on AC power"
```

To turn it off, run `GLOV_KEEP_AWAKE=0 glov host install`. The LaunchAgent keeps the setting across later installs and
upgrades; `GLOV_KEEP_AWAKE=1 glov host install` turns it back on.

## Short command names

The `vm`, `share` and `snapshot` commands accept `ls` for `list` and `rm` for `delete`/`remove`; `vm rm` asks for
confirmation, just like `vm delete`:

```sh
glov vm ls
glov share ls win11
glov snapshot ls win11
glov vm rm win11
```
