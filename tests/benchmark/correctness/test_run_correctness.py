"""编排器的无 Docker 聚焦测试。"""

from __future__ import annotations

import argparse
import json
import os
import shutil
import signal
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from unittest import mock

import run_correctness


def runner_for(tmp: str, scenario: str = "distinct_orders") -> run_correctness.Runner:
    args = argparse.Namespace(
        scenario=scenario,
        migrate_image="local/migrate:test",
        artifacts_dir=tmp,
        docker=None,
        k6=None,
        go=None,
        psql=None,
    )
    return run_correctness.Runner(args)


class PlanTest(unittest.TestCase):
    def setUp(self) -> None:
        base = Path("/tmp/opencode") if Path("/tmp/opencode").is_dir() else Path(tempfile.gettempdir())
        self.tmp = tempfile.mkdtemp(prefix="phc-runner-test-", dir=str(base))
        self.runner = runner_for(self.tmp)
        self.runner.run_id = "a1b2c3d4e5f6"
        self.runner.db_name = "phc_a1b2c3d4e5f6"
        self.runner.db_user = "phc_a1b2c3d4e5f6"
        self.runner.client_id = "correctness-a1b2c3d4e5f6"

    def tearDown(self) -> None:
        import shutil
        shutil.rmtree(self.tmp, ignore_errors=True)

    def test_two_fixed_stages_and_distinct_orders(self) -> None:
        plan = self.runner.scenario_spec.build_plan(
            run_id=self.runner.run_id,
            database=self.runner.db_name,
            user=self.runner.db_user,
            client_id=self.runner.client_id,
        )
        self.assertEqual([stage["name"] for stage in plan["stages"]], ["r50", "r200"])
        self.assertEqual([stage["rate"] for stage in plan["stages"]], [50, 200])
        self.assertEqual([stage["planned"] for stage in plan["stages"]], [1500, 6000])
        self.assertEqual(len(plan["orders"]), 7500)
        self.assertEqual(len({order["order_no"] for order in plan["orders"]}), 7500)
        self.assertEqual(plan["stages"][0]["prefix"], "c50a1b2c3d4e5f6")
        self.assertEqual(plan["stages"][1]["prefix"], "c200a1b2c3d4e5f6")
        amounts = {order["amount"] for order in plan["orders"]}
        self.assertGreater(len(amounts), 1)
        for order in plan["orders"]:
            self.assertEqual(order["amount"], plan["amounts"][order["seq"] % len(plan["amounts"])])

    def test_same_order_concurrency_plan_shape(self) -> None:
        runner = runner_for(self.tmp, "same_order_concurrency")
        runner.run_id = "a1b2c3d4e5f6"
        runner.db_name = "phc_a1b2c3d4e5f6"
        runner.db_user = "phc_a1b2c3d4e5f6"
        runner.client_id = "correctness-a1b2c3d4e5f6"
        plan = runner.scenario_spec.build_plan(
            run_id=runner.run_id,
            database=runner.db_name,
            user=runner.db_user,
            client_id=runner.client_id,
        )
        self.assertEqual([stage["name"] for stage in plan["stages"]],
                         ["pair_warmup", "mixed"])
        self.assertEqual([stage["planned"] for stage in plan["stages"]], [20, 6150])
        self.assertEqual(len(plan["orders"]), 6170)
        self.assertEqual(plan["total_requests"], 6340)
        self.assertEqual(
            {group["name"]: (group["planned_orders"], group["requests_per_order"])
             for group in plan["groups"]},
            {"warmup": (20, 2), "background": (6000, 1), "probe": (150, 2)},
        )
        self.assertEqual(len({order["order_no"] for order in plan["orders"]}), 6170)

    def test_same_order_amount_conflict_plan_shape(self) -> None:
        runner = runner_for(self.tmp, "same_order_amount_conflict")
        runner.run_id = "a1b2c3d4e5f6"
        runner.db_name = "phc_a1b2c3d4e5f6"
        runner.db_user = "phc_a1b2c3d4e5f6"
        runner.client_id = "correctness-a1b2c3d4e5f6"
        plan = runner.scenario_spec.build_plan(
            run_id=runner.run_id,
            database=runner.db_name,
            user=runner.db_user,
            client_id=runner.client_id,
        )
        self.assertEqual(plan["scenario"], "same_order_amount_conflict")
        self.assertEqual(plan["pair_mode"], "amount_conflict")
        self.assertEqual(plan["conflict_slot_amounts"], [100, 200])
        self.assertEqual([stage["name"] for stage in plan["stages"]],
                         ["pair_warmup", "mixed"])
        self.assertEqual([stage["planned"] for stage in plan["stages"]], [20, 6150])
        self.assertEqual(len(plan["orders"]), 6170)
        self.assertEqual(plan["total_requests"], 6340)
        pairs = [order for order in plan["orders"] if order["requests"] == 2]
        self.assertEqual(len(pairs), 170)
        for order in pairs:
            self.assertIsNone(order["amount"])
            self.assertIn(order["slot_amounts"], ([100, 200], [200, 100]))
        for order in plan["orders"]:
            if order["requests"] == 2 and order["seq"] % 2 == 0:
                self.assertEqual(order["slot_amounts"], [100, 200])
            elif order["requests"] == 2:
                self.assertEqual(order["slot_amounts"], [200, 100])

    def test_artifacts_root_inside_repository_is_rejected(self) -> None:
        with self.assertRaises(run_correctness.PreconditionError):
            run_correctness.validate_artifacts_root(run_correctness.REPO / "artifacts")

    def test_compose_port_requires_loopback(self) -> None:
        self.assertEqual(self.runner.parse_compose_port("127.0.0.1:49153\n"), 49153)
        with self.assertRaises(run_correctness.PreconditionError):
            self.runner.parse_compose_port("0.0.0.0:49153\n")
        with self.assertRaises(run_correctness.PreconditionError):
            self.runner.parse_compose_port("")

    def test_sanitized_env_drops_ambient_secrets(self) -> None:
        with mock.patch.dict(os.environ, {
            "PERF_API_KEY": "ambient-secret",
            "PGPASSWORD": "ambient-pg",
            "DOCKER_HOST": "tcp://example:2375",
        }, clear=False):
            env = run_correctness.sanitized_env()
            self.assertNotIn("PERF_API_KEY", env)
            self.assertNotIn("PGPASSWORD", env)
            docker = run_correctness.docker_env()
            self.assertEqual(docker["DOCKER_HOST"], run_correctness.DOCKER_HOST)

    def test_parse_console_records_uses_logfmt_msg(self) -> None:
        path = Path(self.tmp) / "console.log"
        path.write_text(
            'time="2026-01-01T00:00:00Z" level=info '
            'msg="CORRECTNESS_RECORD {\\"seq\\":7,\\"order_no\\":\\"x7\\"}" source=console\n'
            'time="2026-01-01T00:00:00Z" level=info msg="other" source=console\n'
            'time="2026-01-01T00:00:00Z" level=info '
            'msg="CORRECTNESS_RECORD {not-json" source=console\n',
            encoding="utf-8",
        )
        records, errors = run_correctness.parse_console_records(path)
        self.assertIsNotNone(records)
        self.assertEqual(len(records), 1)
        self.assertEqual(records[0]["seq"], 7)
        self.assertEqual(records[0]["order_no"], "x7")
        self.assertEqual(errors, 1)

    def test_parse_console_records_missing_file(self) -> None:
        records, errors = run_correctness.parse_console_records(Path(self.tmp) / "absent.log")
        self.assertIsNone(records)
        self.assertEqual(errors, 0)

    def test_go_version_helpers(self) -> None:
        self.assertEqual(run_correctness._version_tuple("1.27.4"), (1, 27, 4))
        self.assertEqual(run_correctness._go_output_version(
            "go version go1.27.4 linux/amd64"
        ), (1, 27, 4))
        self.assertIsNone(run_correctness._version_tuple("not-a-version"))

    def test_run_iterates_declared_stages_and_stops_on_failure(self) -> None:
        self.runner.plan = {
            "stages": [{"name": "s1"}, {"name": "s2"}, {"name": "s3"}],
        }
        self.runner.run_dir = Path(self.tmp)
        stage_calls = []
        audit_calls = []

        def fake_run_stage(stage):
            stage_calls.append(stage["name"])
            return {"stage": stage["name"], "summary": {}, "records": [], "k6_exit": 0}

        def fake_audit(label, evidence, expected, path):
            audit_calls.append((label, list(expected)))
            if label == "all":
                return {"status": "fail"}
            return {"status": "pass" if label != "s2" else "fail"}

        with mock.patch.object(self.runner, "run_stage", side_effect=fake_run_stage), \
                mock.patch.object(self.runner, "fetch_db_snapshot", return_value={}), \
                mock.patch.object(self.runner, "run_audit", side_effect=fake_audit):
            exit_code = self.runner.run()
        self.assertEqual(exit_code, 3)
        self.assertEqual(stage_calls, ["s1", "s2"])
        self.assertEqual(audit_calls[-1], ("all", ["s1", "s2", "s3"]))
        self.assertEqual(self.runner.status, "fail")

    def test_image_reference_option_injection_is_rejected(self) -> None:
        self.assertEqual(
            run_correctness.validate_image_ref("payment-hub-migrate:load-local"),
            "payment-hub-migrate:load-local",
        )
        for bad in ("", "--privileged", "-it", "image with space", "image\nnewline"):
            with self.subTest(bad=bad):
                with self.assertRaises(run_correctness.PreconditionError):
                    run_correctness.validate_image_ref(bad)

    def test_migration_uses_verified_image_id(self) -> None:
        image_id = "sha256:" + "a" * 64
        self.runner.docker = "/usr/bin/docker"
        self.runner.project = "phc-test"
        self.runner.run_dir = Path(self.tmp)
        self.runner.migrate_image_id = image_id
        self.runner.migrate_image = "mutable:tag"
        self.runner.container_dsn = "postgres://user:pass@postgres:5432/db?sslmode=disable"
        captured = []

        def fake_run_to_file(cmd, path, env, timeout, error_cls, message, cwd=None):
            captured.append(list(cmd))
            return subprocess.CompletedProcess(cmd, 0)

        with mock.patch.object(self.runner, "run_to_file", side_effect=fake_run_to_file), \
                mock.patch.object(self.runner, "assert_fresh_database"):
            self.runner.migrate_database()
        self.assertEqual(len(captured), 1)
        command = captured[0]
        self.assertIn(image_id, command)
        self.assertNotIn("mutable:tag", command)
        self.assertNotIn(self.runner.args.migrate_image, command)
        self.assertIn("--", command)
        self.assertLess(command.index("--"), command.index(image_id))

    def test_same_order_k6_record_does_not_echo_arbitrary_text(self) -> None:
        k6_path = shutil.which("k6")
        if not k6_path:
            self.skipTest("未找到 k6")
        marker = "UNTRUSTED-SAME-ORDER-CANARY"
        state = {"count": 0}

        class Handler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def do_POST(self):
                length = int(self.headers.get("Content-Length", "0"))
                self.rfile.read(length)
                state["count"] += 1
                body = json.dumps({
                    "request_id": marker,
                    "payment": {
                        "business_order_no": marker,
                        "payment_id": marker,
                        "amount": 100,
                        "currency": marker,
                        "result": marker,
                        "confirmed_at": marker,
                    },
                    "issues": [{"code": marker, "message": marker}],
                    "error": {"code": marker, "message": marker},
                }).encode()
                self.send_response(500)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def log_message(self, *args):
                pass

        server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        port = server.server_address[1]
        console_path = Path(self.tmp) / "same-order-console.log"
        summary_path = Path(self.tmp) / "same-order-summary.json"
        env = run_correctness.sanitized_env(
            run_correctness.same_order_spec.inspect_environment()
        )
        env.update({
            "STAGE": "pair_warmup",
            "STAGE_KIND": "warmup",
            "DURATION": "1s",
            "PAIR_GROUP": "warmup",
            "PAIR_PREFIX": "w000000000000",
            "PAIR_PLANNED": "1",
            "PAIR_RATE": "1",
            "PAIR_PRE_VUS": "1",
            "PAIR_MAX_VUS": "2",
            "BACKGROUND_PREFIX": "b000000000000",
            "BACKGROUND_PLANNED": "0",
            "BACKGROUND_RATE": "0",
            "BACKGROUND_PRE_VUS": "0",
            "BACKGROUND_MAX_VUS": "0",
            "BASE_URL": f"http://127.0.0.1:{port}",
            "PERF_API_KEY": "test-key",
            "SUMMARY_PATH": str(summary_path),
            "HOME": str(Path(self.tmp) / "same-order-home"),
            "TMPDIR": str(Path(self.tmp) / "same-order-tmp"),
        })
        Path(env["HOME"]).mkdir()
        Path(env["TMPDIR"]).mkdir()
        try:
            proc = subprocess.run(
                [
                    k6_path, "run", "--no-color", "--quiet",
                    "--console-output", str(console_path),
                    str(run_correctness.CORRECTNESS_DIR / "scenarios" /
                        "same_order_concurrency" / "scenario.js"),
                ],
                env=env, cwd=str(run_correctness.REPO),
                stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
                timeout=30, check=False,
            )
        finally:
            server.shutdown()
            server.server_close()
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertGreaterEqual(state["count"], 2)
        records, errors = run_correctness.parse_console_records(console_path)
        self.assertEqual(errors, 0)
        self.assertEqual(len(records), 2)
        for record in records:
            self.assertEqual(record["role"], "warmup")
            self.assertEqual(record["business_error_code"], "OTHER")
            self.assertIsNone(record["payment_id"])
            self.assertIsNone(record["request_id"])
            self.assertEqual(record["currency"], "OTHER")
            self.assertEqual(record["result"], "OTHER")
        self.assertNotIn(marker, console_path.read_text(encoding="utf-8"))
        self.assertNotIn(marker, summary_path.read_text(encoding="utf-8"))

    def test_amount_conflict_k6_record_does_not_echo_arbitrary_text(self) -> None:
        k6_path = shutil.which("k6")
        if not k6_path:
            self.skipTest("未找到 k6")
        marker = "UNTRUSTED-AMOUNT-CONFLICT-CANARY"
        state = {"count": 0}
        lock = threading.Lock()

        class Handler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def do_POST(self):
                length = int(self.headers.get("Content-Length", "0"))
                self.rfile.read(length)
                with lock:
                    index = state["count"]
                    state["count"] += 1
                if index == 0:
                    body = json.dumps({
                        "request_id": marker,
                        "payment": {
                            "business_order_no": marker,
                            "payment_id": marker,
                            "amount": 100,
                            "currency": marker,
                            "result": marker,
                            "confirmed_at": marker,
                        },
                        "issues": [{"code": marker, "message": marker}],
                    }).encode()
                    status = 201
                    location = marker
                else:
                    body = json.dumps({
                        "request_id": marker,
                        "error": {"code": "PAYMENT_CONFLICT", "message": marker},
                    }).encode()
                    status = 409
                    location = ""
                self.send_response(status)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                if location:
                    self.send_header("Location", location)
                self.end_headers()
                self.wfile.write(body)

            def log_message(self, *args):
                pass

        server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        port = server.server_address[1]
        console_path = Path(self.tmp) / "conflict-console.log"
        summary_path = Path(self.tmp) / "conflict-summary.json"
        env = run_correctness.sanitized_env(
            run_correctness.same_order_conflict_spec.inspect_environment()
        )
        self.assertEqual(env["PAIR_MODE"], "amount_conflict")
        self.assertEqual(env["SLOT_AMOUNTS"], "100,200")
        env.update({
            "STAGE": "pair_warmup",
            "STAGE_KIND": "warmup",
            "DURATION": "1s",
            "PAIR_GROUP": "warmup",
            "PAIR_PREFIX": "w000000000000",
            "PAIR_PLANNED": "1",
            "PAIR_RATE": "1",
            "PAIR_PRE_VUS": "1",
            "PAIR_MAX_VUS": "2",
            "BACKGROUND_PREFIX": "b000000000000",
            "BACKGROUND_PLANNED": "0",
            "BACKGROUND_RATE": "0",
            "BACKGROUND_PRE_VUS": "0",
            "BACKGROUND_MAX_VUS": "0",
            "BASE_URL": f"http://127.0.0.1:{port}",
            "PERF_API_KEY": "test-key",
            "SUMMARY_PATH": str(summary_path),
            "HOME": str(Path(self.tmp) / "conflict-home"),
            "TMPDIR": str(Path(self.tmp) / "conflict-tmp"),
        })
        Path(env["HOME"]).mkdir()
        Path(env["TMPDIR"]).mkdir()
        try:
            proc = subprocess.run(
                [
                    k6_path, "run", "--no-color", "--quiet",
                    "--console-output", str(console_path),
                    str(run_correctness.same_order_conflict_spec.SCENARIO_JS),
                ],
                env=env, cwd=str(run_correctness.REPO),
                stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
                timeout=30, check=False,
            )
        finally:
            server.shutdown()
            server.server_close()
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(state["count"], 2)
        records, errors = run_correctness.parse_console_records(console_path)
        self.assertEqual(errors, 0)
        self.assertEqual(len(records), 2)
        self.assertEqual(sorted(record["status"] for record in records), [201, 409])
        conflict = next(record for record in records if record["status"] == 409)
        self.assertEqual(conflict["business_error_code"], "PAYMENT_CONFLICT")
        self.assertIsNone(conflict["payment_id"])
        self.assertIsNone(conflict["request_id"])
        self.assertTrue(conflict["error_present"])
        created = next(record for record in records if record["status"] == 201)
        self.assertEqual(created["business_order_no"], "OTHER")
        self.assertIsNone(created["payment_id"])
        self.assertEqual(created["currency"], "OTHER")
        self.assertEqual(created["result"], "OTHER")
        self.assertIsNone(created["confirmed_at"])
        self.assertNotIn(marker, console_path.read_text(encoding="utf-8"))
        self.assertNotIn(marker, summary_path.read_text(encoding="utf-8"))

    def test_verify_resources_absent_fails_closed_on_docker_list_error(self) -> None:
        self.runner.docker = "/usr/bin/docker"
        self.runner.project = "phc-test"
        failed = subprocess.CompletedProcess([], 1, "", "")
        succeeded_empty = subprocess.CompletedProcess([], 0, "", "")
        with mock.patch("run_correctness.subprocess.run", return_value=failed):
            self.assertFalse(self.runner.verify_resources_absent())
            with self.assertRaises(run_correctness.PreconditionError):
                self.runner.project_resources_exist("phc-test")
        with mock.patch("run_correctness.subprocess.run", return_value=succeeded_empty):
            self.assertTrue(self.runner.verify_resources_absent())
            self.assertFalse(self.runner.project_resources_exist("phc-test"))

    def test_entrypoint_subcommands(self) -> None:
        entry = run_correctness.REPO / "tests" / "benchmark" / "run-k6.sh"
        help_proc = subprocess.run(
            [str(entry), "--help"], cwd=str(run_correctness.REPO),
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, check=False,
        )
        self.assertEqual(help_proc.returncode, 0)
        self.assertIn("correctness", help_proc.stdout)
        self.assertIn("same_order_concurrency", help_proc.stdout)
        self.assertIn("same_order_amount_conflict", help_proc.stdout)
        unknown = subprocess.run(
            [str(entry), "smoke"], cwd=str(run_correctness.REPO),
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, check=False,
        )
        self.assertEqual(unknown.returncode, 2)
        self.assertIn("未知命令", unknown.stderr)
        correct_help = subprocess.run(
            [str(entry), "correctness", "--help"], cwd=str(run_correctness.REPO),
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, check=False,
        )
        self.assertEqual(correct_help.returncode, 0)
        unknown_scenario = subprocess.run(
            [str(entry), "correctness", "--migrate-image", "local/image:test",
             "--scenario", "unknown"],
            cwd=str(run_correctness.REPO),
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, check=False,
        )
        self.assertEqual(unknown_scenario.returncode, 2)

    def test_sigterm_runs_main_cleanup(self) -> None:
        start_marker = Path(self.tmp) / "started"
        done_marker = Path(self.tmp) / "cleaned"
        script = f'''
import sys, time
from pathlib import Path
sys.path.insert(0, {str(run_correctness.CORRECTNESS_DIR)!r})
import run_correctness

class FakeRunner:
    def __init__(self, args):
        self.cleanup_ok = True
        self.cleanup_notes = []
        self.secret_leak = False
        self.status = "running"
        self.failure = None
    def prepare(self):
        Path({str(start_marker)!r}).write_text("started")
        while True:
            time.sleep(0.1)
    def cleanup(self):
        Path({str(done_marker)!r}).write_text("cleaned")
        return True
    def redact_artifacts(self):
        pass
    def write_summary(self, code):
        pass
    def print_report(self, code):
        pass

run_correctness.Runner = FakeRunner
raise SystemExit(run_correctness.main(["--migrate-image", "local/image:test"]))
'''
        proc = subprocess.Popen(
            [sys.executable, "-B", "-c", script], cwd=str(run_correctness.REPO),
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
        )
        try:
            deadline = time.monotonic() + 10
            while time.monotonic() < deadline and not start_marker.is_file():
                time.sleep(0.05)
            self.assertTrue(start_marker.is_file(), "子进程未进入 prepare")
            proc.send_signal(signal.SIGTERM)
            _stdout, stderr = proc.communicate(timeout=15)
        finally:
            if proc.poll() is None:
                proc.kill()
                proc.wait(timeout=5)
        self.assertEqual(proc.returncode, 143, stderr)
        self.assertTrue(done_marker.is_file(), "SIGTERM 后未执行 cleanup")

    def test_k6_record_does_not_echo_arbitrary_business_error_text(self) -> None:
        k6_path = shutil.which("k6")
        if not k6_path:
            self.skipTest("未找到 k6")
        marker = "UNTRUSTED-CANARY-TEXT"
        state = {"count": 0}

        class Handler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def do_POST(self):
                length = int(self.headers.get("Content-Length", "0"))
                self.rfile.read(length)
                state["count"] += 1
                body = json.dumps({
                    "request_id": marker,
                    "payment": {
                        "business_order_no": marker,
                        "payment_id": marker,
                        "amount": 100,
                        "currency": marker,
                        "result": marker,
                        "confirmed_at": marker,
                    },
                    "error": {"code": marker, "message": marker},
                }).encode()
                self.send_response(500)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def log_message(self, *args):
                pass

        server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        port = server.server_address[1]
        console_path = Path(self.tmp) / "console.log"
        summary_path = Path(self.tmp) / "summary.json"
        env = run_correctness.sanitized_env(
            self.runner.scenario_spec.inspect_environment()
        )
        env.update({
            "RATE": "1",
            "DURATION": "1s",
            "PLANNED": "1",
            "BASE_URL": f"http://127.0.0.1:{port}",
            "PERF_API_KEY": "test-key",
            "ORDER_PREFIX": "c50a1b2c3d4e",
            "SUMMARY_PATH": str(summary_path),
            "HOME": str(Path(self.tmp) / "home"),
            "TMPDIR": str(Path(self.tmp) / "tmp"),
        })
        Path(env["HOME"]).mkdir()
        Path(env["TMPDIR"]).mkdir()
        try:
            proc = subprocess.run(
                [
                    k6_path, "run", "--no-color", "--quiet",
                    "--console-output", str(console_path),
                    str(run_correctness.CORRECTNESS_DIR / "scenarios" / "distinct_orders" / "scenario.js"),
                ],
                env=env, cwd=str(run_correctness.REPO),
                stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
                timeout=30, check=False,
            )
        finally:
            server.shutdown()
            server.server_close()
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertGreaterEqual(state["count"], 1)
        records, errors = run_correctness.parse_console_records(console_path)
        self.assertEqual(errors, 0)
        self.assertTrue(records)
        self.assertEqual(records[0]["business_error_code"], "OTHER")
        self.assertIsNone(records[0]["payment_id"])
        self.assertEqual(records[0]["business_order_no"], "OTHER")
        self.assertIsNone(records[0]["request_id"])
        self.assertEqual(records[0]["currency"], "OTHER")
        self.assertEqual(records[0]["result"], "OTHER")
        self.assertIsNone(records[0]["confirmed_at"])
        self.assertNotIn(marker, console_path.read_text(encoding="utf-8"))
        self.assertNotIn(marker, summary_path.read_text(encoding="utf-8"))


if __name__ == "__main__":
    unittest.main()
