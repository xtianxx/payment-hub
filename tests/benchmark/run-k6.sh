#!/usr/bin/env bash
set -euo pipefail

usage() {
  cat <<'EOF'
用法：
  tests/benchmark/run-k6.sh correctness --migrate-image IMAGE [OPTIONS]
  tests/benchmark/run-k6.sh recovery --migrate-image IMAGE --cache-dir DIR [OPTIONS]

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

recovery 可选参数：
  --cache-dir DIR                  仓库之外的 Go 构建/临时缓存目录
  --artifacts-dir DIR              仓库之外的证据根目录
  --rounds 1|2                     默认 2；1 只跑第一轮
  --docker/--k6/--go/--psql PATH   可执行文件路径
  --gomodcache DIR --gopath DIR    绝对 Go 缓存；默认取 go env

前置条件：
  - 本地 Docker/Compose、psql、匹配 go.mod 的 Go、k6 v2.4.0；
  - 与当前 migrations/ 匹配的本地迁移镜像；
  - 首次运行前已准备 Go 模块缓存（两个入口都以 GOPROXY=off 构建）。
EOF
}

command=${1-}
case "$command" in
  correctness)
    shift
    ;;
  recovery)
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

if [[ "$command" == "recovery" ]]; then
  exec python3 -B "$script_dir/correctness/run_k6_recovery.py" "$@"
fi
exec python3 -B "$script_dir/correctness/run_correctness.py" "$@"
