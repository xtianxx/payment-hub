"""distinct_orders 场景的严格正确性审计。

审计只做比较，不写数据库。输入包括：
- 计划：每个阶段的订单号、金额、币种与顺序号；
- k6 证据：每个阶段的摘要计数和逐迭代记录；
- 数据库快照：audit.sql 对三张表的全量只读快照。

判定原则：
- 计划、HTTP 201 响应、数据库订单逐单严格集合相等；不设百分比容差。
- 计划数、起发数、完成数、实际 HTTP 请求数必须与计划完全一致；k6 丢失调度
  不能只用名义到达率掩盖。
- 每单恰好一条按 platform_reference_id 反向匹配的渠道交易，且恰好一条正确的
  结果处理记录。
- 鲜库中任何计划外订单、额外渠道记录或额外结果处理记录都失败；不是只从正常
  订单向外 JOIN。
- 无响应时可以继续读取数据库证据，但只要 HTTP 集合不完整就不得判通过。
"""

from __future__ import annotations

import re
from collections import defaultdict
from typing import Any, Dict, List, Mapping, Optional, Sequence, Set, Tuple

AUDIT_SCHEMA = "payment-hub.correctness.audit.v1"
K6_SCHEMA = "payment-hub.correctness.k6.v1"
DB_SCHEMA = "payment-hub.correctness.audit-db.v1"

SUCCEEDED = "SUCCEEDED"
UNKNOWN = "UNKNOWN"
PAYMENT_SOURCE = "PAYMENT"
ACCEPT_CONFIRMATION = "ACCEPT_CONFIRMATION"

MAX_SAMPLES = 10
UUID4_RE = re.compile(
    r"^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-4[0-9a-fA-F]{3}-"
    r"[89abAB][0-9a-fA-F]{3}-[0-9a-fA-F]{12}$"
)
EVIDENCE_KEYS = {
    "platform_reference_id",
    "mock_transaction_id",
    "amount",
    "currency",
    "result",
    "differences",
}


def _is_int(value: Any) -> bool:
    return isinstance(value, int) and not isinstance(value, bool)


def _is_uuid4(value: Any) -> bool:
    return isinstance(value, str) and UUID4_RE.fullmatch(value) is not None


class Findings:
    """按 code + stage 聚合异常，样本有上限，避免证据文件失控。"""

    def __init__(self) -> None:
        self._items: Dict[Tuple[str, Optional[str]], Dict[str, Any]] = {}

    def add(
        self,
        code: str,
        stage: Optional[str] = None,
        sample: Optional[str] = None,
        count: int = 1,
    ) -> None:
        if count <= 0:
            return
        key = (code, stage)
        item = self._items.get(key)
        if item is None:
            item = {"code": code, "stage": stage, "count": 0, "samples": []}
            self._items[key] = item
        item["count"] += int(count)
        if sample is not None and len(item["samples"]) < MAX_SAMPLES:
            item["samples"].append(str(sample))

    def __bool__(self) -> bool:
        return bool(self._items)

    def as_list(self) -> List[Dict[str, Any]]:
        return sorted(
            self._items.values(),
            key=lambda item: (item["code"], item["stage"] or ""),
        )


def _index_plan(plan: Mapping[str, Any]) -> Tuple[str, Dict[str, Dict[str, Any]]]:
    """把服务端生成的计划展开为阶段索引；计划由场景 spec 唯一构造。"""
    currency = plan["currency"]
    stages: Dict[str, Dict[str, Any]] = {}
    for raw_stage in plan["stages"]:
        name = raw_stage["name"]
        seq_orders: Dict[int, Dict[str, Any]] = {}
        order_by_no: Dict[str, Dict[str, Any]] = {}
        for order in plan["orders"]:
            if order["stage"] != name:
                continue
            seq_orders[order["seq"]] = order
            order_by_no[order["order_no"]] = order
        stages[name] = {
            "name": name,
            "rate": raw_stage["rate"],
            "duration_s": raw_stage["duration_s"],
            "planned": raw_stage["planned"],
            "seq_orders": seq_orders,
            "order_by_no": order_by_no,
            "order_set": set(order_by_no),
        }
    return currency, stages


