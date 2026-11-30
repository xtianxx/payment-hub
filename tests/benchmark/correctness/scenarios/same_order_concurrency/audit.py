"""同单同参并发场景的审计。

分层：
1. 组层：校验每个实际 k6 阶段的角色计数、逐单/逐对响应、200/201 集合、
   request_id/payment_id 唯一性、200 UNKNOWN/SUCCEEDED 分布，以及 mixed 阶段
   背景与探针的实际时间窗重叠。
2. 创建投影：为每个订单只投影 201 创建响应和既有 plan order，复用
   distinct_orders.audit 的严格 DB/渠道/处理记录审计；不复制那部分大模块。
3. 阶段顺序：warmup 必须早于 mixed；第一阶段失败由 run_correctness 停止。
"""

from __future__ import annotations

import sys
from collections import defaultdict
from pathlib import Path
from typing import Any, Dict, List, Mapping, Optional, Sequence, Tuple

try:
    from scenarios.distinct_orders import audit as strict_audit
except ImportError:  # 允许从场景目录直接运行聚焦测试
    sys.path.insert(0, str(Path(__file__).resolve().parents[2]))
    from scenarios.distinct_orders import audit as strict_audit

AUDIT_SCHEMA = "payment-hub.correctness.audit.v1"
K6_SCHEMA = strict_audit.K6_SCHEMA
Findings = strict_audit.Findings
SUCCEEDED = "SUCCEEDED"
UNKNOWN = "UNKNOWN"
PAYMENT_CONFLICT = "PAYMENT_CONFLICT"
HTTP_CONFLICT = 409
PAIR_MODE_SAME = "same_params"
PAIR_MODE_CONFLICT = "amount_conflict"


def _is_int(value: Any) -> bool:
    return isinstance(value, int) and not isinstance(value, bool)


def _is_uuid4(value: Any) -> bool:
    return strict_audit._is_uuid4(value)


def _count(metrics: Any, name: str) -> Optional[int]:
    if not isinstance(metrics, dict):
        return None
    metric = metrics.get(name)
    if not isinstance(metric, dict):
        return None
    value = metric.get("count")
    return value if _is_int(value) else None


def _index_plan(plan: Mapping[str, Any]) -> Tuple[Dict[str, Dict[str, Any]], Dict[str, List[str]]]:
    groups: Dict[str, Dict[str, Any]] = {}
    for raw_group in plan["groups"]:
        name = raw_group["name"]
        order_by_seq: Dict[int, Dict[str, Any]] = {}
        for order in plan["orders"]:
            if order["group"] == name:
                order_by_seq[order["seq"]] = order
        groups[name] = {
            "name": name,
            "stage": raw_group["stage"],
            "planned_orders": raw_group["planned_orders"],
            "requests_per_order": raw_group["requests_per_order"],
            "rate": raw_group["rate"],
            "duration_s": raw_group["duration_s"],
            "prefix": raw_group["prefix"],
            "order_by_seq": order_by_seq,
        }
    stage_groups: Dict[str, List[str]] = defaultdict(list)
    for group in groups.values():
        stage_groups[group["stage"]].append(group["name"])
    return groups, stage_groups


def _stage_metrics(
    stage_name: str,
    evidence: Mapping[str, Any],
    findings: Findings,
) -> Optional[Dict[str, Any]]:
    summary = evidence.get("summary")
    if not isinstance(summary, dict):
        findings.add("summary_missing", stage=stage_name)
        return None
    if summary.get("schema") != K6_SCHEMA:
        findings.add("summary_invalid", stage=stage_name)
    if summary.get("stage") != stage_name:
        findings.add("summary_stage_mismatch", stage=stage_name)
    metrics = summary.get("metrics")
    if not isinstance(metrics, dict):
        findings.add("summary_metrics_missing", stage=stage_name)
        return None
    k6_exit = evidence.get("k6_exit")
    if k6_exit != 0:
        findings.add("k6_exit_nonzero", stage=stage_name, sample=str(k6_exit))
    try:
        parse_errors = int(evidence.get("record_parse_errors") or 0)
    except (TypeError, ValueError):
        parse_errors = 0
    if parse_errors > 0:
        findings.add("record_parse_error", stage=stage_name, count=parse_errors)
    return metrics


