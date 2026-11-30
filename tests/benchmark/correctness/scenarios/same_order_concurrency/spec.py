"""同单同参并发场景的显式定义。

首版并发场景：
1. pair_warmup：5 对/秒，共 20 对，4 秒；每对同一订单、同参数、两个并发 POST。
2. mixed：30 秒内同时启动背景 200 个不同订单/秒和探针 5 对/秒（150 对）。

背景 200 RPS 不含探针；探针每对通过 http.batch 发 2 个 POST，因此混合阶段
实际约 210 个 POST/秒。该场景不是性能基准，不设延迟/吞吐阈值。
"""

from __future__ import annotations

from dataclasses import dataclass
from pathlib import Path
from typing import Any, Dict, Tuple

SCENARIO_ID = "same_order_concurrency"
SCENARIO_DIR = Path(__file__).resolve().parent
SCENARIO_JS = SCENARIO_DIR / "scenario.js"
# 复用既有只读三表快照；不复制 SQL，也不改变 distinct_orders 的审计语义。
AUDIT_SQL = SCENARIO_DIR.parent / "distinct_orders" / "audit.sql"

CURRENCY = "CNY"
AMOUNTS: Tuple[int, ...] = (100, 101, 102, 103, 999, 1000, 10000, 100000)
PLAN_SCHEMA = "payment-hub.correctness.plan.v1"
MAX_PLANNED_ORDERS = 10000
PAIR_MODE_SAME = "same_params"
PAIR_MODE_CONFLICT = "amount_conflict"
CONFLICT_SLOT_AMOUNTS: Tuple[int, int] = (100, 200)


@dataclass(frozen=True)
class Stage:
    name: str
    kind: str
    duration_s: int
    pair_group: str
    pair_planned: int
    pair_rate: int
    pair_pre_vus: int
    pair_max_vus: int
    background_planned: int
    background_rate: int
    background_pre_vus: int
    background_max_vus: int


@dataclass(frozen=True)
class Group:
    name: str
    stage: str
    planned_orders: int
    requests_per_order: int
    rate: int
    duration_s: int
    prefix_letter: str


WARMUP_PAIRS = 20
BACKGROUND_ORDERS = 6000
PROBE_PAIRS = 150

STAGES: Tuple[Stage, ...] = (
    Stage(
        name="pair_warmup",
        kind="warmup",
        duration_s=4,
        pair_group="warmup",
        pair_planned=WARMUP_PAIRS,
        pair_rate=5,
        pair_pre_vus=16,
        pair_max_vus=32,
        background_planned=0,
        background_rate=0,
        background_pre_vus=0,
        background_max_vus=0,
    ),
    Stage(
        name="mixed",
        kind="mixed",
        duration_s=30,
        pair_group="probe",
        pair_planned=PROBE_PAIRS,
        pair_rate=5,
        pair_pre_vus=16,
        pair_max_vus=32,
        background_planned=BACKGROUND_ORDERS,
        background_rate=200,
        background_pre_vus=128,
        background_max_vus=128,
    ),
)

GROUPS: Tuple[Group, ...] = (
    Group(
        name="warmup",
        stage="pair_warmup",
        planned_orders=WARMUP_PAIRS,
        requests_per_order=2,
        rate=5,
        duration_s=4,
        prefix_letter="w",
    ),
    Group(
        name="background",
        stage="mixed",
        planned_orders=BACKGROUND_ORDERS,
        requests_per_order=1,
        rate=200,
        duration_s=30,
        prefix_letter="b",
    ),
    Group(
        name="probe",
        stage="mixed",
        planned_orders=PROBE_PAIRS,
        requests_per_order=2,
        rate=5,
        duration_s=30,
        prefix_letter="p",
    ),
)


def _prefix(letter: str, run_id: str) -> str:
    prefix = letter + run_id
    if not prefix.isalnum() or len(prefix) > 40:
        raise RuntimeError("生成的订单前缀不合法")
    return prefix


def _pair_slot_amounts(
    seq: int,
    amount: int,
    pair_mode: str,
    conflict_slot_amounts: Tuple[int, int],
) -> Tuple[int, int]:
    if pair_mode == PAIR_MODE_SAME:
        return (amount, amount)
    if pair_mode != PAIR_MODE_CONFLICT:
        raise RuntimeError("unknown pair mode")
    first, second = conflict_slot_amounts
    return (first, second) if seq % 2 == 0 else (second, first)


