import importlib.util
from pathlib import Path
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[2]
SCRIPT_PATH = ROOT / "tools" / "release-notes.py"


def _load_module():
    spec = importlib.util.spec_from_file_location("release_notes", SCRIPT_PATH)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


rn = _load_module()


def _git(repo: Path, *args: str) -> None:
    subprocess.run(["git", "-C", str(repo), *args], check=True, capture_output=True, text=True)


def _protocol_source(protocol: int, min_protocol: int, revision: int | None = None) -> str:
    rev_line = f"\tRevision    = {revision}\n" if revision is not None else ""
    return (
        "package broker\n\n"
        "const (\n"
        f"\tProtocol    = {protocol}\n"
        f"\tMinProtocol = {min_protocol}\n"
        f"{rev_line}"
        ")\n"
    )


class ReleaseNotesTests(unittest.TestCase):
    def test_parses_current_protocol_file(self):
        source = (ROOT / rn.BROKER_PROTOCOL_PATH).read_text(encoding="utf-8")
        proto = rn.parse_broker_protocol(source)
        self.assertGreaterEqual(proto.min_protocol, 1)
        self.assertGreaterEqual(proto.protocol, proto.min_protocol)
        self.assertGreaterEqual(proto.revision, 1)

    def test_parse_rejects_missing_protocol_and_defaults_revision(self):
        proto = rn.parse_broker_protocol(_protocol_source(1, 1, revision=None))
        self.assertEqual(proto, rn.BrokerProtocol(protocol=1, min_protocol=1, revision=0))
        with self.assertRaises(ValueError):
            rn.parse_broker_protocol("package broker\nconst Protocol = 1\n")

    def test_render_broker_not_needed_and_guest_unchanged(self):
        p = rn.BrokerProtocol(protocol=1, min_protocol=1, revision=1)
        out = rn.render_upgrade_notes("v0.5.0", p, p, guest_updated=False)
        self.assertIn("From `v0.5.0`, on macOS and Windows", out)
        self.assertIn("glov host upgrade", out)
        self.assertIn("**not needed**; `glov host upgrade` (or `glov host install`) alone is enough.", out)
        self.assertIn("The Guest Service did not change since `v0.5.0`.", out)
        self.assertIn("running it is optional.", out)

    def test_render_broker_optional_on_revision_or_protocol_bump(self):
        old = rn.BrokerProtocol(protocol=1, min_protocol=1, revision=1)
        rev_bump = rn.BrokerProtocol(protocol=1, min_protocol=1, revision=2)
        proto_bump = rn.BrokerProtocol(protocol=2, min_protocol=1, revision=1)
        for new in (rev_bump, proto_bump):
            out = rn.render_upgrade_notes("v0.6.0", old, new, guest_updated=False)
            self.assertIn("**optional**", out)
            self.assertIn("`glov-broker` was updated since `v0.6.0`", out)

    def test_render_broker_required_on_min_protocol_bump(self):
        old = rn.BrokerProtocol(protocol=1, min_protocol=1, revision=1)
        new = rn.BrokerProtocol(protocol=2, min_protocol=2, revision=1)
        out = rn.render_upgrade_notes("v0.6.0", old, new, guest_updated=False)
        self.assertIn("requires a newer protocol (`MinProtocol` increased from `1` to `2`)", out)
        self.assertIn("run `glov host install-broker` in an elevated PowerShell", out)

    def test_render_guest_changed(self):
        p = rn.BrokerProtocol(protocol=1, min_protocol=1, revision=1)
        out = rn.render_upgrade_notes("v0.6.0", p, p, guest_updated=True)
        self.assertIn("The Guest Service changed since `v0.6.0`.", out)
        self.assertIn("```sh\nglov vm guest update <vm>\n```", out)

    def test_end_to_end_temp_git_repo(self):
        with tempfile.TemporaryDirectory() as tmp:
            repo = Path(tmp)
            _git(repo, "init")
            _git(repo, "config", "user.name", "Test")
            _git(repo, "config", "user.email", "test@example.com")
            _git(repo, "config", "commit.gpgsign", "false")
            _git(repo, "config", "tag.gpgsign", "false")

            proto_file = repo / rn.BROKER_PROTOCOL_PATH
            guest_file = repo / "guest" / "main.go"
            proto_file.parent.mkdir(parents=True)
            guest_file.parent.mkdir(parents=True)

            proto_file.write_text(_protocol_source(1, 1, revision=1), encoding="utf-8")
            guest_file.write_text("package main\n", encoding="utf-8")
            _git(repo, "add", ".")
            _git(repo, "commit", "-m", "v0.5.0")
            _git(repo, "tag", "-a", "v0.5.0", "-m", "v0.5.0")

            # Unchanged broker and guest for v0.6.0.
            (repo / "README.md").write_text("hello\n", encoding="utf-8")
            _git(repo, "add", ".")
            _git(repo, "commit", "-m", "v0.6.0")
            _git(repo, "tag", "-a", "v0.6.0", "-m", "v0.6.0")

            cli = subprocess.run(
                [str(SCRIPT_PATH), "v0.6.0", "--repo", str(repo)],
                check=True,
                capture_output=True,
                text=True,
            )
            self.assertIn("From `v0.5.0`", cli.stdout)
            self.assertIn("**not needed**", cli.stdout)
            self.assertIn("The Guest Service did not change since `v0.5.0`.", cli.stdout)

            # Bump Revision and edit guest for v0.7.0.
            proto_file.write_text(_protocol_source(1, 1, revision=2), encoding="utf-8")
            guest_file.write_text("package main\n// updated\n", encoding="utf-8")
            _git(repo, "add", ".")
            _git(repo, "commit", "-m", "v0.7.0")
            _git(repo, "tag", "-a", "v0.7.0", "-m", "v0.7.0")

            v07 = rn.generate_upgrade_notes(repo, "v0.7.0")
            self.assertIn("From `v0.6.0`", v07)
            self.assertIn("**optional**", v07)
            self.assertIn("glov vm guest update <vm>", v07)

            # Bump MinProtocol for v0.8.0.
            proto_file.write_text(_protocol_source(2, 2, revision=1), encoding="utf-8")
            _git(repo, "add", ".")
            _git(repo, "commit", "-m", "v0.8.0")
            _git(repo, "tag", "-a", "v0.8.0", "-m", "v0.8.0")

            v08 = rn.generate_upgrade_notes(repo, "v0.8.0")
            self.assertIn("From `v0.7.0`", v08)
            self.assertIn("`MinProtocol` increased from `1` to `2`", v08)
            self.assertIn("The Guest Service did not change since `v0.7.0`.", v08)


if __name__ == "__main__":
    unittest.main()