def _role_metrics(
    group: Mapping[str, Any],
    metrics: Mapping[str, Any],
    stage_name: str,
    findings: Findings,
) -> Dict[str, Optional[int]]:
    if group["name"] == "warmup":
        names = (
            ("started", "warmup_pair_started"),
            ("completed", "warmup_pair_completed"),
            ("requests", "warmup_request_count"),
            ("boundary", "warmup_boundary_skipped"),
        )
    elif group["name"] == "background":
        names = (
            ("started", "background_started"),
            ("completed", "background_completed"),
            ("requests", "background_request_count"),
            ("boundary", "background_boundary_skipped"),
        )
    else:
        names = (
            ("started", "probe_pair_started"),
            ("completed", "probe_pair_completed"),
            ("requests", "probe_request_count"),
            ("boundary", "probe_boundary_skipped"),
        )
    values: Dict[str, Optional[int]] = {}
    for key, name in names:
        value = _count(metrics, name)
        if value is None and key != "boundary":
            findings.add("metric_missing", stage=stage_name, sample=name)
        values[key] = value
    if values["boundary"] is None:
        # k6 Counter 为 0 时可缺省；iterations 会独立核对总边界数。
        values["boundary"] = 0
    if values["boundary"] is not None and values["boundary"] > 1:
        findings.add(
            "scheduler_boundary_excess",
            stage=stage_name,
            sample=group["name"],
            count=values["boundary"] - 1,
        )
    return values


def _planned_slot_amount(
    order: Mapping[str, Any],
    slot: int,
    pair_mode: str,
) -> Optional[int]:
    """只从计划读取预期金额；绝不从响应反推赢家金额。"""
    if pair_mode == PAIR_MODE_CONFLICT and order.get("requests") == 2:
        slot_amounts = order.get("slot_amounts")
        if (not isinstance(slot_amounts, (list, tuple)) or
                len(slot_amounts) != 2 or slot not in (0, 1)):
            return None
        value = slot_amounts[slot]
        return value if _is_int(value) else None
    value = order.get("amount")
    return value if _is_int(value) else None


