"""校验 Grafana 预置总览看板的经典 JSON 结构（T038）。

断言范围：
- 固定 UID、标题、schemaVersion、时间范围和刷新间隔；
- 面板数量、分组行标题、每个面板的 id/type/title/gridPos/targets；
- “Go 资源”行下的 goroutine、堆、GC、进程 CPU 与常驻内存面板；
- 原有 35 个面板及其应用侧数据库计时段不丢失；
- “PostgreSQL 按需诊断”行下的 WAL、等待事件与 I/O 面板；
- 所有 target.expr 中的契约指标名与 $__rate_interval / $__range 口径；
- 不出现 usename、application_name 或订单号类标签；
- 不引用合同之外的模板变量。
"""

import json
import re
import unittest
from pathlib import Path

REPO = Path(__file__).resolve().parents[2]
DASHBOARD = (
    REPO
    / "deploy"
    / "observability"
    / "grafana"
    / "dashboards"
    / "overview.json"
)

EXPECTED_UID = "payment-hub-overview"
EXPECTED_TITLE = "Payment Hub 压测总览"
EXPECTED_SCHEMA_VERSION = 39
EXPECTED_TIME = {"from": "now-6h", "to": "now"}
EXPECTED_REFRESH = "30s"
EXPECTED_PANEL_COUNT = 45
EXPECTED_GROUP_TITLES = (
    "HTTP 请求",
    "Go 资源",
    "数据库连接池",
    "数据库耗时诊断",
    "PostgreSQL",
    "抓取状态",
    "PostgreSQL 按需诊断",
)
DIAGNOSTIC_ROW_TITLE = "PostgreSQL 按需诊断"
ORIGINAL_PANEL_IDS = frozenset(range(1, 36))

