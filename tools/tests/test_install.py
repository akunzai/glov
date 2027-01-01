import hashlib
import io
import os
from pathlib import Path
import pty
import re
import subprocess
import sys
import tarfile
import tempfile
import unittest


INSTALL = Path(__file__).resolve().parents[2] / "install.sh"
NAME = "glov-1.2.3-macos-arm64"

# Serves the release from $TEST_ROOT/release, and GitHub's redirect to the latest tag.
CURL = '''#!/bin/bash
out= url=
while [ $# -gt 0 ]; do
  case "$1" in -o) out="$2"; shift ;; -w) shift ;; https:*) url="$1" ;; esac
  shift
done
case "$url" in
  */releases/latest) printf 'https://github.com/akunzai/glov/releases/tag/v1.2.3' ;;
  */download/v1.2.3/*) cp "$TEST_ROOT/release/${url##*/}" "$out" ;;
  *) exit 22 ;;
esac
'''


@unittest.skipUnless(sys.platform == "darwin", "install.sh is for macOS")
class InstallTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory(prefix="glov install ")
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        self.home = self.root / "home"
        self.home.mkdir()
        self.log = self.root / "calls"
        release = self.root / "release"
        release.mkdir()
        self.archive = release / f"{NAME}.tar.gz"
        glov = b'#!/bin/bash\necho "glov $*" >> "$TEST_ROOT/calls"\n[ -z "$TEST_RELOADED" ] || { mkdir -p "$GLOV_HOME/bin"; touch "$GLOV_HOME/bin/glovd"; }\nexit "${TEST_GLOV_EXIT:-0}"\n'
        with tarfile.open(self.archive, "w:gz") as tar:
            info = tarfile.TarInfo(f"{NAME}/glov")
            info.mode, info.size = 0o755, len(glov)
            tar.addfile(info, io.BytesIO(glov))
        digest = hashlib.sha256(self.archive.read_bytes()).hexdigest()
        (release / f"{NAME}.tar.gz.sha256").write_text(f"{digest}  {NAME}.tar.gz\n")
        self.bin = self.root / "bin"
        self.bin.mkdir()
        self.stub("curl", CURL)
        self.stub("sw_vers", "#!/bin/bash\necho 26.1\n")
        self.stub("sysctl", "#!/bin/bash\necho 1\n")
        self.stub("brew", '#!/bin/bash\necho "brew $*" >> "$TEST_ROOT/calls"\nexit 1\n')

    def stub(self, name, text):
        path = self.bin / name
        path.write_text(text)
        path.chmod(0o755)

    def script(self):
        # Without the tools this Mac may have.
        text = INSTALL.read_text()
        for prefix in ("/opt/homebrew", "/usr/local"):
            text = text.replace(prefix, "/nonexistent")
        return text

    def env(self, **env):
        return {"HOME": str(self.home), "PATH": f"{self.bin}:/usr/bin:/bin:/usr/sbin:/sbin", "TEST_ROOT": str(self.root), **env}

    def install(self, *args, **env):
        # A new session has no terminal, so nothing can ask.
        return subprocess.run(["/bin/bash", "-s", "--", *args], input=self.script(), text=True, capture_output=True,
                              start_new_session=True, env=self.env(**env))

    def install_on_a_terminal(self, *answers):
        """Pipes the script as curl does, and types an answer to each question; returns the exit code and what the terminal showed."""
        path = self.root / "install.sh"
        path.write_text(self.script())
        pid, terminal = pty.fork()
        if pid == 0:
            os.execve("/bin/bash", ["bash", "-c", 'cat "$0" | bash', str(path)], self.env())
        shown, answered = b"", 0
        while True:
            try:
                data = os.read(terminal, 4096)
            except OSError:
                break
            if not data:
                break
            shown += data
            if answered < min(shown.count(b"[y/N]"), len(answers)):
                os.write(terminal, answers[answered].encode() + b"\n")
                answered += 1
        status = os.waitstatus_to_exitcode(os.waitpid(pid, 0)[1])
        os.close(terminal)
        self.assertEqual(shown.count(b"[y/N]"), len(answers), shown)
        return status, shown.decode()

    def calls(self):
        return self.log.read_text().splitlines() if self.log.exists() else []

    def test_installs_the_latest_release(self):
        result = self.install()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.calls(), ["glov host install"])
        self.assertEqual(os.readlink(self.home / ".local/bin/glov"), str(self.home / ".local/opt/glov/glov"))
        self.assertIn("not on your PATH", result.stderr)
        self.assertEqual(os.listdir(self.home / ".local/opt"), ["glov"])

    def test_replaces_the_previous_release(self):
        old = self.home / ".local/opt/glov"
        old.mkdir(parents=True)
        (old / "glovd").touch()
        result = self.install("--version", "1.2.3")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(os.listdir(old), ["glov"])

    def test_keeps_files_that_are_not_glovs(self):
        old = self.home / ".local/opt/glov"
        old.mkdir(parents=True)
        (old / "my notes").touch()
        result = self.install()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("my notes", result.stderr)
        self.assertEqual(self.calls(), [])
        self.assertEqual(os.listdir(old), ["my notes"])

    def test_knows_what_a_release_holds(self):
        swift = (INSTALL.parent / "Sources/GlovDaemonAPI/SelfUpgrade.swift").read_text()
        names = re.search(r"bundleContents: Set<String> = \[(.*?)\]", swift)[1]
        known = re.search(r"\n +(glov \| .*?)\) ;;", INSTALL.read_text())[1].split(" | ")
        self.assertEqual(sorted(known), sorted(re.findall(r'"(.*?)"', names)))

    def test_yes_reaches_glov(self):
        self.assertEqual(self.install("--yes").returncode, 0)
        self.assertEqual(self.calls(), ["glov host install --yes"])

    def test_a_wrong_checksum_installs_nothing(self):
        self.archive.write_bytes(self.archive.read_bytes() + b"x")
        result = self.install()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("does not match", result.stderr)
        self.assertEqual(self.calls(), [])
        self.assertEqual(os.listdir(self.home / ".local/opt"), [])

    def test_a_glov_that_is_no_link_stays(self):
        path = self.home / ".local/bin/glov"
        path.parent.mkdir(parents=True)
        path.write_text("mine")
        self.assertNotEqual(self.install().returncode, 0)
        self.assertEqual(path.read_text(), "mine")

    def test_a_failed_brew_install_still_installs_glov(self):
        result = self.install("--windows-guests")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.calls(), ["brew install akunzai/tap/glov-qemu swtpm wimlib", "glov host install"])
        self.assertIn("brew install failed", result.stderr)

    def test_yes_on_a_terminal_installs_the_windows_tools(self):
        status, shown = self.install_on_a_terminal("y")
        self.assertEqual(status, 0, shown)
        self.assertEqual(self.calls(), ["brew install akunzai/tap/glov-qemu swtpm wimlib", "glov host install"])

    def test_glov_qemu_joins_an_installed_qemu_only_when_asked(self):
        for tool in ("qemu-system-aarch64", "qemu-img"):
            self.stub(tool, "")
        result = self.install("--windows-guests")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("never gives memory back", result.stderr)
        self.assertIn("To install it later: brew install akunzai/tap/glov-qemu", result.stderr)
        status, shown = self.install_on_a_terminal("y", "n")
        self.assertEqual(status, 0, shown)
        for tool in ("swtpm", "wimlib-imagex"):
            self.stub(tool, "")
        status, shown = self.install_on_a_terminal("y")
        self.assertEqual(status, 0, shown)
        self.assertEqual(self.calls(), ["brew install swtpm wimlib", "glov host install"] * 2
                         + ["brew install akunzai/tap/glov-qemu", "glov host install"])

    def test_enter_on_a_terminal_skips_the_windows_tools(self):
        status, shown = self.install_on_a_terminal("")
        self.assertEqual(status, 0, shown)
        self.assertEqual(self.calls(), ["glov host install"])

    def test_without_homebrew_it_says_where_to_get_it(self):
        (self.bin / "brew").unlink()
        status, shown = self.install_on_a_terminal("y")
        self.assertEqual(status, 0, shown)
        self.assertIn("https://brew.sh", shown)
        self.assertEqual(self.calls(), ["glov host install"])

    def test_a_declined_host_install_keeps_the_previous_release(self):
        old = self.home / ".local/opt/glov"
        old.mkdir(parents=True)
        (old / "glovd").touch()
        result = self.install(TEST_GLOV_EXIT="1")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("is not installed", result.stderr)
        self.assertEqual(os.listdir(old), ["glovd"])
        self.assertEqual(os.listdir(old.parent), ["glov"])

    def test_a_vm_that_did_not_come_back_keeps_the_new_release(self):
        result = self.install(TEST_GLOV_EXIT="3")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("not every VM", result.stderr)
        self.assertTrue((self.home / ".local/bin/glov").exists())

    def test_a_release_without_exit_code_3_is_told_by_its_new_glovd(self):
        result = self.install(TEST_GLOV_EXIT="1", TEST_RELOADED="1", GLOV_HOME=str(self.root / "glov"))
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("not every VM", result.stderr)
        self.assertTrue((self.home / ".local/bin/glov").exists())


if __name__ == "__main__":
    unittest.main()
