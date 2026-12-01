import json
import os
import shutil
import socket
import subprocess
import sys
import tempfile
import time
import unittest
from pathlib import Path
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parent))

import run_payment_create  # noqa: E402
from cpu_plan import DEFAULT_GROUPS, parse_cpu_set  # noqa: E402
from run_payment_create import (  # noqa: E402
    DEFAULT_ARTIFACTS_ROOT,
    METRICS_HOST_PORT,
    PG_HOST_PORT,
    PROFILE,
    REQUIRED_ROUNDS,
    REPO,
    PreconditionError,
    RunError,
    Runner,
    parse_args,
    read_process_affinity,
    summarize_cpu_windows,
    validate_artifacts_root,
)


def metrics(http_reqs=24000, iterations=24000, started=None, dropped=0,
            business_passes=None, response_passes=None, timeouts=0):
    if started is None:
        started = iterations
    if business_passes is None:
        business_passes = http_reqs
    if response_passes is None:
        response_passes = http_reqs
    business_rate = 1 if http_reqs > 0 and business_passes == http_reqs else 0
    response_rate = 1 if http_reqs > 0 and response_passes == http_reqs else 0
    return {
        "metrics": {
            "http_reqs": {"values": {"count": http_reqs}},
            "iterations": {"values": {"count": iterations}},
            "payment_iteration_started": {"values": {"count": started}},
            "dropped_iterations": {"values": {"count": dropped}},
            "http_req_duration": {"values": {"p(95)": 1.0, "p(99)": 2.0}},
            "payment_business_ok": {
                "values": {"rate": business_rate, "passes": business_passes}
            },
            "payment_response_received": {
                "values": {"rate": response_rate, "passes": response_passes}
            },
            "http_req_failed": {"values": {"rate": 0 if business_rate == 1 else 1}},
            "checks": {"values": {"rate": business_rate}},
            "payment_business_fail": {
                "values": {"count": max(0, http_reqs - business_passes)}
            },
            "payment_issues": {"values": {"count": 0}},
            "payment_timeout": {"values": {"count": timeouts}},
            "payment_transport_error": {"values": {"count": 0}},
            "payment_status_5xx": {"values": {"count": 0}},
            "payment_status_4xx": {"values": {"count": 0}},
            "payment_status_other": {"values": {"count": 0}},
            "vus_max": {"values": {"max": 128}},
        }
    }


class CliConfigTest(unittest.TestCase):
    def test_fixed_profile_and_rounds_remain_compatible(self):
        args = parse_args([
            "--migrate-image", "local/migrate:test",
            "--profile", "200", "--rounds", "5",
        ])
        self.assertEqual(args.profile, PROFILE)
        self.assertEqual(args.rounds, REQUIRED_ROUNDS)

    def test_other_profiles_and_round_counts_are_rejected(self):
        for argv in (
            ["--profile", "smoke"],
            ["--rounds", "1"],
            ["--rounds", "3"],
        ):
            with self.assertRaises(SystemExit, msg=argv):
                parse_args(argv)

    def test_default_evidence_root_is_outside_repository(self):
        self.assertFalse(DEFAULT_ARTIFACTS_ROOT.resolve().is_relative_to(REPO.resolve()))
        self.assertEqual(parse_args(["--check-cpu-plan"]).artifacts_dir, None)

    def test_relative_artifacts_dir_is_resolved(self):
        runner = Runner(parse_args(["--migrate-image", "local/migrate:test",
                                    "--artifacts-dir", "evidence"]))
        self.assertTrue(runner.run_root.is_absolute())

    def test_artifacts_root_inside_repository_is_rejected(self):
        with self.assertRaises(PreconditionError):
            validate_artifacts_root(REPO)
        with self.assertRaises(PreconditionError):
            validate_artifacts_root(REPO / "artifacts" / "run")

    def test_artifacts_root_outside_repository_is_accepted(self):
        with tempfile.TemporaryDirectory() as tmp:
            validate_artifacts_root(Path(tmp) / "run")


class FixedPortTest(unittest.TestCase):
    def test_benchmark_ports_are_pinned(self):
        self.assertEqual(PG_HOST_PORT, 55432)
        self.assertEqual(METRICS_HOST_PORT, 9091)

    def test_benchmark_overlay_pins_the_fixed_port(self):
        text = (REPO / "tests" / "benchmark" / "compose.benchmark.yaml").read_text(
            encoding="utf-8"
        )
        self.assertIn('published: "55432"', text)
        self.assertIn("!override", text)

    def test_environment_uses_fixed_port_and_metrics_address(self):
        with tempfile.TemporaryDirectory() as tmp:
            runner = Runner(parse_args([
                "--migrate-image", "local/migrate:test",
                "--artifacts-dir", tmp,
            ]))
            runner.prepare_dirs()
            runner.env_dir.mkdir(parents=True, exist_ok=True)
            with mock.patch.dict(os.environ, {"PAYMENT_HUB_DB_TIMING_DIAGNOSTICS": "1"}):
                runner.create_environment()
            self.assertEqual(runner.pg_port, 55432)
            self.assertEqual(
                runner.app_env["PAYMENT_HUB_METRICS_ADDR"], "127.0.0.1:9091"
            )
            self.assertNotIn("PAYMENT_HUB_DB_TIMING_DIAGNOSTICS", runner.app_env)
            compose_env = runner.compose_env_path.read_text(encoding="utf-8")
            self.assertIn("PAYMENT_HUB_TEST_PG_PORT=55432", compose_env)

    def test_busy_port_is_rejected_with_the_port_number(self):
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as busy:
            busy.bind(("127.0.0.1", 0))
            busy.listen(1)
            busy_port = busy.getsockname()[1]
            with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as spare:
                spare.bind(("127.0.0.1", 0))
                free_port = spare.getsockname()[1]
            runner = Runner.__new__(Runner)
            with self.assertRaises(PreconditionError) as caught:
                runner.check_fixed_ports(pg_port=busy_port, metrics_port=free_port)
            self.assertIn(str(busy_port), str(caught.exception))


class RunLockPathTest(unittest.TestCase):
    def test_lock_path_is_fixed_and_ignores_temp_environment(self):
        self.assertEqual(
            run_payment_create.run_lock_path(), Path("/tmp/payment-hub-load.lock")
        )
        with mock.patch.dict(
            os.environ,
            {"TMPDIR": "/var/tmp", "TEMP": "/var/tmp", "TMP": "/var/tmp"},
        ):
            self.assertEqual(
                run_payment_create.run_lock_path(),
                Path("/tmp/payment-hub-load.lock"),
            )


class RunLockTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.lock_path = Path(self.tmp.name) / "payment-hub-load.lock"
        patcher = mock.patch.object(
            run_payment_create, "run_lock_path", return_value=self.lock_path
        )
        patcher.start()
        self.addCleanup(patcher.stop)

    def make_runner(self, name):
        artifacts = Path(self.tmp.name) / name
        artifacts.mkdir()
        runner = Runner(parse_args([
            "--migrate-image", "local/migrate:test",
            "--artifacts-dir", str(artifacts),
        ]))
        runner.prepare_dirs()
        return runner

    def test_lock_is_host_wide_and_records_holder(self):
        first = self.make_runner("run-a")
        first.acquire_run_lock()
        holder = self.lock_path.read_text(encoding="utf-8")
        self.assertIn(f"pid={os.getpid()}", holder)
        self.assertIn(first.base_run_id, holder)
        self.assertNotIn("password", holder.lower())

        # A different artifacts root must not bypass the host-wide lock.
        second = self.make_runner("run-b")
        with self.assertRaises(PreconditionError) as caught:
            second.acquire_run_lock()
        self.assertIn(str(self.lock_path), str(caught.exception))
        self.assertIn(f"pid={os.getpid()}", str(caught.exception))

        first.release_run_lock()
        first.release_run_lock()
        second.acquire_run_lock()
        second.release_run_lock()

    def test_symlink_lock_path_is_rejected_without_touching_target(self):
        target = Path(self.tmp.name) / "target"
        target.write_text("keep\n", encoding="utf-8")
        self.lock_path.symlink_to(target)
        runner = self.make_runner("run-link")
        with self.assertRaises(PreconditionError) as caught:
            runner.acquire_run_lock()
        self.assertIn("symlink", str(caught.exception))
        self.assertEqual(target.read_text(encoding="utf-8"), "keep\n")

    def test_hard_linked_lock_file_is_rejected(self):
        self.lock_path.write_text("", encoding="utf-8")
        os.link(self.lock_path, Path(self.tmp.name) / "second-link")
        runner = self.make_runner("run-hardlink")
        with self.assertRaises(PreconditionError) as caught:
            runner.acquire_run_lock()
        self.assertIn("hard links", str(caught.exception))


class CpuWindowTest(unittest.TestCase):
    def test_short_saturated_window_is_not_hidden_by_average(self):
        # 0.5, 0.5, 1.8, 0.5 cores in four 1 s windows: average 0.825, peak 1.8.
        ticks = [(0.0, 0), (1.0, 50), (2.0, 100), (3.0, 280), (4.0, 330)]
        result = summarize_cpu_windows(ticks, attempts=5, clock_ticks=100, allowed_cpus=2)
        self.assertTrue(result["saturated"])
        self.assertEqual(result["saturated_windows"], 1)
        self.assertEqual(result["peak_window_cores"], 1.8)
        self.assertLess(result["avg_cores"], 1.0)
        self.assertEqual(result["sampling_status"], "ok")

    def test_missing_cpu_sample_is_unknown(self):
        ticks = [(0.0, 0), (1.0, 50), (2.0, 100)]
        result = summarize_cpu_windows(ticks, attempts=4, clock_ticks=100, allowed_cpus=2)
        self.assertEqual(result["sampling_status"], "unknown")
        self.assertEqual(result["missing_samples"], 1)
        self.assertFalse(result["saturated"])


class ExecRaceTest(unittest.TestCase):
    def setUp(self):
        self.app_cpus = parse_cpu_set(DEFAULT_GROUPS["app"])
        try:
            allowed = set(os.sched_getaffinity(0))
        except AttributeError:
            self.skipTest("sched_getaffinity unavailable")
        if not self.app_cpus <= allowed:
            self.skipTest(f"{sorted(self.app_cpus)} not in guest affinity {sorted(allowed)}")
        start = sorted(allowed - self.app_cpus)
        if not start:
            self.skipTest("no CPU outside the app mask to start the launcher")
        self.start_cpus = {start[0]}
        self.sleep_path = shutil.which("sleep")
        if not self.sleep_path:
            self.skipTest("sleep executable unavailable")

    def test_wait_for_exec_waits_for_late_affinity_launcher(self):
        # A local launcher starts on a CPU outside the app mask, waits for the
        # parent's go-ahead, then pins itself and execs sleep. This reproduces
        # the read-before-exec window without depending on the caller's own
        # affinity or on a fixed sleep delay.
        with tempfile.TemporaryDirectory() as tmp:
            ready = Path(tmp) / "ready"
            proceed = Path(tmp) / "proceed"
            launcher = (
                "import os,time,pathlib\n"
                f"os.sched_setaffinity(0,{sorted(self.start_cpus)!r})\n"
                f"pathlib.Path({str(ready)!r}).write_text('ready')\n"
                f"while not pathlib.Path({str(proceed)!r}).exists():\n"
                "    time.sleep(0.02)\n"
                f"os.sched_setaffinity(0,{sorted(self.app_cpus)!r})\n"
                f"os.execv({self.sleep_path!r}, ['sleep','2'])\n"
            )
            proc = subprocess.Popen([sys.executable, "-c", launcher])
            try:
                deadline = time.time() + 5
                while not ready.exists() and time.time() < deadline:
                    time.sleep(0.01)
                self.assertTrue(ready.exists(), "launcher did not reach ready state")
                pre = read_process_affinity(proc.pid)
                self.assertNotEqual(pre, self.app_cpus)
                proceed.write_text("go", encoding="utf-8")
                actual = Runner.__new__(Runner).wait_for_exec(
                    proc, Path(self.sleep_path), "sleep", 10
                )
                self.assertEqual(actual, Path(self.sleep_path).resolve())
                self.assertEqual(read_process_affinity(proc.pid), self.app_cpus)
            finally:
                if proc.poll() is None:
                    proc.kill()
                proc.wait(timeout=5)

    def test_wait_for_exec_with_real_taskset(self):
        if not shutil.which("taskset"):
            self.skipTest("taskset unavailable")
        proc = subprocess.Popen(
            ["taskset", "-c", DEFAULT_GROUPS["app"], self.sleep_path, "1"]
        )
        try:
            actual = Runner.__new__(Runner).wait_for_exec(
                proc, Path(self.sleep_path), "sleep", 10
            )
            self.assertEqual(actual, Path(self.sleep_path).resolve())
            self.assertEqual(read_process_affinity(proc.pid), self.app_cpus)
        finally:
            if proc.poll() is None:
                proc.kill()
            proc.wait(timeout=5)

    def test_wait_for_exec_rejects_early_exit(self):
        proc = subprocess.Popen(
            [sys.executable, "-c", "import time; time.sleep(0.05)"]
        )
        try:
            with self.assertRaises(RunError):
                Runner.__new__(Runner).wait_for_exec(
                    proc, Path(self.sleep_path), "sleep", 5
                )
        finally:
            proc.wait(timeout=5)


