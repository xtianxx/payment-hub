"""distinct_orders 审计测试的确定性夹具。

这里只构造最小计划、k6 逐迭代记录和数据库快照，不启动应用或 k6。
真实数据库反例测试会把夹具写入一个一次性 PostgreSQL 容器，再执行 audit.sql。
"""

from __future__ import annotations

import json
import uuid
from typing import Any, Dict, List, Mapping, Optional, Sequence

CNY = "CNY"
SUCCEEDED = "SUCCEEDED"
PLAN_SCHEMA = "payment-hub.correctness.plan.v1"
K6_SCHEMA = "payment-hub.correctness.k6.v1"
DB_SCHEMA = "payment-hub.correctness.audit-db.v1"

DEFAULT_AMOUNTS = [100, 101, 102, 103]
DEFAULT_PREFIX = "c50a1b2c3d4e"
DEFAULT_DATABASE = "payment_correctness_test"
DEFAULT_USER = "phc_test"
DEFAULT_CLIENT = "correctness-test"


def uuid4(index: int) -> str:
    return str(uuid.UUID(f"00000000-0000-4000-8000-{index:012x}"))


def stage_index(plan: Mapping[str, Any], stage_name: str) -> int:
    for index, stage in enumerate(plan["stages"]):
        if stage["name"] == stage_name:
            return index
    raise KeyError(stage_name)


def order_index(plan: Mapping[str, Any], order: Mapping[str, Any]) -> int:
    return stage_index(plan, order["stage"]) * 1000 + int(order["seq"])


def payment_id_for(plan: Mapping[str, Any], order: Mapping[str, Any]) -> str:
    return uuid4(1000 + order_index(plan, order))


def request_id_for(plan: Mapping[str, Any], order: Mapping[str, Any]) -> str:
    return uuid4(2000 + order_index(plan, order))


def mock_id_for(plan: Mapping[str, Any], order: Mapping[str, Any]) -> str:
    return uuid4(3000 + order_index(plan, order))


def handling_id_for(plan: Mapping[str, Any], order: Mapping[str, Any]) -> str:
    return uuid4(4000 + order_index(plan, order))


def make_plan(
    order_count: int = 4,
    rate: int = 1,
    duration_s: int = 4,
    stage_name: str = "r50",
    prefix: str = DEFAULT_PREFIX,
    amounts: Optional[Sequence[int]] = None,
    database: str = DEFAULT_DATABASE,
    user: str = DEFAULT_USER,
    client_id: str = DEFAULT_CLIENT,
) -> Dict[str, Any]:
    if order_count != rate * duration_s:
        raise ValueError("order_count must equal rate * duration_s")
    plan_amounts = list(amounts or DEFAULT_AMOUNTS)
    orders = []
    for seq in range(order_count):
        orders.append({
            "stage": stage_name,
            "seq": seq,
            "order_no": prefix + f"{seq:08d}",
            "amount": plan_amounts[seq % len(plan_amounts)],
            "currency": CNY,
        })
    return {
        "schema": PLAN_SCHEMA,
        "run_id": "a1b2c3d4e5f6",
        "scenario": "distinct_orders",
        "client_id": client_id,
        "database": database,
        "user": user,
        "currency": CNY,
        "amounts": plan_amounts,
        "stages": [{
            "name": stage_name,
            "rate": rate,
            "duration_s": duration_s,
            "planned": order_count,
            "prefix": prefix,
            "pre_vus": 2,
            "max_vus": 4,
        }],
        "orders": orders,
    }


def make_records(plan: Mapping[str, Any], stage_name: str) -> List[Dict[str, Any]]:
    records = []
    for order in plan["orders"]:
        if order["stage"] != stage_name:
            continue
        records.append({
            "seq": order["seq"],
            "order_no": order["order_no"],
            "status": 201,
            "response_received": True,
            "parse_ok": True,
            "business_order_no": order["order_no"],
            "payment_id": payment_id_for(plan, order),
            "amount": order["amount"],
            "currency": CNY,
            "result": SUCCEEDED,
            "confirmed_at": "2026-01-01T00:00:00Z",
            "request_id": request_id_for(plan, order),
            "has_issues": False,
            "business_error_code": None,
            "transport_error_code": None,
        })
    return records


def make_summary(
    plan: Mapping[str, Any],
    stage_name: str,
    dropped_present: bool = True,
    boundary_skipped: int = 0,
) -> Dict[str, Any]:
    orders = [order for order in plan["orders"] if order["stage"] == stage_name]
    planned = len(orders)
    metrics: Dict[str, Any] = {
        "iterations": {"count": planned + boundary_skipped},
        "http_reqs": {"count": planned},
        "payment_iteration_started": {"count": planned},
        "payment_iteration_completed": {"count": planned},
        "payment_boundary_skipped": {"count": boundary_skipped},
    }
    if dropped_present:
        metrics["dropped_iterations"] = {"count": 0}
    return {
        "schema": K6_SCHEMA,
        "stage": stage_name,
        "metrics": metrics,
    }


