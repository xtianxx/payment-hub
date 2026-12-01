#!/usr/bin/env python3
"""答复丢失恢复验证的薄入口。

复用 correctness 既有隔离生命周期（Compose PostgreSQL、一次性迁移、唯一
run_id、清理与脱敏），但不启动 run_correctness 的正常模式应用、不执行其
性能/并发场景。真实应用由 Go 集成测试宿主启动，k6 只作为受控 HTTP 客户端。

两个显式隔离的场景：
- reply_loss（默认，入口 `recovery`）：Mock 提交答复丢失。第一轮单目标
  `ReplyHidden` 后 201 UNKNOWN 并重放/查单；第二轮两个真实应用实例共享隔离
  PostgreSQL，目标应用 test mode on + 私有 UDS observer，背景应用 test mode
  off、独立地址/接入方/凭据，两者不是同一实例。
- client_reply_loss（入口 `client-loss`）：客户端 HTTP 响应丢失。Go 测试宿主
  在同一进程内组装真实 Router/Store/Submitter/Query/Mock，本地代理完整收到
  真实 201 SUCCEEDED 后向 k6 零字节断连；单笔轮与背景轮复用同一个真实应用
  HTTP/支付组件实例，背景轮在同一实例内接收目标与 200 RPS × 30s 背景流量。

固定入口：
  tests/benchmark/run-k6.sh recovery --migrate-image IMAGE ...
  tests/benchmark/run-k6.sh client-loss --migrate-image IMAGE ...
或：
  python3 -B tests/benchmark/correctness/run_k6_recovery.py ... [--scenario ...]

不提供 --database-url/--dsn；每次运行创建自己的隔离数据库，绝不连接现有
业务库。默认执行两轮；`--rounds 1` 只用于聚焦小样。
"""

from __future__ import annotations

import argparse
import os
import secrets
import signal
import subprocess
import sys
import time
from datetime import datetime, timezone
from pathlib import Path
from typing import Dict, List, Mapping, Optional, Sequence

CORRECTNESS_DIR = Path(__file__).resolve().parent
REPO = CORRECTNESS_DIR.parents[2]
sys.path.insert(0, str(CORRECTNESS_DIR))

import run_correctness as rc  # noqa: E402

SCHEMA = "payment-hub.k6-recovery.run.v1"
DEFAULT_CACHE_DIR = "/tmp/opencode/payment-hub-k6-recovery-cache"
DEFAULT_ARTIFACTS_DIR = "/tmp/opencode/payment-hub-k6-recovery"
RECOVERY_SCENARIO_JS = (
    CORRECTNESS_DIR / "scenarios" / "reply_loss_recovery" / "scenario.js"
)
GO_TEST_TIMEOUT_S = 900
SCENARIO_REPLY_LOSS = "reply_loss"
SCENARIO_CLIENT_REPLY_LOSS = "client_reply_loss"
GO_TEST_NAMES = {
    SCENARIO_REPLY_LOSS: ("TestK6RecoveryCorrectness",),
    SCENARIO_CLIENT_REPLY_LOSS: (
        "TestK6ClientReplyLossCorrectness",
        "TestK6ClientReplyLossK6OrderMillisecondBoundary",
    ),
}
GO_TEST_PASS_PREFIX = "--- PASS: "
SCENARIO_LABELS = {
    SCENARIO_REPLY_LOSS: "Mock 提交答复丢失",
    SCENARIO_CLIENT_REPLY_LOSS: "客户端 HTTP 响应丢失",
}


def utc_now() -> str:
    return datetime.now(timezone.utc).isoformat()


