"""run_k6_recovery 入口的无 Docker 聚焦测试。"""

from __future__ import annotations

import argparse
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parent))

import run_k6_recovery


def test_base() -> Path:
    base = Path("/tmp/opencode") if Path("/tmp/opencode").is_dir() else Path(tempfile.gettempdir())
    return base


class ArgsTest(unittest.TestCase):
    def test_migrate_image_is_required(self) -> None:
        with self.assertRaises(SystemExit):
            run_k6_recovery.parse_args([])

    def test_rounds_default_and_reject_unknown(self) -> None:
        args = run_k6_recovery.parse_args(["--migrate-image", "local/migrate:test"])
        self.assertEqual(args.rounds, "2")
        with self.assertRaises(SystemExit):
            run_k6_recovery.parse_args([
                "--migrate-image", "local/migrate:test", "--rounds", "3",
            ])

    def test_runner_arguments_use_isolated_lifecycle_scenario(self) -> None:
        args = run_k6_recovery.parse_args([
            "--migrate-image", "local/migrate:test",
            "--artifacts-dir", "/tmp/opencode/k6-recovery-test-artifacts",
        ])
        runner_args = run_k6_recovery.runner_arguments(args)
        self.assertEqual(runner_args.scenario, "distinct_orders")
        self.assertEqual(runner_args.migrate_image, "local/migrate:test")

    def test_scenario_defaults_to_reply_loss_and_accepts_client_loss(self) -> None:
        args = run_k6_recovery.parse_args(["--migrate-image", "local/migrate:test"])
        self.assertEqual(args.scenario, run_k6_recovery.SCENARIO_REPLY_LOSS)
        args = run_k6_recovery.parse_args([
            "--migrate-image", "local/migrate:test",
            "--scenario", run_k6_recovery.SCENARIO_CLIENT_REPLY_LOSS,
        ])
        self.assertEqual(
            run_k6_recovery.GO_TEST_NAMES[args.scenario],
            (
                "TestK6ClientReplyLossCorrectness",
                "TestK6ClientReplyLossK6OrderMillisecondBoundary",
            ),
        )
        with self.assertRaises(SystemExit):
            run_k6_recovery.parse_args([
                "--migrate-image", "local/migrate:test", "--scenario", "unknown",
            ])


class CacheTest(unittest.TestCase):
    def test_cache_outside_repository_creates_layout(self) -> None:
        tmp = tempfile.mkdtemp(prefix="phc-k6-rec-cache-", dir=str(test_base()))
        try:
            path = run_k6_recovery.prepare_cache(tmp)
            for name in ("config", "gobuild", "gopath", "tmp"):
                self.assertTrue((path / name).is_dir(), name)
        finally:
            import shutil
            shutil.rmtree(tmp, ignore_errors=True)

    def test_cache_inside_repository_is_rejected(self) -> None:
        with self.assertRaises(run_k6_recovery.rc.PreconditionError):
            run_k6_recovery.prepare_cache(str(run_k6_recovery.REPO / "tmp-cache"))


class GoEnvTest(unittest.TestCase):
    def test_env_propagates_isolated_db_and_rounds(self) -> None:
        base = tempfile.mkdtemp(prefix="phc-k6-rec-env-", dir=str(test_base()))
        try:
            cache = run_k6_recovery.prepare_cache(str(Path(base) / "cache"))
            gomod = Path(base) / "gomod"
            gopath = Path(base) / "gopath"
            gomod.mkdir()
            gopath.mkdir()
            run_dir = Path(base) / "run"
            run_dir.mkdir()
            runner = SimpleNamespace(
                go="/usr/bin/go",
                run_dir=run_dir,
                app_dsn="postgres://user:pass@127.0.0.1:5432/payment_hub_test_x?sslmode=disable",
                run_id="a" * 32,
                k6="/usr/bin/k6",
            )
            args = argparse.Namespace(
                gomodcache=str(gomod), gopath=str(gopath), rounds="1",
                scenario=run_k6_recovery.SCENARIO_CLIENT_REPLY_LOSS,
            )
            env = run_k6_recovery.build_go_env(runner, args, cache)
            self.assertEqual(env["PAYMENT_HUB_TEST_RUN_ID"], "a" * 32)
            self.assertEqual(env["PAYMENT_HUB_TEST_DATABASE_URL"], runner.app_dsn)
            self.assertEqual(env["PAYMENT_HUB_K6_ROUNDS"], "1")
            self.assertNotIn("PAYMENT_HUB_K6_SCENARIO", env)
            self.assertEqual(env["PAYMENT_HUB_K6"], "/usr/bin/k6")
            self.assertEqual(env["GOMODCACHE"], str(gomod))
            self.assertEqual(env["GOPATH"], str(gopath))
            self.assertEqual(env["GOPROXY"], "off")
            self.assertTrue(Path(env["PAYMENT_HUB_TEST_ARTIFACT_ROOT"]).is_dir())
        finally:
            import shutil
            shutil.rmtree(base, ignore_errors=True)


