"""distinct_orders 审计的纯函数反例测试（不启动 Docker）。"""

from __future__ import annotations

import unittest

import audit
import fixtures


class AuditStrictnessTest(unittest.TestCase):
    def setUp(self) -> None:
        self.plan = fixtures.make_plan()
        self.stage = "r50"

    def clean_evidence(self):
        return fixtures.make_evidence(self.plan, self.stage)

    def test_clean_dataset_passes(self) -> None:
        db = fixtures.make_db(self.plan)
        report = audit.audit(self.plan, db, [self.clean_evidence()], [self.stage])
        self.assertEqual(report["status"], "pass", report["findings"])
        self.assertEqual(report["findings"], [])
        self.assertEqual(report["counts"]["expected_orders"], 4)
        self.assertEqual(report["counts"]["http_201"], 4)
        self.assertEqual(report["counts"]["db_orders"], 4)
        self.assertEqual(report["stages"][0]["dropped_state"], "reported_zero")

    def test_same_total_missing_plus_extra_fails(self) -> None:
        db = fixtures.make_db(self.plan)
        fixtures.replace_one_with_extra_order(self.plan, db)
        report = audit.audit(self.plan, db, [self.clean_evidence()], [self.stage])
        codes = {finding["code"] for finding in report["findings"]}
        self.assertEqual(report["status"], "fail")
        self.assertIn("db_missing", codes)
        self.assertIn("db_extra", codes)
        self.assertEqual(report["counts"]["db_orders"], 4)
        self.assertEqual(report["counts"]["expected_orders"], 4)
        self.assertEqual(report["counts"]["missing_db_orders"], 1)
        self.assertEqual(report["counts"]["extra_db_orders"], 1)

    def test_amount_swap_fails_despite_unchanged_totals(self) -> None:
        db = fixtures.make_db(self.plan)
        fixtures.swap_amounts(
            db,
            self.plan["orders"][0]["order_no"],
            self.plan["orders"][1]["order_no"],
        )
        report = audit.audit(self.plan, db, [self.clean_evidence()], [self.stage])
        codes = {finding["code"] for finding in report["findings"]}
        self.assertEqual(report["status"], "fail")
        self.assertIn("db_amount_mismatch", codes)
        self.assertEqual(report["counts"]["expected_orders"], 4)
        self.assertEqual(report["counts"]["db_orders"], 4)

    def test_http_amount_swap_fails(self) -> None:
        db = fixtures.make_db(self.plan)
        records = fixtures.make_records(self.plan, self.stage)
        records[0]["amount"], records[1]["amount"] = records[1]["amount"], records[0]["amount"]
        evidence = fixtures.make_evidence(self.plan, self.stage, records=records)
        report = audit.audit(self.plan, db, [evidence], [self.stage])
        codes = {finding["code"] for finding in report["findings"]}
        self.assertEqual(report["status"], "fail")
        self.assertIn("http_amount_mismatch", codes)

    def test_extra_channel_record_fails(self) -> None:
        db = fixtures.make_db(self.plan)
        fixtures.add_extra_channel(db)
        report = audit.audit(self.plan, db, [self.clean_evidence()], [self.stage])
        codes = {finding["code"] for finding in report["findings"]}
        self.assertEqual(report["status"], "fail")
        self.assertIn("channel_orphan", codes)
        self.assertEqual(report["counts"]["mock_transactions"], 5)

    def test_missing_response_fails_but_database_is_still_audited(self) -> None:
        db = fixtures.make_db(self.plan)
        records = fixtures.make_records(self.plan, self.stage)
        records[1].update({
            "status": 0,
            "response_received": False,
            "parse_ok": False,
            "business_order_no": None,
            "payment_id": None,
            "amount": None,
            "currency": None,
            "result": None,
            "confirmed_at": None,
            "request_id": None,
            "business_error_code": None,
            "transport_error_code": 1050,
        })
        summary = fixtures.make_summary(self.plan, self.stage)
        evidence = fixtures.make_evidence(
            self.plan, self.stage, records=records, summary=summary
        )
        report = audit.audit(self.plan, db, [evidence], [self.stage])
        codes = {finding["code"] for finding in report["findings"]}
        self.assertEqual(report["status"], "fail")
        self.assertIn("http_response_missing", codes)
        self.assertIn("http_missing", codes)
        self.assertEqual(report["counts"]["db_orders"], 4)
        self.assertEqual(report["counts"]["http_201"], 3)
        self.assertEqual(report["stages"][0]["started"], 4)

    def test_absent_dropped_metric_is_accepted_only_with_exact_coverage(self) -> None:
        db = fixtures.make_db(self.plan)
        summary = fixtures.make_summary(self.plan, self.stage, dropped_present=False)
        evidence = fixtures.make_evidence(self.plan, self.stage, summary=summary)
        report = audit.audit(self.plan, db, [evidence], [self.stage])
        self.assertEqual(report["status"], "pass", report["findings"])
        self.assertEqual(report["stages"][0]["dropped_state"], "absent_inferred_zero")

    def test_one_scheduler_boundary_iteration_is_counted_not_paid(self) -> None:
        db = fixtures.make_db(self.plan)
        summary = fixtures.make_summary(self.plan, self.stage, boundary_skipped=1)
        evidence = fixtures.make_evidence(self.plan, self.stage, summary=summary)
        report = audit.audit(self.plan, db, [evidence], [self.stage])
        self.assertEqual(report["status"], "pass", report["findings"])
        self.assertEqual(report["stages"][0]["iterations"], 5)
        self.assertEqual(report["stages"][0]["started"], 4)
        self.assertEqual(report["stages"][0]["completed"], 4)
        self.assertEqual(report["stages"][0]["boundary_skipped"], 1)
        self.assertEqual(report["counts"]["boundary_skipped"], 1)

    def test_more_than_one_boundary_iteration_fails(self) -> None:
        db = fixtures.make_db(self.plan)
        summary = fixtures.make_summary(self.plan, self.stage, boundary_skipped=2)
        evidence = fixtures.make_evidence(self.plan, self.stage, summary=summary)
        report = audit.audit(self.plan, db, [evidence], [self.stage])
        codes = {finding["code"] for finding in report["findings"]}
        self.assertEqual(report["status"], "fail")
        self.assertIn("scheduler_boundary_excess", codes)

    def test_absent_dropped_metric_is_rejected_when_started_is_short(self) -> None:
        db = fixtures.make_db(self.plan)
        summary = fixtures.make_summary(self.plan, self.stage, dropped_present=False)
        summary["metrics"]["payment_iteration_started"]["count"] = 3
        evidence = fixtures.make_evidence(self.plan, self.stage, summary=summary)
        report = audit.audit(self.plan, db, [evidence], [self.stage])
        codes = {finding["code"] for finding in report["findings"]}
        self.assertEqual(report["status"], "fail")
        self.assertIn("schedule_missing", codes)
        self.assertIn("dropped_metric_absent_not_accepted", codes)

    def test_duplicate_http_payment_id_fails(self) -> None:
        db = fixtures.make_db(self.plan)
        records = fixtures.make_records(self.plan, self.stage)
        records[1]["payment_id"] = records[0]["payment_id"]
        evidence = fixtures.make_evidence(self.plan, self.stage, records=records)
        report = audit.audit(self.plan, db, [evidence], [self.stage])
        codes = {finding["code"] for finding in report["findings"]}
        self.assertEqual(report["status"], "fail")
        self.assertIn("http_payment_id_duplicate", codes)

    def test_wrong_database_identity_is_rejected_before_comparison(self) -> None:
        db = fixtures.make_db(self.plan)
        db["database"] = "some_business_database"
        report = audit.audit(self.plan, db, [self.clean_evidence()], [self.stage])
        codes = {finding["code"] for finding in report["findings"]}
        self.assertEqual(report["status"], "fail")
        self.assertIn("db_identity_mismatch", codes)
        self.assertEqual(report["counts"], {})

    def test_not_run_second_stage_is_classified_without_claiming_it_missing(self) -> None:
        stage1 = self.plan["stages"][0]
        stage2 = {
            "name": "r200",
            "rate": 1,
            "duration_s": 2,
            "planned": 2,
            "prefix": "c200a1b2c3d4e",
            "pre_vus": 2,
            "max_vus": 4,
        }
        stage2_orders = []
        for seq in range(stage2["planned"]):
            stage2_orders.append({
                "stage": stage2["name"],
                "seq": seq,
                "order_no": stage2["prefix"] + f"{seq:08d}",
                "amount": self.plan["amounts"][seq % len(self.plan["amounts"])],
                "currency": "CNY",
            })
        two_stage_plan = dict(self.plan)
        two_stage_plan["stages"] = [stage1, stage2]
        two_stage_plan["orders"] = self.plan["orders"] + stage2_orders
        db = fixtures.make_db(two_stage_plan, ["r50"])
        evidence = fixtures.make_evidence(two_stage_plan, "r50")
        report = audit.audit(
            two_stage_plan, db, [evidence], ["r50", "r200"]
        )
        codes = {finding["code"] for finding in report["findings"]}
        self.assertEqual(report["status"], "fail")
        self.assertIn("stage_not_run", codes)
        self.assertEqual(report["counts"]["expected_orders"], 4)
        self.assertEqual(report["counts"]["missing_db_orders"], 0)
        self.assertEqual(report["counts"]["missing_http_orders"], 0)
        not_run = [stage for stage in report["stages"] if stage["name"] == "r200"]
        self.assertEqual(not_run[0]["dropped_state"], "not_run")

    def test_extra_db_order_with_different_client_is_still_extra(self) -> None:
        db = fixtures.make_db(self.plan)
        # 只追加一条计划外订单，保持总数多一；仍必须按全表集合拒绝。
        db["payment_orders"].append({
            "id": fixtures.uuid4(7001),
            "client_id": "other-client",
            "business_order_no": self.plan["stages"][0]["prefix"] + "88888888",
            "amount": 100,
            "currency": "CNY",
            "result": "SUCCEEDED",
            "mock_transaction_id": fixtures.uuid4(7002),
            "registered_at": "2026-01-01T00:00:00Z",
            "confirmed_at": "2026-01-01T00:00:00Z",
        })
        db["mock_transactions"].append({
            "id": fixtures.uuid4(7002),
            "platform_reference_id": fixtures.uuid4(7001),
            "amount": 100,
            "currency": "CNY",
            "result": "SUCCEEDED",
            "processed_at": "2026-01-01T00:00:00Z",
        })
        report = audit.audit(self.plan, db, [self.clean_evidence()], [self.stage])
        codes = {finding["code"] for finding in report["findings"]}
        self.assertEqual(report["status"], "fail")
        self.assertIn("db_extra", codes)
        self.assertEqual(report["counts"]["db_orders"], 5)


if __name__ == "__main__":
    unittest.main()
