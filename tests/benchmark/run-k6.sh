#!/usr/bin/env bash
set -euo pipefail

usage() {
  local entry=${1:-all}
  cat <<'EOF'
用法：
  tests/benchmark/run-k6.sh correctness --migrate-image IMAGE [OPTIONS]
  tests/benchmark/run-k6.sh recovery --migrate-image IMAGE [OPTIONS]
  tests/benchmark/run-k6.sh client-loss --migrate-image IMAGE [OPTIONS]

correctness 显式注册场景（当前）：
  distinct_orders              50 RPS×30s（1500），通过后 200 RPS×30s（6000）。
  same_order_concurrency       20 对同参 warmup；随后 30s 背景 200 POST/s + 探针 5 对/s。
  same_order_amount_conflict   20 对 100/200 冲突 warmup；随后同一 mixed 调度。
  一对用 http.batch 同时发两个 POST；不预设赢家，按 201 槽位计划金额审计。
  一迭代/一对按场景定义发送，不自动重试；计划/HTTP/数据库逐单严格集合相等。
  不连接现有业务库，不启动监控栈，不运行五轮性能基准。

recovery 是 Go 集成测试宿主驱动的 Mock 提交答复丢失恢复验证：
  第一轮：真实 Mock COMMIT 后隐藏答复 → 201 UNKNOWN，同参重放 200 UNKNOWN，
          按业务单号查单 200 SUCCEEDED；精确校验 PAYMENT/QUERY 记录与渠道事实。
  第二轮：另一目标单先在目标应用形成 UNKNOWN；目标应用 test mode + 私有 observer，
          背景应用 normal mode，两者共享同一隔离 PostgreSQL 但为不同实例、不同地址/
          接入方/凭据。背景 200 个不同新订单/秒 × 30s（6000 笔）；目标重放/查单
          只在实际观测到的背景窗口内发生。
  默认两轮；第一轮失败不启动第二轮；--rounds 1 只跑第一轮聚焦小样。

client-loss 是客户端 HTTP 响应丢失验证（与渠道答复丢失不同）：
  Go 集成测试宿主在同一进程内组装真实 Router/Store/Submitter/Query/Mock；
  本地代理完整收到目标首单真实 201 SUCCEEDED 后向 k6 零字节断连，k6 必须观察到
  真实连接重置；同单同参重试返回 200 SUCCEEDED 同支付 ID。单笔轮与背景轮复用
  同一个真实应用实例；背景轮在同一实例内同时接收 200 个不同新订单/秒 × 30s
  （6000 笔）背景流量，故障与重试必须落在实际背景窗口内；Mock 付款调用按订单
  精确计数，不以渠道表行数替代。
  默认两轮；--rounds 1 只跑单笔轮。

必须参数：
  --migrate-image IMAGE            与当前 migrations 匹配的本地迁移镜像
EOF
  if [[ "$entry" != "recovery" && "$entry" != "client-loss" ]]; then
    cat <<'EOF'

correctness 可选参数：
  --scenario <registered>          显式注册场景；当前 distinct_orders /
                                   same_order_concurrency /
                                   same_order_amount_conflict
  --artifacts-dir DIR              仓库之外的证据根目录
  --docker PATH                    docker 可执行文件
  --k6 PATH                        k6 可执行文件
  --go PATH                        go 可执行文件
  --psql PATH                      psql 可执行文件
EOF
  fi
  cat <<'EOF'

recovery/client-loss 可选参数：
  --cache-dir DIR                  仓库之外的 Go 构建/临时缓存目录
  --artifacts-dir DIR              仓库之外的证据根目录
  --rounds 1|2                     默认 2；1 只跑第一轮
  --docker/--k6/--go/--psql PATH   可执行文件路径
  --gomodcache DIR --gopath DIR    绝对 Go 缓存；默认取 go env
EOF
  if [[ "$entry" != "recovery" && "$entry" != "client-loss" ]]; then
    cat <<'EOF'

recovery/client-loss 的场景由子命令固定；公开 shell 入口拒绝 --scenario 及其
argparse 前缀缩写（含 = 形式）。Python 直调 run_k6_recovery.py 仍保留
--scenario（默认 reply_loss），仅供显式内部/直接调用。
EOF
  fi
  cat <<'EOF'

前置条件：
  - 本地 Docker/Compose、psql、匹配 go.mod 的 Go、k6 v2.4.0；
  - 与当前 migrations/ 匹配的本地迁移镜像；
  - 首次运行前已准备 Go 模块缓存（所有入口都以 GOPROXY=off 构建）。
EOF
}

handle_public_help() {
  local arg
  for arg in "$@"; do
    case "$arg" in
      -h|--help)
        # 公开 shell 入口是文档约定的参数来源。不要把 --help 转发给仍公开
        # --scenario 的 Python 入口，否则帮助会展示该入口明确拒绝的选项。
        # 按入口裁剪 usage，recovery/client-loss 的帮助不出现 --scenario。
        usage "$command"
        exit 0
        ;;
    esac
  done
}

reject_public_scenario() {
  local arg
  for arg in "$@"; do
    # Reject the full option and every argparse long-option prefix, with or
    # without '=value'. The explicit Python --scenario parameter remains
    # available for direct/internal runs; the public shell subcommands choose
    # their scenario exactly once and must not let a caller override it.
    if [[ "$arg" =~ ^--s(c(e(n(a(r(i(o)?)?)?)?)?)?)?(=.*)?$ ]]; then
      printf '%s\n' 'recovery/client-loss 入口不接受 --scenario；请使用对应子命令选择场景。' >&2
      exit 2
    fi
  done
}

command=${1-}
case "$command" in
  correctness)
    shift
    ;;
  recovery)
    handle_public_help "$@"
    reject_public_scenario "$@"
    shift
    ;;
  client-loss)
    handle_public_help "$@"
    reject_public_scenario "$@"
    shift
    set -- --scenario client_reply_loss "$@"
    ;;
  -h|--help)
    usage
    exit 0
    ;;
  *)
    printf '未知命令：%s\n\n' "${command:-<空>}" >&2
    usage >&2
    exit 2
    ;;
esac

script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
if ! command -v python3 >/dev/null 2>&1; then
  printf '%s\n' '未找到 python3，请安装 Python 3.9+ 后重试。' >&2
  exit 2
fi

if [[ "$command" == "recovery" || "$command" == "client-loss" ]]; then
  exec python3 -B "$script_dir/correctness/run_k6_recovery.py" "$@"
fi
exec python3 -B "$script_dir/correctness/run_correctness.py" "$@"
