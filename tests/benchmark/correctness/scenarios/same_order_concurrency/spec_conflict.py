"""同单不同金额并发场景的薄注册层。

调度、k6 证据和审计都复用同目录的 ``spec.py`` / ``scenario.js`` / ``audit.py``；
这里只固定场景 ID、pair 模式和两个金额，不复制实现。
"""

from __future__ import annotations

from typing import Any, Dict, Tuple

try:
    from scenarios.same_order_concurrency import spec as _shared
except ImportError:  # 允许从场景目录直接运行
    import spec as _shared

SCENARIO_ID = "same_order_amount_conflict"
PAIR_MODE = _shared.PAIR_MODE_CONFLICT
CONFLICT_SLOT_AMOUNTS: Tuple[int, ...] = (100, 200)

SCENARIO_JS = _shared.SCENARIO_JS
AUDIT_SQL = _shared.AUDIT_SQL
PLAN_SCHEMA = _shared.PLAN_SCHEMA
AMOUNTS = _shared.AMOUNTS
CURRENCY = _shared.CURRENCY
STAGES = _shared.STAGES
GROUPS = _shared.GROUPS


def inspect_environment() -> Dict[str, str]:
    return _shared.inspect_environment(
        pair_mode=PAIR_MODE,
        conflict_slot_amounts=CONFLICT_SLOT_AMOUNTS,
    )


def k6_environment(
    stage_plan: Dict[str, Any],
    *,
    base_url: str,
    api_key: str,
    summary_path,
) -> Dict[str, str]:
    effective = dict(stage_plan)
    effective["pair_mode"] = PAIR_MODE
    effective["conflict_slot_amounts"] = list(CONFLICT_SLOT_AMOUNTS)
    return _shared.k6_environment(
        effective,
        base_url=base_url,
        api_key=api_key,
        summary_path=summary_path,
    )


def build_plan(
    *,
    run_id: str,
    database: str,
    user: str,
    client_id: str,
) -> Dict[str, Any]:
    return _shared.build_plan(
        run_id=run_id,
        database=database,
        user=user,
        client_id=client_id,
        pair_mode=PAIR_MODE,
        conflict_slot_amounts=CONFLICT_SLOT_AMOUNTS,
        scenario_id=SCENARIO_ID,
    )