GO_RESOURCE_METRICS = (
    "go_goroutines",
    "go_memstats_heap_inuse_bytes",
    "go_gc_duration_seconds_count",
    "go_gc_duration_seconds_sum",
    "process_cpu_seconds_total",
    "process_resident_memory_bytes",
)
# title -> 完整表达式；逐一核对，避免 goroutine 与堆面板互换等串位错误。
GO_RESOURCE_PANELS = {
    "goroutine 数": 'go_goroutines{job="payment-hub"}',
    "堆使用量": 'go_memstats_heap_inuse_bytes{job="payment-hub"}',
    "GC 次数速率": (
        'rate(go_gc_duration_seconds_count{job="payment-hub"}'
        '[$__rate_interval])'
    ),
    "GC 平均暂停": (
        'rate(go_gc_duration_seconds_sum{job="payment-hub"}'
        '[$__rate_interval]) / (rate(go_gc_duration_seconds_count'
        '{job="payment-hub"}[$__rate_interval]) > 0)'
    ),
    "进程 CPU 速率": (
        'rate(process_cpu_seconds_total{job="payment-hub"}'
        '[$__rate_interval])'
    ),
    "常驻内存": 'process_resident_memory_bytes{job="payment-hub"}',
}
# title -> (x, y)；全部面板 h=8、w=8。
GO_RESOURCE_LAYOUT = {
    "goroutine 数": (0, 18),
    "堆使用量": (8, 18),
    "GC 次数速率": (16, 18),
    "GC 平均暂停": (0, 26),
    "进程 CPU 速率": (8, 26),
    "常驻内存": (16, 26),
}
WAL_AVERAGE_WRITE_EXPR = (
    'rate(pg_diagnostics_wal_write_seconds_total{job="postgres"}'
    '[$__rate_interval])'
    ' / (rate(pg_diagnostics_wal_write_total{job="postgres"}'
    '[$__rate_interval]) > 0)'
)
WAL_AVERAGE_SYNC_EXPR = (
    'rate(pg_diagnostics_wal_sync_seconds_total{job="postgres"}'
    '[$__rate_interval])'
    ' / (rate(pg_diagnostics_wal_sync_total{job="postgres"}'
    '[$__rate_interval]) > 0)'
)
WAL_WRITE_RATE_EXPR = (
    'rate(pg_diagnostics_wal_write_total{job="postgres"}[$__rate_interval])'
)
WAL_SYNC_RATE_EXPR = (
    'rate(pg_diagnostics_wal_sync_total{job="postgres"}[$__rate_interval])'
)
WAL_BYTES_RATE_EXPR = (
    'rate(pg_diagnostics_wal_bytes_total{job="postgres"}[$__rate_interval])'
)
WAL_BUFFERS_FULL_RATE_EXPR = (
    'rate(pg_diagnostics_wal_buffers_full_total{job="postgres"}'
    '[$__rate_interval])'
)
WAL_PANELS = {
    "WAL 平均写入耗时": (WAL_AVERAGE_WRITE_EXPR, "s"),
    "WAL 平均同步耗时": (WAL_AVERAGE_SYNC_EXPR, "s"),
    "WAL 写入速率": (WAL_WRITE_RATE_EXPR, "ops"),
    "WAL 同步速率": (WAL_SYNC_RATE_EXPR, "ops"),
    "WAL 生成速率": (WAL_BYTES_RATE_EXPR, "Bps"),
    "WAL 缓冲区满事件速率": (WAL_BUFFERS_FULL_RATE_EXPR, "ops"),
}
WAIT_EVENT_PAIRS = (
    ("IO", "WALSync"),
    ("IO", "WALWrite"),
    ("LWLock", "WALWrite"),
    ("LWLock", "WALInsert"),
    ("Lock", "transactionid"),
    ("IPC", "SyncRep"),
)
WAIT_EVENT_EXPR = " or ".join(
    f'pg_diagnostics_wait_active_sessions{{job="postgres", '
    f'wait_event_type="{event_type}", wait_event="{event}"}}'
    for event_type, event in WAIT_EVENT_PAIRS
)
WAIT_PANEL_TITLE = "等待事件活跃会话（按 Wait Event）"
IO_OPERATION_MATCHER = 'operation=~"read|write|writeback|fsync|extend"'
IO_GROUP_BY = "sum by (backend_type, object, context, operation)"
IO_OPERATIONS = ("read", "write", "writeback", "fsync", "extend")
IO_RATE_TITLE = "I/O 操作速率（按后端/对象/上下文/操作）"
IO_AVERAGE_TITLE = "I/O 平均操作耗时（按后端/对象/上下文/操作）"
IO_RATE_EXPR = (
    f'{IO_GROUP_BY} (rate(pg_diagnostics_io_operations_total'
    f'{{job="postgres", {IO_OPERATION_MATCHER}}}[$__rate_interval]))'
)
IO_AVERAGE_EXPR = (
    f'{IO_GROUP_BY} (rate(pg_diagnostics_io_seconds_total'
    f'{{job="postgres", {IO_OPERATION_MATCHER}}}[$__rate_interval]))'
    f' / ({IO_GROUP_BY} (rate(pg_diagnostics_io_operations_total'
    f'{{job="postgres", {IO_OPERATION_MATCHER}}}[$__rate_interval])) > 0)'
)
DIAGNOSTIC_LAYOUT = {
    "WAL 平均写入耗时": (0, 95, 8, 8),
    "WAL 平均同步耗时": (8, 95, 8, 8),
    "WAL 写入速率": (16, 95, 8, 8),
    "WAL 同步速率": (0, 103, 8, 8),
    "WAL 生成速率": (8, 103, 8, 8),
    "WAL 缓冲区满事件速率": (16, 103, 8, 8),
    WAIT_PANEL_TITLE: (0, 111, 24, 8),
    IO_RATE_TITLE: (0, 119, 12, 8),
    IO_AVERAGE_TITLE: (12, 119, 12, 8),
}
REQUIRED_METRICS = (
    "payment_hub_http_requests_total",
    "payment_hub_http_request_duration_seconds_bucket",
    "payment_hub_db_pool_connections_in_use",
    "payment_hub_db_pool_empty_acquires_total",
    "pg_stat_database_xact_commit",
    "pg_benchmark_waiting_locks",
    "pg_stat_database_blks_hit",
    "pg_stat_database_blks_read",
    "pg_stat_database_temp_files",
    "pg_stat_bgwriter_checkpoint_write_time_total",
    "pg_up",
) + GO_RESOURCE_METRICS + (
    "pg_diagnostics_wal_write_total",
    "pg_diagnostics_wal_sync_total",
    "pg_diagnostics_wal_write_seconds_total",
    "pg_diagnostics_wal_sync_seconds_total",
    "pg_diagnostics_wal_buffers_full_total",
    "pg_diagnostics_wal_bytes_total",
    "pg_diagnostics_wait_active_sessions",
    "pg_diagnostics_io_operations_total",
    "pg_diagnostics_io_seconds_total",
)
REQUIRED_UP_SELECTORS = ('up{job="payment-hub"}', 'up{job="postgres"}')
DB_DURATION_METRICS = (
    "payment_hub_db_pool_acquire_duration_seconds",
    "payment_hub_db_pool_hold_duration_seconds",
    "payment_hub_db_transaction_duration_seconds",
    "payment_hub_db_commit_duration_seconds",
)
FORBIDDEN_LABEL_TOKENS = (
    "usename",
    "application_name",
    "order_id",
    "order_no",
    "order_number",
    "payment_id",
    "request_id",
    "trace_id",
    "user_id",
)
# 只允许 Grafana 内置的 $__rate_interval / $__range 等变量，不允许看板自定义变量。
TEMPLATE_VARIABLE = re.compile(r"\$(?!__)[A-Za-z_][A-Za-z0-9_]*")