def _metric_count(metrics: Any, name: str) -> Optional[int]:
    if not isinstance(metrics, dict):
        return None
    metric = metrics.get(name)
    if not isinstance(metric, dict):
        return None
    value = metric.get("count")
    return value if _is_int(value) else None
def _metric_count(metrics: Any, name: str) -> Optional[int]:
    if not isinstance(metrics, dict):
        return None
    metric = metrics.get(name)
    if not isinstance(metric, dict):
        return None
    value = metric.get("count")
    return value if _is_int(value) else None


def _stage_summary(
    stage: Dict[str, Any],
    evidence: Mapping[str, Any],
    currency: str,
    findings: Findings,
) -> Dict[str, Any]:
    """校验阶段摘要并返回实际指标；摘要只保留计数，不复制计划元数据。"""
    name = stage["name"]
    summary = evidence.get("summary")
    metrics: Any = {}
    metrics_available = False
    if not isinstance(summary, dict):
        findings.add("summary_missing", stage=name)
    else:
        if summary.get("schema") != K6_SCHEMA:
            findings.add("summary_invalid", stage=name)
        if summary.get("stage") != name:
            findings.add("summary_stage_mismatch", stage=name)
        candidate = summary.get("metrics")
        if isinstance(candidate, dict):
            metrics = candidate
            metrics_available = True
        else:
            findings.add("summary_metrics_missing", stage=name)

    k6_exit = evidence.get("k6_exit")
    if k6_exit != 0:
        findings.add("k6_exit_nonzero", stage=name, sample=str(k6_exit))
    try:
        parse_errors = int(evidence.get("record_parse_errors") or 0)
    except (TypeError, ValueError):
        parse_errors = 0
    if parse_errors > 0:
        findings.add("record_parse_error", stage=name, count=parse_errors)

    records = evidence.get("records")
    if records is None:
        findings.add("records_missing", stage=name)
        records = []
    elif not isinstance(records, list):
        findings.add("records_invalid", stage=name)
        records = []

    records_by_seq: Dict[int, Dict[str, Any]] = {}
    for record in records:
        if not isinstance(record, dict):
            findings.add("record_row_invalid", stage=name)
            continue
        seq = record.get("seq")
        if not _is_int(seq):
            findings.add("record_seq_invalid", stage=name)
            continue
        if seq in records_by_seq:
            findings.add("record_duplicate", stage=name, sample=str(seq))
            continue
        records_by_seq[seq] = record

    started = _metric_count(metrics, "payment_iteration_started")
    completed = _metric_count(metrics, "payment_iteration_completed")
    iterations = _metric_count(metrics, "iterations")
    http_reqs = _metric_count(metrics, "http_reqs")
    boundary = _metric_count(metrics, "payment_boundary_skipped")
    planned = stage["planned"]

    if metrics_available:
        if started is None:
            findings.add("metric_missing", stage=name, sample="payment_iteration_started.count")
        if completed is None:
            findings.add("metric_missing", stage=name, sample="payment_iteration_completed.count")
        if iterations is None:
            findings.add("metric_missing", stage=name, sample="iterations.count")
        if http_reqs is None:
            findings.add("metric_missing", stage=name, sample="http_reqs.count")
        if boundary is None:
            if iterations == planned:
                boundary = 0
            else:
                findings.add("metric_missing", stage=name, sample="payment_boundary_skipped.count")

    if started is not None:
        if started < planned:
            findings.add("schedule_missing", stage=name, count=planned - started)
        elif started > planned:
            findings.add("schedule_extra", stage=name, count=started - planned)
    if completed is not None and completed != planned:
        findings.add("completion_mismatch", stage=name, count=abs(completed - planned))
    if iterations is not None:
        expected_scheduler = planned + (boundary if boundary is not None else 0)
        if iterations != expected_scheduler:
            findings.add(
                "iterations_mismatch",
                stage=name,
                count=abs(iterations - expected_scheduler),
            )
    if boundary is not None and boundary > 1:
        findings.add("scheduler_boundary_excess", stage=name, count=boundary - 1)
    if boundary is not None and boundary < 0:
        findings.add("scheduler_boundary_invalid", stage=name)
    if http_reqs is not None and http_reqs != planned:
        findings.add("http_reqs_mismatch", stage=name, count=abs(http_reqs - planned))

    dropped_metric = metrics.get("dropped_iterations") if metrics_available else None
    dropped: Optional[int] = None
    dropped_state = "unavailable" if not metrics_available else "absent"
    if metrics_available:
        if dropped_metric is not None:
            if not isinstance(dropped_metric, dict) or not _is_int(dropped_metric.get("count")):
                dropped_state = "present_malformed"
                findings.add("dropped_metric_malformed", stage=name)
            else:
                dropped = dropped_metric["count"]
                if dropped < 0:
                    dropped_state = "present_malformed"
                    findings.add("dropped_metric_malformed", stage=name)
                elif dropped == 0:
                    dropped_state = "reported_zero"
                else:
                    dropped_state = "reported_positive"
                    findings.add("schedule_dropped", stage=name, count=dropped)
        else:
            if (started == planned and completed == planned and
                    len(records_by_seq) == planned and parse_errors == 0 and
                    iterations == planned + (boundary or 0)):
                dropped = 0
                dropped_state = "absent_inferred_zero"
            else:
                dropped_state = "absent_not_accepted"
                findings.add("dropped_metric_absent_not_accepted", stage=name)

    expected_records = started if started is not None else planned
    if len(records_by_seq) != expected_records:
        findings.add(
            "record_count_mismatch",
            stage=name,
            count=abs(len(records_by_seq) - expected_records),
        )

    stage_seq_orders = stage["seq_orders"]
    for seq in sorted(records_by_seq):
        if seq not in stage_seq_orders:
            findings.add("record_unexpected", stage=name, sample=str(seq))
        else:
            expected_no = stage_seq_orders[seq]["order_no"]
            if records_by_seq[seq].get("order_no") != expected_no:
                findings.add("record_order_mismatch", stage=name, sample=str(seq))

    http_orders: Set[str] = set()
    http_by_order: Dict[str, Dict[str, Any]] = {}
    for record in records_by_seq.values():
        if record.get("status") == 201 and isinstance(record.get("order_no"), str):
            order_no = record["order_no"]
            http_orders.add(order_no)
            http_by_order.setdefault(order_no, record)

    expected_orders = stage["order_set"]
    for order_no in sorted(expected_orders - http_orders):
        findings.add("http_missing", stage=name, sample=order_no)
    for order_no in sorted(http_orders - expected_orders):
        findings.add("http_extra", stage=name, sample=order_no)

    http_ok: Set[str] = set()
    for seq in sorted(stage_seq_orders):
        expected = stage_seq_orders[seq]
        order_no = expected["order_no"]
        record = records_by_seq.get(seq)
        if record is None:
            continue
        status = record.get("status")
        if status != 201:
            findings.add("http_status", stage=name, sample=f"{order_no}:{status}")
            if status == 0 or record.get("response_received") is not True:
                findings.add("http_response_missing", stage=name, sample=order_no)
            continue

        ok = True

        def check(condition: bool, code: str, sample: str = order_no) -> None:
            nonlocal ok
            if not condition:
                findings.add(code, stage=name, sample=sample)
                ok = False

        check(record.get("response_received") is True, "http_response_missing")
        check(record.get("parse_ok") is True, "http_body_invalid")
        check(record.get("business_order_no") == order_no, "http_business_order_mismatch")
        check(record.get("amount") == expected["amount"], "http_amount_mismatch")
        check(record.get("currency") == currency, "http_currency_mismatch")
        check(record.get("result") == SUCCEEDED, "http_result_mismatch")
        check(isinstance(record.get("confirmed_at"), str) and bool(record.get("confirmed_at")),
              "http_confirmed_missing")
        check(_is_uuid4(record.get("payment_id")), "http_payment_id_invalid")
        check(_is_uuid4(record.get("request_id")), "http_request_id_invalid")
        check(record.get("has_issues") is False, "http_issues")
        check(record.get("business_error_code") is None, "http_business_error")
        check(record.get("transport_error_code") is None, "http_transport_error")
        if ok:
            http_ok.add(order_no)

    report = {
        "name": name,
        "planned": planned,
        "rate": stage["rate"],
        "duration_s": stage["duration_s"],
        "started": started,
        "completed": completed,
        "iterations": iterations,
        "boundary_skipped": boundary,
        "http_reqs": http_reqs,
        "dropped": dropped,
        "dropped_state": dropped_state,
        "record_count": len(records_by_seq),
        "http_201": len(http_orders),
        "http_ok": len(http_ok),
        "k6_exit": k6_exit,
    }
    return {
        "report": report,
        "records_by_seq": records_by_seq,
        "http_orders": http_orders,
        "http_by_order": http_by_order,
        "http_ok": http_ok,
    }