def make_evidence(
    plan: Mapping[str, Any],
    stage_name: str,
    records: Optional[Sequence[Mapping[str, Any]]] = None,
    summary: Optional[Mapping[str, Any]] = None,
    k6_exit: int = 0,
    parse_errors: int = 0,
) -> Dict[str, Any]:
    if records is None:
        records = make_records(plan, stage_name)
    if summary is None:
        summary = make_summary(plan, stage_name)
    return {
        "stage": stage_name,
        "summary": dict(summary),
        "records": [dict(record) for record in records],
        "k6_exit": k6_exit,
        "record_parse_errors": parse_errors,
    }


def _db_bundle(
    plan: Mapping[str, Any],
    order: Mapping[str, Any],
    amount: Optional[int] = None,
) -> Dict[str, Any]:
    payment_id = payment_id_for(plan, order)
    mock_id = mock_id_for(plan, order)
    request_id = request_id_for(plan, order)
    effective_amount = order["amount"] if amount is None else amount
    evidence = {
        "platform_reference_id": payment_id,
        "mock_transaction_id": mock_id,
        "amount": effective_amount,
        "currency": CNY,
        "result": SUCCEEDED,
    }
    return {
        "order": {
            "id": payment_id,
            "client_id": plan["client_id"],
            "business_order_no": order["order_no"],
            "amount": effective_amount,
            "currency": CNY,
            "result": SUCCEEDED,
            "mock_transaction_id": mock_id,
            "registered_at": "2026-01-01T00:00:00Z",
            "confirmed_at": "2026-01-01T00:00:00Z",
        },
        "mock": {
            "id": mock_id,
            "platform_reference_id": payment_id,
            "amount": effective_amount,
            "currency": CNY,
            "result": SUCCEEDED,
            "processed_at": "2026-01-01T00:00:00Z",
        },
        "handling": {
            "id": handling_id_for(plan, order),
            "payment_order_id": payment_id,
            "request_id": request_id,
            "source": "PAYMENT",
            "observed_at": "2026-01-01T00:00:00Z",
            "evidence": evidence,
            "result_before": "UNKNOWN",
            "result_after": SUCCEEDED,
            "decision": "ACCEPT_CONFIRMATION",
            "reason_code": None,
            "reason_message": None,
        },
    }


def make_db(
    plan: Mapping[str, Any],
    stage_names: Optional[Sequence[str]] = None,
) -> Dict[str, Any]:
    selected = set(stage_names or [stage["name"] for stage in plan["stages"]])
    orders: List[Dict[str, Any]] = []
    mocks: List[Dict[str, Any]] = []
    handling: List[Dict[str, Any]] = []
    for order in plan["orders"]:
        if order["stage"] not in selected:
            continue
        bundle = _db_bundle(plan, order)
        orders.append(bundle["order"])
        mocks.append(bundle["mock"])
        handling.append(bundle["handling"])
    return {
        "schema": DB_SCHEMA,
        "database": plan["database"],
        "user": plan["user"],
        "payment_orders": orders,
        "mock_transactions": mocks,
        "result_handling_records": handling,
    }


def swap_amounts(db: Dict[str, Any], first_order_no: str, second_order_no: str) -> None:
    first = next(row for row in db["payment_orders"] if row["business_order_no"] == first_order_no)
    second = next(row for row in db["payment_orders"] if row["business_order_no"] == second_order_no)
    first_amount = first["amount"]
    second_amount = second["amount"]
    first["amount"] = second_amount
    second["amount"] = first_amount
    for mock in db["mock_transactions"]:
        if mock["platform_reference_id"] == first["id"]:
            mock["amount"] = first["amount"]
        elif mock["platform_reference_id"] == second["id"]:
            mock["amount"] = second["amount"]
    for record in db["result_handling_records"]:
        if record["payment_order_id"] == first["id"]:
            record["evidence"]["amount"] = first["amount"]
        elif record["payment_order_id"] == second["id"]:
            record["evidence"]["amount"] = second["amount"]


def add_extra_channel(db: Dict[str, Any]) -> None:
    db["mock_transactions"].append({
        "id": uuid4(6001),
        "platform_reference_id": uuid4(6002),
        "amount": 100,
        "currency": CNY,
        "result": SUCCEEDED,
        "processed_at": "2026-01-01T00:00:00Z",
    })


