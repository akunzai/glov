import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest


VERIFY = Path(__file__).resolve().parents[1] / "verify.sh"


class VerificationTests(unittest.TestCase):
    def run_verification(self, clt=False, fail_at="", extra_env=None, stub_body=None):
        with tempfile.TemporaryDirectory(prefix="glov verify ") as directory:
            root = Path(directory)
            developer = root / ("CommandLineTools" if clt else "Xcode.app/Contents/Developer")
            if clt:
                (developer / "Library/Developer/Frameworks/Testing.framework").mkdir(parents=True)
                plugins = developer / "usr/lib/swift/host/plugins/testing"
                plugins.mkdir(parents=True)
                (plugins / "libTestingMacros.dylib").touch()
            default_body = '''import json, os, pathlib, sys
if pathlib.Path(sys.argv[0]).name == "xcode-select":
    print(os.environ["TEST_DEVELOPER_DIR"])
else:
    with open(os.environ["TEST_LOG"], "a") as log:
        log.write(json.dumps([sys.argv[1:], os.getenv("LIBDISPATCH_COOPERATIVE_POOL_STRICT")]) + "\\n")
    if sys.argv[1] == os.environ["TEST_FAIL_AT"]:
        sys.exit(23)
'''
            stub = f"#!{sys.executable}\n" + (stub_body or default_body)
            for name in ("swift", "xcode-select"):
                path = root / name
                path.write_text(stub)
                path.chmod(0o755)
            log = root / "calls.jsonl"
            env = dict(os.environ, PATH=f"{root}:{os.environ['PATH']}",
                       TEST_DEVELOPER_DIR=str(developer), TEST_LOG=str(log), TEST_FAIL_AT=fail_at)
            env.pop("LIBDISPATCH_COOPERATIVE_POOL_STRICT", None)
            if extra_env:
                env.update(extra_env)
            result = subprocess.run(["/bin/bash", str(VERIFY)], cwd=root, env=env,
                                    capture_output=True, text=True)
            calls = [json.loads(line) for line in log.read_text().splitlines()] if log.exists() else []
            return result, calls, str(developer)

    def test_default_toolchain_runs_both_test_modes(self):
        result, calls, _ = self.run_verification()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(calls, [[["build", "--build-tests"], None], [["test", "--skip-build"], None],
                                 [["test", "--skip-build"], "1"]])
        self.assertIn("verify: ok", result.stdout)

    def test_clt_layout_supplies_testing_paths_including_spaces(self):
        result, calls, developer = self.run_verification(clt=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(len(calls), 3)
        for arguments, _ in calls:
            self.assertIn("native", arguments)
            self.assertIn(developer + "/Library/Developer/Frameworks", arguments)
            self.assertIn(developer + "/usr/lib/swift/host/plugins/testing", arguments)
        self.assertIn("--build-tests", calls[0][0])
        self.assertNotIn("--disable-xctest", calls[0][0])
        self.assertTrue(all("--disable-xctest" in call[0] and "--skip-build" in call[0] for call in calls[1:]))
        self.assertEqual(calls[-1][1], "1")

    def test_failure_stops_without_retrying_another_backend(self):
        for clt in (False, True):
            for command, count in (("build", 1), ("test", 2)):
                with self.subTest(clt=clt, command=command):
                    result, calls, _ = self.run_verification(clt=clt, fail_at=command)
                    self.assertEqual(result.returncode, 23)
                    self.assertEqual(len(calls), count)
                    self.assertNotIn("verify: ok", result.stdout)

    def test_timeout_reports_unfinished_tests_and_live_descendants(self):
        stub_body = '''import os, pathlib, subprocess, sys
if pathlib.Path(sys.argv[0]).name == "xcode-select":
    print(os.environ["TEST_DEVELOPER_DIR"])
elif sys.argv[1] == "test":
    print("Test plain() started.", flush=True)
    print("Test plain() passed after 0.1 seconds.", flush=True)
    print("Test param(x:) started.", flush=True)
    print("Test param(x:) with 2 test cases passed after 0.1 seconds.", flush=True)
    print("Test stuck() started.", flush=True)
    subprocess.Popen(["/bin/sleep", "10"]).wait()
'''
        result, _, _ = self.run_verification(extra_env={"VERIFY_TEST_TIMEOUT": "1"}, stub_body=stub_body)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("verify: timeout:", result.stdout)
        self.assertIn("verify: live descendant processes:", result.stdout)
        unfinished = result.stdout.split("verify: tests started but not finished:", 1)[-1]
        self.assertIn("Test stuck()", unfinished)
        self.assertNotIn("Test plain()", unfinished)
        self.assertNotIn("Test param(x:)", unfinished)


if __name__ == "__main__":
    unittest.main()