class PoolConfigTest(unittest.TestCase):
    def make_runner(self, text):
        runner = Runner.__new__(Runner)
        root = Path(tempfile.mkdtemp(prefix="payment-pool-config-test-"))
        runner.app_log = root / "app.log"
        runner.app_log.write_text(text, encoding="utf-8")
        return runner

    def test_valid_max_conns_evidence(self):
        runner = self.make_runner(
            'POOL_CONFIG {"configured_max_conns":16,"max_conns":16}\n'
        )
        result = runner.parse_pool_config()
        self.assertTrue(result["ok"])
        self.assertEqual(result["configured_max_conns"], 16)
        self.assertEqual(result["max_conns"], 16)

    def test_wrong_max_conns_is_rejected(self):
        runner = self.make_runner(
            'POOL_CONFIG {"configured_max_conns":16,"max_conns":32}\n'
        )
        self.assertFalse(runner.parse_pool_config()["ok"])

    def test_missing_evidence_is_rejected(self):
        runner = self.make_runner("ordinary app log line\n")
        self.assertFalse(runner.parse_pool_config()["ok"])


class StageLogicTest(unittest.TestCase):
    def make_runner(self, data, sql_ok=True, cpu_available=True,
                    summary_error=None, k6_exit=0):
        runner = Runner.__new__(Runner)
        root = Path(tempfile.mkdtemp(prefix="payment-stage-test-"))
        runner.run_dir = root
        runner.logs_dir = root / "logs"
        runner.db_dir = root / "db"
        runner.logs_dir.mkdir()
        runner.db_dir.mkdir()
        observation = {
            "affinity_required": "0-1",
            "affinity_effective": "0-1",
            "started_epoch": 100.0,
            "finished_epoch": 220.0,
            "cpu": {
                "available": cpu_available,
                "sampling_status": "ok" if cpu_available else "unknown",
                "avg_cores": 0.5,
                "peak_window_cores": 0.5,
                "saturated": False,
            },
        }
        if summary_error:
            observation["summary_error"] = summary_error
        runner.run_k6 = lambda *args, **kwargs: (
            k6_exit, data, root / "summary.json", observation
        )
        runner.verify_sql = lambda *args, **kwargs: {
            "ok": sql_ok,
            "exact": args[3] if len(args) > 3 else None,
            "values": {"succeeded": args[2] if len(args) > 2 else 0},
            "seq_limit": kwargs.get("seq_limit", 0),
            "expected_count": args[2] if len(args) > 2 else 0,
        }
        return runner

    def test_clean_load_is_complete_and_nonfatal(self):
        runner = self.make_runner(metrics())
        record = runner.stage_record("load200", 200, 120, "P", 128, 128)
        self.assertTrue(record["complete"])
        self.assertFalse(record["fatal"])
        self.assertTrue(record["target_met"])
        self.assertTrue(record["target_exact"])
        self.assertTrue(record["key_metrics_ok"])
        self.assertEqual(record["sequence_set"], "exact")
        self.assertTrue(record["sequence_set_exact"])
        self.assertEqual(record["sql"]["seq_limit"], 24000)
        self.assertEqual(record["sql"]["expected_count"], 24000)
        self.assertEqual(record["started_iterations"], 24000)
        self.assertEqual(record["completed_iterations"], 24000)
        self.assertEqual(record["iterations"], 24000)
        self.assertAlmostEqual(record["actual_start_rate"], 200.0, places=6)
        self.assertAlmostEqual(record["actual_completion_rate"], 200.0, places=6)
        self.assertAlmostEqual(record["actual_http_rate"], 200.0, places=6)

    def test_small_dropped_count_is_tolerated_for_load200(self):
        # 一次瞬时停顿可以占满 VU 并丢弃到达事件；load200 允许 ≤0.5%。
        runner = self.make_runner(metrics(
            http_reqs=23999, iterations=23999, started=23999, dropped=1,
            business_passes=23999, response_passes=23999,
        ))
        record = runner.stage_record("load200", 200, 120, "P", 128, 128)
        self.assertTrue(record["complete"], record["incomplete_reasons"])
        self.assertFalse(record["fatal"])
        self.assertTrue(record["target_met"])
        self.assertEqual(record["dropped_tolerance"], 120)
        self.assertTrue(record["dropped_within_tolerance"])
        self.assertEqual(record["sequence_set"], "exact_within_drop_tolerance")
        self.assertIn(
            "within the load200 scheduling tolerance",
            record["dropped_iterations_note"],
        )
        self.assertEqual(record["sql"]["seq_limit"], 23999)
        self.assertEqual(record["sql"]["expected_count"], 23999)

    def test_dropped_above_tolerance_is_incomplete_but_not_fatal(self):
        runner = self.make_runner(metrics(
            http_reqs=23800, iterations=23800, started=23800, dropped=200,
            business_passes=23800, response_passes=23800,
        ))
        record = runner.stage_record("load200", 200, 120, "P", 128, 128)
        self.assertFalse(record["complete"])
        self.assertFalse(record["fatal"])
        self.assertFalse(record["target_met"])
        self.assertFalse(record["dropped_within_tolerance"])
        self.assertIn(
            "dropped_iterations 200 exceeds tolerance 120",
            "; ".join(record["incomplete_reasons"]),
        )
        self.assertEqual(record["sequence_set"], "not_exact_due_to_dropped_iterations")

    def test_dropped_count_fails_rampdown_regardless_of_tolerance(self):
        runner = self.make_runner(metrics(
            http_reqs=2999, iterations=2999, started=2999, dropped=1,
            business_passes=2999, response_passes=2999,
        ))
        record = runner.stage_record(
            "rampdown", 0, 30, "RDN", 128, 128,
            executor="ramping-arrival-rate", start_rate=200,
        )
        self.assertFalse(record["complete"])
        self.assertEqual(record["dropped_tolerance"], 0)
        self.assertIn(
            "dropped_iterations 1 exceeds tolerance 0",
            "; ".join(record["incomplete_reasons"]),
        )

    def test_load200_300s_round_four_dropped_71_is_complete(self):
        # 2026-11-27 运行 5d1b222e2011 第 4 轮实测：59930/60000，丢弃 71（0.118%）。
        runner = self.make_runner(metrics(
            http_reqs=59930, iterations=59930, started=59930, dropped=71,
            business_passes=59930, response_passes=59930,
        ))
        record = runner.stage_record("load200", 200, 300, "P", 128, 128)
        self.assertTrue(record["complete"], record["incomplete_reasons"])
        self.assertEqual(record["target_iterations"], 60000)
        self.assertEqual(record["dropped_tolerance"], 300)
        self.assertTrue(record["dropped_within_tolerance"])
        self.assertAlmostEqual(record["dropped_rate"], 71 / 60000, places=9)
        self.assertEqual(record["sequence_set"], "exact_within_drop_tolerance")
        self.assertFalse(record["target_exact"])
        self.assertIn(
            "scheduling tolerance",
            record["target_overshoot_note"],
        )

    def test_zero_drops_but_short_target_beyond_tolerance_is_incomplete(self):
        runner = self.make_runner(metrics(
            http_reqs=23800, iterations=23800, started=23800, dropped=0,
            business_passes=23800, response_passes=23800,
        ))
        record = runner.stage_record("load200", 200, 120, "P", 128, 128)
        self.assertFalse(record["complete"])
        self.assertFalse(record["fatal"])
        self.assertFalse(record["target_met"])
        self.assertEqual(record["target_iterations"], 24000)
        self.assertIn(
            "below target 24000 (tolerance 120)",
            "; ".join(record["incomplete_reasons"]),
        )
        self.assertEqual(record["sequence_set"], "not_exact_due_to_target_shortfall")

    def test_missing_p95_is_incomplete(self):
        data = metrics()
        del data["metrics"]["http_req_duration"]
        runner = self.make_runner(data)
        record = runner.stage_record("load200", 200, 120, "P", 128, 128)
        self.assertFalse(record["complete"])
        self.assertFalse(record["fatal"])
        self.assertFalse(record["key_metrics_ok"])
        self.assertIn("http_req_duration.p(95)", record["missing_metrics"])
        self.assertIn("missing key metrics", "; ".join(record["incomplete_reasons"]))
        self.assertEqual(record["sequence_set"], "not_exact_due_to_missing_metrics")

    def test_absent_dropped_metric_accepted_when_exit_key_target_ok(self):
        data = metrics(
            http_reqs=11, iterations=11, started=11,
            business_passes=11, response_passes=11,
        )
        del data["metrics"]["dropped_iterations"]
        record = self.make_runner(data).stage_record("smoke", 2, 5, "S", 4, 8)
        self.assertTrue(record["complete"])
        self.assertEqual(
            record["dropped_iterations_metric_state"],
            "absent_accepted_not_reported",
        )
        self.assertEqual(
            record["dropped_iterations_source"],
            "k6_v2.4.0_summary_absent_no_samples",
        )
        self.assertTrue(record["dropped_iterations_absent_accepted"])
        self.assertEqual(record["dropped_iterations"], 0)
        self.assertNotIn("dropped_iterations.count", record["missing_metrics"])

    def test_absent_dropped_metric_rejected_when_exit_nonzero(self):
        data = metrics(
            http_reqs=11, iterations=11, started=11,
            business_passes=11, response_passes=11,
        )
        del data["metrics"]["dropped_iterations"]
        record = self.make_runner(data, k6_exit=1).stage_record(
            "smoke", 2, 5, "S", 4, 8
        )
        self.assertFalse(record["complete"])
        self.assertEqual(
            record["dropped_iterations_metric_state"], "absent_not_accepted"
        )
        self.assertFalse(record["dropped_iterations_absent_accepted"])
        self.assertIn("dropped_iterations.count", record["missing_metrics"])
        self.assertIn("k6 exit 1", record["incomplete_reasons"])

    def test_absent_dropped_metric_rejected_when_target_short(self):
        data = metrics(
            http_reqs=9, iterations=9, started=9,
            business_passes=9, response_passes=9,
        )
        del data["metrics"]["dropped_iterations"]
        record = self.make_runner(data).stage_record("smoke", 2, 5, "S", 4, 8)
        self.assertFalse(record["complete"])
        self.assertEqual(
            record["dropped_iterations_metric_state"], "absent_not_accepted"
        )
        self.assertFalse(record["target_met"])
        self.assertIn("outside [10, 11] tolerance", "; ".join(record["incomplete_reasons"]))

    def test_absent_dropped_metric_rejected_when_other_metric_missing(self):
        data = metrics(
            http_reqs=11, iterations=11, started=11,
            business_passes=11, response_passes=11,
        )
        del data["metrics"]["dropped_iterations"]
        del data["metrics"]["http_req_duration"]
        record = self.make_runner(data).stage_record("smoke", 2, 5, "S", 4, 8)
        self.assertFalse(record["complete"])
        self.assertEqual(
            record["dropped_iterations_metric_state"], "absent_not_accepted"
        )
        self.assertIn("dropped_iterations.count", record["missing_metrics"])
        self.assertIn("http_req_duration.p(95)", record["missing_metrics"])

    def test_present_positive_dropped_is_rejected(self):
        data = metrics(
            http_reqs=10, iterations=10, started=10, dropped=1,
            business_passes=10, response_passes=10,
        )
        record = self.make_runner(data).stage_record("smoke", 2, 5, "S", 4, 8)
        self.assertFalse(record["complete"])
        self.assertEqual(
            record["dropped_iterations_metric_state"], "reported_positive"
        )
        self.assertEqual(record["dropped_iterations"], 1)
        self.assertIn("dropped_iterations 1", "; ".join(record["incomplete_reasons"]))

    def test_present_malformed_dropped_is_rejected(self):
        data = metrics(
            http_reqs=11, iterations=11, started=11,
            business_passes=11, response_passes=11,
        )
        data["metrics"]["dropped_iterations"] = {"values": {"count": "bad"}}
        record = self.make_runner(data).stage_record("smoke", 2, 5, "S", 4, 8)
        self.assertFalse(record["complete"])
        self.assertEqual(
            record["dropped_iterations_metric_state"], "present_malformed"
        )
        self.assertIn("dropped_iterations.malformed", record["missing_metrics"])
        self.assertIn(
            "dropped_iterations metric present but malformed",
            "; ".join(record["incomplete_reasons"]),
        )

    def test_present_null_dropped_is_rejected(self):
        data = metrics(
            http_reqs=11, iterations=11, started=11,
            business_passes=11, response_passes=11,
        )
        data["metrics"]["dropped_iterations"] = None
        record = self.make_runner(data).stage_record("smoke", 2, 5, "S", 4, 8)
        self.assertFalse(record["complete"])
        self.assertEqual(
            record["dropped_iterations_metric_state"], "present_malformed"
        )
        self.assertIn("dropped_iterations.malformed", record["missing_metrics"])

    def test_reported_zero_dropped_is_accepted(self):
        data = metrics(
            http_reqs=11, iterations=11, started=11,
            business_passes=11, response_passes=11,
        )
        record = self.make_runner(data).stage_record("smoke", 2, 5, "S", 4, 8)
        self.assertTrue(record["complete"])
        self.assertEqual(record["dropped_iterations_metric_state"], "reported_zero")
        self.assertEqual(record["dropped_iterations_source"], "summary_reported_zero")

    def test_absent_dropped_metric_rejected_when_load_target_short(self):
        data = metrics(
            http_reqs=23800, iterations=23800, started=23800,
            business_passes=23800, response_passes=23800,
        )
        del data["metrics"]["dropped_iterations"]
        record = self.make_runner(data).stage_record(
            "load200", 200, 120, "P", 128, 128
        )
        self.assertFalse(record["complete"])
        self.assertEqual(
            record["dropped_iterations_metric_state"], "absent_not_accepted"
        )
        self.assertIn(
            "below target 24000 (tolerance 120)",
            "; ".join(record["incomplete_reasons"]),
        )

    def test_absent_dropped_metric_rejected_even_within_shortfall_tolerance(self):
        # 摘要缺 dropped_iterations 时无法区分“丢弃”与“其他缺失”，
        # 起发缺口即使落在 0.5% 容差内也不能当作零丢弃接受。
        data = metrics(
            http_reqs=23999, iterations=23999, started=23999,
            business_passes=23999, response_passes=23999,
        )
        del data["metrics"]["dropped_iterations"]
        record = self.make_runner(data).stage_record(
            "load200", 200, 120, "P", 128, 128
        )
        self.assertFalse(record["complete"])
        self.assertFalse(record["target_met"])
        self.assertFalse(record["drop_accounting_ok"])
        self.assertFalse(record["dropped_within_tolerance"])
        self.assertEqual(
            record["dropped_iterations_metric_state"], "absent_not_accepted"
        )
        self.assertEqual(record["sequence_set"], "not_exact_due_to_missing_metrics")
        self.assertIn(
            "dropped_iterations metric absent and not accepted",
            "; ".join(record["incomplete_reasons"]),
        )

    def test_missing_started_counter_is_incomplete(self):
        data = metrics()
        del data["metrics"]["payment_iteration_started"]
        runner = self.make_runner(data)
        record = runner.stage_record("load200", 200, 120, "P", 128, 128)
        self.assertFalse(record["complete"])
        self.assertFalse(record["fatal"])
        self.assertIn("payment_iteration_started.count", record["missing_metrics"])
        self.assertFalse(record["target_met"])

    def test_one_over_target_is_recorded_not_silent(self):
        runner = self.make_runner(metrics(
            http_reqs=24001, iterations=24001, started=24001,
            business_passes=24001, response_passes=24001,
        ))
        record = runner.stage_record("load200", 200, 120, "P", 128, 128)
        self.assertTrue(record["complete"])
        self.assertTrue(record["target_met"])
        self.assertFalse(record["target_exact"])
        self.assertEqual(record["target_overshoot"], 1)
        self.assertIsNotNone(record["target_overshoot_note"])
        self.assertEqual(record["sequence_set"], "exact_with_target_overshoot")
        self.assertFalse(record["sequence_set_exact"])

    def test_smoke_10_or_11_tolerance(self):
        for count in (10, 11):
            runner = self.make_runner(metrics(
                http_reqs=count, iterations=count, started=count,
                business_passes=count, response_passes=count,
            ))
            record = runner.stage_record("smoke", 2, 5, "S", 4, 8)
            self.assertTrue(record["complete"], count)
            self.assertTrue(record["target_met"], count)
        runner = self.make_runner(metrics(
            http_reqs=9, iterations=9, started=9,
            business_passes=9, response_passes=9,
        ))
        record = runner.stage_record("smoke", 2, 5, "S", 4, 8)
        self.assertFalse(record["complete"])
        self.assertFalse(record["target_met"])
        self.assertIn("outside [10, 11] tolerance", "; ".join(record["incomplete_reasons"]))

    def test_sql_failure_is_incomplete_not_fatal(self):
        runner = self.make_runner(metrics(), sql_ok=False)
        record = runner.stage_record("load200", 200, 120, "P", 128, 128)
        self.assertFalse(record["complete"])
        self.assertFalse(record["fatal"])
        self.assertEqual(record["sequence_set"], "not_exact_due_to_sql_reconciliation")
        self.assertIn("SQL reconciliation gate failed", record["incomplete_reasons"])

    def test_missing_k6_summary_is_incomplete_not_fatal(self):
        runner = self.make_runner(
            None, summary_error="k6 did not write summary for load200"
        )
        record = runner.stage_record("load200", 200, 120, "P", 128, 128)
        self.assertFalse(record["complete"])
        self.assertFalse(record["fatal"])
        self.assertIn("k6 did not write summary", record["incomplete_reasons"][0])
        self.assertEqual(record["missing_metrics"], ["k6_summary"])

    def test_missing_k6_cpu_is_unknown_not_fatal(self):
        runner = self.make_runner(metrics(), cpu_available=False)
        record = runner.stage_record("load200", 200, 120, "P", 128, 128)
        self.assertTrue(record["complete"])
        self.assertFalse(record["fatal"])
        self.assertFalse(record["k6_cpu"]["available"])
        self.assertEqual(record["k6_cpu"]["sampling_status"], "unknown")

    def test_no_response_is_incomplete_not_fatal(self):
        runner = self.make_runner(metrics(response_passes=0))
        record = runner.stage_record("load200", 200, 120, "P", 128, 128)
        self.assertFalse(record["complete"])
        self.assertFalse(record["fatal"])
        self.assertIn("no HTTP responses received", record["incomplete_reasons"])

    def test_rampup_uses_integral_target_and_tolerance(self):
        runner = self.make_runner(metrics(
            http_reqs=2500, iterations=2500, started=2500,
            business_passes=2500, response_passes=2500,
        ))
        record = runner.stage_record(
            "rampup", 200, 20, "P", 128, 128,
            executor="ramping-arrival-rate", start_rate=50,
        )
        self.assertTrue(record["complete"])
        self.assertEqual(record["executor"], "ramping-arrival-rate")
        self.assertEqual(record["start_rate"], 50)
        self.assertEqual(record["target_iterations"], 2500)
        self.assertEqual(record["target_tolerance"], 50)
        self.assertEqual(record["target_check"], "ramp_tolerance")
        self.assertAlmostEqual(record["expected_iterations"], 2500.0, places=6)
        self.assertTrue(record["target_met"])

    def test_rampdown_counts_without_drops_and_errors_fail_round(self):
        clean = self.make_runner(metrics(
            http_reqs=3000, iterations=3000, started=3000,
            business_passes=3000, response_passes=3000,
        ))
        record = clean.stage_record(
            "rampdown", 0, 30, "P", 128, 128,
            executor="ramping-arrival-rate", start_rate=200,
        )
        self.assertTrue(record["complete"])
        self.assertEqual(record["target_iterations"], 3000)
        self.assertEqual(record["target_tolerance"], 60)

        failing = self.make_runner(metrics(
            http_reqs=2999, iterations=3000, started=3000, dropped=0,
            business_passes=2999, response_passes=2999, timeouts=1,
        ))
        record = failing.stage_record(
            "rampdown", 0, 30, "P", 128, 128,
            executor="ramping-arrival-rate", start_rate=200,
        )
        self.assertFalse(record["complete"])
        self.assertIn("timeouts 1", "; ".join(record["incomplete_reasons"]))

    def test_ramp_outside_tolerance_is_incomplete(self):
        runner = self.make_runner(metrics(
            http_reqs=2400, iterations=2400, started=2400,
            business_passes=2400, response_passes=2400,
        ))
        record = runner.stage_record(
            "rampup", 200, 20, "P", 128, 128,
            executor="ramping-arrival-rate", start_rate=50,
        )
        self.assertFalse(record["complete"])
        self.assertFalse(record["target_met"])
        self.assertIn(
            "outside ±50 of expected 2500",
            "; ".join(record["incomplete_reasons"]),
        )

    def test_stage_markers_cover_both_ramps(self):
        runner = Runner.__new__(Runner)
        runner.target_rate = 200
        runner.profile = "200"
        runner.stage_records = []
        record = {"stages": []}
        runner.ensure_stage_markers(record, ["interrupted"])
        names = [stage["stage"] for stage in record["stages"]]
        self.assertEqual(
            names, ["smoke", "warmup", "rampup", "load200", "rampdown"]
        )
        by_name = {stage["stage"]: stage for stage in record["stages"]}
        self.assertEqual(by_name["rampup"]["executor"], "ramping-arrival-rate")
        self.assertEqual(by_name["rampup"]["start_rate"], 50)
        self.assertEqual(by_name["rampup"]["duration_s"],
                         run_payment_create.RAMPUP_DURATION_S)
        self.assertEqual(by_name["load200"]["duration_s"],
                         run_payment_create.LOAD_DURATION_S)
        self.assertEqual(by_name["rampdown"]["start_rate"], 200)
        self.assertEqual(by_name["rampdown"]["target_rps"], 0)
        self.assertEqual(by_name["rampdown"]["duration_s"],
                         run_payment_create.RAMPDOWN_DURATION_S)

    def test_protocol_constants_and_300s_target(self):
        self.assertEqual(run_payment_create.LOAD_DURATION_S, 300)
        self.assertEqual(run_payment_create.RAMPUP_DURATION_S, 20)
        self.assertEqual(run_payment_create.RAMPDOWN_DURATION_S, 30)
        self.assertEqual(run_payment_create.RAMPUP_START_RATE, 50)
        self.assertEqual(run_payment_create.TARGET_RATE, 200)

        runner = self.make_runner(metrics(
            http_reqs=60000, iterations=60000, started=60000,
            business_passes=60000, response_passes=60000,
        ))
        record = runner.stage_record("load200", 200, 300, "P", 128, 128)
        self.assertTrue(record["complete"])
        self.assertEqual(record["target_iterations"], 60000)
        self.assertAlmostEqual(record["actual_http_rate"], 200.0, places=6)


    def test_load200_absent_dropped_metric_accepted_when_not_short(self):
        # 实测 load200 也有零丢弃指标被 k6 省略的轮次；起发未少发时应接受。
        data = metrics(
            http_reqs=60001, iterations=60001, started=60001,
            business_passes=60001, response_passes=60001,
        )
        del data["metrics"]["dropped_iterations"]
        record = self.make_runner(data).stage_record(
            "load200", 200, 300, "P", 128, 128
        )
        self.assertTrue(record["complete"], record["incomplete_reasons"])
        self.assertTrue(record["target_met"])
        self.assertEqual(record["dropped_iterations_metric_state"],
                         "absent_accepted_not_reported")
        self.assertEqual(record["dropped_tolerance"], 300)
        self.assertTrue(record["dropped_within_tolerance"])

    def test_load200_drop_upper_bound_is_floor_without_minimum(self):
        # 200 RPS × 0.05 秒 = 10 个计划迭代；floor(10 / 200) = 0，
        # 不能因为“至少 10 次”的旧保底而放过 1 次丢弃。
        runner = self.make_runner(metrics(
            http_reqs=10, iterations=10, started=10, dropped=1,
            business_passes=10, response_passes=10,
        ))
        record = runner.stage_record("load200", 200, 0.05, "P", 128, 128)
        self.assertEqual(record["target_iterations"], 10)
        self.assertEqual(record["dropped_tolerance"], 0)
        self.assertEqual(
            record["target_check"], "planned_or_plus_one_within_drop_tolerance"
        )
        self.assertFalse(record["complete"])
        self.assertFalse(record["dropped_within_tolerance"])
        self.assertIn(
            "dropped_iterations 1 exceeds tolerance 0",
            "; ".join(record["incomplete_reasons"]),
        )

    def test_load200_drop_exactly_at_upper_bound_is_complete(self):
        runner = self.make_runner(metrics(
            http_reqs=59700, iterations=59700, started=59700, dropped=300,
            business_passes=59700, response_passes=59700,
        ))
        record = runner.stage_record("load200", 200, 300, "P", 128, 128)
        self.assertTrue(record["complete"], record["incomplete_reasons"])
        self.assertEqual(record["target_iterations"], 60000)
        self.assertEqual(record["dropped_tolerance"], 300)
        self.assertTrue(record["target_met"])
        self.assertTrue(record["drop_accounting_ok"])
        self.assertTrue(record["dropped_within_tolerance"])
        self.assertEqual(record["sequence_set"], "exact_within_drop_tolerance")
        self.assertFalse(record["sequence_set_exact"])
        self.assertEqual(record["sql"]["expected_count"], 59700)
        self.assertEqual(record["sql"]["seq_limit"], 59700)
        self.assertEqual(record["sql"]["exact"], 1)

    def test_load200_drop_one_over_upper_bound_is_rejected(self):
        runner = self.make_runner(metrics(
            http_reqs=59699, iterations=59699, started=59699, dropped=301,
            business_passes=59699, response_passes=59699,
        ))
        record = runner.stage_record("load200", 200, 300, "P", 128, 128)
        self.assertFalse(record["complete"])
        self.assertFalse(record["fatal"])
        self.assertEqual(record["dropped_tolerance"], 300)
        self.assertFalse(record["target_met"])
        self.assertFalse(record["drop_accounting_ok"])
        self.assertFalse(record["dropped_within_tolerance"])
        self.assertIn(
            "dropped_iterations 301 exceeds tolerance 300",
            "; ".join(record["incomplete_reasons"]),
        )
        self.assertEqual(record["sequence_set"], "not_exact_due_to_dropped_iterations")

    def test_load200_zero_drops_with_unexplained_small_shortfall_is_rejected(self):
        # 显式零不能解释 24,000 → 23,999 的缺口，即使缺口落在旧 0.5% 容差内。
        runner = self.make_runner(metrics(
            http_reqs=23999, iterations=23999, started=23999, dropped=0,
            business_passes=23999, response_passes=23999,
        ))
        record = runner.stage_record("load200", 200, 120, "P", 128, 128)
        self.assertFalse(record["complete"])
        self.assertFalse(record["target_met"])
        self.assertFalse(record["drop_accounting_ok"])
        self.assertFalse(record["dropped_within_tolerance"])
        self.assertEqual(record["sequence_set"], "not_exact_due_to_target_shortfall")
        reasons = "; ".join(record["incomplete_reasons"])
        self.assertIn("below target 24000 (tolerance 120)", reasons)
        self.assertIn(
            "started + dropped_iterations = 23999 is not planned 24000 or 24001",
            reasons,
        )
        self.assertEqual(record["sql"]["expected_count"], 23999)
        self.assertEqual(record["sql"]["exact"], 1)

    def test_load200_positive_drops_that_do_not_reconcile_are_rejected(self):
        # 23,998 起发 + 1 次丢弃 = 23,999，仍然无法解释到计划数或计划+1。
        runner = self.make_runner(metrics(
            http_reqs=23998, iterations=23998, started=23998, dropped=1,
            business_passes=23998, response_passes=23998,
        ))
        record = runner.stage_record("load200", 200, 120, "P", 128, 128)
        self.assertFalse(record["complete"])
        self.assertFalse(record["target_met"])
        self.assertFalse(record["drop_accounting_ok"])
        self.assertFalse(record["dropped_within_tolerance"])
        self.assertEqual(record["sequence_set"], "not_exact_due_to_dropped_iterations")
        self.assertIn(
            "started + dropped_iterations = 23999 is not planned 24000 or 24001",
            "; ".join(record["incomplete_reasons"]),
        )
        self.assertEqual(record["sql"]["expected_count"], 23998)
        self.assertEqual(record["sql"]["exact"], 1)

    def test_load200_drop_at_planned_plus_one_is_not_sequence_exact(self):
        # 起发 24,000 + 丢弃 1 = 24,001 按计划+1 接受，但实际发生丢弃，
        # 不能把 sequence_set_exact 或 target_exact 标成精确。
        runner = self.make_runner(metrics(
            http_reqs=24000, iterations=24000, started=24000, dropped=1,
            business_passes=24000, response_passes=24000,
        ))
        record = runner.stage_record("load200", 200, 120, "P", 128, 128)
        self.assertTrue(record["complete"], record["incomplete_reasons"])
        self.assertTrue(record["target_met"])
        self.assertTrue(record["drop_accounting_ok"])
        self.assertTrue(record["dropped_within_tolerance"])
        self.assertEqual(record["target_overshoot"], 0)
        self.assertFalse(record["target_exact"])
        self.assertEqual(record["sequence_set"], "exact_within_drop_tolerance")
        self.assertFalse(record["sequence_set_exact"])

    def test_rampup_absent_dropped_metric_accepts_measured_2499(self):
        # 2026-11-27 实测升载 2,499/2,500；k6 省略零丢弃指标时仍应按
        # ramp 的 ±2% 目标容差接受。
        data = metrics(
            http_reqs=2499, iterations=2499, started=2499,
            business_passes=2499, response_passes=2499,
        )
        del data["metrics"]["dropped_iterations"]
        record = self.make_runner(data).stage_record(
            "rampup", 200, 20, "P", 128, 128,
            executor="ramping-arrival-rate", start_rate=50,
        )
        self.assertTrue(record["complete"], record["incomplete_reasons"])
        self.assertTrue(record["target_met"])
        self.assertEqual(record["dropped_iterations_metric_state"],
                         "absent_accepted_not_reported")
        self.assertEqual(record["dropped_tolerance"], 0)
        self.assertTrue(record["dropped_within_tolerance"])
        self.assertEqual(
            record["sequence_set"],
            "exact_with_target_shortfall_within_tolerance",
        )
        self.assertFalse(record["sequence_set_exact"])
        self.assertEqual(record["sql"]["exact"], 1)

    def test_rampdown_absent_dropped_metric_accepts_measured_2999(self):
        # 2026-11-27 实测降载 2,999/3,000；省略零丢弃指标不等于已报告丢弃。
        data = metrics(
            http_reqs=2999, iterations=2999, started=2999,
            business_passes=2999, response_passes=2999,
        )
        del data["metrics"]["dropped_iterations"]
        record = self.make_runner(data).stage_record(
            "rampdown", 0, 30, "P", 128, 128,
            executor="ramping-arrival-rate", start_rate=200,
        )
        self.assertTrue(record["complete"], record["incomplete_reasons"])
        self.assertTrue(record["target_met"])
        self.assertEqual(record["dropped_iterations_metric_state"],
                         "absent_accepted_not_reported")
        self.assertEqual(record["dropped_tolerance"], 0)
        self.assertTrue(record["dropped_within_tolerance"])
        self.assertEqual(
            record["sequence_set"],
            "exact_with_target_shortfall_within_tolerance",
        )
        self.assertFalse(record["sequence_set_exact"])
        self.assertEqual(record["sql"]["exact"], 1)

    def test_fractional_summary_counts_are_rejected(self):
        for metric in (
            "http_reqs",
            "iterations",
            "payment_iteration_started",
            "payment_timeout",
        ):
            with self.subTest(metric=metric):
                data = metrics()
                data["metrics"][metric]["values"]["count"] += 0.5
                record = self.make_runner(data).stage_record(
                    "load200", 200, 120, "P", 128, 128
                )
                self.assertFalse(record["complete"])
                self.assertFalse(record["key_metrics_ok"])
                self.assertIn(f"{metric}.count", record["missing_metrics"])

    def test_fractional_passes_are_rejected(self):
        data = metrics()
        data["metrics"]["payment_business_ok"]["values"]["passes"] += 0.5
        record = self.make_runner(data).stage_record(
            "load200", 200, 120, "P", 128, 128
        )
        self.assertFalse(record["complete"])
        self.assertFalse(record["key_metrics_ok"])
        self.assertIn("payment_business_ok.passes", record["missing_metrics"])

    def test_optional_counter_absent_is_zero_but_malformed_is_rejected(self):
        absent = metrics()
        for metric_name in (
            "payment_business_fail",
            "payment_issues",
            "payment_timeout",
            "payment_transport_error",
            "payment_status_5xx",
            "payment_status_4xx",
            "payment_status_other",
        ):
            del absent["metrics"][metric_name]
        record = self.make_runner(absent).stage_record(
            "load200", 200, 120, "P", 128, 128
        )
        self.assertTrue(record["complete"], record["incomplete_reasons"])
        self.assertTrue(record["key_metrics_ok"])
        self.assertEqual(record["timeout"], 0)

        malformed = metrics()
        malformed["metrics"]["payment_timeout"] = {"values": {}}
        record = self.make_runner(malformed).stage_record(
            "load200", 200, 120, "P", 128, 128
        )
        self.assertFalse(record["complete"])
        self.assertFalse(record["key_metrics_ok"])
        self.assertIn("payment_timeout.count", record["missing_metrics"])

    def test_fractional_dropped_count_is_rejected(self):
        data = metrics()
        data["metrics"]["dropped_iterations"]["values"]["count"] = 1.5
        record = self.make_runner(data).stage_record(
            "load200", 200, 120, "P", 128, 128
        )
        self.assertFalse(record["complete"])
        self.assertEqual(
            record["dropped_iterations_metric_state"], "present_malformed"
        )
        self.assertIn("dropped_iterations.malformed", record["missing_metrics"])
        self.assertFalse(record["dropped_within_tolerance"])

    def test_integral_float_summary_count_is_accepted(self):
        data = metrics()
        data["metrics"]["http_reqs"]["values"]["count"] = 24000.0
        record = self.make_runner(data).stage_record(
            "load200", 200, 120, "P", 128, 128
        )
        self.assertTrue(record["complete"], record["incomplete_reasons"])
        self.assertEqual(record["http_reqs"], 24000)


