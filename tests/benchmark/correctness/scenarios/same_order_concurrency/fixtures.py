"""same_order_concurrency / same_order_amount_conflict 审计的确定性小夹具。"""

from __future__ import annotations

import sys
import uuid
from pathlib import Path
from typing import Any, Dict, List, Mapping, Optional, Sequence, Tuple

try:
    from scenarios.same_order_concurrency import spec
except ImportError:  # 允许从场景目录直接运行聚焦测试
    sys.path.insert(0, str(Path(__file__).resolve().parents[2]))
    from scenarios.same_order_concurrency import spec

CNY = "CNY"
SUCCEEDED = "SUCCEEDED"
UNKNOWN = "UNKNOWN"
PAYMENT_CONFLICT = "PAYMENT_CONFLICT"


def uuid4(index: int) -> str:
    return str(uuid.UUID(f"00000000-0000-4000-8000-{index:012x}"))


def make_plan(
    pairs: int = 2,
    background: int = 3,
    probe: int = 2,
    run_id: str = "a1b2c3d4e5f6",
    database: str = "payment_correctness_test",
    user: str = "phc_test",
    client_id: str = "correctness-test",
    pair_mode: str = spec.PAIR_MODE_SAME,
    conflict_slot_amounts: Tuple[int, ...] = spec.CONFLICT_SLOT_AMOUNTS,
    scenario_id: str = spec.SCENARIO_ID,
) -> Dict[str, Any]:
    groups = [
        {"name": "warmup", "stage": "pair_warmup", "planned_orders": pairs,
         "requests_per_order": 2, "rate": max(1, pairs), "duration_s": 1,
         "prefix": "w" + run_id},
        {"name": "background", "stage": "mixed", "planned_orders": background,
         "requests_per_order": 1, "rate": max(1, background), "duration_s": 1,
         "prefix": "b" + run_id},
        {"name": "probe", "stage": "mixed", "planned_orders": probe,
         "requests_per_order": 2, "rate": max(1, probe), "duration_s": 1,
         "prefix": "p" + run_id},
    ]
    orders = []
    for group in groups:
        for seq in range(group["planned_orders"]):
            base_amount = spec.AMOUNTS[seq % len(spec.AMOUNTS)]
            if group["requests_per_order"] == 2 and pair_mode == spec.PAIR_MODE_CONFLICT:
                first, second = conflict_slot_amounts
                slot_amounts = [first, second] if seq % 2 == 0 else [second, first]
                amount = None
            elif group["requests_per_order"] == 2:
                slot_amounts = [base_amount, base_amount]
                amount = base_amount
            else:
                slot_amounts = [base_amount]
                amount = base_amount
            orders.append({
                "stage": group["stage"],
                "group": group["name"],
                "seq": seq,
                "order_no": group["prefix"] + f"{seq:08d}",
                "amount": amount,
                "slot_amounts": slot_amounts,
                "currency": CNY,
                "requests": group["requests_per_order"],
            })
    stages = [
        {"name": "pair_warmup", "kind": "warmup", "duration_s": 1,
         "planned": pairs, "pair_group": "warmup", "pair_prefix": "w" + run_id,
         "pair_mode": pair_mode,
         "conflict_slot_amounts": list(conflict_slot_amounts),
         "pair_planned": pairs, "pair_rate": max(1, pairs), "pair_pre_vus": 16,
         "pair_max_vus": 32, "background_prefix": "b" + run_id,
         "background_planned": 0, "background_rate": 0,
         "background_pre_vus": 0, "background_max_vus": 0},
        {"name": "mixed", "kind": "mixed", "duration_s": 1,
         "planned": background + probe, "pair_group": "probe",
         "pair_prefix": "p" + run_id,
         "pair_mode": pair_mode,
         "conflict_slot_amounts": list(conflict_slot_amounts),
         "pair_planned": probe,
         "pair_rate": max(1, probe), "pair_pre_vus": 16, "pair_max_vus": 32,
         "background_prefix": "b" + run_id, "background_planned": background,
         "background_rate": max(1, background), "background_pre_vus": 128,
         "background_max_vus": 128},
    ]
    return {
        "schema": spec.PLAN_SCHEMA,
        "run_id": run_id,
        "scenario": scenario_id,
        "client_id": client_id,
        "database": database,
        "user": user,
        "currency": CNY,
        "amounts": list(spec.AMOUNTS),
        "pair_mode": pair_mode,
        "conflict_slot_amounts": list(conflict_slot_amounts),
        "stages": stages,
        "groups": groups,
        "orders": orders,
        "total_orders": len(orders),
        "total_requests": sum(order["requests"] for order in orders),
    }