class ShellScenarioGuardTest(unittest.TestCase):
    def test_public_subcommands_pin_their_scenario(self) -> None:
        script = run_k6_recovery.REPO / "tests" / "benchmark" / "run-k6.sh"
        with tempfile.TemporaryDirectory() as tmp:
            capture = Path(tmp) / "argv.txt"
            stub = Path(tmp) / "python3"
            stub.write_text(
                "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$CAPTURE\"\n",
                encoding="utf-8",
            )
            stub.chmod(0o755)
            env = dict(
                os.environ,
                PATH=str(tmp) + os.pathsep + os.environ.get("PATH", ""),
                CAPTURE=str(capture),
            )
            for subcommand, pinned in (("client-loss", True), ("recovery", False)):
                with self.subTest(subcommand=subcommand):
                    proc = subprocess.run(
                        [
                            "/bin/bash", str(script), subcommand,
                            "--migrate-image", "local/migrate:test",
                        ],
                        cwd=str(run_k6_recovery.REPO),
                        env=env,
                        stdout=subprocess.PIPE,
                        stderr=subprocess.PIPE,
                        text=True,
                        timeout=10,
                        check=False,
                    )
                    self.assertEqual(proc.returncode, 0, proc.stderr)
                    argv = capture.read_text(encoding="utf-8").splitlines()
                    self.assertEqual(argv[0], "-B")
                    self.assertTrue(
                        argv[1].endswith("correctness/run_k6_recovery.py"), argv
                    )
                    if pinned:
                        self.assertEqual(
                            argv[2:4],
                            ["--scenario", run_k6_recovery.SCENARIO_CLIENT_REPLY_LOSS],
                        )
                    else:
                        self.assertNotIn("--scenario", argv)

    def test_public_subcommand_help_hides_rejected_scenario(self) -> None:
        script = run_k6_recovery.REPO / "tests" / "benchmark" / "run-k6.sh"
        top = subprocess.run(
            ["/bin/bash", str(script), "--help"],
            cwd=str(run_k6_recovery.REPO),
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, timeout=10,
            check=False,
        )
        self.assertEqual(top.returncode, 0, top.stderr)
        self.assertIn("--scenario", top.stdout)
        for subcommand in ("recovery", "client-loss"):
            with self.subTest(subcommand=subcommand):
                proc = subprocess.run(
                    ["/bin/bash", str(script), subcommand, "--help"],
                    cwd=str(run_k6_recovery.REPO),
                    stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
                    timeout=10, check=False,
                )
                self.assertEqual(proc.returncode, 0, proc.stderr)
                self.assertNotIn("--scenario", proc.stdout)
                self.assertIn("--rounds 1|2", proc.stdout)

    def test_public_subcommands_reject_manual_scenario(self) -> None:
        script = run_k6_recovery.REPO / "tests" / "benchmark" / "run-k6.sh"
        base_args = ["--migrate-image", "local/migrate:test"]
        cases = []
        for subcommand in ("recovery", "client-loss"):
            for option in ("--scenario", "--scen", "--s", "--scenari"):
                cases.append([subcommand, option, "reply_loss", *base_args])
            for option in (
                "--scenario=reply_loss", "--scen=reply_loss",
                "--s=reply_loss", "--scenari=reply_loss",
            ):
                cases.append([subcommand, option, *base_args])
            cases.append([subcommand, "--", "--scenario", "reply_loss", *base_args])
        for args in cases:
            proc = subprocess.run(
                ["/bin/bash", str(script), *args],
                cwd=str(run_k6_recovery.REPO),
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
                timeout=10,
                check=False,
            )
            self.assertEqual(
                proc.returncode, 2,
                f"args={args} stdout={proc.stdout!r} stderr={proc.stderr!r}",
            )
            self.assertIn("不接受 --scenario", proc.stderr, args)