def _validate_record(
    record: Mapping[str, Any],
    group: Mapping[str, Any],
    order: Mapping[str, Any],
    slot: int,
    findings: Findings,
    stage_name: str,
    pair_mode: str,
) -> Optional[int]:
    """校验一条受控记录，返回合法状态；不合法时返回 None。"""
    order_no = order["order_no"]
    if record.get("group") != group["name"] or record.get("role") != group["name"]:
        findings.add("record_group_mismatch", stage=stage_name, sample=order_no)
    if record.get("seq") != order["seq"] or record.get("slot") != slot:
        findings.add("record_slot_mismatch", stage=stage_name, sample=order_no)
    if record.get("order_no") != order_no:
        findings.add("record_order_mismatch", stage=stage_name, sample=order_no)
    status = record.get("status")
    if record.get("response_received") is not True:
        findings.add("http_response_missing", stage=stage_name, sample=order_no)
    if record.get("parse_ok") is not True:
        findings.add("http_body_invalid", stage=stage_name, sample=order_no)
    is_pair = group["requests_per_order"] == 2
    allowed = (
        (201, HTTP_CONFLICT)
        if pair_mode == PAIR_MODE_CONFLICT and is_pair
        else (200, 201)
        if is_pair
        else (201,)
    )
    if status not in allowed:
        findings.add("pair_status_invalid", stage=stage_name, sample=order_no)
        return None
    if not _is_uuid4(record.get("request_id")):
        findings.add("http_request_id_invalid", stage=stage_name, sample=order_no)
    started = record.get("started_at_ms")
    finished = record.get("finished_at_ms")
    if not _is_int(started) or not _is_int(finished) or finished < started:
        findings.add("record_timestamp_invalid", stage=stage_name, sample=order_no)
    if record.get("transport_error_code") is not None:
        findings.add("http_transport_error", stage=stage_name, sample=order_no)

    planned_amount = _planned_slot_amount(order, slot, pair_mode)
    if status == 201:
        if planned_amount is None:
            findings.add("planned_amount_invalid", stage=stage_name, sample=order_no)
        elif record.get("amount") != planned_amount:
            findings.add("http_amount_mismatch", stage=stage_name, sample=order_no)
        if record.get("business_order_no") != order_no:
            findings.add("http_business_order_mismatch", stage=stage_name, sample=order_no)
        if record.get("currency") != group.get("currency", "CNY"):
            findings.add("http_currency_mismatch", stage=stage_name, sample=order_no)
        if record.get("result") != SUCCEEDED:
            findings.add("creation_not_succeeded", stage=stage_name, sample=order_no)
        if record.get("payment_present") is not True:
            findings.add("creation_payment_missing", stage=stage_name, sample=order_no)
        if record.get("issues_present") is not False or \
                record.get("has_issues") is not False or \
                record.get("other_issue") is not False:
            findings.add("creation_has_issues", stage=stage_name, sample=order_no)
        if record.get("error_present") is not False:
            findings.add("creation_has_error", stage=stage_name, sample=order_no)
        if record.get("business_error_code") is not None:
            findings.add("http_business_error", stage=stage_name, sample=order_no)
        if not _is_uuid4(record.get("payment_id")):
            findings.add("http_payment_id_invalid", stage=stage_name, sample=order_no)
        if record.get("location_ok") is not True or \
                record.get("location_present") is not True:
            findings.add("creation_location_mismatch", stage=stage_name, sample=order_no)
        if not (isinstance(record.get("confirmed_at"), str) and record["confirmed_at"]):
            findings.add("creation_confirmed_missing", stage=stage_name, sample=order_no)
        return status

    if status == HTTP_CONFLICT:
        if record.get("payment_present") is not False:
            findings.add("conflict_payment_present", stage=stage_name, sample=order_no)
        if record.get("business_order_no") is not None:
            findings.add("conflict_payment_present", stage=stage_name, sample=order_no)
        if record.get("issues_present") is not False or \
                record.get("has_issues") is not False or \
                record.get("other_issue") is not False:
            findings.add("conflict_issues_present", stage=stage_name, sample=order_no)
        if record.get("location_present") is not False or \
                record.get("location_ok") is not True:
            findings.add("conflict_location_present", stage=stage_name, sample=order_no)
        if record.get("payment_id") is not None:
            findings.add("conflict_payment_present", stage=stage_name, sample=order_no)
        if record.get("amount") is not None:
            findings.add("conflict_payment_present", stage=stage_name, sample=order_no)
        if record.get("currency") is not None:
            findings.add("conflict_payment_present", stage=stage_name, sample=order_no)
        if record.get("result") is not None:
            findings.add("conflict_payment_present", stage=stage_name, sample=order_no)
        if record.get("confirmed_at") is not None:
            findings.add("conflict_payment_present", stage=stage_name, sample=order_no)
        if record.get("error_present") is not True:
            findings.add("conflict_error_missing", stage=stage_name, sample=order_no)
        if record.get("business_error_code") != PAYMENT_CONFLICT:
            findings.add("conflict_error_code", stage=stage_name, sample=order_no)
        return status

    # 同参 pair 的 200：可能是 SUCCEEDED 或 UNKNOWN，必须返回原 payment。
    if planned_amount is None:
        findings.add("planned_amount_invalid", stage=stage_name, sample=order_no)
    elif record.get("amount") != planned_amount:
        findings.add("http_amount_mismatch", stage=stage_name, sample=order_no)
    if record.get("business_order_no") != order_no:
        findings.add("http_business_order_mismatch", stage=stage_name, sample=order_no)
    if record.get("currency") != group.get("currency", "CNY"):
        findings.add("http_currency_mismatch", stage=stage_name, sample=order_no)
    if record.get("result") not in (SUCCEEDED, UNKNOWN):
        findings.add("http_result_mismatch", stage=stage_name, sample=order_no)
    if record.get("payment_present") is not True:
        findings.add("reuse_payment_missing", stage=stage_name, sample=order_no)
    if not _is_uuid4(record.get("payment_id")):
        findings.add("http_payment_id_invalid", stage=stage_name, sample=order_no)
    if record.get("location_ok") is not True or \
            record.get("location_present") is not False:
        findings.add("reuse_location_mismatch", stage=stage_name, sample=order_no)
    if record.get("error_present") is not False or \
            record.get("business_error_code") is not None:
        findings.add("http_business_error", stage=stage_name, sample=order_no)
    if record.get("other_issue") is True:
        findings.add("reuse_unexpected_issue", stage=stage_name, sample=order_no)
    if record.get("result") == UNKNOWN:
        if record.get("confirmed_at") is not None:
            findings.add("unknown_confirmed_present", stage=stage_name, sample=order_no)
        if record.get("issues_present") is True and \
                record.get("unconfirmed_issue") is not True:
            findings.add("unknown_issue_invalid", stage=stage_name, sample=order_no)
    else:
        if record.get("issues_present") is not False or \
                record.get("unconfirmed_issue") is True:
            findings.add("reuse_succeeded_has_issues", stage=stage_name, sample=order_no)
        if not (isinstance(record.get("confirmed_at"), str) and record["confirmed_at"]):
            findings.add("reuse_confirmed_missing", stage=stage_name, sample=order_no)
    return status


