#!/usr/bin/env bash
set -euo pipefail

usage() {
  cat <<'EOF'
用法：run-k6.sh {smoke|trial} [--rate RPS] [--duration 10s]
                             [--pre-vus N] [--max-vus N]

先启动使用独立测试库的本地 Mock 应用，并导出 BASE_URL 和 PERF_API_KEY。
不传负载参数时沿用 k6 入口默认值；显式参数优先于同名环境变量。
每次运行自动生成订单前缀和摘要路径；此脚本不运行正式五轮基准。
EOF
}

fail() {
  printf '%s\n' "$1" >&2
  exit 2
}

case "${1-}" in
  -h|--help) usage; exit 0 ;;
  smoke) entry=smoke.js; prefix=SMK; namespace=SMOKE ;;
  trial) entry=run.js; prefix=TRL; namespace=TRIAL; export TRIAL=1 ;;
  *) usage >&2; exit 2 ;;
esac
shift

while (($#)); do
  case "$1" in
    -h|--help) usage; exit 0 ;;
    --rate) key=RATE ;;
    --duration) key=DURATION ;;
    --pre-vus) key=PRE_VUS ;;
    --max-vus) key=MAX_VUS ;;
    *) fail "未知参数：$1" ;;
  esac
  [[ -n ${2-} && $2 != --* ]] || fail "$1 缺少参数值"
  export "$key=$2"
  shift 2
done

[[ -n ${BASE_URL:-} ]] || fail '请先设置 BASE_URL 为本地 Mock 应用地址。'
[[ -n ${PERF_API_KEY:+set} ]] || fail '请先从环境注入 PERF_API_KEY。'
command -v k6 >/dev/null || fail '未找到 k6，请将 k6 加入 PATH。'

script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
tmp_root=/tmp
[[ ! -w /tmp/opencode ]] || tmp_root=/tmp/opencode
out=$(mktemp -d "$tmp_root/payment-k6.XXXXXXXXXX")
tag="$(date -u +%Y%m%d%H%M%S)${out##*.}"
summary="$out/summary.json"
export "${namespace}_ORDER_PREFIX=${prefix}${tag}"
export "${namespace}_SUMMARY_PATH=$summary"

printf 'k6 摘要路径：%s\n' "$summary"
exec k6 run "$script_dir/k6/$entry"