def load_dashboard():
    with DASHBOARD.open(encoding="utf-8") as handle:
        return json.load(handle)


def iter_targets(panel):
    targets = panel.get("targets")
    if not isinstance(targets, list):
        return []
    return [target for target in targets if isinstance(target, dict)]


def all_expressions(dashboard):
    expressions = []
    for panel in dashboard["panels"]:
        for target in iter_targets(panel):
            expression = target.get("expr")
            if isinstance(expression, str):
                expressions.append(expression)
    return expressions


def datasource_name(reference):
    if isinstance(reference, str):
        return reference
    if isinstance(reference, dict):
        return reference.get("name")
    return None


class DashboardJsonTest(unittest.TestCase):
    def setUp(self):
        self.dashboard = load_dashboard()
        self.panels = self.dashboard["panels"]

    def test_identity_and_time_window(self):
        self.assertEqual(self.dashboard["uid"], EXPECTED_UID)
        self.assertEqual(self.dashboard["title"], EXPECTED_TITLE)
        self.assertEqual(self.dashboard["schemaVersion"], EXPECTED_SCHEMA_VERSION)
        self.assertEqual(self.dashboard["time"], EXPECTED_TIME)
        self.assertEqual(self.dashboard["refresh"], EXPECTED_REFRESH)

    def test_panel_count_and_group_titles(self):
        self.assertIsInstance(self.panels, list)
        self.assertEqual(len(self.panels), EXPECTED_PANEL_COUNT)
        row_titles = [
            panel["title"] for panel in self.panels if panel.get("type") == "row"
        ]
        self.assertEqual(tuple(row_titles), EXPECTED_GROUP_TITLES)
        for title in EXPECTED_GROUP_TITLES:
            with self.subTest(title=title):
                self.assertIn(title, row_titles)

    def test_go_resource_row_and_panels(self):
        row_indexes = [
            index
            for index, panel in enumerate(self.panels)
            if panel.get("type") == "row" and panel.get("title") == "Go 资源"
        ]
        self.assertEqual(len(row_indexes), 1, "缺少标题为“Go 资源”的 row")

        start = row_indexes[0] + 1
        end = len(self.panels)
        for index in range(start, len(self.panels)):
            if self.panels[index].get("type") == "row":
                end = index
                break
        go_panels = self.panels[start:end]

        self.assertEqual(len(go_panels), 6, "“Go 资源”行下应有 6 个面板")

        panels_by_title = {panel["title"]: panel for panel in go_panels}
        self.assertEqual(
            set(panels_by_title),
            set(GO_RESOURCE_PANELS),
            f"Go 资源面板标题不符：{sorted(panels_by_title)}",
        )

        for title, expected_expr in GO_RESOURCE_PANELS.items():
            with self.subTest(panel=title):
                panel = panels_by_title[title]
                self.assertEqual(panel.get("type"), "timeseries")
                self.assertEqual(
                    datasource_name(panel.get("datasource")), "Prometheus"
                )
                targets = iter_targets(panel)
                self.assertEqual(len(targets), 1)
                target = targets[0]
                self.assertEqual(
                    datasource_name(target.get("datasource")), "Prometheus"
                )
                self.assertEqual(target.get("expr"), expected_expr)

                grid = panel["gridPos"]
                self.assertEqual(
                    (grid["x"], grid["y"]), GO_RESOURCE_LAYOUT[title]
                )
                self.assertEqual((grid["h"], grid["w"]), (8, 8))

        for index, left in enumerate(go_panels):
            for right in go_panels[index + 1:]:
                left_grid = left["gridPos"]
                right_grid = right["gridPos"]
                overlaps = (
                    left_grid["x"] < right_grid["x"] + right_grid["w"]
                    and right_grid["x"] < left_grid["x"] + left_grid["w"]
                    and left_grid["y"] < right_grid["y"] + right_grid["h"]
                    and right_grid["y"] < left_grid["y"] + left_grid["h"]
                )
                self.assertFalse(
                    overlaps,
                    f"Go 资源面板重叠：{left['title']} 与 {right['title']}",
                )

    def test_original_panels_are_preserved(self):
        ids = [panel["id"] for panel in self.panels]
        self.assertTrue(
            ORIGINAL_PANEL_IDS.issubset(ids),
            f"原有面板 id 丢失：{sorted(ORIGINAL_PANEL_IDS - set(ids))}",
        )
        titles = {panel["title"] for panel in self.panels}
        for title in (
            "HTTP 请求速率",
            "整轮 P95 延迟（按路由）",
            "连接池获取耗时滚动 P95/P99（按结果）",
            "事务耗时滚动 P95/P99（按操作与结果）",
            "提交耗时滚动 P95/P99（按操作与结果）",
            "PostgreSQL 事务速率",
            "等待锁的会话数",
            "抓取状态：pg_up",
        ):
            with self.subTest(title=title):
                self.assertIn(title, titles)

    def test_diagnostic_row_and_panels(self):
        row_indexes = [
            index
            for index, panel in enumerate(self.panels)
            if panel.get("type") == "row"
            and panel.get("title") == DIAGNOSTIC_ROW_TITLE
        ]
        self.assertEqual(len(row_indexes), 1, "缺少“PostgreSQL 按需诊断”行")
        row_index = row_indexes[0]
        row = self.panels[row_index]
        self.assertFalse(row["collapsed"])
        self.assertEqual(row["id"], 36)
        self.assertEqual(row["gridPos"], {"h": 1, "w": 24, "x": 0, "y": 94})
        self.assertEqual(row["targets"], [])

        diagnostic_panels = self.panels[row_index + 1:]
        expected_titles = [
            *WAL_PANELS,
            WAIT_PANEL_TITLE,
            IO_RATE_TITLE,
            IO_AVERAGE_TITLE,
        ]
        self.assertEqual(
            [panel["title"] for panel in diagnostic_panels], expected_titles
        )
        self.assertEqual(len(diagnostic_panels), 9)
        self.assertEqual(
            [panel["id"] for panel in diagnostic_panels], list(range(37, 46))
        )
        self.assertEqual(
            [panel["title"] for panel in self.panels if panel["type"] == "row"][-1],
            DIAGNOSTIC_ROW_TITLE,
            "按需诊断行应是最后一个分组",
        )

        for panel in diagnostic_panels:
            with self.subTest(panel=panel["title"]):
                self.assertEqual(panel["type"], "timeseries")
                self.assertEqual(
                    datasource_name(panel.get("datasource")), "Prometheus"
                )
                targets = iter_targets(panel)
                self.assertEqual(len(targets), 1)
                self.assertEqual(
                    datasource_name(targets[0].get("datasource")), "Prometheus"
                )
                grid = panel["gridPos"]
                self.assertEqual(
                    (grid["x"], grid["y"], grid["w"], grid["h"]),
                    DIAGNOSTIC_LAYOUT[panel["title"]],
                )

    def test_wal_panels_use_instance_rates_and_positive_denominators(self):
        panels = {panel["title"]: panel for panel in self.panels}
        for title, (expected_expr, expected_unit) in WAL_PANELS.items():
            with self.subTest(panel=title):
                panel = panels[title]
                targets = iter_targets(panel)
                self.assertEqual(len(targets), 1)
                expression = targets[0]["expr"]
                self.assertEqual(expression, expected_expr)
                self.assertIn('job="postgres"', expression)
                self.assertIn("$__rate_interval", expression)
                self.assertNotIn("vector(0)", expression)
                self.assertEqual(
                    panel["fieldConfig"]["defaults"]["unit"], expected_unit
                )
                self.assertEqual(panel["fieldConfig"]["defaults"]["min"], 0)
                description = panel["description"]
                self.assertIn("实例级", description)
                self.assertIn("诊断", description)
                self.assertTrue(
                    "No data" in description or "无数据" in description,
                    f"{title} 未说明无数据",
                )

        for title in ("WAL 平均写入耗时", "WAL 平均同步耗时"):
            with self.subTest(panel=title):
                panel = panels[title]
                expression = iter_targets(panel)[0]["expr"]
                self.assertIn(" / (rate(", expression)
                self.assertIn("> 0", expression)
                self.assertIn("track_wal_io_timing", panel["description"])
        self.assertIn(
            "不是设备实际写入", panels["WAL 生成速率"]["description"]
        )
        self.assertIn("open_datasync", panels["WAL 平均同步耗时"]["description"])

    def test_wait_event_panel_is_stacked_snapshot(self):
        panels = {panel["title"]: panel for panel in self.panels}
        panel = panels[WAIT_PANEL_TITLE]
        targets = iter_targets(panel)
        self.assertEqual(len(targets), 1)
        expression = targets[0]["expr"]
        self.assertEqual(expression, WAIT_EVENT_EXPR)
        self.assertEqual(expression.count(" or "), 5)
        for event_type, event in WAIT_EVENT_PAIRS:
            with self.subTest(wait_event=f"{event_type}/{event}"):
                self.assertIn(
                    f'wait_event_type="{event_type}", wait_event="{event}"',
                    expression,
                )
        for token in ("rate(", "increase(", "irate(", "sum_over_time("):
            with self.subTest(forbidden=token):
                self.assertNotIn(token, expression)

        defaults = panel["fieldConfig"]["defaults"]
        self.assertEqual(defaults["unit"], "short")
        self.assertEqual(
            defaults["custom"]["stacking"], {"group": "A", "mode": "normal"}
        )
        legend = targets[0]["legendFormat"]
        self.assertIn("{{wait_event_type}}", legend)
        self.assertIn("{{wait_event}}", legend)

        description = panel["description"]
        for token in (
            "快照",
            "不是累计",
            "正常堆叠",
            "不是百分比",
            "payment_hub_diagnostics",
            "5 秒",
        ):
            with self.subTest(token=token):
                self.assertIn(token, description)

    def test_io_panels_keep_dimensions_and_positive_time_denominators(self):
        panels = {panel["title"]: panel for panel in self.panels}
        for title, expected_expr, expected_unit in (
            (IO_RATE_TITLE, IO_RATE_EXPR, "ops"),
            (IO_AVERAGE_TITLE, IO_AVERAGE_EXPR, "s"),
        ):
            with self.subTest(panel=title):
                panel = panels[title]
                targets = iter_targets(panel)
                self.assertEqual(len(targets), 1)
                expression = targets[0]["expr"]
                self.assertEqual(expression, expected_expr)
                self.assertIn('job="postgres"', expression)
                self.assertIn("$__rate_interval", expression)
                self.assertNotIn("vector(0)", expression)
                self.assertIn(IO_GROUP_BY, expression)
                for operation in IO_OPERATIONS:
                    self.assertIn(operation, expression)
                self.assertEqual(
                    panel["fieldConfig"]["defaults"]["unit"], expected_unit
                )
                legend = targets[0]["legendFormat"]
                for label in ("backend_type", "object", "context", "operation"):
                    self.assertIn("{{" + label + "}}", legend)

                description = panel["description"]
                self.assertIn("实例级", description)
                self.assertIn("诊断", description)
                self.assertIn("writeback", description)
                self.assertIn("块", description)
                self.assertIn("fsync", description)
                self.assertIn("不适用", description)

        average_expression = iter_targets(panels[IO_AVERAGE_TITLE])[0]["expr"]
        self.assertIn("pg_diagnostics_io_seconds_total", average_expression)
        self.assertIn("pg_diagnostics_io_operations_total", average_expression)
        self.assertIn("> 0", average_expression)
        average_description = panels[IO_AVERAGE_TITLE]["description"]
        self.assertIn("track_io_timing", average_description)
        self.assertTrue(
            "No data" in average_description or "无数据" in average_description
        )

    def test_all_panels_do_not_overlap(self):
        for index, left in enumerate(self.panels):
            for right in self.panels[index + 1:]:
                left_grid = left["gridPos"]
                right_grid = right["gridPos"]
                overlaps = (
                    left_grid["x"] < right_grid["x"] + right_grid["w"]
                    and right_grid["x"] < left_grid["x"] + left_grid["w"]
                    and left_grid["y"] < right_grid["y"] + right_grid["h"]
                    and right_grid["y"] < left_grid["y"] + left_grid["h"]
                )
                self.assertFalse(
                    overlaps,
                    f"面板重叠：{left['title']} 与 {right['title']}",
                )

    def test_rows_are_full_width_and_ordered(self):
        rows = [panel for panel in self.panels if panel["type"] == "row"]
        self.assertEqual(
            [row["gridPos"]["y"] for row in rows],
            sorted(row["gridPos"]["y"] for row in rows),
        )
        for row in rows:
            with self.subTest(row=row["title"]):
                self.assertEqual(row["gridPos"]["h"], 1)
                self.assertEqual(row["gridPos"]["w"], 24)

    def test_every_panel_has_required_structure(self):
        for panel in self.panels:
            with self.subTest(panel=panel.get("title")):
                for key in ("id", "type", "title", "gridPos", "targets"):
                    self.assertIn(key, panel)
                self.assertIsInstance(panel["id"], int)
                self.assertGreater(panel["id"], 0)
                self.assertIsInstance(panel["type"], str)
                self.assertTrue(panel["type"])
                self.assertIsInstance(panel["title"], str)
                self.assertTrue(panel["title"])
                self.assertIsInstance(panel["gridPos"], dict)
                self.assertIsInstance(panel["targets"], list)
                if panel["type"] != "row":
                    self.assertTrue(
                        panel["targets"], f"{panel['title']} 缺少查询 target"
                    )
                    for target in iter_targets(panel):
                        self.assertIsInstance(target.get("expr"), str)
                        self.assertTrue(target["expr"].strip())

    def test_panel_ids_are_unique_and_grid_positions_non_zero(self):
        ids = [panel["id"] for panel in self.panels]
        self.assertEqual(len(ids), len(set(ids)), f"面板 id 重复：{ids}")
        for panel in self.panels:
            with self.subTest(panel=panel["title"]):
                grid = panel["gridPos"]
                for key in ("h", "w", "x", "y"):
                    self.assertIn(key, grid)
                    self.assertIsInstance(grid[key], int)
                self.assertGreater(grid["h"], 0)
                self.assertGreater(grid["w"], 0)
                self.assertGreaterEqual(grid["x"], 0)
                self.assertGreaterEqual(grid["y"], 0)
                self.assertLessEqual(grid["x"] + grid["w"], 24)

    def test_queries_cover_contract_metrics(self):
        expressions = all_expressions(self.dashboard)
        self.assertTrue(expressions, "看板中没有任何 target.expr")
        text = "\n".join(expressions)
        for metric in REQUIRED_METRICS:
            with self.subTest(metric=metric):
                self.assertIn(metric, text)
        for selector in REQUIRED_UP_SELECTORS:
            with self.subTest(selector=selector):
                self.assertIn(selector, text)
        self.assertRegex(text, r"(?<![A-Za-z0-9_])up\{")
        self.assertRegex(text, r"(?<![A-Za-z0-9_])pg_up\b")

    def test_database_durations_include_quantiles_and_sample_counts(self):
        expressions = all_expressions(self.dashboard)
        for metric in DB_DURATION_METRICS:
            with self.subTest(metric=metric):
                quantiles = [
                    expr for expr in expressions if f"{metric}_bucket" in expr
                ]
                for quantile in ("0.95", "0.99"):
                    self.assertTrue(
                        any(f"histogram_quantile({quantile}," in expr for expr in quantiles),
                        f"{metric} 缺少分位数 {quantile}",
                    )
                self.assertTrue(
                    any(f"{metric}_count" in expr for expr in expressions),
                    f"{metric} 缺少样本量",
                )
                if metric.endswith(("transaction_duration_seconds", "commit_duration_seconds")):
                    self.assertTrue(all("operation" in expr for expr in quantiles))

    def test_rolling_http_quantiles_use_the_same_route_and_window(self):
        expressions = [
            expr for expr in all_expressions(self.dashboard)
            if "payment_hub_http_request_duration_seconds_bucket" in expr
            and "$__rate_interval" in expr
        ]
        p95 = [expr for expr in expressions if "histogram_quantile(0.95," in expr]
        self.assertEqual(len(p95), 1)
        self.assertIn("sum by (le, route)", p95[0])
        self.assertIn(p95[0].replace("histogram_quantile(0.95,", "histogram_quantile(0.99,"), expressions)

    def test_queries_use_grafana_time_variables(self):
        expressions = all_expressions(self.dashboard)
        text = "\n".join(expressions)
        self.assertIn("$__rate_interval", text)
        self.assertNotIn("[1m]", text)
        self.assertIn("$__range", text)

        round_p95 = [
            panel
            for panel in self.panels
            if panel.get("title") == "整轮 P95 延迟（按路由）"
        ]
        self.assertEqual(len(round_p95), 1)
        round_p95_expr = round_p95[0]["targets"][0]["expr"]
        self.assertIn("histogram_quantile", round_p95_expr)
        self.assertIn("increase(", round_p95_expr)
        self.assertIn("[$__range]", round_p95_expr)

    def test_round_p95_is_instant_stat_result(self):
        round_p95 = [
            panel
            for panel in self.panels
            if panel.get("title") == "整轮 P95 延迟（按路由）"
        ]
        self.assertEqual(len(round_p95), 1)
        panel = round_p95[0]
        self.assertIn(panel.get("type"), ("stat", "table"))

        targets = panel.get("targets")
        self.assertIsInstance(targets, list)
        self.assertEqual(len(targets), 1)
        target = targets[0]
        self.assertIs(target.get("instant"), True)
        self.assertIs(target.get("range"), False)

        expression = target.get("expr", "")
        self.assertIn("histogram_quantile", expression)
        self.assertIn("increase(", expression)
        self.assertIn("[$__range]", expression)

    def test_no_forbidden_labels_or_template_variables(self):
        expressions = all_expressions(self.dashboard)
        text = "\n".join(expressions)
        for token in FORBIDDEN_LABEL_TOKENS:
            with self.subTest(token=token):
                self.assertNotIn(token, text)

        self.assertEqual(
            self.dashboard.get("templating", {}).get("list", []),
            [],
            "看板不应定义模板变量",
        )
        serialized = json.dumps(self.dashboard, ensure_ascii=False)
        unexpected = sorted(set(TEMPLATE_VARIABLE.findall(serialized)))
        self.assertEqual(unexpected, [], f"引用了未知模板变量：{unexpected}")

    def test_datasource_references_prometheus(self):
        for panel in self.panels:
            if panel.get("type") == "row":
                continue
            with self.subTest(panel=panel["title"]):
                self.assertEqual(
                    datasource_name(panel.get("datasource")), "Prometheus"
                )
                for target in iter_targets(panel):
                    self.assertEqual(
                        datasource_name(target.get("datasource")), "Prometheus"
                    )


if __name__ == "__main__":
    unittest.main()