def parse_args(argv: Optional[Sequence[str]] = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(
        description=(
            "在一次性隔离 PostgreSQL 上运行 k6 答复丢失恢复正确性验证。"
            "reply_loss 验证 Mock 提交答复丢失；client_reply_loss 验证客户端 "
            "HTTP 响应丢失。两者均先跑单笔轮，再跑 6000/30s 背景窗口轮。"
        )
    )
    parser.add_argument(
        "--scenario",
        choices=(SCENARIO_REPLY_LOSS, SCENARIO_CLIENT_REPLY_LOSS),
        default=SCENARIO_REPLY_LOSS,
        help="显式选择丢失类型；默认 reply_loss（保持 recovery 入口行为）",
    )
    parser.add_argument(
        "--migrate-image", required=True,
        help="与当前 migrations 匹配的本地迁移镜像",
    )
    parser.add_argument(
        "--cache-dir", default=DEFAULT_CACHE_DIR,
        help="仓库之外的 Go 构建/临时缓存目录",
    )
    parser.add_argument(
        "--artifacts-dir", default=DEFAULT_ARTIFACTS_DIR,
        help="仓库之外的证据根目录",
    )
    parser.add_argument(
        "--rounds", choices=("1", "2"), default="2",
        help="1 只跑第一轮聚焦小样；2 跑完整两轮（默认）",
    )
    parser.add_argument("--docker", default=None, help="docker 可执行文件路径")
    parser.add_argument("--k6", default=None, help="k6 可执行文件路径")
    parser.add_argument("--go", default=None, help="go 可执行文件路径")
    parser.add_argument("--psql", default=None, help="psql 可执行文件路径")
    parser.add_argument("--gomodcache", default=None, help="绝对 GOMODCACHE；默认取 go env")
    parser.add_argument("--gopath", default=None, help="绝对 GOPATH；默认取 go env")
    return parser.parse_args(argv)


def prepare_cache(value: str) -> Path:
    raw = Path(value).expanduser()
    if not raw.is_absolute():
        raise rc.PreconditionError("cache-dir 必须是绝对路径")
    path = raw.resolve()
    repo = REPO.resolve()
    if path == repo or repo in path.parents:
        raise rc.PreconditionError("cache-dir 必须在仓库之外")
    try:
        path.mkdir(parents=True, exist_ok=True)
        for name in ("config", "gobuild", "gopath", "tmp"):
            (path / name).mkdir(exist_ok=True)
    except OSError as exc:
        raise rc.PreconditionError("cache-dir 创建失败") from exc
    return path


def runner_arguments(args: argparse.Namespace) -> argparse.Namespace:
    # 复用 run_correctness.Runner 的隔离生命周期；场景参数只用于其工具检查。
    # 固定使用已提交的 distinct_orders，避免依赖其他未提交场景文件。
    return argparse.Namespace(
        scenario="distinct_orders",
        migrate_image=args.migrate_image,
        artifacts_dir=args.artifacts_dir,
        docker=args.docker,
        k6=args.k6,
        go=args.go,
        psql=args.psql,
    )


def prepare_identity(runner: rc.Runner) -> None:
    for _ in range(10):
        run_id = secrets.token_hex(16)
        project = rc.PROJECT_PREFIX + run_id[:12]
        if not runner.project_resources_exist(project):
            runner.run_id = run_id
            runner.project = project
            break
    else:
        raise rc.PreconditionError("无法生成不冲突的隔离 Compose 项目名")
    # Go harness 要求数据库名为 payment_hub_test_<32位小写十六进制 run_id>。
    runner.db_name = "payment_hub_test_" + run_id
    runner.db_user = "phc_" + run_id[:12]
    runner.db_password = secrets.token_hex(24)
    runner.api_key = secrets.token_urlsafe(32)
    runner.client_id = "recovery-" + run_id[:12]


def check_recovery_scenario(runner: rc.Runner, scenario: str) -> None:
    if not RECOVERY_SCENARIO_JS.is_file():
        raise rc.PreconditionError("恢复场景 k6 脚本不存在")
    env = rc.sanitized_env({
        "MODE": "target",
        "BASE_URL": "http://127.0.0.1:1",
        "PERF_API_KEY": "inspect-only",
        "SUMMARY_PATH": "/tmp/payment-hub-k6-inspect.json",
        "CURRENCY": "CNY",
        "TARGET_ORDER_NO": "k1" + "0" * 32 + "t",
        "TARGET_AMOUNT": "100",
        "BACKGROUND_PREFIX": "k2" + "0" * 32 + "b",
        "BACKGROUND_PLANNED": "6000",
        "BACKGROUND_RATE": "200",
        "BACKGROUND_DURATION": "30s",
        "BACKGROUND_PRE_VUS": "128",
        "BACKGROUND_MAX_VUS": "128",
        "PROBE_START": "10s",
        "AMOUNTS": "100,101,102,103,999,1000,10000,100000",
    })
    if scenario == SCENARIO_CLIENT_REPLY_LOSS:
        env.update({
            "MODE": "client_mixed",
            "BACKGROUND_BASE_URL": "http://127.0.0.1:2",
            "BACKGROUND_API_KEY": "inspect-only",
        })
    cmd = [runner.k6, "inspect"]  # type: ignore[index]
    for key in sorted(env):
        cmd.extend(["-e", f"{key}={env[key]}"])
    cmd.append(str(RECOVERY_SCENARIO_JS))
    runner.run_capture(
        cmd, rc.sanitized_env(), 30,
        rc.PreconditionError, "恢复场景 k6 语法检查失败",
    )


def _go_env_value(runner: rc.Runner, name: str) -> str:
    proc = runner.run_capture(
        [runner.go, "env", name],  # type: ignore[index]
        rc.sanitized_env(), 30,
        rc.PreconditionError, f"无法读取 go env {name}",
        cwd=REPO,
    )
    value = proc.stdout.strip()
    if not value or not Path(value).is_absolute():
        raise rc.PreconditionError(f"go env {name} 不是绝对路径")
    return value


def build_go_env(
    runner: rc.Runner,
    args: argparse.Namespace,
    cache: Path,
) -> Dict[str, str]:
    gomodcache = args.gomodcache or _go_env_value(runner, "GOMODCACHE")
    gopath = args.gopath or _go_env_value(runner, "GOPATH")
    for label, value in (("GOMODCACHE", gomodcache), ("GOPATH", gopath)):
        path = Path(value)
        if not path.is_absolute():
            raise rc.PreconditionError(f"{label} 必须是绝对路径")
    artifact_root = runner.run_dir / "recovery"  # type: ignore[operator]
    try:
        artifact_root.mkdir(mode=0o700, exist_ok=True)
    except OSError as exc:
        raise rc.PreconditionError("恢复证据目录创建失败") from exc
    env = rc.sanitized_env({
        "GOENV": "off",
        "GOTOOLCHAIN": "local",
        "GOWORK": "off",
        "GOFLAGS": "",
        "GOPROXY": "off",
        "GOSUMDB": "off",
        "GOPRIVATE": "",
        "GONOPROXY": "",
        "GONOSUMDB": "",
        "CGO_ENABLED": "1",
        "GOMAXPROCS": "2",
        "XDG_CONFIG_HOME": str(cache / "config"),
        "GOPATH": gopath,
        "GOMODCACHE": gomodcache,
        "GOCACHE": str(cache / "gobuild"),
        "TMPDIR": str(cache / "tmp"),
        "PAYMENT_HUB_TEST_DATABASE_URL": runner.app_dsn,
        "PAYMENT_HUB_TEST_RUN_ID": runner.run_id,
        "PAYMENT_HUB_TEST_ARTIFACT_ROOT": str(artifact_root),
        "PAYMENT_HUB_K6": runner.k6,
        "PAYMENT_HUB_K6_ROUNDS": str(args.rounds),
    })
    return env


def _pids_with_env(variable: str, value: str, proc_root: Path = Path("/proc")) -> List[int]:
    """Return PIDs whose NUL-separated /proc/<pid>/environ contains variable=value."""
    if not variable or not value:
        return []
    token = f"{variable}={value}".encode("utf-8")
    try:
        entries = list(proc_root.iterdir())
    except OSError:
        return []
    pids: List[int] = []
    for entry in entries:
        if not entry.name.isdigit():
            continue
        pid = int(entry.name)
        if pid <= 1 or pid == os.getpid():
            continue
        try:
            environ = (entry / "environ").read_bytes()
        except OSError:
            continue
        if token in environ.split(b"\0"):
            pids.append(pid)
    return sorted(pids)


def _terminate_recovery_handles(run_id: str, notes: Optional[List[str]] = None) -> List[int]:
    """Best-effort kill of both recovery apps and k6 by the unique run-id env.

    The Go harness starts each app in its own process group, so killing only
    the go test group is insufficient. Both apps and k6 carry
    PAYMENT_HUB_RECOVERY_RUN_ID=<run_id>; the app groups are leaders of their
    own groups. Residual PIDs are reported instead of claiming full cleanup.
    """
    if not run_id:
        return []
    killed = _pids_with_env("PAYMENT_HUB_RECOVERY_RUN_ID", run_id)
    for pid in killed:
        if pid <= 1 or pid == os.getpid():
            continue
        try:
            pgid = os.getpgid(pid)
        except OSError:
            pgid = None
        try:
            if pgid == pid:
                os.killpg(pid, signal.SIGKILL)
            else:
                os.kill(pid, signal.SIGKILL)
        except (ProcessLookupError, PermissionError, OSError):
            pass
    if killed:
        time.sleep(0.05)
    residual = _pids_with_env("PAYMENT_HUB_RECOVERY_RUN_ID", run_id)
    if residual and notes is not None:
        notes.append(f"恢复进程残留 {len(residual)} 个")
    return residual


def _terminate_go_test_tree(proc: subprocess.Popen[bytes], runner: rc.Runner) -> None:
    """Kill recovery app/k6 handles, then the outer go test process group, reap."""
    run_id = runner.run_id or ""
    _terminate_recovery_handles(run_id)
    try:
        os.killpg(proc.pid, signal.SIGKILL)
    except (ProcessLookupError, OSError):
        pass
    try:
        proc.wait(timeout=5)
    except subprocess.TimeoutExpired:
        try:
            proc.kill()
        except OSError:
            pass
        try:
            proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            runner.cleanup_notes.append("go test 进程未能回收")
    residual = _terminate_recovery_handles(run_id)
    if residual:
        runner.cleanup_notes.append(f"恢复进程残留 {len(residual)} 个（中断清理仅部分保证）")


def missing_go_test_passes(log_path: Path, test_names: Sequence[str]) -> List[str]:
    """返回没有留下 `--- PASS: <name>` 记录的顶层测试名。

    `go test -run` 没有匹配到任何测试时仍以 0 退出，只打印
    `testing: warning: no tests to run`。只看退出码会把“测试从未执行”记为通过，
    因此这里要求每个预期测试都留下顶层 PASS 记录。
    """
    try:
        text = log_path.read_text(encoding="utf-8", errors="replace")
    except OSError:
        return list(test_names)
    passed = {
        line[len(GO_TEST_PASS_PREFIX):].split(" ", 1)[0]
        for line in text.splitlines()
        if line.startswith(GO_TEST_PASS_PREFIX)
    }
    return [name for name in test_names if name not in passed]


def run_go_test(runner: rc.Runner, env: Mapping[str, str], scenario: str) -> int:
    assert runner.run_dir is not None and runner.go is not None
    test_names = GO_TEST_NAMES.get(scenario)
    if not test_names:
        raise rc.PreconditionError("未知恢复场景")
    test_run = "^(" + "|".join(test_names) + ")$"
    log_path = runner.run_dir / "logs" / "go-test.log"
    cmd = [
        runner.go, "test",
        "-mod=readonly",
        "-tags=integration,k6correctness",
        "-count=1",
        "-p=1",
        f"-timeout={GO_TEST_TIMEOUT_S}s",
        "-run", test_run,
        "-v",
        "./tests",
    ]
    runner.log_command(cmd)
    proc: Optional[subprocess.Popen[bytes]] = None
    try:
        with log_path.open("wb") as handle:
            proc = subprocess.Popen(
                cmd, cwd=str(REPO), env=dict(env),
                stdout=handle, stderr=subprocess.STDOUT,
                start_new_session=True,
            )
            try:
                exit_code = proc.wait(timeout=GO_TEST_TIMEOUT_S)
            except subprocess.TimeoutExpired:
                _terminate_go_test_tree(proc, runner)
                exit_code = -9
    except OSError as exc:
        if proc is not None:
            _terminate_go_test_tree(proc, runner)
        raise rc.PreconditionError("go test 无法启动") from exc
    except BaseException:
        if proc is not None:
            _terminate_go_test_tree(proc, runner)
        raise
    try:
        os.chmod(log_path, 0o600)
    except OSError:
        pass
    if exit_code == 0:
        missing = missing_go_test_passes(log_path, test_names)
        if missing:
            raise rc.RunError("go test 未执行预期测试：" + ",".join(missing))
    return exit_code


class RecoveryRunner(rc.Runner):
    def prepare_environment(self, cache: Path, scenario: str) -> None:
        self.resolve_tools()
        prepare_identity(self)
        self.create_run_layout()
        self.check_tools()
        self.check_images()
        self.read_source_info()
        self.start_compose()
        self.migrate_database()
        check_recovery_scenario(self, scenario)

    def run_recovery(self, cache: Path, args: argparse.Namespace) -> int:
        scenario = getattr(args, "scenario", SCENARIO_REPLY_LOSS)
        self.prepare_environment(cache, scenario)
        env = build_go_env(self, args, cache)
        return run_go_test(self, env, scenario)


def recovery_notes(scenario: str) -> List[str]:
    notes = [
        "k6 仅作为受控 HTTP 客户端；真实应用由 Go 集成测试宿主启动。",
        "第一轮失败时不启动第二轮；--rounds 1 只用于聚焦小样。",
        "本运行不判定性能，不执行正式基准、Stress 或五轮计划。",
        "证据包含受控订单/支付/请求 ID，不包含凭据。",
    ]
    if scenario == SCENARIO_CLIENT_REPLY_LOSS:
        notes.insert(
            1,
            "单笔与背景轮均由同一真实 Router/Store/Submitter/Query/Mock 实例 "
            "接收目标与背景流量；代理只吞目标首单的一笔真实 201 响应。",
        )
    else:
        notes.insert(
            1,
            "第二轮目标/背景两个应用共享同一隔离 PostgreSQL，但不是同一实例。",
        )
    return notes


def write_summary(
    runner: rc.Runner,
    args: argparse.Namespace,
    exit_code: int,
    started_at: str,
) -> None:
    if runner.run_dir is None:
        return
    scenario = getattr(args, "scenario", SCENARIO_REPLY_LOSS)
    summary = {
        "schema": SCHEMA,
        "status": runner.status,
        "exit_code": exit_code,
        "started_at": started_at,
        "finished_at": utc_now(),
        "run_id": runner.run_id,
        "scenario": scenario,
        "scenario_label": SCENARIO_LABELS.get(scenario, scenario),
        "rounds": args.rounds,
        "source": runner.source_info,
        "images": runner.image_info,
        "database": {
            "name": runner.db_name,
            "user": runner.db_user,
            "compose_project": runner.project,
        },
        "artifacts": {
            "run_dir": str(runner.run_dir),
            "go_test_log": str(runner.run_dir / "logs" / "go-test.log"),
        },
        "failure": runner.failure,
        "cleanup": {
            "ok": runner.cleanup_ok,
            "notes": runner.cleanup_notes,
        },
        "secret_redaction_ok": not runner.secret_leak,
        "notes": recovery_notes(scenario),
    }
    rc.write_json(runner.run_dir / "recovery-run.json", summary)


def print_report(
    args: argparse.Namespace,
    runner: Optional[rc.Runner],
    exit_code: int,
) -> None:
    labels = {
        "pass": "通过",
        "fail": "未通过",
        "setup_error": "前置条件失败",
        "error": "内部错误",
        "interrupted": "已中断",
        "cleanup_failed": "清理失败",
        "new": "未完成",
    }
    status = runner.status if runner is not None else "error"
    scenario = getattr(args, "scenario", SCENARIO_REPLY_LOSS)
    print(f"k6 恢复正确性运行：{labels.get(status, status)}")
    print(f"场景：{scenario}（{SCENARIO_LABELS.get(scenario, scenario)}）")
    print(f"轮次：{args.rounds}")
    if runner is not None and runner.run_id:
        print(f"运行 ID：{runner.run_id}")
    if runner is not None and runner.run_dir is not None:
        print(f"证据目录：{runner.run_dir}")
    print(f"退出码：{exit_code}")
    if runner is not None and runner.failure:
        print(f"失败原因：{runner.failure.get('message', '')}")
    if runner is not None and runner.cleanup_notes:
        print("清理提示：" + "；".join(runner.cleanup_notes))
    if runner is not None and runner.secret_leak:
        print("安全提示：证据中仍检测到敏感值，已按内部错误处理。")


def main(argv: Optional[Sequence[str]] = None) -> int:
    args = parse_args(argv)
    rc.install_signal_handlers()
    started_at = utc_now()
    runner: Optional[RecoveryRunner] = None
    exit_code = 4
    try:
        cache = prepare_cache(args.cache_dir)
        runner = RecoveryRunner(runner_arguments(args))
        exit_code = runner.run_recovery(cache, args)
        if exit_code == 0:
            runner.status = "pass"
        else:
            runner.status = "fail"
            runner.failure = {
                "kind": "test",
                "message": f"go test exited {exit_code}",
            }
    except rc.TerminationRequested:
        exit_code = 143
        if runner is not None:
            runner.status = "interrupted"
            runner.failure = {"kind": "interrupted", "message": "收到 SIGTERM"}
    except rc.PreconditionError as exc:
        exit_code = 2
        if runner is not None:
            runner.status = "setup_error"
            runner.failure = {"kind": "precondition", "message": str(exc)}
        else:
            print(f"前置条件失败：{exc}")
    except rc.RunError as exc:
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
                signal.signal(signal.SIGTERM, signal.SIG_IGN)
            except (OSError, ValueError):
                pass
            try:
                residual = _terminate_recovery_handles(
                    runner.run_id or "", runner.cleanup_notes
                )
                if residual:
                    runner.cleanup_ok = False
            except Exception as exc:  # noqa: BLE001
                runner.cleanup_ok = False
                runner.cleanup_notes.append(f"恢复进程清理异常：{type(exc).__name__}")
            try:
                runner.cleanup()
            except Exception as exc:  # noqa: BLE001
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
            try:
                write_summary(runner, args, exit_code, started_at)
            except Exception as exc:  # noqa: BLE001
                runner.log_event(f"summary failed: {type(exc).__name__}")
                exit_code = 4
            print_report(args, runner, exit_code)
    return exit_code


if __name__ == "__main__":
    raise SystemExit(main())