def _validate_pair_mode(
    pair_mode: str,
    conflict_slot_amounts: Tuple[int, ...],
) -> None:
    if pair_mode not in (PAIR_MODE_SAME, PAIR_MODE_CONFLICT):
        raise RuntimeError("unknown pair mode")
    if pair_mode == PAIR_MODE_CONFLICT:
        if (len(conflict_slot_amounts) != 2 or
                conflict_slot_amounts[0] == conflict_slot_amounts[1]):
            raise RuntimeError("conflict slot amounts must be two distinct integers")
        for amount in conflict_slot_amounts:
            if not isinstance(amount, int) or not 1 <= amount <= 1000000:
                raise RuntimeError("conflict slot amount is invalid")


def _stage_env(
    stage: Stage,
    *,
    pair_prefix: str,
    background_prefix: str,
    pair_mode: str,
    conflict_slot_amounts: Tuple[int, ...],
) -> Dict[str, str]:
    _validate_pair_mode(pair_mode, conflict_slot_amounts)
    return {
        "STAGE": stage.name,
        "STAGE_KIND": stage.kind,
        "DURATION": f"{stage.duration_s}s",
        "PAIR_MODE": pair_mode,
        "SLOT_AMOUNTS": ",".join(str(value) for value in conflict_slot_amounts),
        "PAIR_GROUP": stage.pair_group,
        "PAIR_PREFIX": pair_prefix,
        "PAIR_PLANNED": str(stage.pair_planned),
        "PAIR_RATE": str(stage.pair_rate),
        "PAIR_PRE_VUS": str(stage.pair_pre_vus),
        "PAIR_MAX_VUS": str(stage.pair_max_vus),
        "BACKGROUND_PREFIX": background_prefix,
        "BACKGROUND_PLANNED": str(stage.background_planned),
        "BACKGROUND_RATE": str(stage.background_rate),
        "BACKGROUND_PRE_VUS": str(stage.background_pre_vus),
        "BACKGROUND_MAX_VUS": str(stage.background_max_vus),
        "AMOUNTS": ",".join(str(value) for value in AMOUNTS),
        "CURRENCY": CURRENCY,
    }


def inspect_environment(
    *,
    pair_mode: str = PAIR_MODE_SAME,
    conflict_slot_amounts: Tuple[int, ...] = CONFLICT_SLOT_AMOUNTS,
) -> Dict[str, str]:
    """k6 inspect 只需要首个 warmup 阶段的非敏感选项参数。"""
    return _stage_env(
        STAGES[0],
        pair_prefix="w" + "0" * 12,
        background_prefix="b" + "0" * 12,
        pair_mode=pair_mode,
        conflict_slot_amounts=conflict_slot_amounts,
    )


def k6_environment(
    stage_plan: Dict[str, Any],
    *,
    base_url: str,
    api_key: str,
    summary_path: Path,
) -> Dict[str, str]:
    stage = Stage(
        name=str(stage_plan["name"]),
        kind=str(stage_plan["kind"]),
        duration_s=int(stage_plan["duration_s"]),
        pair_group=str(stage_plan["pair_group"]),
        pair_planned=int(stage_plan["pair_planned"]),
        pair_rate=int(stage_plan["pair_rate"]),
        pair_pre_vus=int(stage_plan["pair_pre_vus"]),
        pair_max_vus=int(stage_plan["pair_max_vus"]),
        background_planned=int(stage_plan["background_planned"]),
        background_rate=int(stage_plan["background_rate"]),
        background_pre_vus=int(stage_plan["background_pre_vus"]),
        background_max_vus=int(stage_plan["background_max_vus"]),
    )
    env = _stage_env(
        stage,
        pair_prefix=str(stage_plan["pair_prefix"]),
        background_prefix=str(stage_plan["background_prefix"]),
        pair_mode=str(stage_plan.get("pair_mode", PAIR_MODE_SAME)),
        conflict_slot_amounts=tuple(stage_plan.get(
            "conflict_slot_amounts", CONFLICT_SLOT_AMOUNTS
        )),
    )
    env.update({
        "BASE_URL": base_url,
        "PERF_API_KEY": api_key,
        "SUMMARY_PATH": str(summary_path),
    })
    return env


