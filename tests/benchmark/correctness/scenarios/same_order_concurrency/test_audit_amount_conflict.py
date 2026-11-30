"""same_order_amount_conflict 审计的聚焦反例测试。"""

from __future__ import annotations

import unittest

import audit
import fixtures
import spec
import spec_conflict


class AmountConflictAuditTest(unittest.TestCase):
    def setUp(self) -> None:
        self.plan = fixtures.make_plan(
            pair_mode=spec.PAIR_MODE_CONFLICT,
            scenario_id=spec_conflict.SCENARIO_ID,
        )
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

    def rebuild(self, winner_slots=None) -> None:
        self.records = fixtures.make_records(self.plan, winner_slots)
        self.db = fixtures.make_db(self.plan, self.records)
        self.refresh_evidence()

    def report(self):
        return audit.audit(
            self.plan, self.db, self.evidence, ["pair_warmup", "mixed"]
        )

    def refresh_evidence(self) -> None:
        self.evidence[0] = fixtures.make_evidence(
            self.plan, "pair_warmup",
            records=[r for r in self.records if r["group"] == "warmup"],
            summary=self.evidence[0]["summary"],
        )
        self.evidence[1] = fixtures.make_evidence(
            self.plan, "mixed",
            records=[r for r in self.records
                     if r["group"] in ("background", "probe")],
            summary=self.evidence[1]["summary"],
        )

    def codes(self, report):
        return {finding["code"] for finding in report["findings"]}

    def record(self, group: str, seq: int, slot: int):
        return next(
            record for record in self.records
            if record["group"] == group and record["seq"] == seq and record["slot"] == slot
        )

    def test_clean_conflict_data_passes(self) -> None:
        report = self.report()
        self.assertEqual(report["status"], "pass", report["findings"])
        self.assertEqual(report["counts"]["http_201"], 7)
        self.assertEqual(report["counts"]["http_200"], 0)
        self.assertEqual(report["counts"]["http_409"], 4)
        self.assertEqual(report["counts"]["winner_amounts"], {"100": 2, "200": 2})
        self.assertEqual(report["counts"]["winner_slots"], {"0": 4})
        self.assertTrue(report["counts"]["background_probe_overlap"])
        self.assertTrue(report["counts"]["warmup_before_mixed"])

    def test_either_slot_can_win_with_planned_slot_amount(self) -> None:
        # 两个槽位都实际胜出过；预期金额始终来自 201 槽位的计划金额。
        self.rebuild({("warmup", 0): 1, ("probe", 1): 1})
        report = self.report()
        self.assertEqual(report["status"], "pass", report["findings"])
        self.assertEqual(report["counts"]["winner_slots"], {"0": 2, "1": 2})
        self.assertEqual(report["counts"]["winner_amounts"], {"100": 2, "200": 2})
        warmup = next(row for row in self.db["payment_orders"]
                      if row["business_order_no"].endswith("00000000")
                      and row["business_order_no"].startswith("w"))
        self.assertEqual(warmup["amount"], 200)
        probe = next(row for row in self.db["payment_orders"]
                     if row["business_order_no"].endswith("00000001")
                     and row["business_order_no"].startswith("p"))
        self.assertEqual(probe["amount"], 100)

    def test_201_amount_must_match_planned_winner_slot(self) -> None:
        # 201 对应 slot 0 的计划金额是 100；把响应改成输家槽位的 200 必须失败。
        record = self.record("warmup", 0, 0)
        record["amount"] = 200
        self.refresh_evidence()
        report = self.report()
        self.assertEqual(report["status"], "fail")
        self.assertIn("http_amount_mismatch", self.codes(report))

    def test_wrong_error_code_fails(self) -> None:
        self.record("probe", 0, 1)["business_error_code"] = "PROCESSING_ERROR"
        self.refresh_evidence()
        report = self.report()
        self.assertEqual(report["status"], "fail")
        self.assertIn("conflict_error_code", self.codes(report))

    def test_double_201_pair_fails(self) -> None:
        record = self.record("warmup", 0, 1)
        order = next(order for order in self.plan["orders"]
                     if order["group"] == "warmup" and order["seq"] == 0)
        record.update({
            "status": 201,
            "payment_present": True,
            "business_order_no": order["order_no"],
            "payment_id": fixtures.uuid4(88888),
            "amount": order["slot_amounts"][1],
            "currency": "CNY",
            "result": "SUCCEEDED",
            "confirmed_at": "2026-01-01T00:00:00Z",
            "location_present": True,
            "location_ok": True,
            "error_present": False,
            "business_error_code": None,
        })
        self.refresh_evidence()
        report = self.report()
        self.assertEqual(report["status"], "fail")
        self.assertIn("pair_status_set", self.codes(report))

    def test_winner_amount_overwritten_by_loser_fails(self) -> None:
        record = self.record("warmup", 0, 0)
        payment_id = record["payment_id"]
        loser_amount = 200
        for row in self.db["payment_orders"]:
            if row["id"] == payment_id:
                row["amount"] = loser_amount
        for row in self.db["mock_transactions"]:
            if row["platform_reference_id"] == payment_id:
                row["amount"] = loser_amount
        for row in self.db["result_handling_records"]:
            if row["payment_order_id"] == payment_id:
                row["evidence"]["amount"] = loser_amount
        report = self.report()
        self.assertEqual(report["status"], "fail")
        self.assertIn("strict_creation_audit_failed", self.codes(report))
        self.assertTrue(self.codes(report) & {
            "db_amount_mismatch",
            "channel_amount_mismatch",
            "handling_evidence_amount",
        })

    def test_extra_channel_transaction_fails(self) -> None:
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
        self.assertTrue(self.codes(report) & {
            "channel_orphan",
            "channel_count_mismatch",
        })

    def test_extra_handling_record_fails(self) -> None:
        extra = dict(self.db["result_handling_records"][0])
        extra["id"] = fixtures.uuid4(90001)
        extra["evidence"] = dict(extra["evidence"])
        self.db["result_handling_records"].append(extra)
        report = self.report()
        self.assertEqual(report["status"], "fail")
        self.assertIn("strict_creation_audit_failed", self.codes(report))
        self.assertTrue(self.codes(report) & {
            "handling_extra",
            "handling_count_mismatch",
        })

    def test_missing_response_fails(self) -> None:
        record = self.record("probe", 0, 1)
        record.update({
            "status": 0,
            "response_received": False,
            "parse_ok": False,
            "error_present": False,
            "business_error_code": None,
        })
        self.refresh_evidence()
        report = self.report()
        self.assertEqual(report["status"], "fail")
        self.assertIn("http_response_missing", self.codes(report))
        self.assertIn("pair_status_set", self.codes(report))

    def test_missing_probe_and_background_fails(self) -> None:
        self.records.remove(self.record("probe", 1, 1))
        self.records.remove(self.record("background", 2, 0))
        self.refresh_evidence()
        report = self.report()
        self.assertEqual(report["status"], "fail")
        self.assertIn("group_record_set_mismatch", self.codes(report))

    def test_409_mixed_payment_issues_location_fails(self) -> None:
        record = self.record("warmup", 1, 1)
        order = next(order for order in self.plan["orders"]
                     if order["group"] == "warmup" and order["seq"] == 1)
        record.update({
            "payment_present": True,
            "business_order_no": order["order_no"],
            "payment_id": fixtures.uuid4(77777),
            "amount": 100,
            "currency": "CNY",
            "result": "SUCCEEDED",
            "confirmed_at": "2026-01-01T00:00:00Z",
            "issues_present": True,
            "has_issues": True,
            "location_present": True,
            "location_ok": False,
        })
        self.refresh_evidence()
        report = self.report()
        self.assertEqual(report["status"], "fail")
        codes = self.codes(report)
        self.assertIn("conflict_payment_present", codes)
        self.assertIn("conflict_issues_present", codes)
        self.assertIn("conflict_location_present", codes)

    def test_409_error_wrapper_required(self) -> None:
        record = self.record("probe", 1, 1)
        record["error_present"] = False
        record["business_error_code"] = None
        self.refresh_evidence()
        report = self.report()
        self.assertEqual(report["status"], "fail")
        self.assertIn("conflict_error_missing", self.codes(report))
        self.assertIn("conflict_error_code", self.codes(report))

    def test_duplicate_409_request_id_fails(self) -> None:
        self.record("probe", 1, 1)["request_id"] = self.record("probe", 0, 0)["request_id"]
        self.refresh_evidence()
        report = self.report()
        self.assertEqual(report["status"], "fail")
        self.assertIn("request_id_duplicate", self.codes(report))


if __name__ == "__main__":
    unittest.main()
