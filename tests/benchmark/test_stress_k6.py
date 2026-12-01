import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

REPO = Path(__file__).resolve().parents[2]
STRESS_JS = REPO / "tests" / "benchmark" / "k6" / "stress.js"
RUN_SH = REPO / "tests" / "benchmark" / "run-k6-stress.sh"
K6 = shutil.which("k6")


class MockPaymentServer:
    """Local loopback create-payment target for short, controlled k6 checks."""

    def __init__(self, fail_prefixes=(), delay_s=0.0):
        self.requests = []
        self.lock = threading.Lock()
        self.fail_prefixes = tuple(fail_prefixes)
        self.delay_s = delay_s
        self.httpd = ThreadingHTTPServer(
            ("127.0.0.1", 0), self._handler_class(),
        )
        self.httpd.daemon_threads = True
        self.httpd.block_on_close = False
        self.port = self.httpd.server_address[1]
        self.thread = threading.Thread(target=self.httpd.serve_forever, daemon=True)

    @property
    def base_url(self):
        return f"http://127.0.0.1:{self.port}"

    def _handler_class(self):
        outer = self

        class Handler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, *_args):
                pass

            def do_POST(self):
                length = int(self.headers.get("Content-Length", "0") or 0)
                raw = self.rfile.read(length)
                try:
                    body = json.loads(raw)
                except Exception:
                    body = {}
                order = body.get("business_order_no", "")
                with outer.lock:
                    outer.requests.append({
                        "path": self.path,
                        "order": order,
                        "authorization": self.headers.get("Authorization"),
                    })
                if outer.delay_s:
                    time.sleep(outer.delay_s)
                failed = any(
                    order.startswith(prefix) for prefix in outer.fail_prefixes
                )
                if failed:
                    status = 500
                    payload = {
                        "error": {"code": "INJECTED"},
                        "request_id": "injected-error",
                    }
                else:
                    status = 201
                    payload = {
                        "payment": {
                            "result": "SUCCEEDED",
                            "amount": 100,
                            "currency": "CNY",
                        },
                        "request_id": f"req-{len(outer.requests)}",
                    }
                data = json.dumps(payload).encode("utf-8")
                try:
                    self.send_response(status)
                    self.send_header("Content-Type", "application/json")
                    self.send_header("Content-Length", str(len(data)))
                    self.end_headers()
                    self.wfile.write(data)
                except (BrokenPipeError, ConnectionResetError):
                    pass

        return Handler

    def __enter__(self):
        self.thread.start()
        return self

    def __exit__(self, *_exc):
        self.httpd.shutdown()
        self.httpd.server_close()
        self.thread.join(timeout=5)


def stress_env(base_url, summary_path, prefix="STRTESTA", overrides=None):
    env = os.environ.copy()
    for key in list(env):
        if key.startswith("STRESS_") or key in (
            "BASE_URL", "PERF_API_KEY", "PRE_VUS", "MAX_VUS",
        ):
            env.pop(key, None)
    env.update({
        "STRESS": "1",
        "BASE_URL": base_url,
        "PERF_API_KEY": "test-key",
        "STRESS_ORDER_PREFIX": prefix,
        "STRESS_RATES": "20,25",
        "STRESS_RECOVERY_RATE": "10",
        "STRESS_DURATION": "2",
        "STRESS_RECOVERY_DURATION": "2",
        "STRESS_TRANSITION_DURATION": "2",
        "STRESS_GRACEFUL_STOP": "1",
        "STRESS_STAGE_GAP": "0",
        "PRE_VUS": "8",
        "MAX_VUS": "16",
        "STRESS_SUMMARY_PATH": str(summary_path),
    })
    for key, value in (overrides or {}).items():
        if value is None:
            env.pop(key, None)
        else:
            env[key] = str(value)
    return env


def run_k6(env, timeout=120):
    return subprocess.run(
        [K6, "run", "--quiet", str(STRESS_JS)],
        cwd=REPO,
        env=env,
        capture_output=True,
        text=True,
        timeout=timeout,
    )