def replace_one_with_extra_order(
    plan: Mapping[str, Any],
    db: Dict[str, Any],
    replace_order_no: Optional[str] = None,
) -> None:
    """删除一个计划订单的三条记录，并以计划外订单补齐同样行数。"""
    order_no = replace_order_no or plan["orders"][0]["order_no"]
    victim = next(row for row in db["payment_orders"] if row["business_order_no"] == order_no)
    victim_id = victim["id"]
    db["payment_orders"] = [row for row in db["payment_orders"] if row["id"] != victim_id]
    db["mock_transactions"] = [
        row for row in db["mock_transactions"] if row["platform_reference_id"] != victim_id
    ]
    db["result_handling_records"] = [
        row for row in db["result_handling_records"] if row["payment_order_id"] != victim_id
    ]

    stage = next(stage for stage in plan["stages"] if stage["name"] == plan["orders"][0]["stage"])
    extra_order_no = stage["prefix"] + "99999999"
    extra_payment_id = uuid4(5001)
    extra_mock_id = uuid4(5002)
    extra_request_id = uuid4(5003)
    extra_amount = 100
    evidence = {
        "platform_reference_id": extra_payment_id,
        "mock_transaction_id": extra_mock_id,
        "amount": extra_amount,
        "currency": CNY,
        "result": SUCCEEDED,
    }
    db["payment_orders"].append({
        "id": extra_payment_id,
        "client_id": plan["client_id"],
        "business_order_no": extra_order_no,
        "amount": extra_amount,
        "currency": CNY,
        "result": SUCCEEDED,
        "mock_transaction_id": extra_mock_id,
        "registered_at": "2026-01-01T00:00:00Z",
        "confirmed_at": "2026-01-01T00:00:00Z",
    })
    db["mock_transactions"].append({
        "id": extra_mock_id,
        "platform_reference_id": extra_payment_id,
        "amount": extra_amount,
        "currency": CNY,
        "result": SUCCEEDED,
        "processed_at": "2026-01-01T00:00:00Z",
    })
    db["result_handling_records"].append({
        "id": uuid4(5004),
        "payment_order_id": extra_payment_id,
        "request_id": extra_request_id,
        "source": "PAYMENT",
        "observed_at": "2026-01-01T00:00:00Z",
        "evidence": evidence,
        "result_before": "UNKNOWN",
        "result_after": SUCCEEDED,
        "decision": "ACCEPT_CONFIRMATION",
        "reason_code": None,
        "reason_message": None,
    })


def _sql_quote(value: Any) -> str:
    if value is None:
        return "NULL"
    return "'" + str(value).replace("'", "''") + "'"


def _sql_json(value: Any) -> str:
    text = json.dumps(value, separators=(",", ":"), sort_keys=True)
    return _sql_quote(text) + "::jsonb"


def insert_db_sql(db: Mapping[str, Any]) -> str:
    lines = [
        "TRUNCATE result_handling_records, mock_transactions, payment_orders;",
    ]
    for row in db["payment_orders"]:
        lines.append(
            "INSERT INTO payment_orders "
            "(id, client_id, business_order_no, amount, currency, result, "
            " mock_transaction_id, registered_at, confirmed_at) VALUES ("
            f"{_sql_quote(row['id'])}, {_sql_quote(row['client_id'])}, "
            f"{_sql_quote(row['business_order_no'])}, {int(row['amount'])}, "
            f"{_sql_quote(row['currency'])}, {_sql_quote(row['result'])}, "
            f"{_sql_quote(row['mock_transaction_id'])}, "
            f"{_sql_quote(row['registered_at'])}, {_sql_quote(row['confirmed_at'])});"
        )
    for row in db["mock_transactions"]:
        lines.append(
            "INSERT INTO mock_transactions "
            "(id, platform_reference_id, amount, currency, result, processed_at) VALUES ("
            f"{_sql_quote(row['id'])}, {_sql_quote(row['platform_reference_id'])}, "
            f"{int(row['amount'])}, {_sql_quote(row['currency'])}, "
            f"{_sql_quote(row['result'])}, {_sql_quote(row['processed_at'])});"
        )
    for row in db["result_handling_records"]:
        lines.append(
            "INSERT INTO result_handling_records "
            "(id, payment_order_id, request_id, source, observed_at, evidence, "
            " result_before, result_after, decision, reason_code, reason_message) VALUES ("
            f"{_sql_quote(row['id'])}, {_sql_quote(row['payment_order_id'])}, "
            f"{_sql_quote(row['request_id'])}, {_sql_quote(row['source'])}, "
            f"{_sql_quote(row['observed_at'])}, {_sql_json(row['evidence'])}, "
            f"{_sql_quote(row['result_before'])}, {_sql_quote(row['result_after'])}, "
            f"{_sql_quote(row['decision'])}, {_sql_quote(row['reason_code'])}, "
            f"{_sql_quote(row['reason_message'])});"
        )
    return "\n".join(lines) + "\n"
