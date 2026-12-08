# Mock 支付与全额退款：演示与验收

本手册分两部分：先用普通 HTTP 接口演示支付、退款、查询和重放；再用隔离测试证明并发防重与不确定结果恢复。只使用 Mock 和临时数据，不处理真实资金，不发布或部署。

## 1. 准备一对本地镜像

从仓库根目录执行。需要 Bash、本地 Docker/Compose、GNU `timeout`、`curl` 7.71 或更新版本、`jq`、`openssl` 和一个空闲回环 HTTP 端口。准备与当前代码匹配、已完成本地验收的 `linux/amd64` 应用和迁移镜像。若还没有，按[退款验证指南第 6 步](../specs/004-mock-full-refund/quickstart.md#准备和运行)构建。先确认同轮 `validation/*/images.json` 的 `result` 和 `cleanup.result` 都是 `pass`，再使用该轮产物根目录的 `build-record.json`（指南示例为 `$root/images/artifacts/build-record.json`）。单有构建记录不算验收通过。PostgreSQL 使用 Compose 文件固定的镜像。

```bash
record=/absolute/path/to/build-record.json
unset PAYMENT_HUB_APP_IMAGE PAYMENT_HUB_MIGRATE_IMAGE
use_demo_images() {
  local app migrate app_id migrate_id actual_app actual_migrate
  app="$(jq -er '.app_image | strings | select(length>0)' "$record")" || return 1
  migrate="$(jq -er '.migrate_image | strings | select(length>0)' "$record")" || return 1
  app_id="$(jq -er '.app_image_id | strings | select(length>0)' "$record")" || return 1
  migrate_id="$(jq -er '.migrate_image_id | strings | select(length>0)' "$record")" || return 1
  actual_app="$(docker image inspect --format '{{.Id}}' "$app")" || return 1
  actual_migrate="$(docker image inspect --format '{{.Id}}' "$migrate")" || return 1
  [ "$actual_app" = "$app_id" ] && [ "$actual_migrate" = "$migrate_id" ] || return 1
  export PAYMENT_HUB_APP_IMAGE="$app_id" PAYMENT_HUB_MIGRATE_IMAGE="$migrate_id"
}
use_demo_images
```

核对失败就停止。Compose 使用通过核对的镜像 ID，不会因标签被重新指向而改用其他镜像。下面是一个完整 Bash 块；不要开 `set -x`。它生成本轮的随机模拟凭据、新 Compose 项目和新卷，只在回环地址开放业务端口。默认 `18080`，被占用时预先设置 `DEMO_HTTP_PORT`。本轮退出时会尝试清除**该临时项目**的容器、网络和卷；不要把清理命令指向其他项目或共享环境。

## 2. 启动、迁移并走完 HTTP 闭环

```bash
(
  set -euo pipefail
  umask 077
  : "${PAYMENT_HUB_APP_IMAGE:?先核对应用镜像}"
  : "${PAYMENT_HUB_MIGRATE_IMAGE:?先核对迁移镜像}"
  run="$(openssl rand -hex 8)"
  project="payment-hub-refund-demo-$run"
  migration_container="$project-migrate"
  export COMPOSE_PROJECT_NAME="$project"
  export PAYMENT_HUB_POSTGRES_DB=refund_demo PAYMENT_HUB_POSTGRES_USER=refund_demo
  export PAYMENT_HUB_POSTGRES_PASSWORD="$(openssl rand -hex 24)"
  export PAYMENT_HUB_CLIENT_ID=refund-demo PAYMENT_HUB_API_KEY="$(openssl rand -hex 32)"
  export PAYMENT_HUB_DATABASE_URL="postgresql://refund_demo:${PAYMENT_HUB_POSTGRES_PASSWORD}@postgres:5432/refund_demo?sslmode=disable"
  export PAYMENT_HUB_TEST_HTTP_PORT="${DEMO_HTTP_PORT:-18080}"
  base="http://127.0.0.1:$PAYMENT_HUB_TEST_HTTP_PORT"
  scratch="$(mktemp -d)"
  # Compose 解析整个叠加文件；这些仅用于插值，不启用 app-test。
  export PAYMENT_HUB_TEST_UID="$(id -u)" PAYMENT_HUB_TEST_GID="$(id -g)"
  export PAYMENT_HUB_TEST_SOCKET_DIR="$scratch"
  compose=(docker compose --env-file /dev/null -p "$project"
    -f deploy/compose.yaml -f deploy/compose.app.yaml)
  dc() { "${compose[@]}" "$@"; }
  cleanup() {
    local rc=$? migration_id cleanup_failed=0
    # 客户端超时后，--rm 未必来得及删除一次性迁移容器。
    if ! migration_id="$(timeout --kill-after=5s 15s docker ps -aq \
      --filter "name=^/${migration_container}$" \
      --filter "label=com.docker.compose.project=$project" \
      --filter 'label=com.docker.compose.service=migrate')"; then
      cleanup_failed=1
    elif [ -n "$migration_id" ]; then
      timeout --kill-after=5s 15s docker rm -f "$migration_id" || cleanup_failed=1
    fi
    if ! timeout --kill-after=5s 60s "${compose[@]}" --profile app --profile migrate down --volumes; then
      cleanup_failed=1
    fi
    if [ "$cleanup_failed" = 1 ]; then
      printf '清理失败，请核对临时项目 %s\n' "$project" >&2
      rc=1
    fi
    rm -f -- "$scratch/body.json"
    rmdir -- "$scratch"
    exit "$rc"
  }
  trap cleanup EXIT
  printf '临时项目：%s\n' "$project"
  dc up -d --wait --wait-timeout 90 postgres
  timeout --kill-after=5s 75s "${compose[@]}" \
    run --rm --no-deps --name "$migration_container" -T migrate up
  dc up -d app
  # 只重试就绪探测：容器已启动，但应用尚未监听时连接可能被重置。
  test "$(curl --noproxy '*' -sS --fail --retry 10 --retry-all-errors --retry-max-time 30 \
    --max-time 5 -o /dev/null -w '%{http_code}' "$base/readyz")" = 200

  response_summary() {
    jq -c '{request_id, code: .error.code, result: (.refund.result // .payment.result),
      issues: [.issues[]?.code]}' "$scratch/body.json" >&2 || true
  }
  request() {
    local want="$1" code
    shift
    if ! code="$(printf 'Authorization: Bearer %s\n' "$PAYMENT_HUB_API_KEY" |
      curl --noproxy '*' -sS --max-time 15 --header @- \
        --output "$scratch/body.json" --write-out '%{http_code}' "$@")"; then
      printf 'HTTP 传输失败；不能据此判断业务是否执行\n' >&2
      return 1
    fi
    if [ "$code" != "$want" ]; then
      printf '预期 HTTP %s，实际 %s\n' "$want" "$code" >&2
      response_summary
      return 1
    fi
  }
  request 201 -H 'Content-Type: application/json' \
    --data '{"business_order_no":"demo-payment","amount":100,"currency":"CNY"}' \
    "$base/api/v1/payments"
  payment_id="$(jq -er '.payment | select(.result=="SUCCEEDED" and .amount==100 and .currency=="CNY") | .payment_id' \
    "$scratch/body.json")" || { response_summary; exit 1; }
  printf '支付：201 SUCCEEDED；payment_id=%s\n' "$payment_id"

  order=demo-refund
  payload="$(jq -nc --arg p "$payment_id" --arg o "$order" \
    '{payment_id:$p,refund_order_no:$o}')"
  check_refund() {
    jq -er --arg p "$payment_id" --arg o "$order" \
      '.refund | select(.payment_id==$p and .refund_order_no==$o and
         .amount==100 and .currency=="CNY" and .result=="SUCCEEDED" and
         (.confirmed_at | type=="string")) | .refund_id | strings | select(length>0)' \
      "$scratch/body.json" || { response_summary; return 1; }
  }
  request 201 -H 'Content-Type: application/json' --data "$payload" "$base/api/v1/refunds"
  refund_id="$(check_refund)"
  printf '首次退款：201 SUCCEEDED；refund_id=%s；100 分 CNY\n' "$refund_id"

  request 200 "$base/api/v1/refunds/by-order-no/$order"
  test "$(check_refund)" = "$refund_id"
  printf '按单号查询：200 SUCCEEDED；同一退款 ID\n'

  request 200 -H 'Content-Type: application/json' --data "$payload" "$base/api/v1/refunds"
  test "$(check_refund)" = "$refund_id"
  printf '原参重放：200 SUCCEEDED；同一退款 ID\n'

  other="$(jq -nc --arg p "$payment_id" '{payment_id:$p,refund_order_no:"demo-refund-other"}')"
  request 409 -H 'Content-Type: application/json' --data "$other" "$base/api/v1/refunds"
  jq -e --arg o "$order" '.error | .code=="REFUND_BLOCKED" and
    .existing_refund_order_no==$o and .existing_refund_result=="SUCCEEDED"' \
    "$scratch/body.json" >/dev/null
  request 404 "$base/api/v1/refunds/by-order-no/demo-refund-other"
  jq -e '.error.code=="REFUND_NOT_FOUND"' "$scratch/body.json" >/dev/null
  printf '同支付换号：409 REFUND_BLOCKED；查询被拒绝的新单号：404 REFUND_NOT_FOUND\n'
)
```

迁移服务须退出 `0` 并输出 `"status":"ok"`；当前应用启动会检查迁移 1–6。若迁移超时，演示不启动应用，退出处理会尝试回收本轮的一次性容器及其所属项目资源。演示退出 `0` 且看到上述各行才算当轮通过。`201` 仅表示新登记，是否退款成功要看 `refund.result`；发起端不传退款金额，示例的 100 分来自原支付。HTTP 复用同一个退款 ID 证明调用方看到的是同一笔退款，不能单独证明底层只产生了一次退款效果。

## 3. 验收并发防重与结果不明

按[退款验证指南的启动器入口](../specs/004-mock-full-refund/quickstart.md#准备和运行)运行 `scripts/check-db-foundation.py`。它另建隔离 PostgreSQL 和双 Hub 夹具，不依赖前面的演示项目；不要把临时故障控制改成公开接口，也不要用随手拔网线来替代阶段明确的夹具。

| 场景 | 应核对的事实 |
|---|---|
| 两个 Hub 并发发起（`TestRefundConcurrency`） | 同支付同单号和同支付不同单号的竞争，都只有一次登记、一次 Mock 发起和一份持久效果；被拒绝的新单号未被占用。 |
| Mock 已提交成功，Hub 尚未确认（`TestRefundRecovery` 下 `controlled termination before Hub confirmation/Mock succeeded but Hub not confirmed`） | 在受控阶段终止首个 Hub；另一 Hub 用原单号查回同一退款 ID，并凭确定证据确认 `SUCCEEDED`。第二个 Hub 不再次发起，数据库只有一份持久退款效果。 |
| 只有登记，没有 Mock 事实（同组 `registered without Mock`） | 查回同一退款 ID，但仍为 `UNKNOWN`，不能推定 `FAILED`；换新单号被阻止，数据库没有退款效果。 |

看当轮退出状态和 `db-foundation.json`：`tests.required_test_results` 至少核对上述两个用例为 `pass`，同时按原指南核对七项退款必需结果、原夹具计数及退款资源回收。子场景以 `TestRefundRecovery` 内的实际断言为准，不把启动器进程退出或一个 HTTP 状态当作持久效果证据。

## 4. 出现异常时先查什么

| 表现 | 下一步 |
|---|---|
| 镜像、迁移或 `/readyz` 失败 | 停止业务请求；依次核对本地镜像 ID、当前 Compose 项目、一次性迁移是否成功、回环端口和应用就绪。不要换共享库、清库或反向迁移来绕过失败。 |
| Docker 报 `all predefined address pools have been fully subnetted` | 尚未进入业务流程。等并行的隔离验收结束、释放其自有网络后再试，或改用独立的本地 Docker 环境；不要清理其他项目的网络。 |
| `401` | 确认请求携带当前临时应用的 Bearer API key；只记录脱敏 `request_id`，不打印认证头、DSN 或完整 Compose 配置。 |
| 提交断线、`503 REFUND_UNAVAILABLE` 或 `UNKNOWN` | 保留原支付 ID 和原退款单号，先按原退款单号查；若重试提交，使用原支付 ID 和原退款单号。查无记录或等待超时不证明退款未发生。只有原退款已持久确认为 `FAILED`，才可用新单号重新发起。 |
| 自动验收失败 | 先看当轮 `db-foundation.json` 的失败阶段、用例结果和清理状态；只保留脱敏摘要。不得引用旧报告替代失败轮，也不对其他项目执行清理。 |

原单查询的建议适用于保留原库的接入环境。第 2 节退出会销毁临时示例数据；重新运行是全新演示，不是恢复旧单。要复现并检查恢复，使用第 3 节的隔离夹具。

完整字段和状态规则见[退款 HTTP 契约](../specs/004-mock-full-refund/contracts/http-api.md)。

## 5. 单独启用与核对退款成功通知

第 2 节的 Compose 演示未传入通知配置，因此只验收退款 HTTP 闭环，不会发送退款通知。需要演示通知时，用迁移到版本 6 的隔离库启动一个本地 Hub，并在 **Hub 所在网络**准备回环 HTTP Mock 接收端。容器内的 `127.0.0.1` 不是宿主机；不要把连接不到的宿主机地址写进容器配置。下面是传给 Hub 进程的配置示例，密钥为隔离演示用占位值：

```bash
export PAYMENT_HUB_REFUND_NOTIFICATION_DESTINATIONS='{"refund-demo":{"url":"http://127.0.0.1:18082/refund","key":"demo-only-refund-notify-key"}}'
```

留空或不设置即关闭。若同时启用支付通知，两个地址可不同，也可显式写成同一地址；不填写退款地址不会继承支付地址。同一接入方两类通知共用签名密钥：支付通知已配置时，退款可省略 `key` 以沿用本方的密钥；只开启退款通知时必须显式配置。签名密钥不是 API Key，也不能跨接入方共享。共址接收端按[通知契约](../specs/005-mock-refund-notification/contracts/notification-http.md)分别验签并校验消息；旧支付通知仍为四字段。

若复用已有退款的版本 5 隔离库，先停止所有能确认退款的旧 Hub，再用新版配对迁移镜像升级到版本 6。不要让旧实例混跑：已启动的旧 Hub 不会因账本更新而自动退出，仍可能确认退款但不生成通知。版本 6 不会为历史已成功的退款补发。

如果运行角色与迁移角色分离，迁移不会自动给运行角色授权。在启动新版并启用通知前，由管理角色将下列权限授给现有的受限运行角色（将 `hub_runtime` 替换为该隔离库的实际角色名）；原有业务表权限不变。不授予待发表的全列 `UPDATE`、`DELETE` 或 `TRUNCATE`：

```sql
GRANT SELECT, INSERT ON public.refund_notifications TO hub_runtime;
GRANT UPDATE (
    status, attempt_count, next_attempt_at, current_attempt_number,
    current_attempt_registered_at, current_attempt_deadline,
    current_attempt_finished_at, current_attempt_confirmed,
    last_failure, updated_at, confirmed_at
) ON public.refund_notifications TO hub_runtime;
```

就绪检查通过并不等于这些权限已授予；缺少写权限时，需要生成待发记录的退款确认会整体回滚。升级后不能只换回旧应用镜像：旧版拒绝在版本 6 账本上重新启动。若只需停止新通知，保留新版配对与版本 6，按关闭配置重启；这不会删除待发记录或回退数据库。

准备独立的原支付和退款关联后，核对首次确认成功的退款收到 `refund.succeeded`，消息里的退款 ID、单号和原支付与原单查询一致，接收端可靠处理后回显原通知 ID。可按[退款通知验收指南](../specs/005-mock-refund-notification/quickstart.md)执行：`TestRefundNotificationResult/production_app_wiring` 用常规 `app.Run`、真实 HTTP 和隔离数据库分别验证仅开退款和支付／退款共址；恢复、重试及去重由 `TestRefundNotificationRecovery` 和 `TestRefundNotificationDeliveryRecovery` 验证。验证配对镜像时使用当前源码同轮构建和验收记录；核对报告中的清理结果，只回收本轮资源。

维护者可在隔离数据库以只读权限执行下列查询，将 `$1` 绑定为 Hub 退款 ID。应用内部对应 `RefundStore.InspectRefundNotification`，没有公开诊断接口：

```sql
SELECT id AS notification_id, attempt_count, status, last_failure
FROM refund_notifications
WHERE refund_id = $1;
```

无记录不证明退款失败；`attempt_count` 统计登记，不是网络请求数。`EXHAUSTED` 表示「送达未确认」，不是「接入方未收到」。`last_failure` 为空表示没有可靠获知的原因；后续中断不覆盖之前可靠获知的脱敏类别。排查不输出签名、密钥或完整报文。

本手册不替代 CI 配对镜像验收，不覆盖真实渠道、部分退款、对账或生产环境。
