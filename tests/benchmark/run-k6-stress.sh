#!/usr/bin/env bash
set -euo pipefail

usage() {
  cat <<'EOF'
用法：
  run-k6-stress.sh {smoke|trial} [--rate RPS] [--duration 10s]
                          [--pre-vus N] [--max-vus N]
  run-k6-stress.sh stress [--rates 200,250,300,350,400] [--recovery-rate 200]
                   [--duration 60s] [--stress-duration 60s]
                   [--recovery-duration 60s] [--transition-duration 5s]
                   [--gap 0s] [--graceful-stop 2s]
                   [--pre-vus 128] [--max-vus 128]

先启动使用独立测试库的本地应用，并导出 BASE_URL 和 PERF_API_KEY。
BASE_URL 只能是 http://127.0.0.1:<port>，禁止对远程地址发压。

smoke/trial 每次运行自动生成 SMK/TRL 前缀和摘要路径；不运行正式五轮基准。
stress 自动设置 STRESS=1，生成 STR 前缀、完整 k6 摘要和阶段摘要路径。
stress 默认连续换挡：稳态 60s、过渡 5s、档间 gap 0s；过渡样本单独标记，
不混入稳态分位数。--duration 同时设置稳态和恢复时长；也可分别覆盖。
所有 RPS 均限制在 400 以内，每个 scenario 的 VU 限制在 128 以内。
EOF
}

fail() {
  printf '%s\n' "$1" >&2
  exit 2
}

mode=${1-}
case "$mode" in
  -h|--help) usage; exit 0 ;;
  smoke) entry=smoke.js; prefix=SMK; namespace=SMOKE ;;
  trial) entry=run.js; prefix=TRL; namespace=TRIAL; export TRIAL=1 ;;
  stress) entry=stress.js; prefix=STR; namespace=STRESS; export STRESS=1 ;;
  *) usage >&2; exit 2 ;;
esac
shift

stress_only() {
  [[ $mode == stress ]] || fail "$1 仅适用于 stress"
}

while (($#)); do
  case "$1" in
    -h|--help) usage; exit 0 ;;
    --rate)
      [[ $mode != stress ]] || fail 'stress 使用 --rates/--recovery-rate，不使用 --rate'
      key=RATE
      ;;
    --duration)
      key=DURATION
      ;;
    --pre-vus) key=PRE_VUS ;;
    --max-vus) key=MAX_VUS ;;
    --stress-duration) stress_only "$1"; key=STRESS_DURATION ;;
    --recovery-duration) stress_only "$1"; key=STRESS_RECOVERY_DURATION ;;
    --transition-duration) stress_only "$1"; key=STRESS_TRANSITION_DURATION ;;
    --gap) stress_only "$1"; key=STRESS_STAGE_GAP ;;
    --graceful-stop) stress_only "$1"; key=STRESS_GRACEFUL_STOP ;;
    --rates) stress_only "$1"; key=STRESS_RATES ;;
    --recovery-rate) stress_only "$1"; key=STRESS_RECOVERY_RATE ;;
    *) fail "未知参数：$1" ;;
  esac
  [[ -n ${2-} && $2 != --* ]] || fail "$1 缺少参数值"
  if [[ $mode == stress && $1 == --duration ]]; then
    export STRESS_DURATION="$2"
    export STRESS_RECOVERY_DURATION="$2"
  else
    export "$key=$2"
  fi
  shift 2
done

[[ -n ${BASE_URL:-} ]] || fail '请先设置 BASE_URL 为本地 Mock 应用地址。'
if [[ ! $BASE_URL =~ ^http://127\.0\.0\.1:[0-9]+$ ]]; then
  fail 'BASE_URL 必须是固定的 http://127.0.0.1:<port> 地址，禁止对远程地址发压。'
fi
[[ -n ${PERF_API_KEY:+set} ]] || fail '请先从环境注入 PERF_API_KEY。'
command -v k6 >/dev/null || fail '未找到 k6，请将 k6 加入 PATH。'

script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
tmp_root=/tmp
[[ ! -w /tmp/opencode ]] || tmp_root=/tmp/opencode
out=$(mktemp -d "$tmp_root/payment-k6.XXXXXXXXXX")
tag="$(date -u +%Y%m%dT%H%M%SZ)${out##*.}"
summary="$out/summary.json"
export "${namespace}_ORDER_PREFIX=${prefix}${tag}"
export "${namespace}_SUMMARY_PATH=$summary"

if [[ $mode == stress ]]; then
  printf 'STRESS 订单前缀：%s\n' "${namespace}_ORDER_PREFIX=${prefix}${tag}"
  printf 'k6 摘要路径：%s\n' "$summary"
  printf '阶段摘要路径：%s.stages.json\n' "$summary"
else
  printf 'k6 摘要路径：%s\n' "$summary"
fi
exec k6 run "$script_dir/k6/$entry"
