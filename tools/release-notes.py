#!/usr/bin/env python3
"""Generate the Upgrade section of glov release notes from git history.

Compares `<tag>` against its preceding `v*` tag to determine:
- whether `glov-broker` requires an elevated `glov host install-broker`
  (via `windows/internal/broker/protocol.go`'s `MinProtocol`, `Protocol`, and `Revision`)
- whether the Guest Service changed (via `git diff` on `guest/`)

Usage:
  release-notes.py <tag> [--prev <prev-tag>] [--repo <path>]
"""

import argparse
from pathlib import Path
import re
import subprocess
import sys
from typing import NamedTuple


BROKER_PROTOCOL_PATH = "windows/internal/broker/protocol.go"
_INT_CONST_RE = {
    name: re.compile(rf"^\s*{name}\s*=\s*(\d+)\b", re.MULTILINE)
    for name in ("Protocol", "MinProtocol", "Revision")
}


class BrokerProtocol(NamedTuple):
    protocol: int
    min_protocol: int
    revision: int


def parse_broker_protocol(source: str) -> BrokerProtocol:
    """Parse Protocol, MinProtocol, and Revision constants from protocol.go."""
    values: dict[str, int] = {}
    for name, pattern in _INT_CONST_RE.items():
        match = pattern.search(source)
        if match is not None:
            values[name] = int(match.group(1))
    if "Protocol" not in values or "MinProtocol" not in values:
        raise ValueError(f"missing Protocol or MinProtocol constant in {BROKER_PROTOCOL_PATH}")
    return BrokerProtocol(
        protocol=values["Protocol"],
        min_protocol=values["MinProtocol"],
        revision=values.get("Revision", 0),
    )


def classify_broker_change(old: BrokerProtocol, new: BrokerProtocol) -> str:
    """Return 'required', 'optional', or 'not_needed' for elevated install-broker."""
    if new.min_protocol > old.min_protocol:
        return "required"
    if new.protocol > old.protocol or new.revision > old.revision:
        return "optional"
    return "not_needed"


def _run_git(repo: Path, *args: str, check: bool = True) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        ["git", "-C", str(repo), *args],
        capture_output=True,
        text=True,
        check=check,
    )


def previous_tag(repo: Path, tag: str) -> str:
    """Find the most recent `v*` tag merged strictly before `tag`."""
    res = _run_git(repo, "tag", "--merged", f"{tag}^{{commit}}^", "--list", "v*", "--sort=-v:refname")
    for line in res.stdout.splitlines():
        candidate = line.strip()
        if candidate and candidate != tag:
            return candidate
    raise RuntimeError(f"no preceding v* tag found before {tag}")


def broker_protocol_at(repo: Path, rev: str) -> BrokerProtocol:
    """Read and parse `windows/internal/broker/protocol.go` at `rev`."""
    res = _run_git(repo, "show", f"{rev}:{BROKER_PROTOCOL_PATH}")
    return parse_broker_protocol(res.stdout)


def guest_changed(repo: Path, prev: str, tag: str) -> bool:
    """Return True when `guest/` differs between `prev` and `tag`."""
    res = _run_git(repo, "diff", "--quiet", prev, tag, "--", "guest", check=False)
    if res.returncode == 0:
        return False
    if res.returncode == 1:
        return True
    raise RuntimeError(f"git diff failed ({res.returncode}): {res.stderr.strip()}")


def render_upgrade_notes(
    prev: str,
    old_broker: BrokerProtocol,
    new_broker: BrokerProtocol,
    guest_updated: bool,
) -> str:
    """Render the Upgrade section of release notes in Markdown."""
    broker_kind = classify_broker_change(old_broker, new_broker)
    if broker_kind == "required":
        broker_body = (
            f"`glov-broker` requires a newer protocol (`MinProtocol` increased from "
            f"`{old_broker.min_protocol}` to `{new_broker.min_protocol}`). "
            "After `glov host upgrade`, run `glov host install-broker` in an elevated PowerShell "
            "so the updated broker is installed."
        )
    elif broker_kind == "optional":
        broker_body = (
            f"`glov-broker` was updated since `{prev}`, but the installed broker keeps working. "
            "An elevated `glov host install-broker` is **optional**; run it in an elevated PowerShell "
            "to pick up the updated broker."
        )
    else:
        broker_body = (
            f"`glov-broker` did not change since `{prev}`. An elevated `glov host install-broker` is "
            "**not needed**; `glov host upgrade` (or `glov host install`) alone is enough."
        )

    if guest_updated:
        guest_body = (
            f"The Guest Service changed since `{prev}`. Once a VM is running, update it with:\n\n"
            "```sh\n"
            "glov vm guest update <vm>\n"
            "```"
        )
    else:
        guest_body = (
            f"The Guest Service did not change since `{prev}`. `glov vm status` still shows "
            "`update available: glov vm guest update <vm>` because the version differs; "
            "running it is optional."
        )

    return (
        "## Upgrade\n\n"
        f"From `{prev}`, on macOS and Windows (on Windows, in a normal, non-elevated PowerShell):\n\n"
        "```sh\n"
        "glov host upgrade\n"
        "```\n\n"
        "### Windows: glov-broker\n\n"
        f"{broker_body}\n\n"
        "### Existing VMs\n\n"
        f"{guest_body}\n"
    )


def generate_upgrade_notes(repo: Path, tag: str, prev: str | None = None) -> str:
    """Generate Upgrade release notes for `tag` in `repo`."""
    prev_tag = prev if prev is not None else previous_tag(repo, tag)
    old_broker = broker_protocol_at(repo, prev_tag)
    new_broker = broker_protocol_at(repo, tag)
    guest_updated = guest_changed(repo, prev_tag, tag)
    return render_upgrade_notes(prev_tag, old_broker, new_broker, guest_updated)


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Generate the Upgrade section of glov release notes.")
    parser.add_argument("tag", help="Target release tag (e.g. v0.6.0)")
    parser.add_argument("--prev", help="Previous release tag (defaults to the latest merged v* tag)")
    parser.add_argument("--repo", default=".", help="Path to git repository (default: current directory)")
    args = parser.parse_args(argv)
    try:
        notes = generate_upgrade_notes(Path(args.repo), args.tag, prev=args.prev)
    except (RuntimeError, ValueError, subprocess.CalledProcessError) as exc:
        print(f"release-notes.py: {exc}", file=sys.stderr)
        return 1
    sys.stdout.write(notes)
    return 0


if __name__ == "__main__":
    sys.exit(main())
