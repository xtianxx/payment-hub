"""run_k6_recovery 入口的无 Docker 聚焦测试。"""

from __future__ import annotations

import argparse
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
            )
            env = run_k6_recovery.build_go_env(runner, args, cache)
            self.assertEqual(env["PAYMENT_HUB_TEST_RUN_ID"], "a" * 32)
            self.assertEqual(env["PAYMENT_HUB_TEST_DATABASE_URL"], runner.app_dsn)
            self.assertEqual(env["PAYMENT_HUB_K6_ROUNDS"], "1")
            self.assertEqual(env["PAYMENT_HUB_K6"], "/usr/bin/k6")
            self.assertEqual(env["GOMODCACHE"], str(gomod))
            self.assertEqual(env["GOPATH"], str(gopath))
            self.assertEqual(env["GOPROXY"], "off")
            self.assertTrue(Path(env["PAYMENT_HUB_TEST_ARTIFACT_ROOT"]).is_dir())
        finally:
            import shutil
            shutil.rmtree(base, ignore_errors=True)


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
