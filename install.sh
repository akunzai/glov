#!/usr/bin/env bash
#
# Installs or upgrades glov on an Apple silicon Mac: downloads a release, checks its SHA-256, puts it in
# ~/.local/opt/glov with a link in ~/.local/bin, and runs `glov host install`. Needs no sudo, gh or Homebrew.
#
#   curl -fsSL https://raw.githubusercontent.com/akunzai/glov/main/install.sh | bash
#
# Options, after `bash -s --` when piped:
#   --version <tag>          install that release instead of the latest
#   --windows-guests         install the Homebrew packages Windows guests need, without asking
#   --no-windows-guests      do not ask about them
#   --yes                    do not ask before interrupting running VMs and work
set -euo pipefail

# In a function, so a download cut short runs nothing.
main() {
  local repo=akunzai/glov version=latest windows_guests=ask yes=""
  while [ $# -gt 0 ]; do
    case "$1" in
      --version) [ -n "${2:-}" ] || die "--version needs a release tag"; version="$2"; shift 2 ;;
      --windows-guests) windows_guests=yes; shift ;;
      --no-windows-guests) windows_guests=no; shift ;;
      -y | --yes) yes=--yes; shift ;;
      -h | --help) usage; return ;;
      *) die "unknown option $1" ;;
    esac
  done

  # hw.optional.arm64, not uname -m, which says x86_64 in a shell under Rosetta.
  [ "$(uname -s)" = Darwin ] || die "this installs glov on macOS; for Windows see https://github.com/$repo/blob/main/docs/INSTALL.md#windows"
  [ "$(sysctl -n hw.optional.arm64 2>/dev/null || true)" = 1 ] || die "glov needs an Apple silicon Mac"
  local macos; macos="$(sw_vers -productVersion)"
  [ "${macos%%.*}" -ge 26 ] || die "glov needs macOS 26 or later; this is $macos"
  [ "$(id -u)" -ne 0 ] || die "run this as yourself, without sudo: glovd runs as you"

  # Piped from curl, this script is on stdin: questions go to the terminal, if there is one.
  tty=/dev/null
  if { : < /dev/tty; } 2>/dev/null; then tty=/dev/tty; fi

  if [ "$version" = latest ]; then
    local url
    url="$(curl -fsSLI -o /dev/null -w '%{url_effective}' "https://github.com/$repo/releases/latest")" || die "cannot reach GitHub"
    case "$url" in */tag/*) version="${url##*/tag/}" ;; *) die "cannot tell the latest release from $url" ;; esac
  fi
  version="v${version#v}"

  local opt="$HOME/.local/opt" bin="$HOME/.local/bin"
  local name="glov-${version#v}-macos-arm64"
  local archive="$name.tar.gz" base="https://github.com/$repo/releases/download/$version"
  if [ -e "$bin/glov" ] && [ ! -L "$bin/glov" ]; then die "$bin/glov is not a link this script made: move it away first"; fi
  # It is replaced whole. What a release holds: SelfUpgrade.bundleContents.
  if [ -d "$opt/glov" ]; then
    local file others=""
    for file in "$opt/glov"/* "$opt/glov"/.[!.]*; do
      case "${file##*/}" in
        glov | glovd | glov-image | guest-services | LICENSE | THIRD_PARTY_NOTICES.md | .DS_Store) ;;
        *) if [ -e "$file" ] || [ -L "$file" ]; then others="$others ${file##*/}"; fi ;;
      esac
    done
    [ -z "$others" ] || die "$opt/glov is replaced whole, and it holds other files too:$others. Move them away first"
  fi
  mkdir -p "$opt" "$bin"
  # Beside the install, so putting it in place is a rename.
  stage="$(mktemp -d "$opt/.glov-install.XXXXXX")"
  trap 'rm -rf "$stage"' EXIT

  say "downloading glov $version"
  curl -fL --progress-bar "$base/$archive" -o "$stage/$archive" || die "cannot download $archive: is $version a release?"
  curl -fsSL "$base/$archive.sha256" -o "$stage/$archive.sha256" || die "cannot download the checksum of $archive"
  local expected actual
  expected="$(awk -v f="$archive" 'NF == 2 && $2 == f { print $1 }' "$stage/$archive.sha256")"
  actual="$(shasum -a 256 "$stage/$archive" | awk '{ print $1 }')"
  [ -n "$expected" ] && [ "$expected" = "$actual" ] || die "the SHA-256 of $archive does not match: nothing installed"
  tar -xzf "$stage/$archive" -C "$stage"
  [ -x "$stage/$name/glov" ] || die "$archive holds no glov"

  offer_windows_tools

  # Before the new glov takes its place: this asks before it interrupts running VMs, refuses to without a terminal, and
  # then nothing has changed. Exit code 3 means the new glovd runs but a VM did not come back: the old glov must not
  # stay beside that one.
  local daemon="${GLOV_HOME:-$HOME/Library/Application Support/glov}/bin/glovd" incomplete="" before status=0
  before="$(modified "$daemon")"
  "$stage/$name/glov" host install ${yes:+"$yes"} < "$tty" || status=$?
  if [ "$status" -ne 0 ]; then
    # Releases before exit code 3 exit 1 for that too; there a new copy of glovd tells it apart.
    [ "$status" -eq 3 ] || [ "$(modified "$daemon")" != "$before" ] || die "glov host install did not go through: glov $version is not installed"
    incomplete=1
  fi

  if [ -e "$opt/glov" ]; then mv "$opt/glov" "$stage/previous"; fi
  if ! mv "$stage/$name" "$opt/glov"; then
    [ ! -e "$stage/previous" ] || mv "$stage/previous" "$opt/glov"
    die "cannot replace $opt/glov"
  fi
  ln -sfn "$opt/glov/glov" "$bin/glov"

  [ -z "$incomplete" ] || die "glov $version is installed, but not every VM is back: see above"
  say "glov $version is ready: glov --help"
  case ":$PATH:" in
    *":$bin:"*) ;;
    *) say "$bin is not on your PATH; add it and open a new terminal:"
       say "  echo 'export PATH=\"\$HOME/.local/bin:\$PATH\"' >> ~/.zshrc" ;;
  esac
}

