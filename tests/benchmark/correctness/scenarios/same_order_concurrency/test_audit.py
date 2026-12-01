"""same_order_concurrency 审计的聚焦反例测试。"""

from __future__ import annotations

import unittest

import audit
import fixtures


class SameOrderAuditTest(unittest.TestCase):
    def setUp(self) -> None:
        self.plan = fixtures.make_plan()
        self.records = fixtures.make_records(self.plan)
        self.db = fixtures.make_db(self.plan, self.records)
        self.evidence = [
            fixtures.make_evidence(
                self.plan, "pair_warmup",
                records=[r for r in self.records if r["group"] == "warmup"],
            ),
            fixtures.make_evidence(
                self.plan, "mixed",
                records=[r for r in self.records
                         if r["group"] in ("background", "probe")],
            ),
        ]

    def report(self):
        return audit.audit(
            self.plan, self.db, self.evidence, ["pair_warmup", "mixed"]
        )

    def refresh_records(self) -> None:
        self.evidence[0] = fixtures.make_evidence(
            self.plan, "pair_warmup",
            records=[r for r in self.records if r["group"] == "warmup"],
            summary=self.evidence[0]["summary"],
        )
        self.evidence[1] = fixtures.make_evidence(
            self.plan, "mixed",
            records=[r for r in self.records if r["group"] in ("background", "probe")],
            summary=self.evidence[1]["summary"],
        )

    def codes(self, report):
        return {finding["code"] for finding in report["findings"]}

    def record(self, group: str, seq: int, slot: int):
        return next(
            record for record in self.records
            if record["group"] == group and record["seq"] == seq and record["slot"] == slot
        )

    def test_clean_pair_and_background_data_passes(self) -> None:
        report = self.report()
        self.assertEqual(report["status"], "pass", report["findings"])
        self.assertEqual(report["counts"]["orders"], 7)
        self.assertEqual(report["counts"]["requests"], 11)
        self.assertEqual(report["counts"]["http_201"], 7)
        self.assertEqual(report["counts"]["http_200"], 4)
        self.assertTrue(report["counts"]["background_probe_overlap"])
        self.assertTrue(report["counts"]["warmup_before_mixed"])
        self.assertEqual(report["counts"]["reuse_unknown"], 0)
        self.assertEqual(report["counts"]["reuse_succeeded"], 4)

    def test_201_201_pair_fails(self) -> None:
        record = self.record("warmup", 0, 1)
        record["status"] = 201
        record["location_present"] = True
        self.refresh_records()
        report = self.report()
        self.assertEqual(report["status"], "fail")
        self.assertIn("pair_status_set", self.codes(report))

    def test_200_200_pair_fails(self) -> None:
        record = self.record("probe", 0, 0)
        record["status"] = 200
        record["location_present"] = False
        self.refresh_records()
        report = self.report()
        self.assertEqual(report["status"], "fail")
        self.assertIn("pair_status_set", self.codes(report))

    def test_pair_payment_ids_differ_fails(self) -> None:
        self.record("probe", 1, 1)["payment_id"] = fixtures.uuid4(99999)
        self.refresh_records()
        report = self.report()
        self.assertEqual(report["status"], "fail")
        self.assertIn("pair_payment_id_mismatch", self.codes(report))

    def test_missing_probe_fails_coverage(self) -> None:
        self.records.remove(self.record("probe", 1, 1))
        self.refresh_records()
        report = self.report()
        self.assertEqual(report["status"], "fail")
        self.assertIn("group_record_set_mismatch", self.codes(report))

    def test_missing_background_fails_coverage(self) -> None:
        self.records.remove(self.record("background", 2, 0))
        self.refresh_records()
        report = self.report()
        self.assertEqual(report["status"], "fail")
        self.assertIn("group_record_set_mismatch", self.codes(report))

    def test_extra_channel_transaction_fails_strict_audit(self) -> None:
        self.db["mock_transactions"].append({
            "id": fixtures.uuid4(70001),
            "platform_reference_id": fixtures.uuid4(70002),
            "amount": 100,
            "currency": "CNY",
            "result": "SUCCEEDED",
            "processed_at": "2026-01-01T00:00:00Z",
        })
        report = self.report()
        self.assertEqual(report["status"], "fail")
        self.assertIn("strict_creation_audit_failed", self.codes(report))
        self.assertTrue(any(
            finding["code"] in ("channel_orphan", "channel_count_mismatch")
            for finding in report["findings"]
        ))

    def test_200_unknown_is_allowed(self) -> None:
        record = self.record("warmup", 0, 1)
        record["result"] = "UNKNOWN"
        record["confirmed_at"] = None
        self.refresh_records()
        report = self.report()
        self.assertEqual(report["status"], "pass", report["findings"])
        self.assertEqual(report["counts"]["reuse_unknown"], 1)

    def test_200_unknown_with_unconfirmed_issue_is_allowed(self) -> None:
        record = self.record("probe", 0, 1)
        record["result"] = "UNKNOWN"
        record["confirmed_at"] = None
        record["has_issues"] = True
        record["unconfirmed_issue"] = True
        self.refresh_records()
        report = self.report()
        self.assertEqual(report["status"], "pass", report["findings"])
        self.assertEqual(report["counts"]["reuse_unknown"], 1)

    def test_background_probe_time_windows_must_overlap(self) -> None:
        for record in self.records:
            if record["group"] == "background":
                record["started_at_ms"] = 40000 + record["seq"] * 100
                record["finished_at_ms"] = 41000 + record["seq"] * 100
        self.refresh_records()
        report = self.report()
        self.assertEqual(report["status"], "fail")
        self.assertIn("time_window_no_overlap", self.codes(report))

    def test_duplicate_request_id_fails(self) -> None:
        self.record("probe", 1, 1)["request_id"] = self.record("probe", 0, 0)["request_id"]
        self.refresh_records()
        report = self.report()
        self.assertEqual(report["status"], "fail")
        self.assertIn("request_id_duplicate", self.codes(report))

    def test_dropped_iterations_is_not_hidden_by_totals(self) -> None:
        summary = fixtures.make_summary(self.plan, "mixed")
        summary["metrics"]["dropped_iterations"] = {"count": 1}
        self.evidence[1] = fixtures.make_evidence(
            self.plan, "mixed",
            records=[r for r in self.records if r["group"] in ("background", "probe")],
            summary=summary,
        )
        report = self.report()
        self.assertEqual(report["status"], "fail")
        self.assertIn("schedule_dropped", self.codes(report))

    def test_missing_background_started_is_not_hidden_by_probe(self) -> None:
        summary = fixtures.make_summary(self.plan, "mixed")
        summary["metrics"]["background_started"]["count"] -= 1
        self.evidence[1] = fixtures.make_evidence(
            self.plan, "mixed",
            records=[r for r in self.records if r["group"] in ("background", "probe")],
            summary=summary,
        )
        report = self.report()
        self.assertEqual(report["status"], "fail")
        self.assertIn("schedule_missing", self.codes(report))

    def test_missing_probe_started_is_not_hidden_by_background(self) -> None:
        summary = fixtures.make_summary(self.plan, "mixed")
        summary["metrics"]["probe_pair_started"]["count"] -= 1
        self.evidence[1] = fixtures.make_evidence(
            self.plan, "mixed",
            records=[r for r in self.records if r["group"] in ("background", "probe")],
            summary=summary,
        )
        report = self.report()
        self.assertEqual(report["status"], "fail")
        self.assertIn("schedule_missing", self.codes(report))

    def test_probe_completion_mismatch_is_not_hidden(self) -> None:
        summary = fixtures.make_summary(self.plan, "mixed")
        summary["metrics"]["probe_pair_completed"]["count"] -= 1
        self.evidence[1] = fixtures.make_evidence(
            self.plan, "mixed",
            records=[r for r in self.records if r["group"] in ("background", "probe")],
            summary=summary,
        )
        report = self.report()
        self.assertEqual(report["status"], "fail")
        self.assertIn("completion_mismatch", self.codes(report))

    def test_warmup_must_precede_mixed(self) -> None:
        for record in self.records:
            if record["group"] == "warmup":
                record["started_at_ms"] = 50000
                record["finished_at_ms"] = 51000
        self.refresh_records()
        report = self.report()
        self.assertEqual(report["status"], "fail")
        self.assertIn("stage_order_violation", self.codes(report))

    def test_first_stage_failure_does_not_run_mixed(self) -> None:
        bad = fixtures.make_evidence(
            self.plan, "pair_warmup",
            records=[r for r in self.records if r["group"] == "warmup"],
            k6_exit=1,
        )
        report = audit.audit(self.plan, self.db, [bad], ["pair_warmup", "mixed"])
        self.assertEqual(report["status"], "fail")
        self.assertIn("stage_not_run", self.codes(report))
        self.assertNotIn(
            "mixed", {stage["name"] for stage in report["stages"] if stage.get("started") is not None}
        )


if __name__ == "__main__":
    unittest.main()