def _stage_group_audit(
    stage: Mapping[str, Any],
    evidence: Mapping[str, Any],
    groups: Mapping[str, Mapping[str, Any]],
    group_names: Sequence[str],
    currency: str,
    pair_mode: str,
    findings: Findings,
) -> Tuple[
    List[Dict[str, Any]],
    Dict[str, Dict[int, Dict[str, Any]]],
    Dict[str, Any],
    Dict[str, str],
    List[str],
]:
    stage_name = stage["name"]
    metrics = _stage_metrics(stage_name, evidence, findings)
    role_values: Dict[str, Dict[str, Optional[int]]] = {}
    if metrics is not None:
        for name in group_names:
            role_values[name] = _role_metrics(groups[name], metrics, stage_name, findings)

    expected_requests = 0
    expected_iterations = 0
    boundary_total = 0
    for name in group_names:
        group = groups[name]
        expected_requests += group["planned_orders"] * group["requests_per_order"]
        expected_iterations += group["planned_orders"]
        if metrics is not None and role_values.get(name):
            boundary_total += int(role_values[name].get("boundary") or 0)

    if metrics is not None:
        actual_requests = _count(metrics, "http_reqs")
        actual_iterations = _count(metrics, "iterations")
        if actual_requests is None:
            findings.add("metric_missing", stage=stage_name, sample="http_reqs.count")
        elif actual_requests != expected_requests:
            findings.add(
                "http_reqs_mismatch", stage=stage_name,
                count=abs(actual_requests - expected_requests),
            )
        if actual_iterations is None:
            findings.add("metric_missing", stage=stage_name, sample="iterations.count")
        elif actual_iterations != expected_iterations + boundary_total:
            findings.add(
                "iterations_mismatch", stage=stage_name,
                count=abs(actual_iterations - expected_iterations - boundary_total),
            )
        dropped_metric = metrics.get("dropped_iterations")
        dropped: Optional[int] = None
        dropped_state = "absent"
        if dropped_metric is not None:
            if not isinstance(dropped_metric, dict) or not _is_int(dropped_metric.get("count")):
                dropped_state = "present_malformed"
                findings.add("dropped_metric_malformed", stage=stage_name)
            else:
                dropped = dropped_metric["count"]
                if dropped < 0:
                    dropped_state = "present_malformed"
                    findings.add("dropped_metric_malformed", stage=stage_name)
                elif dropped == 0:
                    dropped_state = "reported_zero"
                else:
                    dropped_state = "reported_positive"
                    findings.add("schedule_dropped", stage=stage_name, count=dropped)
        else:
            role_counts_exact = True
            for name in group_names:
                values = role_values.get(name) or {}
                expected = groups[name]["planned_orders"]
                if (values.get("started") != expected or
                        values.get("completed") != expected or
                        values.get("requests") != expected * groups[name]["requests_per_order"]):
                    role_counts_exact = False
            if role_counts_exact:
                dropped = 0
                dropped_state = "absent_inferred_zero"
            else:
                dropped_state = "absent_not_accepted"
                findings.add("dropped_metric_absent_not_accepted", stage=stage_name)

        for name in group_names:
            group = groups[name]
            values = role_values[name]
            expected = group["planned_orders"]
            if values.get("started") is not None and values["started"] < expected:
                findings.add(
                    "schedule_missing", stage=stage_name, sample=name,
                    count=expected - values["started"],
                )
            elif values.get("started") is not None and values["started"] > expected:
                findings.add(
                    "schedule_extra", stage=stage_name, sample=name,
                    count=values["started"] - expected,
                )
            if values.get("completed") is not None and values["completed"] != expected:
                findings.add(
                    "completion_mismatch", stage=stage_name, sample=name,
                    count=abs(values["completed"] - expected),
                )
            expected_group_requests = expected * group["requests_per_order"]
            if values.get("requests") is not None and values["requests"] != expected_group_requests:
                findings.add(
                    "group_request_count_mismatch", stage=stage_name, sample=name,
                    count=abs(values["requests"] - expected_group_requests),
                )
    else:
        dropped = None
        dropped_state = "unavailable"

    records = evidence.get("records")
    if records is None:
        findings.add("records_missing", stage=stage_name)
        records = []
    elif not isinstance(records, list):
        findings.add("records_invalid", stage=stage_name)
        records = []

    records_by_group: Dict[str, Dict[int, List[Dict[str, Any]]]] = {
        name: defaultdict(list) for name in group_names
    }
    for record in records:
        if not isinstance(record, dict):
            findings.add("record_row_invalid", stage=stage_name)
            continue
        group_name = record.get("group")
        seq = record.get("seq")
        slot = record.get("slot")
        if group_name not in records_by_group:
            findings.add("record_unexpected_group", stage=stage_name,
                         sample=str(group_name))
            continue
        if not _is_int(seq) or not _is_int(slot) or slot not in (0, 1):
            findings.add("record_key_invalid", stage=stage_name)
            continue
        records_by_group[group_name][seq].append(record)

    group_reports: List[Dict[str, Any]] = []
    creation_records: Dict[str, Dict[int, Dict[str, Any]]] = {}
    payment_ids_by_order: Dict[str, str] = {}
    for name in group_names:
        group = groups[name]
        entries_by_seq = records_by_group[name]
        creation_records[name] = {}
        http_201 = 0
        http_200 = 0
        http_409 = 0
        reuse_unknown = 0
        reuse_succeeded = 0
        winner_amounts: Dict[str, int] = {}
        winner_slots: Dict[str, int] = {}
        record_count = 0
        starts: List[int] = []
        finishes: List[int] = []
        for seq in sorted(entries_by_seq):
            if seq < 0 or seq >= group["planned_orders"]:
                findings.add("record_unexpected", stage=stage_name,
                             sample=str(seq))
        for seq in range(group["planned_orders"]):
            order = group["order_by_seq"][seq]
            entries = entries_by_seq.get(seq, [])
            record_count += len(entries)
            expected_slots = set(range(group["requests_per_order"]))
            actual_slots = {entry.get("slot") for entry in entries if _is_int(entry.get("slot"))}
            if actual_slots != expected_slots or len(entries) != group["requests_per_order"]:
                findings.add(
                    "group_record_set_mismatch", stage=stage_name, sample=order["order_no"],
                    count=abs(len(entries) - group["requests_per_order"]),
                )
            for entry in entries:
                slot = entry.get("slot")
                status = _validate_record(
                    entry, group, order, int(slot), findings, stage_name, pair_mode,
                )
                started = entry.get("started_at_ms")
                finished = entry.get("finished_at_ms")
                if _is_int(started) and _is_int(finished) and finished >= started:
                    starts.append(started)
                    finishes.append(finished)
                if status == 201:
                    http_201 += 1
                    creation_record = dict(entry)
                    creation_record["seq"] = seq
                    creation_records[name][seq] = creation_record
                    if group["requests_per_order"] == 2:
                        winner_amount = _planned_slot_amount(
                            order, int(slot), pair_mode
                        )
                        if winner_amount is not None:
                            key = str(winner_amount)
                            winner_amounts[key] = winner_amounts.get(key, 0) + 1
                            slot_key = str(slot)
                            winner_slots[slot_key] = winner_slots.get(slot_key, 0) + 1
                elif status == 200:
                    http_200 += 1
                    if entry.get("result") == UNKNOWN:
                        reuse_unknown += 1
                    elif entry.get("result") == SUCCEEDED:
                        reuse_succeeded += 1
                elif status == HTTP_CONFLICT:
                    http_409 += 1
            # 每单 201 创建响应必须恰好一个；200 只在 pair 组允许。
            order_201 = [entry for entry in entries if entry.get("status") == 201]
            order_200 = [entry for entry in entries if entry.get("status") == 200]
            order_409 = [entry for entry in entries if entry.get("status") == HTTP_CONFLICT]
            if group["requests_per_order"] == 2:
                if pair_mode == PAIR_MODE_CONFLICT:
                    if len(order_201) != 1 or len(order_409) != 1:
                        findings.add(
                            "pair_status_set", stage=stage_name,
                            sample=order["order_no"],
                            count=abs(len(order_201) - 1) + abs(len(order_409) - 1),
                        )
                elif len(order_201) != 1 or len(order_200) != 1:
                    findings.add(
                        "pair_status_set", stage=stage_name, sample=order["order_no"],
                        count=abs(len(order_201) - 1) + abs(len(order_200) - 1),
                    )
            elif len(order_201) != 1:
                findings.add("background_status_set", stage=stage_name,
                             sample=order["order_no"], count=abs(len(order_201) - 1))
            payment_ids = {
                entry.get("payment_id") for entry in entries
                if _is_uuid4(entry.get("payment_id"))
            }
            if len(payment_ids) > 1:
                findings.add("pair_payment_id_mismatch", stage=stage_name,
                             sample=order["order_no"])
            if len(order_201) == 1 and len(order_200) == 1:
                if order_201[0].get("payment_id") != order_200[0].get("payment_id"):
                    findings.add("pair_payment_id_mismatch", stage=stage_name,
                                 sample=order["order_no"])
            if len(payment_ids) == 1:
                payment_ids_by_order[order["order_no"]] = next(iter(payment_ids))
        window = None
        if starts and finishes:
            window = {"start_ms": min(starts), "end_ms": max(finishes)}
        values = role_values.get(name, {})
        group_reports.append({
            "name": name,
            "planned": group["planned_orders"],
            "rate": group["rate"],
            "duration_s": group["duration_s"],
            "started": values.get("started"),
            "completed": values.get("completed"),
            "iterations": values.get("started"),
            "http_reqs": values.get("requests"),
            "http_201": http_201,
            "http_200": http_200,
            "http_409": http_409,
            "http_ok": http_201,
            "winner_amounts": winner_amounts,
            "winner_slots": winner_slots,
            "record_count": record_count,
            "boundary_skipped": values.get("boundary"),
            "dropped": dropped,
            "dropped_state": dropped_state,
            "reuse_unknown": reuse_unknown,
            "reuse_succeeded": reuse_succeeded,
            "k6_exit": evidence.get("k6_exit"),
            "window": window,
        })

    # request_id/payment_id 的跨阶段唯一性由 audit() 汇总检查；这里返回
    # 本阶段出现过的有效 request_id，避免只按合计或单阶段互相遮掩。
    request_ids: List[str] = []
    for name in group_names:
        for entries in records_by_group[name].values():
            for entry in entries:
                request_id = entry.get("request_id")
                if _is_uuid4(request_id):
                    request_ids.append(request_id)
    return group_reports, creation_records, {
        "dropped": dropped,
        "dropped_state": dropped_state,
        "boundary_total": boundary_total,
    }, payment_ids_by_order, request_ids