# Windows guests need QEMU, a software TPM and wimlib, from Homebrew; Linux guests need none of them. A failure here
# leaves glov itself to install.
offer_windows_tools() {
  local missing=() brew qemu=akunzai/tap/glov-qemu plain_qemu=""
  [ "$windows_guests" != no ] || return 0
  # The places glovd looks in: WindowsProvisioner.missingHostTools. glov-qemu rather than qemu, which keeps the memory a
  # guest gives back and hangs one restarted after a live snapshot (docs/windows.md).
  if [ ! -x /opt/homebrew/opt/glov-qemu/bin/qemu-system-aarch64 ]; then
    if have qemu-system-aarch64 && have qemu-img; then plain_qemu=1; else missing+=("$qemu"); fi
  fi
  have swtpm || missing+=(swtpm)
  have wimlib-imagex || missing+=(wimlib)

  if [ ${#missing[@]} -gt 0 ] && [ "$windows_guests" = ask ]; then
    [ "$tty" = /dev/tty ] || return 0  # glov host install names what is missing
    ask "Will you run Windows guests? They need ${missing[*]} from Homebrew; Linux guests do not." || return 0
  fi
  # Not without asking: live snapshots revert only under the QEMU they were taken with.
  if [ -n "$plain_qemu" ]; then
    say "Your Mac has Homebrew's qemu, under which a Windows guest never gives memory back to macOS. $qemu does, and glov"
    say "uses it for Windows guests once installed, beside qemu. Live snapshots taken under qemu do not revert while it is there."
    if [ "$tty" = /dev/tty ] && ask "Install $qemu too?"; then
      missing+=("$qemu")
      say "Windows VMs you already have need a change too: https://github.com/akunzai/glov/blob/main/docs/windows.md#give-memory-back-to-macos"
    else
      say "To install it later: brew install $qemu"
    fi
  fi
  [ ${#missing[@]} -gt 0 ] || return 0

  brew="$(command -v brew || true)"
  if [ -z "$brew" ] && [ -x /opt/homebrew/bin/brew ]; then brew=/opt/homebrew/bin/brew; fi
  if [ -z "$brew" ]; then
    say "Homebrew is not installed: get it from https://brew.sh, then run: brew install ${missing[*]}"
    return 0
  fi
  "$brew" install "${missing[@]}" < "$tty" || say "brew install failed; before creating a Windows guest, run: brew install ${missing[*]}"
}

ask() {
  local answer=""
  printf '%s [y/N] ' "$1" > /dev/tty
  read -r answer < /dev/tty || true
  case "$answer" in [Yy] | [Yy][Ee][Ss]) ;; *) return 1 ;; esac
}
have() { command -v "$1" > /dev/null 2>&1 || [ -x "/opt/homebrew/bin/$1" ] || [ -x "/usr/local/bin/$1" ]; }
# To the nanosecond, which bash 3.2's -nt is not. macOS's own stat, whatever is on PATH.
modified() { /usr/bin/stat -f %Fm "$1" 2> /dev/null || true; }
say() { printf '%s\n' "$*" >&2; }
die() { say "error: $*"; exit 1; }
usage() {
  cat << 'USAGE'
Installs or upgrades glov on an Apple silicon Mac.

  curl -fsSL https://raw.githubusercontent.com/akunzai/glov/main/install.sh | bash -s -- [options]

  --version <tag>       install that release instead of the latest
  --windows-guests      install the Homebrew packages Windows guests need, without asking
  --no-windows-guests   do not ask about them
  --yes                 do not ask before interrupting running VMs and work
USAGE
}

main "$@"