def _base_record(
    *,
    role: str,
    group: str,
    seq: int,
    slot: int,
    order: Mapping[str, Any],
    planned_amount: Optional[int],
    started: int,
    finished: int,
) -> Dict[str, Any]:
    return {
        "role": role,
        "group": group,
        "seq": seq,
        "slot": slot,
        "order_no": order["order_no"],
        "planned_amount": planned_amount,
        "status": 0,
        "response_received": True,
        "parse_ok": True,
        "location_present": False,
        "location_ok": True,
        "payment_present": False,
        "business_order_no": None,
        "payment_id": None,
        "amount": None,
        "currency": None,
        "result": None,
        "confirmed_at": None,
        "request_id": None,
        "issues_present": False,
        "has_issues": False,
        "unconfirmed_issue": False,
        "other_issue": False,
        "error_present": False,
        "business_error_code": None,
        "transport_error_code": None,
        "started_at_ms": started,
        "finished_at_ms": finished,
    }


def make_records(
    plan: Mapping[str, Any],
    winner_slots: Optional[Mapping[Tuple[str, int], int]] = None,
) -> List[Dict[str, Any]]:
    pair_mode = plan.get("pair_mode", spec.PAIR_MODE_SAME)
    winner_slots = winner_slots or {}
    records: List[Dict[str, Any]] = []
    index = 0
    for order in plan["orders"]:
        group = order["group"]
        seq = order["seq"]
        if group == "warmup":
            started, finished = 1000, 2000
        else:
            started, finished = 5000 + seq * 100, 30000 + seq * 100
        slot_amounts = order.get("slot_amounts") or [order.get("amount")]
        if order["requests"] == 2:
            if pair_mode == spec.PAIR_MODE_CONFLICT:
                winner = winner_slots.get((group, seq), 0)
                if winner not in (0, 1):
                    raise ValueError("winner slot must be 0 or 1")
                for slot in (0, 1):
                    index += 1
                    record = _base_record(
                        role=group, group=group, seq=seq, slot=slot,
                        order=order, planned_amount=slot_amounts[slot],
                        started=started, finished=finished,
                    )
                    record["request_id"] = uuid4(index)
                    if slot == winner:
                        record["status"] = 201
                        record["payment_id"] = uuid4(
                            1000 + order["seq"] +
                            (10000 if group == "probe" else 0)
                        )
                        record["payment_present"] = True
                        record["business_order_no"] = order["order_no"]
                        record["amount"] = slot_amounts[slot]
                        record["currency"] = CNY
                        record["result"] = SUCCEEDED
                        record["confirmed_at"] = "2026-01-01T00:00:00Z"
                        record["location_present"] = True
                    else:
                        record["status"] = 409
                        record["error_present"] = True
                        record["business_error_code"] = PAYMENT_CONFLICT
                    records.append(record)
            else:
                for slot, status in ((0, 201), (1, 200)):
                    index += 1
                    record = _base_record(
                        role=group, group=group, seq=seq, slot=slot,
                        order=order, planned_amount=slot_amounts[slot],
                        started=started, finished=finished,
                    )
                    record["status"] = status
                    record["payment_id"] = uuid4(
                        1000 + order["seq"] +
                        (10000 if group == "probe" else 0)
                    )
                    record["payment_present"] = True
                    record["business_order_no"] = order["order_no"]
                    record["amount"] = slot_amounts[slot]
                    record["currency"] = CNY
                    record["result"] = SUCCEEDED
                    record["confirmed_at"] = "2026-01-01T00:00:00Z"
                    record["request_id"] = uuid4(index)
                    record["location_present"] = status == 201
                    record["location_ok"] = True
                    records.append(record)
        else:
            index += 1
            record = _base_record(
                role=group, group=group, seq=seq, slot=0,
                order=order, planned_amount=order["amount"],
                started=started, finished=finished,
            )
            record["status"] = 201
            record["payment_id"] = uuid4(1000 + order["seq"] + 20000)
            record["payment_present"] = True
            record["business_order_no"] = order["order_no"]
            record["amount"] = order["amount"]
            record["currency"] = CNY
            record["result"] = SUCCEEDED
            record["confirmed_at"] = "2026-01-01T00:00:00Z"
            record["request_id"] = uuid4(index)
            record["location_present"] = True
            records.append(record)
    return records