class InterruptRecordTest(unittest.TestCase):
    def test_system_exit_finalizes_and_saves_round(self):
        with tempfile.TemporaryDirectory() as tmp:
            runner = Runner.__new__(Runner)
            runner.base_run_id = "abc123"
            runner.profile = "200"
            runner.target_rate = 200
            runner.round_index = 1
            runner.round_records = []
            runner.stage_records = []
            runner.volumes = []
            runner.cleanup_warnings = []
            runner.cpu_plan = {}
            runner.pool_config = None
            runner.volume = None
            runner.cleanup_warning = None
            runner.compose_started = False
            runner.compose_project = None
            runner.compose_network = None
            runner.app_port = 0
            runner.pg_port = 0
            runner.app_sha256 = None
            runner.app_log = Path(tmp) / "app.log"
            runner.env_dir = Path(tmp) / "env"
            runner.run_dir = Path(tmp) / "run"
            runner.begin_round = lambda index: {
                "round": index,
                "round_id": "abc123r1",
                "started_at_utc": "2026-11-25T00:00:00+00:00",
                "status": "running",
                "stages": [],
                "fatal": False,
                "fatal_reasons": [],
            }

            def interrupt():
                raise SystemExit(143)

            runner.start_compose = interrupt
            runner.stop_app = lambda: {"ok": True, "exit": 0}
            runner.stop_compose = lambda: {"ok": True, "exit": 0}
            runner.cap_log = lambda path: False
            runner.tree_bytes = lambda path: 0

            with self.assertRaises(SystemExit):
                runner.run_round(1)

            record = runner.round_records[0]
            self.assertTrue(record["interrupted"])
            self.assertEqual(record["status"], "aborted")
            self.assertIn("finished_at_utc", record)
            self.assertFalse(record["complete"])


if __name__ == "__main__":
    unittest.main()