def load_summary(path):
    data = json.loads(Path(path).read_text(encoding="utf-8"))
    stress = data.get("payment_hub_stress_run")
    if not isinstance(stress, dict):
        raise AssertionError("payment_hub_stress_run sideband missing")
    return data, stress


@unittest.skipUnless(K6, "k6 is not available")
class StressLadderTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.summary_path = Path(self.tmp.name) / "summary.json"

    def test_successful_ladder_isolates_transitions_and_sequences(self):
        with MockPaymentServer() as server:
            env = stress_env(server.base_url, self.summary_path)
            result = run_k6(env)
            self.assertEqual(
                result.returncode, 0,
                msg=(result.stdout + result.stderr)[-6000:],
            )
            data, stress = load_summary(self.summary_path)

        self.assertEqual(stress["overall"]["status"], "ok")
        self.assertTrue(stress["overall"]["complete"])
        self.assertTrue(stress["overall"]["all_stages_ok"])
        self.assertTrue(stress["overall"]["all_steady_stages_ok"])
        self.assertTrue(stress["overall"]["all_transition_stages_ok"])
        self.assertTrue(stress["overall"]["thresholds_ok"])
        self.assertEqual(
            stress["stage_names"],
            [
                "stress20",
                "transition20to25",
                "stress25",
                "transition25to10",
                "recovery10",
            ],
        )
        self.assertEqual(
            stress["steady_stage_names"],
            ["stress20", "stress25", "recovery10"],
        )
        self.assertEqual(
            stress["transition_stage_names"],
            ["transition20to25", "transition25to10"],
        )
        self.assertTrue(stress["sample_isolation"]["transition_samples_separate"])
        self.assertFalse(stress["sample_isolation"]["transition_merged_into_steady"])
        self.assertFalse(stress["sample_isolation"]["whole_run_p99_valid"])
        self.assertTrue(stress["continuous_ladder"])
        self.assertEqual(stress["durations"]["stage_gap_s"], 0)

        for name, stage in stress["stages"].items():
            self.assertEqual(stage["missing"], [], msg=name)
            self.assertEqual(stage["stage_status"], "ok", msg=name)
            self.assertTrue(stage["stage_ok"], msg=name)
            self.assertIsInstance(stage["actual"]["started_rps"], (int, float), name)
            self.assertIsInstance(stage["planned_rps"], (int, float), name)
            self.assertIsInstance(stage["http"]["p95_ms"], (int, float), name)
            self.assertIsInstance(stage["http"]["p99_ms"], (int, float), name)
            self.assertGreater(stage["http"]["duration_samples"], 0, name)
            self.assertEqual(stage["scheduling"]["k6_dropped_iterations"], 0, name)
            self.assertEqual(
                stage["scheduling"]["k6_dropped_iterations_scope"], "scenario",
            )
            self.assertTrue(stage["scheduling"]["k6_dropped_iterations_present"])
            self.assertIn(
                f"dropped_iterations{{scenario:{name}}}", data["metrics"],
            )
            self.assertIsNotNone(stage["window"]["planned_start_utc"])
            self.assertIsNotNone(stage["window"]["planned_end_utc"])
            self.assertIsNotNone(stage["window"]["observed_first_start_utc"])
            self.assertIsNotNone(stage["window"]["observed_last_end_utc"])
            self.assertTrue(
                stage["window"]["planned_start_utc"].endswith("Z"),
            )
            if stage["kind"] == "ramp":
                self.assertEqual(
                    stage["http"]["sample_role"], "transition_only",
                )
                self.assertFalse(
                    stage["http"]["included_in_steady_percentiles"],
                )
            else:
                self.assertEqual(stage["http"]["sample_role"], "steady_stage")
                self.assertTrue(
                    stage["http"]["included_in_steady_percentiles"],
                )

        self.assertTrue(stress["timing"]["windows_clean"])
        self.assertLessEqual(stress["timing"]["max_concurrent_scenarios"], 2)
        for pair in stress["timing"]["overlap_pairs"]:
            self.assertTrue(pair["adjacent"])
            self.assertTrue(pair["allowed"])

        dropped = stress["overall"]["dropped_iterations"]
        self.assertEqual(dropped["value"], 0)
        self.assertEqual(dropped["state"], "reported_zero")
        self.assertTrue(dropped["per_stage_breakdown_available"])
        self.assertTrue(dropped["global_equals_per_stage_sum"])

        sidecar = Path(str(self.summary_path) + ".stages.json")
        self.assertTrue(sidecar.exists())
        self.assertEqual(
            json.loads(sidecar.read_text(encoding="utf-8")), stress,
        )

        # Each stage owns a distinct prefix and its scenario-local sequence
        # starts at zero. This proves the per-stage prefix prevents collisions.
        prefixes = {
            stage["stage"]: stage["order_prefix"]
            for stage in stress["stage_plan"]
        }
        orders = [item["order"] for item in server.requests]
        self.assertEqual(len(orders), len(set(orders)))
        counts = {name: 0 for name in prefixes}
        sequences = {name: [] for name in prefixes}
        for order in orders:
            matches = [
                name for name, prefix in prefixes.items()
                if order.startswith(prefix)
            ]
            self.assertEqual(len(matches), 1, msg=order)
            name = matches[0]
            counts[name] += 1
            suffix = order[len(prefixes[name]):]
            self.assertRegex(suffix, r"^\d{8}$")
            sequences[name].append(int(suffix))
        for name, stage in stress["stages"].items():
            self.assertEqual(counts[name], stage["http"]["requests"], name)
            self.assertEqual(
                sorted(sequences[name]), list(range(stage["http"]["requests"])),
                name,
            )

    def test_transition_error_is_evidence_and_steady_stages_remain_separate(self):
        prefix = "STRTESTC"
        fail_prefix = prefix + "T20TO25"
        with MockPaymentServer(fail_prefixes=[fail_prefix]) as server:
            env = stress_env(
                server.base_url, self.summary_path, prefix=prefix,
            )
            result = run_k6(env)
            self.assertNotEqual(result.returncode, 0)
            data, stress = load_summary(self.summary_path)

        self.assertEqual(stress["overall"]["status"], "failed")
        self.assertTrue(stress["overall"]["complete"])
        self.assertFalse(stress["overall"]["all_stages_ok"])
        self.assertTrue(stress["overall"]["all_steady_stages_ok"])
        self.assertFalse(stress["overall"]["all_transition_stages_ok"])
        self.assertFalse(stress["overall"]["thresholds_ok"])
        self.assertGreater(
            stress["overall"]["errors"]["payment_status_5xx"], 0,
        )

        failed = stress["stages"]["transition20to25"]
        self.assertEqual(failed["stage_status"], "failed")
        self.assertGreater(failed["business"]["status_5xx"], 0)
        self.assertGreater(failed["business"]["business_fail"], 0)
        self.assertLess(failed["business"]["ok_rate"], 1)
        self.assertTrue(failed["failure_reasons"])
        for name in ("stress20", "stress25", "recovery10"):
            self.assertTrue(stress["stages"][name]["stage_ok"], name)
        self.assertEqual(
            data["metrics"]["dropped_iterations{scenario:transition20to25}"]["values"]["count"],
            0,
        )

    def test_scheduling_drops_are_true_per_scenario_evidence(self):
        with MockPaymentServer(delay_s=0.15) as server:
            env = stress_env(
                server.base_url, self.summary_path,
                overrides={
                    "STRESS_RATES": "200",
                    "STRESS_DURATION": "1",
                    "STRESS_RECOVERY_DURATION": "1",
                    "STRESS_TRANSITION_DURATION": "1",
                    "STRESS_GRACEFUL_STOP": "1",
                    "PRE_VUS": "1",
                    "MAX_VUS": "1",
                },
            )
            result = run_k6(env)
            self.assertNotEqual(result.returncode, 0)
            data, stress = load_summary(self.summary_path)

        self.assertEqual(stress["overall"]["status"], "failed")
        self.assertTrue(stress["overall"]["complete"])
        self.assertFalse(stress["overall"]["all_stages_ok"])
        self.assertFalse(stress["overall"]["thresholds_ok"])
        dropped = stress["overall"]["dropped_iterations"]
        self.assertGreater(dropped["value"], 0)
        self.assertEqual(dropped["state"], "reported_positive")
        self.assertTrue(dropped["per_stage_breakdown_available"])
        self.assertTrue(dropped["global_equals_per_stage_sum"])
        self.assertEqual(dropped["per_stage_sum"], dropped["value"])
        self.assertEqual(
            sum(dropped["per_stage"].values()), dropped["value"],
        )
        stress200 = stress["stages"]["stress200"]
        self.assertGreater(
            stress200["scheduling"]["k6_dropped_iterations"], 0,
        )
        self.assertGreater(
            stress200["scheduling"]["unstarted_arrival_slots"], 0,
        )
        self.assertIsInstance(
            stress200["scheduling"]["k6_dropped_iterations"], int,
        )
        self.assertIsInstance(
            stress200["scheduling"]["unstarted_arrival_slots"], int,
        )
        self.assertEqual(
            stress200["scheduling"]["k6_dropped_iterations_scope"], "scenario",
        )
        self.assertGreater(
            data["metrics"]["dropped_iterations{scenario:stress200}"]["values"]["count"],
            0,
        )
        self.assertFalse(stress200["stage_ok"])
        self.assertIn(
            "k6 per-scenario dropped_iterations",
            " ".join(stress200["failure_reasons"]),
        )

    def test_missing_http_samples_are_explicit_and_incomplete(self):
        with MockPaymentServer(delay_s=5.0) as server:
            env = stress_env(
                server.base_url, self.summary_path,
                overrides={
                    "STRESS_RATES": "20",
                    "STRESS_DURATION": "1",
                    "STRESS_RECOVERY_DURATION": "1",
                    "STRESS_TRANSITION_DURATION": "1",
                    "STRESS_GRACEFUL_STOP": "1",
                    "PRE_VUS": "2",
                    "MAX_VUS": "2",
                },
            )
            result = run_k6(env)
            self.assertNotEqual(result.returncode, 0)
            data, stress = load_summary(self.summary_path)

        self.assertEqual(stress["overall"]["status"], "incomplete")
        self.assertFalse(stress["overall"]["complete"])
        self.assertFalse(stress["overall"]["all_stages_ok"])
        stage = stress["stages"]["stress20"]
        self.assertEqual(stage["stage_status"], "incomplete")
        self.assertIsNone(stage["http"]["p95_ms"])
        self.assertIsNone(stage["http"]["p99_ms"])
        self.assertIsNone(stage["window"]["observed_last_end_utc"])
        self.assertIn(
            "stress_s20_http_duration_ms.p(95)", stage["missing"],
        )
        self.assertIn(
            "stress_s20_http_duration_ms.p(99)", stage["missing"],
        )
        self.assertIn(
            "stress_s20_response_received.rate", stage["missing"],
        )
        self.assertIn(
            "stress_s20_business_ok.rate", stage["missing"],
        )
        self.assertIn(
            "stress20.window.observed_last_end", stage["missing"],
        )
        self.assertGreater(
            stage["scheduling"]["k6_dropped_iterations"], 0,
        )
        self.assertGreater(
            stage["scheduling"]["unstarted_arrival_slots"], 0,
        )
        self.assertFalse(stress["overall"]["thresholds_ok"])

    def test_guards_reject_unsafe_or_incomplete_invocation(self):
        cases = [
            (
                "missing stress acknowledgement",
                {"STRESS": None},
                "STRESS=1",
            ),
            (
                "remote base url",
                {"BASE_URL": "http://192.0.2.10:18080"},
                "loopback",
            ),
            (
                "wrong prefix namespace",
                {"STRESS_ORDER_PREFIX": "BAD1"},
                "must start with STR",
            ),
            (
                "rate over cap",
                {"STRESS_RATES": "401"},
                "STRESS_RATES",
            ),
            (
                "vu over cap",
                {"PRE_VUS": "129"},
                "PRE_VUS",
            ),
            (
                "duration over cap",
                {"STRESS_DURATION": "181"},
                "STRESS_DURATION",
            ),
            (
                "transition shorter than graceful stop",
                {
                    "STRESS_TRANSITION_DURATION": "1",
                    "STRESS_GRACEFUL_STOP": "2",
                },
                "STRESS_TRANSITION_DURATION",
            ),
            (
                "stage gap over cap",
                {"STRESS_STAGE_GAP": "31"},
                "STRESS_STAGE_GAP",
            ),
        ]
        with MockPaymentServer() as server:
            for label, overrides, expected in cases:
                with self.subTest(label=label):
                    summary_path = Path(self.tmp.name) / f"{label}.json"
                    env = stress_env(
                        server.base_url, summary_path, overrides=overrides,
                    )
                    result = run_k6(env, timeout=30)
                    combined = result.stdout + result.stderr
                    self.assertNotEqual(result.returncode, 0, combined)
                    self.assertIn(expected, combined, combined[-3000:])
                    self.assertEqual(server.requests, [])
                    if summary_path.exists():
                        _data, stress = load_summary(summary_path)
                        self.assertEqual(stress["overall"]["status"], "incomplete")
                        self.assertFalse(stress["overall"]["all_stages_ok"])

    def test_shell_cli_generates_str_prefix_and_persists_summary(self):
        help_result = subprocess.run(
            [str(RUN_SH), "--help"], cwd=REPO, capture_output=True, text=True,
        )
        self.assertEqual(help_result.returncode, 0)
        self.assertIn("stress", help_result.stdout)
        self.assertIn("--transition-duration", help_result.stdout)

        remote_env = os.environ.copy()
        remote_env.update({
            "BASE_URL": "http://192.0.2.10:18080",
            "PERF_API_KEY": "test-key",
        })
        remote = subprocess.run(
            [str(RUN_SH), "stress"],
            cwd=REPO, env=remote_env, capture_output=True, text=True,
        )
        self.assertEqual(remote.returncode, 2)
        self.assertIn("127.0.0.1", remote.stderr)

        with MockPaymentServer() as server:
            env = os.environ.copy()
            env.update({
                "BASE_URL": server.base_url,
                "PERF_API_KEY": "test-key",
            })
            for key in list(env):
                if key.startswith("STRESS_") or key in ("PRE_VUS", "MAX_VUS"):
                    env.pop(key, None)
            result = subprocess.run(
                [
                    str(RUN_SH), "stress",
                    "--rates", "20",
                    "--recovery-rate", "10",
                    "--duration", "1s",
                    "--transition-duration", "1s",
                    "--graceful-stop", "1s",
                    "--pre-vus", "8",
                    "--max-vus", "16",
                ],
                cwd=REPO, env=env, capture_output=True, text=True, timeout=120,
            )
            self.assertEqual(
                result.returncode, 0,
                msg=(result.stdout + result.stderr)[-6000:],
            )
            summary_match = re.search(
                r"^k6 摘要路径：(.+)$", result.stdout, re.MULTILINE,
            )
            stages_match = re.search(
                r"^阶段摘要路径：(.+)$", result.stdout, re.MULTILINE,
            )
            self.assertIsNotNone(summary_match, result.stdout)
            self.assertIsNotNone(stages_match, result.stdout)
            summary_path = Path(summary_match.group(1).strip())
            stages_path = Path(stages_match.group(1).strip())
            try:
                self.assertTrue(summary_path.exists())
                self.assertTrue(stages_path.exists())
                data, stress = load_summary(summary_path)
                self.assertEqual(stress["overall"]["status"], "ok")
                self.assertTrue(stress["run_id"].startswith("STR"))
                self.assertEqual(
                    stress["stage_names"],
                    ["stress20", "transition20to10", "recovery10"],
                )
                self.assertEqual(
                    json.loads(stages_path.read_text(encoding="utf-8")), stress,
                )
            finally:
                shutil.rmtree(summary_path.parent, ignore_errors=True)


if __name__ == "__main__":
    unittest.main()