def _projection(
    plan: Mapping[str, Any],
    groups: Mapping[str, Mapping[str, Any]],
    attempted_groups: Sequence[str],
    creation_records: Mapping[str, Mapping[int, Mapping[str, Any]]],
) -> Tuple[Dict[str, Any], List[Dict[str, Any]]]:
    pair_mode = plan.get("pair_mode", PAIR_MODE_SAME)
    projection_stages = []
    projection_orders = []
    projection_evidence = []
    for name in attempted_groups:
        group = groups[name]
        projection_stages.append({
            "name": name,
            "rate": group["rate"],
            "duration_s": group["duration_s"],
            "planned": group["planned_orders"],
            "prefix": group["prefix"],
        })
        for seq in range(group["planned_orders"]):
            order = group["order_by_seq"][seq]
            creation = creation_records[name].get(seq)
            slot = creation.get("slot") if isinstance(creation, Mapping) else None
            # 预期金额只从计划读取：冲突场景取 201 对应计划槽位，不取响应金额。
            amount = _planned_slot_amount(order, int(slot), pair_mode) \
                if _is_int(slot) else order.get("amount")
            projection_orders.append({
                "stage": name,
                "seq": seq,
                "order_no": order["order_no"],
                "amount": amount,
                "currency": order["currency"],
            })
        records = [
            creation_records[name][seq]
            for seq in sorted(creation_records[name])
        ]
        projection_evidence.append({
            "stage": name,
            "summary": {
                "schema": K6_SCHEMA,
                "stage": name,
                "metrics": {
                    "iterations": {"count": group["planned_orders"]},
                    "http_reqs": {"count": group["planned_orders"]},
                    "payment_iteration_started": {"count": group["planned_orders"]},
                    "payment_iteration_completed": {"count": group["planned_orders"]},
                    "payment_boundary_skipped": {"count": 0},
                    "dropped_iterations": {"count": 0},
                },
            },
            "records": records,
            "k6_exit": 0,
            "record_parse_errors": 0,
        })
    projection_plan = {
        "schema": plan.get("schema"),
        "run_id": plan.get("run_id"),
        "scenario": plan.get("scenario"),
        "client_id": plan.get("client_id"),
        "database": plan.get("database"),
        "user": plan.get("user"),
        "currency": plan.get("currency"),
        "amounts": plan.get("amounts"),
        "stages": projection_stages,
        "orders": projection_orders,
    }
    return projection_plan, projection_evidence