def _empty_report(
    plan: Mapping[str, Any],
    findings: Findings,
    counts: Optional[Mapping[str, Any]] = None,
    stages: Optional[Sequence[Mapping[str, Any]]] = None,
    expected_stages: Optional[Sequence[str]] = None,
) -> Dict[str, Any]:
    return {
        "schema": AUDIT_SCHEMA,
        "status": "fail" if findings else "pass",
        "run_id": plan.get("run_id"),
        "scenario": plan.get("scenario"),
        "expected_stages": list(expected_stages or []),
        "counts": dict(counts or {}),
        "stages": list(stages or []),
        "findings": findings.as_list(),
    }


def audit(
    plan: Mapping[str, Any],
    db: Any,
    stage_evidence: Optional[Sequence[Mapping[str, Any]]],
    expected_stages: Optional[Sequence[str]] = None,
) -> Dict[str, Any]:
    """执行完整审计并返回可序列化的报告。"""
    findings = Findings()
    currency, stages = _index_plan(plan)

    # 数据库快照必须来自计划声明的库；避免把查询静默指向其他业务库。
    if not isinstance(db, dict) or db.get("schema") != DB_SCHEMA:
        findings.add("db_snapshot_invalid")
        return _empty_report(plan, findings, expected_stages=expected_stages)
    if db.get("database") != plan["database"] or db.get("user") != plan["user"]:
        findings.add("db_identity_mismatch")
        return _empty_report(plan, findings, expected_stages=expected_stages)
    for table in ("payment_orders", "mock_transactions", "result_handling_records"):
        if not isinstance(db.get(table), list):
            findings.add("db_snapshot_invalid", sample=table)
            return _empty_report(plan, findings, expected_stages=expected_stages)

    db_orders_raw: List[Any] = db["payment_orders"]
    db_mocks_raw: List[Any] = db["mock_transactions"]
    db_handling_raw: List[Any] = db["result_handling_records"]

    if expected_stages is None:
        expected_stages = [
            evidence.get("stage") for evidence in (stage_evidence or [])
            if isinstance(evidence, dict) and isinstance(evidence.get("stage"), str)
        ]
    if not isinstance(expected_stages, (list, tuple)) or not expected_stages:
        findings.add("expected_stages_empty")
        return _empty_report(plan, findings, expected_stages=expected_stages)
    expected: List[str] = []
    for name in expected_stages:
        if not isinstance(name, str) or name not in stages:
            findings.add("stage_unknown", sample=str(name))
            continue
        if name not in expected:
            expected.append(name)
    if not expected:
        return _empty_report(plan, findings, expected_stages=expected)

    evidence_by_stage: Dict[str, Mapping[str, Any]] = {}
    for evidence in stage_evidence or []:
        if not isinstance(evidence, dict):
            findings.add("stage_evidence_invalid")
            continue
        name = evidence.get("stage")
        if not isinstance(name, str) or name not in stages:
            findings.add("stage_unknown", sample=str(name))
            continue
        if name not in expected:
            findings.add("stage_unexpected", sample=name)
            continue
        if name in evidence_by_stage:
            findings.add("stage_evidence_duplicate", sample=name)
            continue
        evidence_by_stage[name] = evidence

    attempted = [name for name in expected if name in evidence_by_stage]
    expected_by_no: Dict[str, Dict[str, Any]] = {}
    for name in attempted:
        expected_by_no.update(stages[name]["order_by_no"])
    expected_set = set(expected_by_no)

    stage_results: Dict[str, Dict[str, Any]] = {}
    stage_reports: List[Dict[str, Any]] = []
    for name in expected:
        stage = stages[name]
        evidence = evidence_by_stage.get(name)
        if evidence is None:
            findings.add("stage_not_run", stage=name)
            stage_reports.append({
                "name": name,
                "planned": stage["planned"],
                "rate": stage["rate"],
                "duration_s": stage["duration_s"],
                "started": None,
                "completed": None,
                "iterations": None,
                "boundary_skipped": None,
                "http_reqs": None,
                "dropped": None,
                "dropped_state": "not_run",
                "record_count": 0,
                "http_201": 0,
                "http_ok": 0,
                "k6_exit": None,
            })
            continue
        result = _stage_summary(stage, evidence, currency, findings)
        stage_results[name] = result
        stage_reports.append(result["report"])

    # ---------- 数据库订单：全表集合与逐单字段 ----------
    # ---------- 数据库订单：全表集合与逐单字段 ----------
    db_by_no: Dict[str, Dict[str, Any]] = {}
    for row in db_orders_raw:
        if not isinstance(row, dict):
            findings.add("db_order_row_invalid")
            continue
        order_no = row.get("business_order_no")
        if not isinstance(order_no, str):
            findings.add("db_order_number_invalid")
            continue
        if order_no in db_by_no:
            findings.add("db_order_duplicate", sample=order_no)
            continue
        db_by_no[order_no] = row
    if len(db_by_no) != len(db_orders_raw):
        findings.add("db_order_count_mismatch", count=abs(len(db_orders_raw) - len(db_by_no)))
    db_set = set(db_by_no)

    for order_no in sorted(expected_set - db_set):
        findings.add("db_missing", stage=expected_by_no[order_no]["stage"], sample=order_no)
    for order_no in sorted(db_set - expected_set):
        findings.add("db_extra", sample=order_no)
    if len(db_by_no) != len(expected_set):
        findings.add("db_count_mismatch", count=abs(len(db_by_no) - len(expected_set)))

    db_ids: Dict[str, str] = {}
    for order_no, row in db_by_no.items():
        order_id = row.get("id")
        if not _is_uuid4(order_id):
            findings.add("db_payment_id_invalid", sample=order_no)
        elif order_id in db_ids:
            findings.add("db_payment_id_duplicate", sample=order_id)
        else:
            db_ids[order_id] = order_no

    http_by_order_all: Dict[str, Dict[str, Any]] = {}
    http_orders_all: Set[str] = set()
    http_ok_all: Set[str] = set()
    for name, result in stage_results.items():
        http_by_order_all.update(result["http_by_order"])
        http_orders_all.update(result["http_orders"])
        http_ok_all.update(result["http_ok"])

    seen_payment_ids: Dict[str, str] = {}
    for name, result in stage_results.items():
        for record in result["records_by_seq"].values():
            if record.get("status") != 201:
                continue
            payment_id = record.get("payment_id")
            if not _is_uuid4(payment_id):
                continue
            order_no = record.get("order_no") if isinstance(record.get("order_no"), str) else ""
            if payment_id in seen_payment_ids:
                findings.add(
                    "http_payment_id_duplicate",
                    stage=name,
                    sample=f"{payment_id}:{seen_payment_ids[payment_id]}:{order_no}",
                )
            else:
                seen_payment_ids[payment_id] = order_no

    for order_no, expected_order in expected_by_no.items():
        row = db_by_no.get(order_no)
        if row is None:
            continue
        stage_name = expected_order["stage"]
        order_id = row.get("id")
        if _is_uuid4(order_id):
            db_ids.setdefault(order_id, order_no)
        if row.get("client_id") != plan["client_id"]:
            findings.add("db_client_mismatch", stage=stage_name, sample=order_no)
        if row.get("amount") != expected_order["amount"]:
            findings.add("db_amount_mismatch", stage=stage_name, sample=order_no)
        if row.get("currency") != currency:
            findings.add("db_currency_mismatch", stage=stage_name, sample=order_no)
        if row.get("result") != SUCCEEDED:
            findings.add("db_result_mismatch", stage=stage_name, sample=order_no)
        if not (isinstance(row.get("confirmed_at"), str) and row.get("confirmed_at")):
            findings.add("db_confirmed_missing", stage=stage_name, sample=order_no)
        if not (isinstance(row.get("registered_at"), str) and row.get("registered_at")):
            findings.add("db_registered_missing", stage=stage_name, sample=order_no)
        http_record = http_by_order_all.get(order_no)
        if http_record is not None and _is_uuid4(http_record.get("payment_id")):
            if order_id != http_record["payment_id"]:
                findings.add("db_payment_id_mismatch", stage=stage_name, sample=order_no)
        if not isinstance(row.get("mock_transaction_id"), str):
            findings.add("db_mock_link_missing", stage=stage_name, sample=order_no)

    # 计划与 HTTP 的逐阶段比较已在 _stage_summary 中完成；这里显式比较
    # HTTP 与数据库，避免出现“计划、HTTP、DB 两两相等”的遗漏。
    for order_no in sorted(http_orders_all - db_set):
        findings.add("http_db_missing", sample=order_no)
    for order_no in sorted(db_set - http_orders_all):
        findings.add("http_db_extra", sample=order_no)

    # ---------- 渠道交易：按 platform_reference_id 反向核对 ----------
    db_order_ids = set(db_ids.keys())
    mocks_by_id: Dict[str, Dict[str, Any]] = {}
    mocks_by_ref: Dict[str, List[Dict[str, Any]]] = defaultdict(list)
    for mock in db_mocks_raw:
        if not isinstance(mock, dict):
            findings.add("channel_row_invalid")
            continue
        mock_id = mock.get("id")
        reference = mock.get("platform_reference_id")
        if not _is_uuid4(mock_id) or not _is_uuid4(reference):
            findings.add("channel_id_invalid")
            continue
        if mock_id in mocks_by_id:
            findings.add("channel_duplicate", sample=mock_id)
            continue
        mocks_by_id[mock_id] = mock
        mocks_by_ref[reference].append(mock)
    if len(mocks_by_id) != len(db_mocks_raw):
        findings.add("channel_row_count_mismatch", count=abs(len(db_mocks_raw) - len(mocks_by_id)))
    if len(mocks_by_id) != len(expected_set):
        findings.add("channel_count_mismatch", count=abs(len(mocks_by_id) - len(expected_set)))

    referenced_mock_ids: Set[str] = set()
    for order_no, expected_order in expected_by_no.items():
        row = db_by_no.get(order_no)
        if row is None:
            continue
        stage_name = expected_order["stage"]
        order_id = row.get("id")
        if not _is_uuid4(order_id):
            continue
        mock_id = row.get("mock_transaction_id")
        if not isinstance(mock_id, str) or not _is_uuid4(mock_id):
            findings.add("channel_missing", stage=stage_name, sample=order_no)
            continue
        mock = mocks_by_id.get(mock_id)
        if mock is None:
            findings.add("channel_missing", stage=stage_name, sample=order_no)
            continue
        refs = mocks_by_ref.get(order_id, [])
        if not refs:
            findings.add("channel_missing", stage=stage_name, sample=order_no)
        elif len(refs) > 1:
            findings.add("channel_duplicate", stage=stage_name, sample=order_id)
        elif refs[0].get("id") != mock_id:
            findings.add("channel_link_mismatch", stage=stage_name, sample=order_no)
        if mock.get("platform_reference_id") != order_id:
            findings.add("channel_reference_mismatch", stage=stage_name, sample=order_no)
        if mock.get("amount") != expected_order["amount"]:
            findings.add("channel_amount_mismatch", stage=stage_name, sample=order_no)
        if mock.get("currency") != currency:
            findings.add("channel_currency_mismatch", stage=stage_name, sample=order_no)
        if mock.get("result") != SUCCEEDED:
            findings.add("channel_result_mismatch", stage=stage_name, sample=order_no)
        referenced_mock_ids.add(mock_id)

    for mock_id, mock in mocks_by_id.items():
        reference = mock.get("platform_reference_id")
        if reference not in db_order_ids:
            findings.add("channel_orphan", sample=mock_id)
        elif mock_id not in referenced_mock_ids:
            findings.add("channel_link_mismatch", sample=mock_id)

    # ---------- 结果处理记录：每单恰好一条且字段正确 ----------
    handling_by_order: Dict[str, List[Dict[str, Any]]] = defaultdict(list)
    for record in db_handling_raw:
        if not isinstance(record, dict):
            findings.add("handling_row_invalid")
            continue
        order_id = record.get("payment_order_id")
        if not _is_uuid4(order_id):
            findings.add("handling_order_id_invalid", sample=str(order_id))
            continue
        handling_by_order[order_id].append(record)
    if len(db_handling_raw) != len(expected_set):
        findings.add("handling_count_mismatch", count=abs(len(db_handling_raw) - len(expected_set)))

    for order_no, expected_order in expected_by_no.items():
        row = db_by_no.get(order_no)
        if row is None:
            continue
        stage_name = expected_order["stage"]
        order_id = row.get("id")
        if not _is_uuid4(order_id):
            continue
        records = handling_by_order.get(order_id, [])
        if not records:
            findings.add("handling_missing", stage=stage_name, sample=order_no)
            continue
        if len(records) > 1:
            findings.add("handling_extra", stage=stage_name, count=len(records) - 1,
                         sample=order_no)
        record = records[0]
        ok = True

        def check(condition: bool, code: str, sample: str = order_no) -> None:
            nonlocal ok
            if not condition:
                findings.add(code, stage=stage_name, sample=sample)
                ok = False

        check(record.get("source") == PAYMENT_SOURCE, "handling_source_mismatch")
        check(record.get("result_before") == UNKNOWN, "handling_result_before_mismatch")
        check(record.get("result_after") == SUCCEEDED, "handling_result_after_mismatch")
        check(record.get("decision") == ACCEPT_CONFIRMATION, "handling_decision_mismatch")
        check(isinstance(record.get("observed_at"), str) and bool(record.get("observed_at")),
              "handling_observed_at_missing")
        check(record.get("reason_code") is None, "handling_reason_code_present")
        check(record.get("reason_message") is None, "handling_reason_message_present")
        check(_is_uuid4(record.get("request_id")), "handling_request_id_invalid")
        http_record = http_by_order_all.get(order_no)
        if http_record is not None and _is_uuid4(http_record.get("request_id")):
            check(record.get("request_id") == http_record["request_id"],
                  "handling_request_mismatch")

        evidence = record.get("evidence")
        if not isinstance(evidence, dict):
            check(False, "handling_evidence_mismatch")
        else:
            if set(evidence.keys()) - EVIDENCE_KEYS:
                check(False, "handling_evidence_keys")
            check(evidence.get("platform_reference_id") == order_id,
                  "handling_evidence_reference")
            check(evidence.get("mock_transaction_id") == row.get("mock_transaction_id"),
                  "handling_evidence_mock")
            check(evidence.get("amount") == expected_order["amount"],
                  "handling_evidence_amount")
            check(evidence.get("currency") == currency,
                  "handling_evidence_currency")
            check(evidence.get("result") == SUCCEEDED, "handling_evidence_result")
            differences = evidence.get("differences")
            check(differences is None or differences == [], "handling_evidence_differences")

    for record in db_handling_raw:
        if not isinstance(record, dict):
            continue
        order_id = record.get("payment_order_id")
        if _is_uuid4(order_id) and order_id not in db_order_ids:
            findings.add("handling_orphan", sample=order_id)

    # 阶段报告补充数据库与渠道/结果记录计数。
    for report in stage_reports:
        name = report["name"]
        stage_order_set = stages[name]["order_set"]
        stage_ids = {
            db_by_no[order_no].get("id")
            for order_no in stage_order_set
            if order_no in db_by_no and _is_uuid4(db_by_no[order_no].get("id"))
        }
        report["db_orders"] = len(stage_order_set & db_set)
        report["http_201"] = len(stage_order_set & http_orders_all)
        report["http_ok"] = len(stage_order_set & http_ok_all)
        report["mock_transactions"] = sum(
            1 for mock in mocks_by_id.values()
            if mock.get("platform_reference_id") in stage_ids
        )
        report["handling_records"] = sum(
            1 for record in db_handling_raw
            if isinstance(record, dict) and record.get("payment_order_id") in stage_ids
        )

    counts = {
        "expected_orders": len(expected_set),
        "http_201": len(http_orders_all),
        "http_ok": len(http_ok_all),
        "db_orders": len(db_by_no),
        "db_orders_in_plan": len(db_set & expected_set),
        "mock_transactions": len(mocks_by_id),
        "handling_records": len(db_handling_raw),
        "missing_db_orders": len(expected_set - db_set),
        "extra_db_orders": len(db_set - expected_set),
        "missing_http_orders": len(expected_set - http_orders_all),
        "extra_http_orders": len(http_orders_all - expected_set),
        "boundary_skipped": sum(
            int(report.get("boundary_skipped") or 0) for report in stage_reports
        ),
    }
    return _empty_report(plan, findings, counts=counts, stages=stage_reports,
                         expected_stages=expected)
