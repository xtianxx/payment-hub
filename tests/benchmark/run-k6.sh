#!/usr/bin/env bash
set -euo pipefail

usage() {
  cat <<'EOF'
用法：
  tests/benchmark/run-k6.sh correctness --migrate-image IMAGE [OPTIONS]

correctness 显式注册场景（当前）：
  distinct_orders              50 RPS×30s（1500），通过后 200 RPS×30s（6000）。
  same_order_concurrency       20 对同参 warmup；随后 30s 背景 200 POST/s + 探针 5 对/s。
  same_order_amount_conflict   20 对 100/200 冲突 warmup；随后同一 mixed 调度。
  一对用 http.batch 同时发两个 POST；不预设赢家，按 201 槽位计划金额审计。
  一迭代/一对按场景定义发送，不自动重试；计划/HTTP/数据库逐单严格集合相等。
  不连接现有业务库，不启动监控栈，不运行五轮性能基准。

必须参数：
  --migrate-image IMAGE            与当前 migrations 匹配的本地迁移镜像

correctness 可选参数：
  --scenario <registered>          显式注册场景；当前 distinct_orders /
                                   same_order_concurrency /
                                   same_order_amount_conflict
  --artifacts-dir DIR              仓库之外的证据根目录
  --docker PATH                    docker 可执行文件
  --k6 PATH                        k6 可执行文件
  --go PATH                        go 可执行文件
  --psql PATH                      psql 可执行文件

前置条件：
  - 本地 Docker/Compose、psql、匹配 go.mod 的 Go、k6 v2.4.0；
  - 与当前 migrations/ 匹配的本地迁移镜像；
  - 首次运行前已准备 Go 模块缓存（入口以 GOPROXY=off 构建）。
EOF
}

command=${1-}
case "$command" in
  correctness)
    shift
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

exec python3 -B "$script_dir/correctness/run_correctness.py" "$@"