def _empty_report(
    plan: Mapping[str, Any],
    findings: Findings,
    counts: Optional[Mapping[str, Any]] = None,
    stages: Optional[Sequence[Mapping[str, Any]]] = None,
    expected_stages: Optional[Sequence[str]] = None,
    windows: Optional[Mapping[str, Any]] = None,
) -> Dict[str, Any]:
    return {
        "schema": AUDIT_SCHEMA,
        "status": "fail" if findings else "pass",
        "run_id": plan.get("run_id"),
        "scenario": plan.get("scenario"),
        "expected_stages": list(expected_stages or []),
        "counts": dict(counts or {}),
        "stages": list(stages or []),
        "windows": dict(windows or {}),
        "findings": findings.as_list(),
    }


def audit(
    plan: Mapping[str, Any],
    db: Any,
    stage_evidence: Optional[Sequence[Mapping[str, Any]]],
    expected_stages: Optional[Sequence[str]] = None,
) -> Dict[str, Any]:
    findings = Findings()
    groups, stage_groups = _index_plan(plan)
    pair_mode = plan.get("pair_mode", PAIR_MODE_SAME)
    if pair_mode not in (PAIR_MODE_SAME, PAIR_MODE_CONFLICT):
        findings.add("pair_mode_invalid", sample=str(pair_mode))
        return _empty_report(plan, findings, expected_stages=expected_stages)
    currency = plan["currency"]
    for group in groups.values():
        group["currency"] = currency

    if not isinstance(db, dict) or db.get("schema") != strict_audit.DB_SCHEMA:
        findings.add("db_snapshot_invalid")
        return _empty_report(plan, findings, expected_stages=expected_stages)
    if db.get("database") != plan["database"] or db.get("user") != plan["user"]:
        findings.add("db_identity_mismatch")
        return _empty_report(plan, findings, expected_stages=expected_stages)
    for table in ("payment_orders", "mock_transactions", "result_handling_records"):
        if not isinstance(db.get(table), list):
            findings.add("db_snapshot_invalid", sample=table)
            return _empty_report(plan, findings, expected_stages=expected_stages)

    actual_stage_by_name = {stage["name"]: stage for stage in plan["stages"]}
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
        if not isinstance(name, str) or name not in actual_stage_by_name:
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
        if not isinstance(name, str) or name not in actual_stage_by_name:
            findings.add("stage_unknown", sample=str(name))
            continue
        if name not in expected:
            findings.add("stage_unexpected", sample=name)
            continue
        if name in evidence_by_stage:
            findings.add("stage_evidence_duplicate", sample=name)
            continue
        evidence_by_stage[name] = evidence

    attempted_stages = [name for name in expected if name in evidence_by_stage]
    attempted_groups: List[str] = []
    group_reports: List[Dict[str, Any]] = []
    creation_records: Dict[str, Dict[int, Dict[str, Any]]] = {}
    seen_order_payment_ids: Dict[str, str] = {}
    seen_request_ids: Dict[str, str] = {}
    windows: Dict[str, Any] = {}
    dropped_by_stage: Dict[str, Any] = {}
    for name in expected:
        stage = actual_stage_by_name[name]
        group_names = stage_groups.get(name, [])
        evidence = evidence_by_stage.get(name)
        if evidence is None:
            findings.add("stage_not_run", stage=name)
            for group_name in group_names:
                group = groups[group_name]
                group_reports.append({
                    "name": group_name,
                    "planned": group["planned_orders"],
                    "rate": group["rate"],
                    "duration_s": group["duration_s"],
                    "started": None,
                    "completed": None,
                    "iterations": None,
                    "http_reqs": None,
                    "http_201": 0,
                    "http_200": 0,
                    "http_409": 0,
                    "http_ok": 0,
                    "winner_amounts": {},
                    "winner_slots": {},
                    "record_count": 0,
                    "boundary_skipped": None,
                    "dropped": None,
                    "dropped_state": "not_run",
                    "reuse_unknown": 0,
                    "reuse_succeeded": 0,
                    "k6_exit": None,
                    "window": None,
                })
            continue
        attempted_groups.extend(group_names)
        reports, creations, dropped, payment_ids_by_order, request_ids = _stage_group_audit(
            stage, evidence, groups, group_names, currency, pair_mode, findings
        )
        for request_id in request_ids:
            if request_id in seen_request_ids:
                findings.add("request_id_duplicate", stage=name, sample=request_id)
            else:
                seen_request_ids[request_id] = name
        group_reports.extend(reports)
        for group_name, records in creations.items():
            creation_records.setdefault(group_name, {}).update(records)
        for order_no, payment_id in payment_ids_by_order.items():
            if payment_id in seen_order_payment_ids:
                findings.add("payment_id_duplicate", stage=name, sample=payment_id)
            else:
                seen_order_payment_ids[payment_id] = order_no
        dropped_by_stage[name] = dropped
        for report in reports:
            if report["window"] is not None:
                windows[report["name"]] = report["window"]

    if "background" in windows and "probe" in windows:
        background = windows["background"]
        probe = windows["probe"]
        overlap = max(background["start_ms"], probe["start_ms"]) < min(
            background["end_ms"], probe["end_ms"]
        )
        windows["background_probe_overlap"] = overlap
        if not overlap:
            findings.add("time_window_no_overlap")
    if "warmup" in windows and "background" in windows:
        ordered = windows["warmup"]["end_ms"] <= windows["background"]["start_ms"]
        windows["warmup_before_mixed"] = ordered
        if not ordered:
            findings.add("stage_order_violation")
    elif "warmup" in windows and "probe" in windows:
        ordered = windows["warmup"]["end_ms"] <= windows["probe"]["start_ms"]
        windows["warmup_before_mixed"] = ordered
        if not ordered:
            findings.add("stage_order_violation")

    strict_report = None
    if attempted_groups:
        projection_plan, projection_evidence = _projection(
            plan, groups, attempted_groups, creation_records
        )
        strict_report = strict_audit.audit(
            projection_plan, db, projection_evidence, attempted_groups
        )
        for finding in strict_report.get("findings", []):
            samples = finding.get("samples") or [None]
            findings.add(
                finding.get("code", "strict_creation_failure"),
                stage=finding.get("stage"),
                sample=samples[0],
                count=int(finding.get("count", 1)),
            )
        if strict_report.get("status") != "pass":
            findings.add("strict_creation_audit_failed")

    strict_counts = strict_report.get("counts", {}) if strict_report else {}
    strict_stages = {stage["name"]: stage for stage in strict_report.get("stages", [])} \
        if strict_report else {}
    for report in group_reports:
        strict_stage = strict_stages.get(report["name"], {})
        report["db_orders"] = strict_stage.get("db_orders", 0)
        report["mock_transactions"] = strict_stage.get("mock_transactions", 0)
        report["handling_records"] = strict_stage.get("handling_records", 0)

    attempted_orders = sum(groups[name]["planned_orders"] for name in attempted_groups)
    attempted_requests = sum(
        groups[name]["planned_orders"] * groups[name]["requests_per_order"]
        for name in attempted_groups
    )
    winner_amounts: Dict[str, int] = {}
    winner_slots: Dict[str, int] = {}
    for report in group_reports:
        for key, value in report.get("winner_amounts", {}).items():
            winner_amounts[key] = winner_amounts.get(key, 0) + int(value)
        for key, value in report.get("winner_slots", {}).items():
            winner_slots[key] = winner_slots.get(key, 0) + int(value)
    counts = {
        "pair_mode": pair_mode,
        "warmup_pairs": groups["warmup"]["planned_orders"],
        "background_orders": groups["background"]["planned_orders"],
        "probe_pairs": groups["probe"]["planned_orders"],
        "orders": attempted_orders,
        "requests": attempted_requests,
        "plan_orders": plan.get("total_orders"),
        "plan_requests": plan.get("total_requests"),
        "http_201": sum(report["http_201"] for report in group_reports),
        "http_200": sum(report["http_200"] for report in group_reports),
        "http_409": sum(report["http_409"] for report in group_reports),
        "winner_amounts": dict(sorted(winner_amounts.items())),
        "winner_slots": dict(sorted(winner_slots.items())),
        "reuse_unknown": sum(report["reuse_unknown"] for report in group_reports),
        "reuse_succeeded": sum(report["reuse_succeeded"] for report in group_reports),
        "background_probe_overlap": bool(windows.get("background_probe_overlap")),
        "warmup_before_mixed": bool(windows.get("warmup_before_mixed")),
        "strict_creation": strict_counts,
        "dropped_by_stage": dropped_by_stage,
    }
    return _empty_report(
        plan, findings, counts=counts, stages=group_reports,
        expected_stages=expected, windows=windows,
    )
