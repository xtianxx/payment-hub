import unittest
from pathlib import Path

import yaml

REPO = Path(__file__).resolve().parents[2]
QUERIES = REPO / "deploy" / "observability" / "postgres-exporter-diagnostics-queries.yaml"
OVERLAY = REPO / "deploy" / "compose.observability.diagnostics.yaml"
BASE_QUERIES = REPO / "deploy" / "observability" / "postgres-exporter-queries.yaml"
BASE_COMPOSE = REPO / "deploy" / "compose.observability.yaml"

WAIT_PAIRS = {
    ("IO", "WALSync"),
    ("IO", "WALWrite"),
    ("LWLock", "WALWrite"),
    ("LWLock", "WALInsert"),
    ("Lock", "transactionid"),
    ("IPC", "SyncRep"),
}
IO_OPERATIONS = {"read", "write", "writeback", "fsync", "extend"}


def load(path):
    return yaml.safe_load(path.read_text(encoding="utf-8"))


def metrics(namespace_data):
    result = {}
    for entry in namespace_data["metrics"]:
        result.update(entry)
    return result


def metric_columns(data, namespace):
    return metrics(data[namespace])


class DiagnosticsQueriesTest(unittest.TestCase):
    def setUp(self):
        self.data = load(QUERIES)
        self.base = load(BASE_QUERIES)

    def test_benchmark_lock_metrics_are_preserved(self):
        self.assertEqual(self.data["pg_benchmark"], self.base["pg_benchmark"])

    def test_wal_counters_have_exact_names_and_counter_usage(self):
        expected = {
            "pg_diagnostics_wal": {
                "write_total",
                "sync_total",
                "buffers_full_total",
                "bytes_total",
            },
            "pg_diagnostics_wal_write": {"seconds_total"},
            "pg_diagnostics_wal_sync": {"seconds_total"},
        }
        for namespace, columns in expected.items():
            with self.subTest(namespace=namespace):
                declared = metric_columns(self.data, namespace)
                self.assertEqual(set(declared), columns)
                for column, definition in declared.items():
                    with self.subTest(column=column):
                        self.assertEqual(definition["usage"], "COUNTER")
                        self.assertTrue(definition["description"])
        self.assertIn("pg_stat_wal", self.data["pg_diagnostics_wal"]["query"])

    def test_wal_timing_series_are_gated_instead_of_zero_filled(self):
        write_query = self.data["pg_diagnostics_wal_write"]["query"]
        sync_query = self.data["pg_diagnostics_wal_sync"]["query"]
        self.assertIn("track_wal_io_timing", write_query)
        self.assertIn("track_wal_io_timing", sync_query)
        self.assertNotIn("COALESCE", write_query)
        self.assertNotIn("COALESCE", sync_query)
        self.assertIn("fsync", sync_query)
        self.assertIn("wal_sync_method", sync_query)
        for method in ("fdatasync", "fsync", "fsync_writethrough"):
            self.assertIn(method, sync_query)

    def test_wait_query_is_scoped_to_diagnostic_database_and_active_clients(self):
        query = self.data["pg_diagnostics_wait"]["query"]
        self.assertIn("payment_hub_diagnostics", query)
        self.assertIn("pg_database", query)
        self.assertIn("pg_stat_activity", query)
        self.assertIn("backend_type = 'client backend'", query)
        self.assertIn("state = 'active'", query)
        self.assertIn("pg_has_role(current_user, 'pg_read_all_stats', 'USAGE')", query)
        self.assertIn("CROSS JOIN target_database", query)
        for event_type, wait_event in WAIT_PAIRS:
            with self.subTest(wait_event_type=event_type, wait_event=wait_event):
                self.assertIn(f"('{event_type}', '{wait_event}')", query)
        self.assertIn("COALESCE", query)
        self.assertIn("active_sessions", query)

    def test_wait_gauge_has_expected_name_and_labels(self):
        declared = metric_columns(self.data, "pg_diagnostics_wait")
        self.assertEqual(declared["active_sessions"]["usage"], "GAUGE")
        labels = {
            name
            for name, definition in declared.items()
            if definition["usage"] == "LABEL"
        }
        self.assertEqual(labels, {"wait_event_type", "wait_event"})

    def test_io_operations_are_long_format_counters(self):
        namespace = "pg_diagnostics_io_operations"
        declared = metric_columns(self.data, namespace)
        self.assertEqual(declared["total"]["usage"], "COUNTER")
        labels = {
            name
            for name, definition in declared.items()
            if definition["usage"] == "LABEL"
        }
        self.assertEqual(labels, {"backend_type", "object", "context", "operation"})
        query = self.data[namespace]["query"]
        self.assertIn("LATERAL", query)
        self.assertIn("total IS NOT NULL", query)
        for operation in IO_OPERATIONS:
            with self.subTest(operation=operation):
                self.assertIn(f"('{operation}'", query)
        self.assertIn("io.writebacks", query)
        self.assertIn("io.fsyncs", query)

    def test_io_seconds_are_gated_and_exclude_not_applicable_rows(self):
        namespace = "pg_diagnostics_io"
        declared = metric_columns(self.data, namespace)
        self.assertEqual(set(declared), {"backend_type", "object", "context", "operation", "seconds_total"})
        self.assertEqual(declared["seconds_total"]["usage"], "COUNTER")
        for label in ("backend_type", "object", "context", "operation"):
            self.assertEqual(declared[label]["usage"], "LABEL")
        query = self.data[namespace]["query"]
        self.assertIn("track_io_timing", query)
        self.assertIn("seconds_total IS NOT NULL", query)
        for column in ("read_time", "write_time", "writeback_time", "fsync_time", "extend_time"):
            with self.subTest(column=column):
                self.assertIn(f"io.{column}", query)

    def test_metric_names_match_required_contract(self):
        names = set()
        for namespace in self.data:
            for column, definition in metric_columns(self.data, namespace).items():
                if definition["usage"] in ("COUNTER", "GAUGE"):
                    names.add(f"{namespace}_{column}")
        self.assertEqual(
            names,
            {
                "pg_benchmark_waiting_locks",
                "pg_benchmark_granted_locks",
                "pg_diagnostics_wal_write_total",
                "pg_diagnostics_wal_sync_total",
                "pg_diagnostics_wal_buffers_full_total",
                "pg_diagnostics_wal_bytes_total",
                "pg_diagnostics_wal_write_seconds_total",
                "pg_diagnostics_wal_sync_seconds_total",
                "pg_diagnostics_wait_active_sessions",
                "pg_diagnostics_io_operations_total",
                "pg_diagnostics_io_seconds_total",
            },
        )


class DiagnosticsComposeOverlayTest(unittest.TestCase):
    def test_overlay_only_replaces_the_exporter_query_mount(self):
        overlay = load(OVERLAY)
        services = overlay["services"]
        self.assertEqual(set(services), {"postgres-exporter"})
        exporter = services["postgres-exporter"]
        self.assertEqual(set(exporter), {"volumes"})
        self.assertEqual(len(exporter["volumes"]), 1)
        mount = exporter["volumes"][0]
        self.assertEqual(mount["type"], "bind")
        self.assertEqual(mount["target"], "/etc/postgres-exporter/queries.yaml")
        self.assertEqual(
            Path(mount["source"]).name,
            "postgres-exporter-diagnostics-queries.yaml",
        )
        self.assertTrue(mount["read_only"])

    def test_default_stack_does_not_load_diagnostics(self):
        base_compose_text = BASE_COMPOSE.read_text(encoding="utf-8")
        base_query_text = BASE_QUERIES.read_text(encoding="utf-8")
        self.assertNotIn("diagnostics", base_compose_text)
        self.assertNotIn("pg_diagnostics", base_query_text)


if __name__ == "__main__":
    unittest.main()