def build_plan(
    *,
    run_id: str,
    database: str,
    user: str,
    client_id: str,
    pair_mode: str = PAIR_MODE_SAME,
    conflict_slot_amounts: Tuple[int, ...] = CONFLICT_SLOT_AMOUNTS,
    scenario_id: str = SCENARIO_ID,
) -> Dict[str, Any]:
    """按固定并发场景生成计划；这是计划结构的唯一生产来源。"""
    _validate_pair_mode(pair_mode, conflict_slot_amounts)
    if not isinstance(scenario_id, str) or not scenario_id:
        raise RuntimeError("scenario id is invalid")
    groups = []
    orders = []
    stage_prefixes: Dict[str, Dict[str, str]] = {}
    seen = set()
    total_orders = 0
    total_requests = 0
    for group in GROUPS:
        prefix = _prefix(group.prefix_letter, run_id)
        stage_prefixes.setdefault(group.stage, {})[group.name] = prefix
        groups.append({
            "name": group.name,
            "stage": group.stage,
            "planned_orders": group.planned_orders,
            "requests_per_order": group.requests_per_order,
            "rate": group.rate,
            "duration_s": group.duration_s,
            "prefix": prefix,
        })
        for seq in range(group.planned_orders):
            order_no = prefix + f"{seq:08d}"
            if order_no in seen:
                raise RuntimeError("生成的订单号重复")
            seen.add(order_no)
            base_amount = AMOUNTS[seq % len(AMOUNTS)]
            if group.requests_per_order == 2:
                slot_amounts = _pair_slot_amounts(
                    seq, base_amount, pair_mode, conflict_slot_amounts
                )
                order_amount = slot_amounts[0] if pair_mode == PAIR_MODE_SAME else None
            else:
                slot_amounts = (base_amount,)
                order_amount = base_amount
            orders.append({
                "stage": group.stage,
                "group": group.name,
                "seq": seq,
                "order_no": order_no,
                "amount": order_amount,
                "slot_amounts": list(slot_amounts),
                "currency": CURRENCY,
                "requests": group.requests_per_order,
            })
        total_orders += group.planned_orders
        total_requests += group.planned_orders * group.requests_per_order
    if total_orders > MAX_PLANNED_ORDERS:
        raise RuntimeError("场景计划数超出安全上限")
    if len(seen) != total_orders:
        raise RuntimeError("计划订单集合不完整")

    stages = []
    for stage in STAGES:
        prefixes = stage_prefixes.get(stage.name, {})
        pair_prefix = prefixes.get(stage.pair_group, _prefix(stage.pair_group[0], run_id))
        background_prefix = prefixes.get("background", _prefix("b", run_id))
        stages.append({
            "name": stage.name,
            "kind": stage.kind,
            "duration_s": stage.duration_s,
            "planned": stage.pair_planned + stage.background_planned,
            "pair_group": stage.pair_group,
            "pair_prefix": pair_prefix,
            "pair_mode": pair_mode,
            "conflict_slot_amounts": list(conflict_slot_amounts),
            "pair_planned": stage.pair_planned,
            "pair_rate": stage.pair_rate,
            "pair_pre_vus": stage.pair_pre_vus,
            "pair_max_vus": stage.pair_max_vus,
            "background_prefix": background_prefix,
            "background_planned": stage.background_planned,
            "background_rate": stage.background_rate,
            "background_pre_vus": stage.background_pre_vus,
            "background_max_vus": stage.background_max_vus,
        })
    return {
        "schema": PLAN_SCHEMA,
        "run_id": run_id,
        "scenario": scenario_id,
        "client_id": client_id,
        "database": database,
        "user": user,
        "currency": CURRENCY,
        "amounts": list(AMOUNTS),
        "pair_mode": pair_mode,
        "conflict_slot_amounts": list(conflict_slot_amounts),
        "stages": stages,
        "groups": groups,
        "orders": orders,
        "total_orders": total_orders,
        "total_requests": total_requests,
    }
