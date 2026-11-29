"""distinct_orders 审计的真实 PostgreSQL 反例测试。

使用一次性临时容器、临时端口和 tmpfs 数据目录，只验证 audit.sql 与审计比较；
不启动应用或 k6，也不接触任何现有业务数据库。容器名称随机，结束时强制删除。
"""

from __future__ import annotations

import json
import os
import secrets
import shutil
import subprocess
import time
import unittest
from pathlib import Path
from typing import Any, Dict, Optional

import audit
import fixtures

SCENARIO_DIR = Path(__file__).resolve().parent
REPO = SCENARIO_DIR.parents[4]
MIGRATIONS = REPO / "migrations"
AUDIT_SQL = SCENARIO_DIR / "audit.sql"
PG_IMAGE = (
    "docker.io/library/postgres:16.15-bookworm"
    "@sha256:5983db9a9c6ad225a48a46cfe2e03e6680b1826662befd0465eb05b34cb1c64e"
)
DATABASE = "payment_correctness_test"
USER = "phc_test"


class PostgresAuditCounterexampleTest(unittest.TestCase):
    container = ""
    port = 0
    password = ""
    psql = ""
    docker = ""

    @classmethod
    def setUpClass(cls) -> None:
        cls.docker = shutil.which("docker") or ""
        cls.psql = shutil.which("psql") or ""
        if not cls.docker:
            raise unittest.SkipTest("未找到 docker，跳过真实数据库反例测试")
        if not cls.psql:
            raise unittest.SkipTest("未找到 psql，跳过真实数据库反例测试")
        image = subprocess.run(
            [cls.docker, "image", "inspect", PG_IMAGE],
            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=False,
        )
        if image.returncode != 0:
            raise unittest.SkipTest("本地固定 PostgreSQL 镜像不存在，跳过真实数据库反例测试")

        cls.container = "phc-audit-" + secrets.token_hex(6)
        cls.password = secrets.token_hex(16)
        env = {
            "PATH": os.environ.get("PATH", "/usr/bin:/bin"),
            "HOME": "/tmp",
            "TZ": "UTC",
            "DOCKER_HOST": "unix:///var/run/docker.sock",
            "POSTGRES_USER": USER,
            "POSTGRES_DB": DATABASE,
            "POSTGRES_PASSWORD": cls.password,
        }
        run = subprocess.run(
            [
                cls.docker, "run", "-d", "--rm", "--pull", "never",
                "--platform", "linux/amd64",
                "--name", cls.container,
                "--tmpfs", "/var/lib/postgresql/data:rw",
                "-e", "POSTGRES_USER", "-e", "POSTGRES_DB", "-e", "POSTGRES_PASSWORD",
                "-p", "127.0.0.1:0:5432",
                PG_IMAGE,
            ],
            env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
            text=True, timeout=60, check=False,
        )
        if run.returncode != 0:
            raise RuntimeError("一次性 PostgreSQL 容器启动失败")
        try:
            cls.port = cls._mapped_port(cls.docker, cls.container)
            cls._wait_ready(cls.docker, cls.container)
            cls._apply_migrations()
        except BaseException:
            cls._remove_container(cls.docker, cls.container)
            raise

    @classmethod
    def tearDownClass(cls) -> None:
        if cls.docker and cls.container:
            cls._remove_container(cls.docker, cls.container)

    @staticmethod
    def _remove_container(docker: str, container: str) -> None:
        subprocess.run(
            [docker, "rm", "-f", container],
            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=30, check=False,
        )

    @staticmethod
    def _mapped_port(docker: str, container: str) -> int:
        proc = subprocess.run(
            [docker, "port", container, "5432/tcp"],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE,
            text=True, timeout=30, check=False,
        )
        if proc.returncode != 0:
            raise RuntimeError("无法读取一次性数据库端口")
        for line in proc.stdout.splitlines():
            line = line.strip()
            if ":" not in line:
                continue
            host, port_text = line.rsplit(":", 1)
            if host != "127.0.0.1":
                raise RuntimeError("一次性数据库端口未绑定回环地址")
            return int(port_text)
        raise RuntimeError("无法解析一次性数据库端口")

    @classmethod
    def _wait_ready(cls, docker: str, container: str) -> None:
        deadline = time.monotonic() + 30
        while time.monotonic() < deadline:
            proc = subprocess.run(
                [docker, "exec", container, "pg_isready", "-U", USER, "-d", DATABASE],
                stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=10, check=False,
            )
            if proc.returncode == 0:
                return
            time.sleep(0.2)
        raise RuntimeError("一次性 PostgreSQL 就绪超时")

    @classmethod
    def _psql_env(cls) -> Dict[str, str]:
        return {
            "PATH": os.environ.get("PATH", "/usr/bin:/bin"),
            "HOME": "/tmp",
            "TZ": "UTC",
            "PGHOST": "127.0.0.1",
            "PGPORT": str(cls.port),
            "PGDATABASE": DATABASE,
            "PGUSER": USER,
            "PGPASSWORD": cls.password,
            "PGSSLMODE": "disable",
            "PGCONNECT_TIMEOUT": "5",
            "PAGER": "cat",
            "PSQL_PAGER": "cat",
        }

    @classmethod
    def _apply_migrations(cls) -> None:
        for path in sorted(MIGRATIONS.glob("*.sql")):
            proc = subprocess.run(
                [
                    cls.docker, "exec", "-i", cls.container,
                    "psql", "-X", "-q", "-v", "ON_ERROR_STOP=1",
                    "-U", USER, "-d", DATABASE,
                ],
                input=path.read_bytes(), stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL, timeout=30, check=False,
            )
            if proc.returncode != 0:
                raise RuntimeError("一次性数据库迁移失败")

    def setUp(self) -> None:
        self.plan = fixtures.make_plan()
        self.stage = "r50"
        self.evidence = fixtures.make_evidence(self.plan, self.stage)

    def apply_db(self, db: Dict[str, Any]) -> None:
        proc = subprocess.run(
            [
                self.psql, "-X", "-q", "-v", "ON_ERROR_STOP=1",
                "-f", "-",
            ],
            env=self._psql_env(), input=fixtures.insert_db_sql(db),
            stdout=subprocess.PIPE, stderr=subprocess.PIPE,
            text=True, timeout=30, check=False,
        )
        self.assertEqual(proc.returncode, 0, "写入确定性测试夹具失败")

    def read_db(self) -> Dict[str, Any]:
        proc = subprocess.run(
            [self.psql, "-X", "-q", "-A", "-t", "-v", "ON_ERROR_STOP=1", "-f", str(AUDIT_SQL)],
            env=self._psql_env(), stdout=subprocess.PIPE, stderr=subprocess.PIPE,
            text=True, timeout=60, check=False,
        )
        self.assertEqual(proc.returncode, 0, "只读数据库快照失败")
        text = proc.stdout.strip()
        try:
            value = json.loads(text)
        except json.JSONDecodeError:
            value = None
            for line in reversed(text.splitlines()):
                if line.startswith("{"):
                    value = json.loads(line)
                    break
        self.assertIsInstance(value, dict, "快照不是 JSON 对象")
        return value

    def audit_live(self, evidence: Optional[Dict[str, Any]] = None) -> Dict[str, Any]:
        db = self.read_db()
        return audit.audit(
            self.plan, db, [evidence if evidence is not None else self.evidence], [self.stage]
        )

    def test_clean_database_passes(self) -> None:
        self.apply_db(fixtures.make_db(self.plan))
        report = self.audit_live()
        self.assertEqual(report["status"], "pass", report["findings"])
        self.assertEqual(report["counts"]["db_orders"], 4)
        self.assertEqual(report["counts"]["mock_transactions"], 4)
        self.assertEqual(report["counts"]["handling_records"], 4)

    def test_same_total_missing_plus_extra_fails(self) -> None:
        db = fixtures.make_db(self.plan)
        fixtures.replace_one_with_extra_order(self.plan, db)
        self.apply_db(db)
        report = self.audit_live()
        codes = {finding["code"] for finding in report["findings"]}
        self.assertEqual(report["status"], "fail")
        self.assertIn("db_missing", codes)
        self.assertIn("db_extra", codes)
        self.assertEqual(report["counts"]["db_orders"], 4)
        self.assertEqual(report["counts"]["missing_db_orders"], 1)
        self.assertEqual(report["counts"]["extra_db_orders"], 1)

    def test_amount_swap_fails(self) -> None:
        db = fixtures.make_db(self.plan)
        fixtures.swap_amounts(
            db,
            self.plan["orders"][0]["order_no"],
            self.plan["orders"][1]["order_no"],
        )
        self.apply_db(db)
        report = self.audit_live()
        codes = {finding["code"] for finding in report["findings"]}
        self.assertEqual(report["status"], "fail")
        self.assertIn("db_amount_mismatch", codes)
        self.assertEqual(report["counts"]["db_orders"], 4)

    def test_extra_channel_record_fails(self) -> None:
        db = fixtures.make_db(self.plan)
        fixtures.add_extra_channel(db)
        self.apply_db(db)
        report = self.audit_live()
        codes = {finding["code"] for finding in report["findings"]}
        self.assertEqual(report["status"], "fail")
        self.assertIn("channel_orphan", codes)
        self.assertEqual(report["counts"]["mock_transactions"], 5)

    def test_missing_response_fails_without_skipping_database_evidence(self) -> None:
        self.apply_db(fixtures.make_db(self.plan))
        records = fixtures.make_records(self.plan, self.stage)
        records[2].update({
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
        report = self.audit_live(evidence)
        codes = {finding["code"] for finding in report["findings"]}
        self.assertEqual(report["status"], "fail")
        self.assertIn("http_response_missing", codes)
        self.assertIn("http_missing", codes)
        self.assertEqual(report["counts"]["db_orders"], 4)
        self.assertEqual(report["counts"]["http_201"], 3)

    def test_extra_result_handling_record_fails(self) -> None:
        db = fixtures.make_db(self.plan)
        order = db["payment_orders"][0]
        db["result_handling_records"].append({
            "id": fixtures.uuid4(8001),
            "payment_order_id": order["id"],
            "request_id": fixtures.uuid4(8002),
            "source": "QUERY",
            "observed_at": "2026-01-01T00:00:00Z",
            "evidence": {
                "platform_reference_id": order["id"],
                "mock_transaction_id": order["mock_transaction_id"],
                "amount": order["amount"],
                "currency": "CNY",
                "result": "SUCCEEDED",
            },
            "result_before": "SUCCEEDED",
            "result_after": "SUCCEEDED",
            "decision": "KEEP_CONFIRMED",
            "reason_code": None,
            "reason_message": None,
        })
        self.apply_db(db)
        report = self.audit_live()
        codes = {finding["code"] for finding in report["findings"]}
        self.assertEqual(report["status"], "fail")
        self.assertIn("handling_extra", codes)


if __name__ == "__main__":
    unittest.main()
