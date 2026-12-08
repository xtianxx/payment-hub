"""正确性测试的薄编排入口。

职责只包括：
1. 校验工具、场景、固定镜像与迁移文件；
2. 创建一次性 Compose PostgreSQL 项目、执行迁移、按当前工作树构建并启动应用；
3. 顺序执行场景定义的两档 k6 到达率阶段；
4. 每阶段做只读数据库快照，调用场景审计，严格判定后立即停止或继续；
5. 只清理本次创建的应用进程、容器、网络、卷与临时凭据。

不负责性能结论、CPU 掩码、五轮基准、Stress、监控栈或 CI 门禁。
固定入口只有 tests/benchmark/run-k6.sh 与 correctness/ 下的文件。
"""

from __future__ import annotations

import argparse
import hashlib
import http.client
import json
import os
import re
import secrets
import shlex
import shutil
import signal
import socket
import subprocess
import sys
import time
from datetime import datetime, timezone
from pathlib import Path
from typing import Any, Dict, List, Mapping, Optional, Sequence, Tuple

from scenarios.distinct_orders import audit as distinct_orders_audit
from scenarios.distinct_orders import spec as distinct_orders_spec
from scenarios.same_order_concurrency import audit as same_order_audit
from scenarios.same_order_concurrency import spec as same_order_spec
from scenarios.same_order_concurrency import spec_conflict as same_order_conflict_spec

sys.dont_write_bytecode = True

CORRECTNESS_DIR = Path(__file__).resolve().parent
REPO = CORRECTNESS_DIR.parents[2]
COMPOSE_BASE = REPO / "deploy" / "compose.yaml"
COMPOSE_TEST = REPO / "deploy" / "compose.test.yaml"
MIGRATIONS = REPO / "migrations"
DEFAULT_ARTIFACTS_ROOT = Path(
    os.environ.get(
        "PAYMENT_HUB_CORRECTNESS_ARTIFACTS_DIR",
        "/tmp/opencode/payment-hub-correctness",
    )
)
DOCKER_HOST = "unix:///var/run/docker.sock"
PG_IMAGE = (
    "docker.io/library/postgres:16.15-bookworm"
    "@sha256:5983db9a9c6ad225a48a46cfe2e03e6680b1826662befd0465eb05b34cb1c64e"
)
MIGRATION_SQL_NAMES = (
    "00001_create_payment_orders.sql",
    "00002_create_mock_transactions.sql",
    "00003_create_result_handling_records.sql",
    "00004_create_payment_notifications.sql",
    "00005_create_refunds.sql",
    "00006_create_refund_notifications.sql",
)
K6_REQUIRED_VERSION = "v2.4.0"
RECORD_MARKER = "CORRECTNESS_RECORD "
LOG_MSG_RE = re.compile(r'\bmsg="((?:[^"\\]|\\.)*)"')
PROJECT_PREFIX = "payment-hub-correctness-"
IMAGE_REF_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._/:@-]{0,255}$")
SCENARIOS = {
    distinct_orders_spec.SCENARIO_ID: (distinct_orders_spec, distinct_orders_audit),
    same_order_spec.SCENARIO_ID: (same_order_spec, same_order_audit),
    same_order_conflict_spec.SCENARIO_ID: (same_order_conflict_spec, same_order_audit),
}
MAX_LOG_BYTES = 4 * 1024 * 1024
MAX_REDACT_BYTES = 64 * 1024 * 1024
K6_TIMEOUT_S = 90
APP_START_TIMEOUT_S = 30
APP_STOP_TIMEOUT_S = 30
COMPOSE_TIMEOUT_S = 150
MIGRATE_TIMEOUT_S = 90
PSQL_TIMEOUT_S = 120
DOWN_TIMEOUT_S = 60


class PreconditionError(RuntimeError):
    """工具、镜像、隔离环境或启动前置条件不满足。"""


class DatabaseIdentityError(PreconditionError):
    """连接成功但数据库名/用户与本次隔离项目不一致。"""


class RunError(RuntimeError):
    """测试已开始，但证据读取或数据库只读快照失败。"""


class InternalError(RuntimeError):
    """编排器自身错误。"""


class TerminationRequested(Exception):
    """SIGTERM 请求退出；由 main 的 finally 执行完整清理。"""


def install_signal_handlers() -> None:
    """SIGTERM 也走 main 的 finally，而不是直接终止进程。"""

    def handler(signum: int, frame: Any) -> None:
        # 第一次请求后忽略后续 SIGTERM，保证清理本身不被再次打断。
        signal.signal(signal.SIGTERM, signal.SIG_IGN)
        raise TerminationRequested(f"signal {signum}")

    signal.signal(signal.SIGTERM, handler)


def utc_now() -> str:
    return datetime.now(timezone.utc).isoformat()


def utc_stamp() -> str:
    return datetime.now(timezone.utc).strftime("%Y%m%dT%H%M%SZ")


def sanitized_env(extra: Optional[Mapping[str, str]] = None) -> Dict[str, str]:
    """只保留无害进程基础变量，不继承凭据、代理或 PG/K6 环境。"""
    keep = ("PATH", "HOME", "TMPDIR", "LANG", "LC_ALL")
    env = {key: os.environ[key] for key in keep if key in os.environ}
    env.setdefault("PATH", "/usr/bin:/bin")
    env.setdefault("HOME", "/tmp")
    env.setdefault("TMPDIR", "/tmp")
    env["TZ"] = "UTC"
    if extra:
        env.update(extra)
    return env


def docker_env(extra: Optional[Mapping[str, str]] = None) -> Dict[str, str]:
    """固定本地 Unix Docker 端点，清除可能把资源带到别处的环境覆盖。"""
    env = sanitized_env(extra)
    env["DOCKER_HOST"] = DOCKER_HOST
    for key in (
        "DOCKER_CONTEXT",
        "DOCKER_TLS_VERIFY",
        "DOCKER_CERT_PATH",
        "COMPOSE_FILE",
        "COMPOSE_PROJECT_NAME",
        "COMPOSE_PROFILES",
        "COMPOSE_ENV_FILES",
    ):
        env.pop(key, None)
    if extra:
        env.update(extra)
    return env


def psql_env(host: str, port: int, database: str, user: str, password: str) -> Dict[str, str]:
    return sanitized_env({
        "PGHOST": host,
        "PGPORT": str(port),
        "PGDATABASE": database,
        "PGUSER": user,
        "PGPASSWORD": password,
        "PGSSLMODE": "disable",
        "PGCONNECT_TIMEOUT": "5",
        "PGTZ": "UTC",
        "PAGER": "cat",
        "PSQL_PAGER": "cat",
    })


def sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as handle:
        for chunk in iter(lambda: handle.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def write_json(path: Path, value: Any) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    temporary = path.with_name(path.name + ".tmp")
    text = json.dumps(value, indent=2, sort_keys=False) + "\n"
    descriptor = os.open(temporary, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    try:
        with os.fdopen(descriptor, "w", encoding="utf-8") as handle:
            handle.write(text)
            handle.flush()
            os.fsync(handle.fileno())
        os.replace(temporary, path)
        os.chmod(path, 0o600)
    finally:
        try:
            temporary.unlink()
        except FileNotFoundError:
            pass


def read_json(path: Path) -> Any:
    with path.open("r", encoding="utf-8") as handle:
        return json.load(handle)


def free_loopback_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
        sock.bind(("127.0.0.1", 0))
        return int(sock.getsockname()[1])


def port_is_free(port: int) -> bool:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
        sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        try:
            sock.bind(("127.0.0.1", port))
        except OSError:
            return False
        return True


def choose_app_port(db_port: int) -> int:
    for _ in range(50):
        port = free_loopback_port()
        if port not in (db_port, 5432) and port_is_free(port):
            return port
    raise PreconditionError("无法选择本地应用回环端口")


def resolve_executable(value: Optional[str], name: str) -> str:
    candidate = value or name
    if os.sep in candidate:
        path = Path(candidate).expanduser()
        if not path.is_file() or not os.access(path, os.X_OK):
            raise PreconditionError(f"未找到可执行文件：{candidate}")
        return str(path.resolve())
    found = shutil.which(candidate)
    if not found:
        raise PreconditionError(f"PATH 中未找到可执行文件：{candidate}")
    return found


def validate_image_ref(value: str) -> str:
    """拒绝空值、空白、控制字符和以 - 开头、可能被当成选项的值。"""
    if not isinstance(value, str) or not value or value.startswith("-"):
        raise PreconditionError("镜像引用不合法")
    if IMAGE_REF_RE.fullmatch(value) is None:
        raise PreconditionError("镜像引用不合法")
    return value


def _version_tuple(value: str) -> Optional[Tuple[int, int, int]]:
    match = re.match(r"^(\d+)\.(\d+)(?:\.(\d+))?", value.strip())
    if match is None:
        return None
    return (int(match.group(1)), int(match.group(2)), int(match.group(3) or 0))


def _go_output_version(value: str) -> Optional[Tuple[int, int, int]]:
    match = re.search(r"\bgo(\d+\.\d+(?:\.\d+)?)\b", value)
    return _version_tuple(match.group(1)) if match else None


def parse_console_records(path: Path) -> Tuple[Optional[List[Dict[str, Any]]], int]:
    """解析 k6 --console-output 的固定标记行；不保留任何原始响应正文。"""
    if not path.is_file():
        return None, 0
    records: List[Dict[str, Any]] = []
    errors = 0
    with path.open("r", encoding="utf-8", errors="replace") as handle:
        for line in handle:
            if RECORD_MARKER not in line:
                continue
            message: Optional[str] = None
            match = LOG_MSG_RE.search(line)
            if match:
                try:
                    message = json.loads('"' + match.group(1) + '"')
                except json.JSONDecodeError:
                    message = None
            if message is None:
                index = line.find(RECORD_MARKER)
                message = line[index:]
            if not message.startswith(RECORD_MARKER):
                errors += 1
                continue
            payload = message[len(RECORD_MARKER):].strip()
            try:
                value = json.loads(payload)
            except json.JSONDecodeError:
                errors += 1
                continue
            if not isinstance(value, dict):
                errors += 1
                continue
            records.append(value)
    return records, errors


def read_summary(path: Path) -> Optional[Dict[str, Any]]:
    if not path.is_file():
        return None
    try:
        value = read_json(path)
    except (OSError, UnicodeDecodeError, json.JSONDecodeError):
        return None
    return value if isinstance(value, dict) else None


def validate_artifacts_root(path: Path) -> Path:
    resolved = path.expanduser().resolve()
    if resolved == REPO or REPO in resolved.parents:
        raise PreconditionError("证据目录必须位于仓库之外")
    if resolved.exists() and not resolved.is_dir():
        raise PreconditionError("证据目录不是目录")
    return resolved


class Runner:
    def __init__(self, args: argparse.Namespace) -> None:
        self.args = args
        self.artifacts_root = validate_artifacts_root(
            Path(args.artifacts_dir) if args.artifacts_dir else DEFAULT_ARTIFACTS_ROOT
        )
        self.scenario_id = args.scenario
        scenario_entry = SCENARIOS.get(self.scenario_id)
        if scenario_entry is None:
            raise PreconditionError("未知场景")
        self.scenario_spec, self.scenario_audit = scenario_entry
        self.scenario_js = self.scenario_spec.SCENARIO_JS
        self.audit_sql = self.scenario_spec.AUDIT_SQL

        self.docker: Optional[str] = None
        self.k6: Optional[str] = None
        self.go: Optional[str] = None
        self.psql: Optional[str] = None

        self.run_id: Optional[str] = None
        self.project: Optional[str] = None
        self.run_dir: Optional[Path] = None
        self.commands_log: Optional[Path] = None
        self.runner_log: Optional[Path] = None

        self.plan: Optional[Dict[str, Any]] = None
        self.migrate_image_id = ""

        self.db_name = ""
        self.db_user = ""
        self.db_password = ""
        self.api_key = ""
        self.client_id = ""
        self.db_port = 0
        self.app_port = 0
        self.app_dsn = ""
        self.container_dsn = ""
        self.psql_env: Dict[str, str] = {}
        self.compose_env: Dict[str, str] = {}

        self.compose_started = False
        self.migration_container = ""
        self.app_proc: Optional[subprocess.Popen[bytes]] = None
        self.k6_proc: Optional[subprocess.Popen[bytes]] = None
        self.app_binary: Optional[Path] = None
        self.app_sha256 = ""
        self.source_info: Dict[str, Any] = {}
        self.image_info: Dict[str, Any] = {}

        self.plan_path: Optional[Path] = None
        self.db_snapshot: Optional[Dict[str, Any]] = None
        self.stage_evidence: List[Dict[str, Any]] = []
        self.audit_final: Optional[Dict[str, Any]] = None
        self.failure: Optional[Dict[str, str]] = None
        self.status = "new"
        self.cleanup_ok = True
        self.cleanup_notes: List[str] = []
        self.secret_leak = False
        self.started_at = utc_now()

    # ---------- 日志与命令 ----------

    def log_event(self, message: str) -> None:
        if self.runner_log is None:
            return
        with self.runner_log.open("a", encoding="utf-8") as handle:
            handle.write(f"{utc_now()} {message}\n")

    def log_command(self, cmd: Sequence[str]) -> None:
        if self.commands_log is None:
            return
        with self.commands_log.open("a", encoding="utf-8") as handle:
            handle.write(f"{utc_now()} $ {shlex.join(str(part) for part in cmd)}\n")

    def run_capture(
        self,
        cmd: Sequence[str],
        env: Mapping[str, str],
        timeout: int,
        error_cls: type,
        message: str,
        cwd: Optional[Path] = None,
    ) -> subprocess.CompletedProcess[str]:
        self.log_command(cmd)
        try:
            proc = subprocess.run(
                list(cmd),
                cwd=str(cwd or REPO),
                env=dict(env),
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
                timeout=timeout,
                check=False,
            )
        except FileNotFoundError:
            raise error_cls(message + "（命令不存在）")
        except subprocess.TimeoutExpired:
            raise error_cls(message + "（超时）")
        if proc.returncode != 0:
            raise error_cls(message)
        return proc

    def run_to_file(
        self,
        cmd: Sequence[str],
        path: Path,
        env: Mapping[str, str],
        timeout: int,
        error_cls: type,
        message: str,
        cwd: Optional[Path] = None,
    ) -> subprocess.CompletedProcess[bytes]:
        self.log_command(cmd)
        path.parent.mkdir(parents=True, exist_ok=True)
        try:
            with path.open("wb") as handle:
                proc = subprocess.run(
                    list(cmd),
                    cwd=str(cwd or REPO),
                    env=dict(env),
                    stdout=handle,
                    stderr=subprocess.STDOUT,
                    timeout=timeout,
                    check=False,
                )
        except FileNotFoundError:
            raise error_cls(message + "（命令不存在）")
        except subprocess.TimeoutExpired:
            raise error_cls(message + "（超时）")
        try:
            os.chmod(path, 0o600)
        except OSError:
            pass
        if proc.returncode != 0:
            raise error_cls(message)
        return proc

    # ---------- 资源身份与目录 ----------

    def _docker_list(self, args: Sequence[str]) -> Optional[str]:
        """返回 list 输出；Docker 不可用或非零时返回 None，由调用方选择 fail closed。"""
        assert self.docker is not None
        try:
            proc = subprocess.run(
                [self.docker, *args], env=docker_env(),
                stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                text=True, timeout=30, check=False,
            )
        except (OSError, subprocess.TimeoutExpired):
            return None
        if proc.returncode != 0:
            return None
        return proc.stdout.strip()

    def project_resources_exist(self, project: str) -> bool:
        if self.docker is None:
            raise PreconditionError("Docker 不可用，无法检查隔离项目")
        commands = [
            ["ps", "-a", "--filter", f"label=com.docker.compose.project={project}",
             "--format", "{{.ID}}"],
            ["volume", "ls", "--filter", f"label=com.docker.compose.project={project}",
             "--format", "{{.Name}}"],
            ["network", "ls", "--filter", f"label=com.docker.compose.project={project}",
             "--format", "{{.Name}}"],
            ["ps", "-a", "--filter", f"name=^{re.escape(project)}-", "--format", "{{.ID}}"],
            ["volume", "ls", "--filter",
             f"name=^{re.escape(project)}_postgres_data$", "--format", "{{.Name}}"],
            ["network", "ls", "--filter",
             f"name=^{re.escape(project)}_default$", "--format", "{{.Name}}"],
        ]
        for args in commands:
            output = self._docker_list(args)
            if output is None:
                raise PreconditionError("Docker 资源检查失败")
            if output:
                return True
        return False

    def prepare_identity(self) -> None:
        for _ in range(10):
            run_id = secrets.token_hex(6)
            project = PROJECT_PREFIX + run_id
            if not self.project_resources_exist(project):
                self.run_id = run_id
                self.project = project
                return
        raise PreconditionError("无法生成不冲突的隔离 Compose 项目名")

    def create_run_layout(self) -> None:
        self.artifacts_root.mkdir(parents=True, exist_ok=True)
        os.chmod(self.artifacts_root, 0o700)
        assert self.run_id is not None
        for attempt in range(5):
            suffix = "" if attempt == 0 else f"-{attempt}"
            run_dir = self.artifacts_root / f"{utc_stamp()}-{self.run_id}{suffix}"
            try:
                run_dir.mkdir(mode=0o700)
                break
            except FileExistsError:
                time.sleep(0.01)
        else:
            raise PreconditionError("无法创建本次证据目录")
        self.run_dir = run_dir
        for name in ("logs", "stages", "build", "app", "k6"):
            path = run_dir / name
            path.mkdir(mode=0o700)
        self.commands_log = run_dir / "commands.log"
        self.runner_log = run_dir / "runner.log"
        for path in (self.commands_log, self.runner_log):
            path.touch(mode=0o600)
        self.log_event("run directory created")

    # ---------- 场景与工具 ----------

    def resolve_tools(self) -> None:
        self.docker = resolve_executable(self.args.docker, "docker")
        self.k6 = resolve_executable(self.args.k6, "k6")
        self.go = resolve_executable(self.args.go, "go")
        self.psql = resolve_executable(self.args.psql, "psql")

    def check_tools(self) -> None:
        assert self.docker is not None and self.k6 is not None
        assert self.go is not None and self.psql is not None
        self.run_capture(
            [self.docker, "version", "--format", "{{.Server.Version}}"],
            docker_env(), 30, PreconditionError, "Docker 不可用",
        )
        self.run_capture(
            [self.docker, "compose", "version"],
            docker_env(), 30, PreconditionError, "Docker Compose 不可用",
        )
        goroot = self.run_capture(
            [self.go, "env", "GOROOT"], sanitized_env({"GOPROXY": "off"}), 30,
            PreconditionError, "无法解析 Go 工具链",
            cwd=REPO,
        ).stdout.strip()
        if goroot:
            selected = Path(goroot) / "bin" / "go"
            if selected.is_file() and os.access(selected, os.X_OK):
                self.go = str(selected)
        go_version = self.run_capture(
            [self.go, "version"], sanitized_env({"GOPROXY": "off"}), 30,
            PreconditionError, "Go 不可用",
        ).stdout.strip()
        try:
            go_mod = (REPO / "go.mod").read_text(encoding="utf-8")
        except OSError:
            raise PreconditionError("无法读取 go.mod")
        match = re.search(r"(?m)^go\s+(\S+)\s*$", go_mod)
        if match is None:
            raise PreconditionError("go.mod 缺少 go 指令")
        required_version = _version_tuple(match.group(1))
        actual_version = _go_output_version(go_version)
        if required_version is None or actual_version is None or actual_version < required_version:
            raise PreconditionError("Go 版本低于 go.mod 要求")
        k6_version = self.run_capture(
            [self.k6, "version"], sanitized_env(), 30, PreconditionError, "k6 不可用",
        )
        k6_text = (k6_version.stdout or k6_version.stderr).strip()
        if not re.match(rf"^k6\s+{re.escape(K6_REQUIRED_VERSION)}(\s|$)", k6_text):
            raise PreconditionError("k6 版本必须为 v2.4.0")
        self.run_capture(
            [self.psql, "--version"], sanitized_env(), 30, PreconditionError, "psql 不可用",
        )
        inspect_cmd = [self.k6, "inspect"]
        for key, value in self.scenario_spec.inspect_environment().items():
            inspect_cmd.extend(["-e", f"{key}={value}"])
        inspect_cmd.append(str(self.scenario_js))
        self.run_capture(
            inspect_cmd, sanitized_env(), 30,
            PreconditionError, "k6 场景语法检查失败",
        )

    def check_images(self) -> None:
        assert self.docker is not None
        migrate_image = validate_image_ref(self.args.migrate_image)
        info = self.run_capture(
            [
                self.docker, "image", "inspect",
                "--format", "{{.Id}}", "--", migrate_image,
            ],
            docker_env(), 30, PreconditionError, "本地迁移镜像不存在",
        )
        image_id = info.stdout.strip()
        if re.fullmatch(r"sha256:[0-9a-f]{64}", image_id) is None:
            raise PreconditionError("迁移镜像 ID 无效")
        self.migrate_image_id = image_id
        self.image_info["migrate_ref"] = migrate_image
        self.image_info["migrate_id"] = image_id
        self.run_capture(
            [
                self.docker, "image", "inspect",
                "--format", "{{.Id}}", "--", PG_IMAGE,
            ],
            docker_env(), 30, PreconditionError, "本地 PostgreSQL 固定镜像不存在",
        )
        self.image_info["postgres_ref"] = PG_IMAGE

        version = self.run_capture(
            [
                self.docker, "run", "--rm", "--pull", "never", "--network", "none",
                "--entrypoint", "/usr/local/bin/goose", "--", image_id, "-version",
            ],
            docker_env(), 30, PreconditionError, "迁移镜像 Goose 版本检查失败",
        )
        if "goose version: v3.29.0" not in (version.stdout or version.stderr):
            raise PreconditionError("迁移镜像 Goose 版本必须为 v3.29.0")

        listing = self.run_capture(
            [
                self.docker, "run", "--rm", "--pull", "never", "--network", "none",
                "--entrypoint", "/bin/ls", "--", image_id, "-1", "/migrations",
            ],
            docker_env(), 30, PreconditionError, "迁移镜像文件列表读取失败",
        )
        names = {line.strip() for line in listing.stdout.splitlines() if line.strip()}
        if names != set(MIGRATION_SQL_NAMES):
            raise PreconditionError("迁移镜像包含的 SQL 文件与当前仓库不一致")

        hashes = self.run_capture(
            [
                self.docker, "run", "--rm", "--pull", "never", "--network", "none",
                "--entrypoint", "/usr/bin/sha256sum", "--", image_id,
                *[f"/migrations/{name}" for name in MIGRATION_SQL_NAMES],
            ],
            docker_env(), 30, PreconditionError, "迁移镜像 SQL 摘要读取失败",
        )
        seen: Dict[str, str] = {}
        for line in hashes.stdout.splitlines():
            parts = line.strip().split(None, 1)
            if len(parts) != 2:
                continue
            seen[Path(parts[1]).name] = parts[0]
        for name in MIGRATION_SQL_NAMES:
            if seen.get(name) != sha256_file(MIGRATIONS / name):
                raise PreconditionError("迁移镜像 SQL 与当前仓库不一致")
        self.image_info["migration_files_match"] = True

    # ---------- 源码与构建 ----------

    def read_source_info(self) -> None:
        def git_output(*args: str) -> str:
            try:
                proc = subprocess.run(
                    ["git", "-C", str(REPO), *args],
                    env=sanitized_env(), stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                    text=True, timeout=30, check=False,
                )
            except (OSError, subprocess.TimeoutExpired):
                return ""
            return proc.stdout.strip() if proc.returncode == 0 else ""

        status = git_output("status", "--porcelain")
        dirty_lines = [line for line in status.splitlines() if line.strip()]
        self.source_info = {
            "sha": git_output("rev-parse", "HEAD"),
            "branch": git_output("branch", "--show-current"),
            "dirty": bool(dirty_lines),
            "dirty_count": len(dirty_lines),
        }

    def build_app(self) -> None:
        assert self.run_dir is not None
        build_dir = self.run_dir / "build"
        gocache = build_dir / "gocache"
        gotmp = build_dir / "gotmp"
        gocache.mkdir(mode=0o700, exist_ok=True)
        gotmp.mkdir(mode=0o700, exist_ok=True)
        self.app_binary = self.run_dir / "app" / "payment-hub"
        env = sanitized_env({
            "GOWORK": "off",
            "GOPROXY": "off",
            "GOSUMDB": "off",
            # check_tools 已解析到 go.mod 选中的本地工具链二进制；
            # 这里固定 local，避免构建期间再次切换工具链或联网。
            "GOTOOLCHAIN": "local",
            "GOFLAGS": "",
            "GOENV": "off",
            "GOTELEMETRY": "off",
            "GOCACHE": str(gocache),
            "GOTMPDIR": str(gotmp),
            "CGO_ENABLED": "0",
        })
        self.run_to_file(
            [
                self.go, "build", "-mod=readonly", "-trimpath",
                "-o", str(self.app_binary), "./cmd/payment-hub",
            ],
            self.run_dir / "logs" / "go-build.log",
            env,
            180,
            PreconditionError,
            "应用构建失败",
            cwd=REPO,
        )
        if not self.app_binary.is_file():
            raise PreconditionError("应用构建未生成二进制")
        self.app_sha256 = sha256_file(self.app_binary)

    # ---------- Compose / 迁移 / 应用 ----------

    def compose_cmd(self) -> List[str]:
        assert self.docker is not None and self.project is not None
        return [
            self.docker, "compose",
            "--env-file", "/dev/null",
            "--project-directory", str(REPO),
            "-f", str(COMPOSE_BASE),
            "-f", str(COMPOSE_TEST),
            "-p", self.project,
        ]

    def start_compose(self) -> None:
        assert self.run_dir is not None
        self.compose_env = docker_env({
            "COMPOSE_PROJECT_NAME": self.project,
            "PAYMENT_HUB_POSTGRES_DB": self.db_name,
            "PAYMENT_HUB_POSTGRES_USER": self.db_user,
            "PAYMENT_HUB_POSTGRES_PASSWORD": self.db_password,
            "PAYMENT_HUB_TEST_PG_PORT": "0",
        })
        self.compose_started = True
        self.run_to_file(
            self.compose_cmd() + ["config", "-q"],
            self.run_dir / "logs" / "compose-config.log",
            self.compose_env, 30, PreconditionError, "Compose 配置无效",
        )
        self.run_to_file(
            self.compose_cmd() + ["up", "-d", "--wait", "--pull", "never", "postgres"],
            self.run_dir / "logs" / "compose-up.log",
            self.compose_env, COMPOSE_TIMEOUT_S, PreconditionError,
            "隔离 PostgreSQL 启动失败",
        )
        proc = self.run_capture(
            self.compose_cmd() + ["port", "postgres", "5432"],
            self.compose_env, 30, PreconditionError, "无法读取隔离数据库端口",
        )
        self.db_port = self.parse_compose_port(proc.stdout)
        self.psql_env = psql_env(
            "127.0.0.1", self.db_port, self.db_name, self.db_user, self.db_password
        )
        self.app_dsn = (
            f"postgres://{self.db_user}:{self.db_password}@127.0.0.1:{self.db_port}/"
            f"{self.db_name}?sslmode=disable"
        )
        self.container_dsn = (
            f"postgres://{self.db_user}:{self.db_password}@postgres:5432/"
            f"{self.db_name}?sslmode=disable"
        )
        self.wait_for_database()

    @staticmethod
    def parse_compose_port(output: str) -> int:
        for line in output.splitlines():
            line = line.strip()
            if not line:
                continue
            if ":" not in line:
                continue
            host, port_text = line.rsplit(":", 1)
            if host not in ("127.0.0.1", "localhost"):
                raise PreconditionError("数据库端口未绑定回环地址")
            try:
                port = int(port_text)
            except ValueError:
                continue
            if 1 <= port <= 65535:
                return port
        raise PreconditionError("无法解析隔离数据库回环端口")

    def wait_for_database(self) -> None:
        deadline = time.monotonic() + 30
        last_error: Optional[Exception] = None
        while time.monotonic() < deadline:
            try:
                self.check_database_identity()
                return
            except DatabaseIdentityError:
                raise
            except PreconditionError as exc:
                last_error = exc
                time.sleep(0.2)
        raise PreconditionError("隔离数据库连接超时") from last_error

    def check_database_identity(self) -> None:
        assert self.psql is not None and self.run_dir is not None
        proc = self.run_capture(
            [
                self.psql, "-X", "-q", "-A", "-t", "-F", "|",
                "-c", "SELECT current_database(), current_user;",
            ],
            self.psql_env, 30, PreconditionError, "隔离数据库连接失败",
        )
        parts = proc.stdout.strip().split("|")
        if len(parts) != 2 or parts[0] != self.db_name or parts[1] != self.db_user:
            raise DatabaseIdentityError("数据库身份与本次隔离项目不匹配")

    def migrate_database(self) -> None:
        assert self.run_dir is not None and self.project is not None
        if not self.migrate_image_id:
            raise InternalError("迁移镜像 ID 未就绪")
        network = f"{self.project}_default"
        container = f"{self.project}-migrate"
        self.migration_container = container
        migrate_env = sanitized_env({
            "GOOSE_DRIVER": "postgres",
            "GOOSE_DBSTRING": self.container_dsn,
            "TZ": "UTC",
            "HOME": "/tmp",
        })
        self.run_to_file(
            [
                self.docker, "run", "--rm", "--pull", "never",
                "--platform", "linux/amd64",
                "--network", network,
                "--name", container,
                "-e", "GOOSE_DBSTRING",
                "-e", "GOOSE_DRIVER=postgres",
                "--", self.migrate_image_id,
                "up",
            ],
            self.run_dir / "logs" / "migration.log",
            migrate_env, MIGRATE_TIMEOUT_S, PreconditionError, "数据库迁移失败",
        )
        self.assert_fresh_database()

    def assert_fresh_database(self) -> None:
        assert self.psql is not None
        proc = self.run_capture(
            [
                self.psql, "-X", "-q", "-A", "-t", "-F", "|",
                "-c",
                "SELECT "
                "(SELECT count(*) FROM payment_orders), "
                "(SELECT count(*) FROM mock_transactions), "
                "(SELECT count(*) FROM result_handling_records);",
            ],
            self.psql_env, 30, PreconditionError, "鲜库计数检查失败",
        )
        parts = proc.stdout.strip().split("|")
        if len(parts) != 3 or any(part != "0" for part in parts):
            raise PreconditionError("数据库不是本次运行专用的鲜库")

    def start_app(self) -> None:
        assert self.run_dir is not None and self.app_binary is not None
        app_home = self.run_dir / "app" / "home"
        app_tmp = self.run_dir / "app" / "tmp"
        app_home.mkdir(mode=0o700, exist_ok=True)
        app_tmp.mkdir(mode=0o700, exist_ok=True)
        self.app_port = choose_app_port(self.db_port)
        env = sanitized_env({
            "PAYMENT_HUB_CLIENT_ID": self.client_id,
            "PAYMENT_HUB_API_KEY": self.api_key,
            "PAYMENT_HUB_DATABASE_URL": self.app_dsn,
            "PAYMENT_HUB_HTTP_ADDR": f"127.0.0.1:{self.app_port}",
            "PAYMENT_HUB_TEST_MODE": "off",
            "HOME": str(app_home),
            "TMPDIR": str(app_tmp),
        })
        log_path = self.run_dir / "app" / "app.log"
        self.log_command([str(self.app_binary)])
        try:
            with log_path.open("wb") as handle:
                self.app_proc = subprocess.Popen(
                    [str(self.app_binary)],
                    cwd=str(REPO),
                    env=env,
                    stdout=handle,
                    stderr=subprocess.STDOUT,
                    start_new_session=True,
                )
        except OSError:
            raise PreconditionError("应用进程启动失败")
        self.wait_for_ready()

    def wait_for_ready(self) -> None:
        assert self.app_proc is not None
        deadline = time.monotonic() + APP_START_TIMEOUT_S
        while time.monotonic() < deadline:
            if self.app_proc.poll() is not None:
                raise PreconditionError("应用在就绪前退出")
            connection: Optional[http.client.HTTPConnection] = None
            try:
                connection = http.client.HTTPConnection("127.0.0.1", self.app_port, timeout=1)
                connection.request("GET", "/readyz")
                response = connection.getresponse()
                response.read()
                if response.status == 200:
                    return
            except (OSError, http.client.HTTPException):
                pass
            finally:
                if connection is not None:
                    connection.close()
            time.sleep(0.2)
        raise PreconditionError("应用就绪超时")

    # ---------- k6 阶段 ----------

    def run_stage(self, stage: Mapping[str, Any]) -> Dict[str, Any]:
        assert self.run_dir is not None and self.k6 is not None
        name = str(stage["name"])
        stage_dir = self.run_dir / "stages" / name
        stage_dir.mkdir(mode=0o700, exist_ok=True)
        k6_home = self.run_dir / "k6" / name
        k6_tmp = stage_dir / "tmp"
        k6_home.mkdir(mode=0o700, exist_ok=True)
        k6_tmp.mkdir(mode=0o700, exist_ok=True)
        summary_path = stage_dir / "summary.json"
        console_path = stage_dir / "console.log"
        k6_log = stage_dir / "k6.log"
        env = sanitized_env(self.scenario_spec.k6_environment(
            dict(stage),
            base_url=f"http://127.0.0.1:{self.app_port}",
            api_key=self.api_key,
            summary_path=summary_path,
        ))
        env["HOME"] = str(k6_home)
        env["TMPDIR"] = str(k6_tmp)
        cmd = [
            self.k6, "run", "--no-color", "--quiet",
            "--console-output", str(console_path),
            str(self.scenario_js),
        ]
        self.log_command(cmd)
        k6_exit = -1
        assert self.scenario_js is not None
        proc: Optional[subprocess.Popen[bytes]] = None
        try:
            with k6_log.open("wb") as handle:
                proc = subprocess.Popen(
                    cmd,
                    cwd=str(REPO),
                    env=env,
                    stdout=handle,
                    stderr=subprocess.STDOUT,
                    start_new_session=True,
                )
            self.k6_proc = proc
            try:
                k6_exit = proc.wait(timeout=K6_TIMEOUT_S)
            except subprocess.TimeoutExpired:
                try:
                    os.killpg(proc.pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
                try:
                    k6_exit = proc.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    k6_exit = -9
        except OSError:
            self.k6_proc = None
            raise PreconditionError("k6 进程启动失败")
        except BaseException:
            if proc is not None and proc.poll() is None:
                try:
                    os.killpg(proc.pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
                try:
                    proc.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    pass
            self.k6_proc = None
            raise
        finally:
            if self.k6_proc is not None and self.k6_proc.poll() is not None:
                self.k6_proc = None
        records, parse_errors = parse_console_records(console_path)
        summary = read_summary(summary_path)
        evidence: Dict[str, Any] = {
            "stage": name,
            "summary": summary,
            "records": records,
            "k6_exit": k6_exit,
            "record_parse_errors": parse_errors,
        }
        write_json(stage_dir / "records.json", {
            "schema": "payment-hub.correctness.records.v1",
            "stage": name,
            "console_file_present": records is not None,
            "parse_errors": parse_errors,
            "records": records or [],
        })
        return evidence

    # ---------- 数据库快照与审计 ----------

    def fetch_db_snapshot(self, label: str) -> Dict[str, Any]:
        assert self.run_dir is not None and self.psql is not None and self.audit_sql is not None
        stage_dir = self.run_dir / "stages" / label
        stage_dir.mkdir(mode=0o700, exist_ok=True)
        output_path = stage_dir / "db.json"
        stderr_path = stage_dir / "psql.log"
        cmd = [
            self.psql, "-X", "-q", "-A", "-t",
            "-v", "ON_ERROR_STOP=1",
            "-f", str(self.audit_sql),
        ]
        self.log_command(cmd)
        try:
            proc = subprocess.run(
                cmd, cwd=str(REPO), env=self.psql_env,
                stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                timeout=PSQL_TIMEOUT_S, check=False,
            )
        except FileNotFoundError:
            raise PreconditionError("psql 不可用")
        except subprocess.TimeoutExpired:
            raise RunError("数据库只读快照超时")
        with stderr_path.open("wb") as handle:
            handle.write(proc.stderr)
        os.chmod(stderr_path, 0o600)
        if proc.returncode != 0:
            raise RunError("数据库只读快照失败")
        text = proc.stdout.decode("utf-8", errors="replace").strip()
        data: Any = None
        if text:
            try:
                data = json.loads(text)
            except json.JSONDecodeError:
                for line in reversed(text.splitlines()):
                    if line.startswith("{"):
                        try:
                            data = json.loads(line)
                        except json.JSONDecodeError:
                            data = None
                        break
        if not isinstance(data, dict) or data.get("schema") != "payment-hub.correctness.audit-db.v1":
            raise RunError("数据库只读快照格式无效")
        write_json(output_path, data)
        self.db_snapshot = data
        return data

    def run_audit(
        self,
        label: str,
        evidence: Sequence[Mapping[str, Any]],
        expected_stages: Sequence[str],
        output_path: Path,
    ) -> Dict[str, Any]:
        assert self.db_snapshot is not None
        report = self.scenario_audit.audit(
            self.plan, self.db_snapshot, list(evidence), list(expected_stages)
        )
        if not isinstance(report, dict):
            raise InternalError("审计模块返回值无效")
        write_json(output_path, report)
        return report

    # ---------- 主流程 ----------

    def prepare(self) -> None:
        self.resolve_tools()
        self.prepare_identity()
        self.create_run_layout()
        self.log_event("prepare started")
        self.check_tools()
        self.check_images()
        assert self.run_id is not None
        self.db_name = f"phc_{self.run_id}"
        self.db_user = f"phc_{self.run_id}"
        self.db_password = secrets.token_hex(24)
        self.api_key = secrets.token_urlsafe(32)
        self.client_id = f"correctness-{self.run_id}"
        self.plan = self.scenario_spec.build_plan(
            run_id=self.run_id,
            database=self.db_name,
            user=self.db_user,
            client_id=self.client_id,
        )
        assert self.run_dir is not None
        self.plan_path = self.run_dir / "plan.json"
        write_json(self.plan_path, self.plan)
        self.read_source_info()
        self.build_app()
        self.start_compose()
        self.migrate_database()
        self.start_app()
        self.log_event("environment ready")

    def run(self) -> int:
        assert self.plan is not None and self.run_dir is not None
        stages = self.plan["stages"]
        if not stages:
            raise InternalError("场景没有阶段")
        for stage in stages:
            evidence = self.run_stage(stage)
            self.stage_evidence.append(evidence)
            try:
                self.fetch_db_snapshot(str(stage["name"]))
            except RunError as exc:
                self.failure = {"kind": "run", "message": str(exc)}
                self.status = "fail"
                return 3
            attempted = [item["stage"] for item in self.stage_evidence]
            stage_report = self.run_audit(
                str(stage["name"]), self.stage_evidence, attempted,
                self.run_dir / f"audit-{stage['name']}.json",
            )
            if stage_report["status"] != "pass":
                # 失败即停止；最终审计仍列出未运行阶段及其 stage_not_run。
                self.audit_final = self.run_audit(
                    "all", self.stage_evidence,
                    [item["name"] for item in stages],
                    self.run_dir / "audit.json",
                )
                self.status = "fail"
                return 3
        self.audit_final = self.run_audit(
            "all", self.stage_evidence,
            [item["name"] for item in stages],
            self.run_dir / "audit.json",
        )
        if self.audit_final["status"] == "pass":
            self.status = "pass"
            return 0
        self.status = "fail"
        return 3

    # ---------- 清理、脱敏与摘要 ----------

    def stop_app(self) -> None:
        proc = self.app_proc
        if proc is None:
            return
        self.app_proc = None
        if proc.poll() is not None:
            return
        try:
            os.killpg(proc.pid, signal.SIGTERM)
        except ProcessLookupError:
            return
        try:
            proc.wait(timeout=APP_STOP_TIMEOUT_S)
            return
        except subprocess.TimeoutExpired:
            pass
        try:
            os.killpg(proc.pid, signal.SIGKILL)
        except ProcessLookupError:
            pass
        try:
            proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            self.cleanup_notes.append("应用进程未能在超时内停止")

    def stop_k6(self) -> None:
        proc = self.k6_proc
        if proc is None:
            return
        self.k6_proc = None
        if proc.poll() is not None:
            return
        try:
            os.killpg(proc.pid, signal.SIGTERM)
        except ProcessLookupError:
            return
        try:
            proc.wait(timeout=5)
            return
        except subprocess.TimeoutExpired:
            pass
        try:
            os.killpg(proc.pid, signal.SIGKILL)
        except ProcessLookupError:
            pass
        try:
            proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            self.cleanup_notes.append("k6 进程未能在超时内停止")

    def remove_migration_container(self) -> None:
        if not self.migration_container or self.docker is None:
            return
        try:
            subprocess.run(
                [self.docker, "rm", "-f", self.migration_container],
                env=docker_env(), stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                timeout=30, check=False,
            )
        except (OSError, subprocess.TimeoutExpired):
            self.cleanup_notes.append("迁移容器清理命令失败")

    def compose_down(self) -> bool:
        if not self.compose_started:
            return True
        assert self.run_dir is not None
        try:
            proc = subprocess.run(
                self.compose_cmd() + ["down", "-v", "--remove-orphans"],
                cwd=str(REPO), env=self.compose_env,
                stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                timeout=DOWN_TIMEOUT_S, check=False,
            )
        except (OSError, subprocess.TimeoutExpired):
            self.cleanup_notes.append("Compose down 超时或失败")
            return False
        with (self.run_dir / "logs" / "compose-down.log").open("wb") as handle:
            handle.write(proc.stdout or b"")
        try:
            os.chmod(self.run_dir / "logs" / "compose-down.log", 0o600)
        except OSError:
            pass
        if proc.returncode != 0:
            self.cleanup_notes.append("Compose down 返回非零")
            return False
        return True

    def targeted_cleanup(self) -> None:
        if self.docker is None or self.project is None:
            return
        try:
            subprocess.run(
                [self.docker, "rm", "-f", f"{self.project}-postgres-1"],
                env=docker_env(), stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                timeout=30, check=False,
            )
        except (OSError, subprocess.TimeoutExpired):
            pass
        try:
            subprocess.run(
                [self.docker, "volume", "rm", f"{self.project}_postgres_data"],
                env=docker_env(), stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                timeout=30, check=False,
            )
        except (OSError, subprocess.TimeoutExpired):
            pass
        try:
            subprocess.run(
                [self.docker, "network", "rm", f"{self.project}_default"],
                env=docker_env(), stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                timeout=30, check=False,
            )
        except (OSError, subprocess.TimeoutExpired):
            pass

    def verify_resources_absent(self) -> bool:
        if self.project is None:
            return True
        if self.docker is None:
            # 无法确认清理结果时必须 fail closed。
            return False
        commands = [
            ["ps", "-a", "--filter",
             f"label=com.docker.compose.project={self.project}", "--format", "{{.ID}}"],
            ["volume", "ls", "--filter",
             f"label=com.docker.compose.project={self.project}", "--format", "{{.Name}}"],
            ["network", "ls", "--filter",
             f"label=com.docker.compose.project={self.project}", "--format", "{{.Name}}"],
            ["ps", "-a", "--filter", f"name=^{re.escape(self.project)}-",
             "--format", "{{.ID}}"],
            ["volume", "ls", "--filter",
             f"name=^{re.escape(self.project)}_postgres_data$", "--format", "{{.Name}}"],
            ["network", "ls", "--filter",
             f"name=^{re.escape(self.project)}_default$", "--format", "{{.Name}}"],
        ]
        for args in commands:
            output = self._docker_list(args)
            if output is None:
                # Docker list 非零/不可用时不能推断资源已清理。
                return False
            if output:
                return False
        return True

    def cleanup(self) -> bool:
        self.stop_k6()
        self.stop_app()
        self.remove_migration_container()
        down_ok = self.compose_down()
        if not down_ok:
            self.targeted_cleanup()
        if not self.verify_resources_absent():
            self.cleanup_notes.append("隔离资源未完全清理")
            self.cleanup_ok = False
        else:
            self.cleanup_ok = down_ok and not self.cleanup_notes
        self.log_event(
            "cleanup finished ok=" + ("true" if self.cleanup_ok else "false")
        )
        return self.cleanup_ok

    def redact_artifacts(self) -> None:
        if self.run_dir is None:
            return
        secrets_values = [
            self.api_key,
            self.db_password,
            self.app_dsn,
            self.container_dsn,
        ]
        secrets_values = sorted(
            {value.encode("utf-8") for value in secrets_values if value},
            key=len,
            reverse=True,
        )
        if not secrets_values:
            return
        for path in self.run_dir.rglob("*"):
            if not path.is_file() or path.name == "payment-hub":
                continue
            if path.suffix not in (".log", ".json", ".txt", ".stderr", ".out"):
                continue
            try:
                size = path.stat().st_size
                if size > MAX_REDACT_BYTES:
                    continue
                data = path.read_bytes()
                if path.suffix in (".log", ".stderr", ".out") and len(data) > MAX_LOG_BYTES:
                    head = data[: MAX_LOG_BYTES // 4]
                    tail = data[-(MAX_LOG_BYTES - MAX_LOG_BYTES // 4):]
                    data = head + b"\n[TRUNCATED]\n" + tail
                redacted = data
                for secret in secrets_values:
                    redacted = redacted.replace(secret, b"<redacted>")
                if redacted != data:
                    path.write_bytes(redacted)
                    os.chmod(path, 0o600)
            except OSError:
                continue
        # 再扫一遍，确保受支持文本中没有残留。
        for path in self.run_dir.rglob("*"):
            if not path.is_file() or path.name == "payment-hub":
                continue
            if path.suffix not in (".log", ".json", ".txt", ".stderr", ".out"):
                continue
            try:
                data = path.read_bytes()
            except OSError:
                continue
            if any(secret in data for secret in secrets_values):
                self.secret_leak = True
                self.log_event("secret leak remains in " + path.name)

    def _stage_reports(self) -> List[Dict[str, Any]]:
        if self.audit_final and isinstance(self.audit_final.get("stages"), list):
            return self.audit_final["stages"]
        reports = []
        for evidence in self.stage_evidence:
            reports.append({
                "name": evidence.get("stage"),
                "k6_exit": evidence.get("k6_exit"),
                "record_count": len(evidence.get("records") or []),
            })
        return reports

    def write_summary(self, exit_code: int) -> None:
        if self.run_dir is None:
            return
        if self.secret_leak:
            self.status = "error"
        findings = []
        if self.audit_final and isinstance(self.audit_final.get("findings"), list):
            findings = self.audit_final["findings"]
        failure = self.failure
        summary = {
            "schema": "payment-hub.correctness.run.v1",
            "status": self.status,
            "exit_code": exit_code,
            "started_at": self.started_at,
            "finished_at": utc_now(),
            "run_id": self.run_id,
            "scenario": self.scenario_id,
            "source": self.source_info,
            "database": {
                "name": self.db_name,
                "user": self.db_user,
                "compose_project": self.project,
                "compose_volume": f"{self.project}_postgres_data" if self.project else None,
                "compose_network": f"{self.project}_default" if self.project else None,
                "loopback_port": self.db_port or None,
            },
            "images": self.image_info,
            "app": {
                "binary": str(self.app_binary) if self.app_binary else None,
                "sha256": self.app_sha256 or None,
            },
            "stages": self._stage_reports(),
            "counts": self.audit_final.get("counts") if self.audit_final else {},
            "windows": self.audit_final.get("windows", {}) if self.audit_final else {},
            "findings": findings,
            "failure": failure,
            "cleanup": {
                "ok": self.cleanup_ok,
                "notes": self.cleanup_notes,
            },
            "secret_redaction_ok": not self.secret_leak,
            "artifacts": {
                "run_dir": str(self.run_dir),
                "plan": str(self.plan_path) if self.plan_path else None,
            },
            "notes": [
                "正确性判定与性能结论无关。",
                "计划/HTTP/DB 逐单严格集合相等，不设比例容差。",
                "计划内每迭代一笔、不同订单、不自动重试；调度边界空转单独计数。",
                "证据目录位于仓库之外，可能包含订单号、支付 ID 和请求 ID，但不包含凭据。",
            ],
        }
        write_json(self.run_dir / "run-summary.json", summary)

    def print_report(self, exit_code: int) -> None:
        labels = {
            "pass": "通过",
            "fail": "未通过",
            "setup_error": "前置条件失败",
            "error": "内部错误",
            "interrupted": "已中断",
            "cleanup_failed": "清理失败",
            "new": "未完成",
        }
        print(f"正确性运行：{labels.get(self.status, self.status)}")
        print(f"运行 ID：{self.run_id or '-'}")
        if self.run_dir is not None:
            print(f"证据目录：{self.run_dir}")
        print(f"退出码：{exit_code}")
        if self.failure:
            print(f"失败原因：{self.failure.get('message', '')}")
        stages = self._stage_reports()
        for report in stages:
            name = report.get("name", "-")
            def show(key: str) -> str:
                value = report.get(key)
                return "-" if value is None else str(value)
            print(
                f"阶段 {name}：计划={show('planned')} 起发={show('started')} "
                f"完成={show('completed')} HTTP请求={show('http_reqs')} "
                f"HTTP201={show('http_201')} HTTP成功={show('http_ok')} "
                f"落库={show('db_orders')} 渠道={show('mock_transactions')} "
                f"结果记录={show('handling_records')} 调度迭代={show('iterations')} "
                f"边界空转={show('boundary_skipped')} 调度={show('dropped_state')} "
                f"k6退出={show('k6_exit')}"
            )
        if self.audit_final:
            print(f"审计状态：{self.audit_final.get('status')}")
            for finding in self.audit_final.get("findings", [])[:10]:
                stage = f" 阶段={finding.get('stage')}" if finding.get("stage") else ""
                samples = finding.get("samples") or []
                sample_text = f" 样本={samples}" if samples else ""
                print(
                    f"  异常 {finding.get('code')} 次数={finding.get('count')}"
                    f"{stage}{sample_text}"
                )
        if self.cleanup_notes:
            print("清理提示：" + "；".join(self.cleanup_notes))
        if self.secret_leak:
            print("安全提示：证据中仍检测到敏感值，已按内部错误处理。")


def parse_args(argv: Optional[Sequence[str]] = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(
        description=(
            "运行本地隔离的支付创建正确性两档：固定 50 RPS×30s，通过后 200 RPS×30s。"
            "不连接现有业务库，不自动重试，不做性能判定。"
        )
    )
    parser.add_argument(
        "--scenario", default="distinct_orders", choices=sorted(SCENARIOS),
        help="显式注册的场景；首版只有 distinct_orders",
    )
    parser.add_argument("--migrate-image", required=True, help="与当前 migrations 匹配的本地迁移镜像")
    parser.add_argument("--artifacts-dir", default=None, help="仓库之外的证据根目录")
    parser.add_argument("--docker", default=None, help="docker 可执行文件路径")
    parser.add_argument("--k6", default=None, help="k6 可执行文件路径")
    parser.add_argument("--go", default=None, help="go 可执行文件路径")
    parser.add_argument("--psql", default=None, help="psql 可执行文件路径")
    return parser.parse_args(argv)


def main(argv: Optional[Sequence[str]] = None) -> int:
    args = parse_args(argv)
    install_signal_handlers()
    runner: Optional[Runner] = None
    exit_code = 4
    try:
        runner = Runner(args)
        runner.prepare()
        exit_code = runner.run()
    except TerminationRequested:
        exit_code = 143
        if runner is not None:
            runner.status = "interrupted"
            runner.failure = {"kind": "interrupted", "message": "收到 SIGTERM"}
    except PreconditionError as exc:
        exit_code = 2
        if runner is not None:
            runner.status = "setup_error"
            runner.failure = {"kind": "precondition", "message": str(exc)}
        else:
            print(f"前置条件失败：{exc}")
    except RunError as exc:
        exit_code = 3
        if runner is not None:
            runner.status = "fail"
            runner.failure = {"kind": "run", "message": str(exc)}
    except KeyboardInterrupt:
        exit_code = 130
        if runner is not None:
            runner.status = "interrupted"
            runner.failure = {"kind": "interrupted", "message": "收到中断"}
    except Exception as exc:  # noqa: BLE001 - 只回显类型，避免原始值泄漏
        exit_code = 4
        if runner is not None:
            runner.status = "error"
            runner.failure = {"kind": "internal", "message": type(exc).__name__}
        else:
            print(f"内部错误：{type(exc).__name__}")
    finally:
        if runner is not None:
            try:
                # 清理阶段不再让后续 SIGTERM 打断自身。
                signal.signal(signal.SIGTERM, signal.SIG_IGN)
            except (OSError, ValueError):
                pass
            try:
                runner.cleanup()
            except Exception as exc:  # noqa: BLE001 - 清理失败不能掩盖原始结果
                runner.cleanup_ok = False
                runner.cleanup_notes.append(f"清理异常：{type(exc).__name__}")
            try:
                runner.redact_artifacts()
            except Exception as exc:  # noqa: BLE001
                runner.secret_leak = True
                runner.log_event(f"redaction failed: {type(exc).__name__}")
            if runner.secret_leak:
                exit_code = 4
                runner.status = "error"
            if not runner.cleanup_ok and exit_code == 0:
                exit_code = 5
                runner.status = "cleanup_failed"
            runner.write_summary(exit_code)
            runner.print_report(exit_code)
    return exit_code


if __name__ == "__main__":
    raise SystemExit(main())