class GoTestLogTest(unittest.TestCase):
    def test_missing_pass_line_is_reported(self) -> None:
        names = (
            "TestK6ClientReplyLossCorrectness",
            "TestK6ClientReplyLossK6OrderMillisecondBoundary",
        )
        with tempfile.TemporaryDirectory() as tmp:
            log = Path(tmp) / "go-test.log"
            log.write_text(
                "=== RUN   TestK6ClientReplyLossCorrectness\n"
                "--- PASS: TestK6ClientReplyLossCorrectness (12.34s)\n"
                "    --- PASS: TestK6ClientReplyLossCorrectness/background (1.00s)\n"
                "PASS\n",
                encoding="utf-8",
            )
            self.assertEqual(
                run_k6_recovery.missing_go_test_passes(log, names),
                ["TestK6ClientReplyLossK6OrderMillisecondBoundary"],
            )
            self.assertEqual(
                run_k6_recovery.missing_go_test_passes(log, names[:1]), []
            )
            log.write_text(
                "testing: warning: no tests to run\n", encoding="utf-8"
            )
            self.assertEqual(run_k6_recovery.missing_go_test_passes(log, names), list(names))


if __name__ == "__main__":
    unittest.main()

class ProcScanTest(unittest.TestCase):
    def test_reads_nul_separated_environ(self) -> None:
        base = tempfile.mkdtemp(prefix="phc-k6-rec-proc-", dir=str(test_base()))
        try:
            root = Path(base)
            (root / "123").mkdir()
            (root / "123" / "environ").write_bytes(
                b"X=1\x00PAYMENT_HUB_RECOVERY_RUN_ID=abc\x00"
            )
            (root / "456").mkdir()
            (root / "456" / "environ").write_bytes(
                b"PAYMENT_HUB_RECOVERY_RUN_ID=other\x00"
            )
            (root / "notpid").mkdir()
            self.assertEqual(
                run_k6_recovery._pids_with_env(
                    "PAYMENT_HUB_RECOVERY_RUN_ID", "abc", root
                ),
                [123],
            )
        finally:
            import shutil
            shutil.rmtree(base, ignore_errors=True)

    def test_missing_proc_root_is_empty(self) -> None:
        self.assertEqual(
            run_k6_recovery._pids_with_env(
                "PAYMENT_HUB_RECOVERY_RUN_ID", "abc", Path("/nonexistent-proc")
            ),
            [],
        )


class TerminateHandlesTest(unittest.TestCase):
    def test_kills_app_group_and_k6_pid_then_reports_residual(self) -> None:
        with mock.patch.object(
            run_k6_recovery, "_pids_with_env", side_effect=[[111, 222], [222]]
        ), mock.patch.object(
            run_k6_recovery.os, "getpgid", side_effect=lambda pid: 111 if pid == 111 else 500
        ), mock.patch.object(run_k6_recovery.os, "killpg") as killpg, mock.patch.object(
            run_k6_recovery.os, "kill"
        ) as kill, mock.patch.object(run_k6_recovery.time, "sleep"):
            notes = []
            residual = run_k6_recovery._terminate_recovery_handles("abc", notes)
        self.assertEqual(residual, [222])
        killpg.assert_called_once_with(111, run_k6_recovery.signal.SIGKILL)
        kill.assert_called_once_with(222, run_k6_recovery.signal.SIGKILL)
        self.assertTrue(any("残留" in note for note in notes))


class GoTestTreeTest(unittest.TestCase):
    def test_kills_go_test_group_and_reaps(self) -> None:
        runner = SimpleNamespace(run_id="abc", cleanup_notes=[])
        proc = mock.Mock()
        proc.pid = 999
        proc.wait.return_value = 0
        with mock.patch.object(
            run_k6_recovery, "_terminate_recovery_handles", return_value=[]
        ) as handles, mock.patch.object(run_k6_recovery.os, "killpg") as killpg:
            run_k6_recovery._terminate_go_test_tree(proc, runner)
        self.assertEqual(handles.call_count, 2)
        killpg.assert_called_once_with(999, run_k6_recovery.signal.SIGKILL)
        proc.wait.assert_called_once_with(timeout=5)
        self.assertEqual(runner.cleanup_notes, [])
