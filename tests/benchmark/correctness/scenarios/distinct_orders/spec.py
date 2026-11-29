"""distinct_orders 场景的显式定义。

首版只有这一个场景，由 run_correctness.py 直接导入并注册，不做目录扫描或
动态加载。计划生成、固定金额/币种/阶段和 k6 参数都集中在这里；审计只消费
计划，不重复定义场景。
"""

from __future__ import annotations

from dataclasses import dataclass
from pathlib import Path
from typing import Any, Dict, Tuple

SCENARIO_ID = "distinct_orders"
SCENARIO_DIR = Path(__file__).resolve().parent
SCENARIO_JS = SCENARIO_DIR / "scenario.js"
AUDIT_SQL = SCENARIO_DIR / "audit.sql"

CURRENCY = "CNY"
AMOUNTS: Tuple[int, ...] = (100, 101, 102, 103, 999, 1000, 10000, 100000)
PLAN_SCHEMA = "payment-hub.correctness.plan.v1"
MAX_PLANNED_ORDERS = 20000


@dataclass(frozen=True)
class Stage:
    name: str
    rate: int
    duration_s: int
    pre_vus: int
    max_vus: int

    @property
    def planned(self) -> int:
        return self.rate * self.duration_s


STAGES: Tuple[Stage, ...] = (
    Stage(name="r50", rate=50, duration_s=30, pre_vus=64, max_vus=128),
    Stage(name="r200", rate=200, duration_s=30, pre_vus=128, max_vus=128),
)


def _stage_env(stage: Stage) -> Dict[str, str]:
    return {
        "STAGE": stage.name,
        "RATE": str(stage.rate),
        "DURATION": f"{stage.duration_s}s",
        "PLANNED": str(stage.planned),
        "PRE_VUS": str(stage.pre_vus),
        "MAX_VUS": str(stage.max_vus),
        "AMOUNTS": ",".join(str(value) for value in AMOUNTS),
        "CURRENCY": CURRENCY,
    }


def inspect_environment() -> Dict[str, str]:
    """k6 inspect 只需要选项初始化所需的非敏感参数。"""
    return _stage_env(STAGES[0])


def k6_environment(
    stage_plan: Dict[str, Any],
    *,
    base_url: str,
    api_key: str,
    summary_path: Path,
) -> Dict[str, str]:
    stage = Stage(
        name=str(stage_plan["name"]),
        rate=int(stage_plan["rate"]),
        duration_s=int(stage_plan["duration_s"]),
        pre_vus=int(stage_plan["pre_vus"]),
        max_vus=int(stage_plan["max_vus"]),
    )
    env = _stage_env(stage)
    env.update({
        "BASE_URL": base_url,
        "PERF_API_KEY": api_key,
        "ORDER_PREFIX": str(stage_plan["prefix"]),
        "SUMMARY_PATH": str(summary_path),
    })
    return env


def build_plan(
    *,
    run_id: str,
    database: str,
    user: str,
    client_id: str,
) -> Dict[str, Any]:
    """按场景常量生成完整计划；这是计划结构的唯一生产来源。"""
    stages = []
    orders = []
    seen = set()
    total = 0
    for stage in STAGES:
        prefix = f"c{stage.rate}{run_id}"
        if not prefix.isalnum() or len(prefix) > 40:
            raise RuntimeError("生成的订单前缀不合法")
        stages.append({
            "name": stage.name,
            "rate": stage.rate,
            "duration_s": stage.duration_s,
            "planned": stage.planned,
            "prefix": prefix,
            "pre_vus": stage.pre_vus,
            "max_vus": stage.max_vus,
        })
        for seq in range(stage.planned):
            order_no = prefix + f"{seq:08d}"
            if order_no in seen:
                raise RuntimeError("生成的订单号重复")
            seen.add(order_no)
            orders.append({
                "stage": stage.name,
                "seq": seq,
                "order_no": order_no,
                "amount": AMOUNTS[seq % len(AMOUNTS)],
                "currency": CURRENCY,
            })
        total += stage.planned
    if total > MAX_PLANNED_ORDERS:
        raise RuntimeError("场景计划数超出安全上限")
    if len(seen) != total:
        raise RuntimeError("计划订单集合不完整")
    return {
        "schema": PLAN_SCHEMA,
        "run_id": run_id,
        "scenario": SCENARIO_ID,
        "client_id": client_id,
        "database": database,
        "user": user,
        "currency": CURRENCY,
        "amounts": list(AMOUNTS),
        "stages": stages,
        "orders": orders,
    }