def make_summary(
    plan: Mapping[str, Any],
    stage_name: str,
    dropped_present: bool = True,
) -> Dict[str, Any]:
    groups = [group for group in plan["groups"] if group["stage"] == stage_name]
    metrics: Dict[str, Any] = {}
    http_reqs = 0
    iterations = 0
    for group in groups:
        count = group["planned_orders"]
        http_reqs += count * group["requests_per_order"]
        iterations += count
        if group["name"] == "warmup":
            metrics.update({
                "warmup_pair_started": {"count": count},
                "warmup_pair_completed": {"count": count},
                "warmup_request_count": {"count": count * 2},
                "warmup_boundary_skipped": {"count": 0},
            })
        elif group["name"] == "background":
            metrics.update({
                "background_started": {"count": count},
                "background_completed": {"count": count},
                "background_request_count": {"count": count},
                "background_boundary_skipped": {"count": 0},
            })
        elif group["name"] == "probe":
            metrics.update({
                "probe_pair_started": {"count": count},
                "probe_pair_completed": {"count": count},
                "probe_request_count": {"count": count * 2},
                "probe_boundary_skipped": {"count": 0},
            })
    metrics.update({
        "iterations": {"count": iterations},
        "http_reqs": {"count": http_reqs},
    })
    if dropped_present:
        metrics["dropped_iterations"] = {"count": 0}
    return {"schema": "payment-hub.correctness.k6.v1", "stage": stage_name,
            "metrics": metrics}


def make_evidence(
    plan: Mapping[str, Any],
    stage_name: str,
    records: Optional[Sequence[Mapping[str, Any]]] = None,
    summary: Optional[Mapping[str, Any]] = None,
    k6_exit: int = 0,
) -> Dict[str, Any]:
    if records is None:
        records = [record for record in make_records(plan)
                   if record["group"] in {g["name"] for g in plan["groups"]
                                          if g["stage"] == stage_name}]
    if summary is None:
        summary = make_summary(plan, stage_name)
    return {
        "stage": stage_name,
        "summary": dict(summary),
        "records": [dict(record) for record in records],
        "k6_exit": k6_exit,
        "record_parse_errors": 0,
    }


def creation_records(
    plan: Mapping[str, Any],
    records: Sequence[Mapping[str, Any]],
) -> Dict[tuple, Mapping[str, Any]]:
    result: Dict[tuple, Mapping[str, Any]] = {}
    for record in records:
        if record.get("status") == 201:
            result[(record.get("group"), record.get("seq"))] = record
    return result


def planned_creation_amount(order: Mapping[str, Any], record: Mapping[str, Any]) -> Optional[int]:
    slot = record.get("slot")
    slot_amounts = order.get("slot_amounts")
    if isinstance(slot, int) and isinstance(slot_amounts, list) and slot < len(slot_amounts):
        value = slot_amounts[slot]
        return value if isinstance(value, int) and not isinstance(value, bool) else None
    value = order.get("amount")
    return value if isinstance(value, int) and not isinstance(value, bool) else None


def make_db(plan: Mapping[str, Any], records: Sequence[Mapping[str, Any]]) -> Dict[str, Any]:
    created = creation_records(plan, records)
    order_rows = []
    mock_rows = []
    handling_rows = []
    for order in plan["orders"]:
        key = (order["group"], order["seq"])
        record = created.get(key)
        if record is None:
            continue
        amount = planned_creation_amount(order, record)
        index = order["seq"] + (10000 if order["group"] == "probe" else
                                20000 if order["group"] == "background" else 0)
        payment_id = record["payment_id"]
        mock_id = uuid4(30000 + index)
        handling_id = uuid4(40000 + index)
        evidence = {
            "platform_reference_id": payment_id,
            "mock_transaction_id": mock_id,
            "amount": amount,
            "currency": CNY,
            "result": SUCCEEDED,
        }
        order_rows.append({
            "id": payment_id,
            "client_id": plan["client_id"],
            "business_order_no": order["order_no"],
            "amount": amount,
            "currency": CNY,
            "result": SUCCEEDED,
            "mock_transaction_id": mock_id,
            "registered_at": "2026-01-01T00:00:00Z",
            "confirmed_at": "2026-01-01T00:00:00Z",
        })
        mock_rows.append({
            "id": mock_id,
            "platform_reference_id": payment_id,
            "amount": amount,
            "currency": CNY,
            "result": SUCCEEDED,
            "processed_at": "2026-01-01T00:00:00Z",
        })
        handling_rows.append({
            "id": handling_id,
            "payment_order_id": payment_id,
            "request_id": record["request_id"],
            "source": "PAYMENT",
            "observed_at": "2026-01-01T00:00:00Z",
            "evidence": evidence,
            "result_before": "UNKNOWN",
            "result_after": SUCCEEDED,
            "decision": "ACCEPT_CONFIRMATION",
            "reason_code": None,
            "reason_message": None,
        })
    return {
        "schema": "payment-hub.correctness.audit-db.v1",
        "database": plan["database"],
        "user": plan["user"],
        "payment_orders": order_rows,
        "mock_transactions": mock_rows,
        "result_handling_records": handling_rows,
    }
