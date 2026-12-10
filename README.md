# Payment Hub

Payment Hub 是一个 Go 聚合支付后端。当前用 **Mock 渠道**演示 CNY 支付和全额退款，不需要第三方支付账号、卡号或真实资金。项目重点是处理不确定结果：并发请求不会重复退款，Hub 中断后仍可以按原退款单号查证。

| 想看什么 | 入口 |
|---|---|
| 从启动到第一笔退款 | [Mock 支付与全额退款演示](docs/mock-refund-demo-guide.md) |
| 业务规则和 HTTP 接口 | [Mock 全额退款规格](specs/004-mock-full-refund/spec.md) · [退款 HTTP 契约](specs/004-mock-full-refund/contracts/http-api.md) |
| 测试证据和本地开发 | [退款验证指南](specs/004-mock-full-refund/quickstart.md) · [开发指南](docs/development.md) |

## 本地跑通：支付 → 退款 → 查询

先用 `git clone` 获取仓库并进入其根目录，不要用不含 Git 元数据的源码压缩包。需要：

- Git、Go 1.27.4、Python 3，以及用于 cgo 和竞态检测的 C 编译器（如 GCC 或 Clang）。
- 可运行 `linux/amd64` 镜像的 Docker 和 Compose v2 插件。确认 `docker compose up --help` 列出了 `--wait` 和 `--wait-timeout`；只有旧版 `docker-compose` 命令不够。
- Bash、`jq`、`openssl`、`curl` 7.71 或更新版本，以及 GNU `timeout`。

从仓库根目录构建并验收同一工作树的应用和迁移镜像。先在仓库外创建一次缓存根目录，同一终端后续重跑保留这个目录：

```bash
cache_root="$(mktemp -d /tmp/payment-hub-demo.XXXXXX)"
```

首次构建执行下列命令。每次执行都会另建产物目录，并生成新的镜像标签后缀：

```bash
root="$(mktemp -d "${cache_root:?先创建缓存根目录}/run.XXXXXX")" &&
suffix="$(openssl rand -hex 8)" &&
TMPDIR="$root" CGO_ENABLED=1 GOMAXPROCS=2 python3 -B scripts/build-images.py \
  --go "$(command -v go)" --cache-dir "$cache_root/images" \
  --artifact-root "$root/artifacts" --tag-suffix "demo-$suffix" --prepare-inputs \
  && printf '镜像记录：%s\n' "$root/artifacts/build-record.json"
```

首次准备可能下载构建依赖，但不访问支付渠道。确认镜像验收报告通过后，把上面的记录路径填入[演示手册第 1 节](docs/mock-refund-demo-guide.md#1-准备一对本地镜像)的 `record`，再在同一个 Bash 终端执行[第 2 节](docs/mock-refund-demo-guide.md#2-启动迁移并走完-http-闭环)的命令。演示会启动独立 PostgreSQL、应用迁移 `1–6`、等待 `/readyz`，最后只清理本次 Compose 项目。退款通知默认关闭，可按[手册第 5 节](docs/mock-refund-demo-guide.md#5-单独启用与核对退款成功通知)单独启用。

重跑只执行第二段，不重新创建 `cache_root`。如果上一轮已准备好 Go 模块和固定基础镜像，即使后续构建或验收失败，也可以省略 `--prepare-inputs`，沿用已准备好的输入；仍会构建并执行完整验收。

`--tag-suffix` 只改变本地标签，不改变构建与验收。不传后缀时继续使用原来的源码摘要标签。所选标签已存在时会报 `tag-exists`；无法确认标签状态时也会停止。同一主机、同一用户运行此脚本时，同一对标签不能同时构建；这不协调其他主机、用户或直接调用 Docker 的命令。

若上一轮未准备好 Go 模块，而本机已有固定基础镜像，也可把镜像命令的 `--cache-dir` 改为下一节已成功准备过的 `"$dbroot"`，省略 `--prepare-inputs`，其余仍按第二段执行。

| 操作 | 预期看到 |
|---|---|
| `POST /api/v1/payments` | `201`，`payment.result=SUCCEEDED`，模拟收款 `100` 分 CNY |
| `POST /api/v1/refunds` | `201`，`refund.result=SUCCEEDED`，全额退回原支付金额 |
| `GET /api/v1/refunds/by-order-no/demo-refund` | `200`，同一退款 ID、同一结果 |
| 原参重提；再对同一支付改用新退款单号 | 原参返回 `200` 和同一 ID；换号返回 `409 REFUND_BLOCKED` |

## 验证并发防重和中断后查回

HTTP 返回相同 ID 不能单独证明底层只退款一次。下面的启动器使用隔离 PostgreSQL、两个 Hub 进程和受控故障点，并独立核对数据库中的持久结果：

```bash
dbroot="$(mktemp -d /tmp/payment-hub-refund.XXXXXX)" &&
TMPDIR="$dbroot" CGO_ENABLED=1 GOMAXPROCS=2 python3 -B scripts/check-db-foundation.py \
  --go "$(command -v go)" --cache-dir "$dbroot" \
  --download-modules --prepare-images --cleanup-owned-resources \
  --artifact-root "$dbroot/artifacts"
```

查看 `$dbroot/artifacts/<run_id>/db-foundation.json` 的 `tests.required_test_results`，确认以下用例实际运行并通过：

| 用例 | 应验证的行为 |
|---|---|
| `TestRefundConcurrency` | 两个 Hub 同时对同一支付退款，即使用了不同退款单号，也只有一次登记、一次 Mock 发起和一份持久退款效果。 |
| `TestRefundRecovery` | Mock 已完成退款、Hub 在确认前中断时，另一 Hub 按原单号确认 `SUCCEEDED`，不再次发起；如果只完成登记、没有 Mock 退款证据，则仍为 `UNKNOWN`。 |

如果浅克隆缺少固定迁移基线，按[退款验证指南](specs/004-mock-full-refund/quickstart.md#准备和运行)准备，不跳过用例。

### 验收退款成功通知

上面的 Compose 演示不发送通知。要单独启用并核对配置，见[演示手册第 5 节](docs/mock-refund-demo-guide.md#5-单独启用与核对退款成功通知)。通知行为由同一次数据库门禁使用真实 HTTP 和隔离数据库验证；在同一份报告的 `tests.required_test_results` 中确认以下用例为 `pass`：

| 用例 | 应验证的行为 |
|---|---|
| `TestRefundNotificationResult` | 仅满足条件的退款首次确认成功时发通知，且通知与退款查询结果一致。 |
| `TestRefundNotificationReceiverIntegration` | 接收端校验签名和订单关联；同通知 ID、同正文重投不重复处理，同 ID 不同正文拒收。 |
| `TestRefundNotificationRecovery` | 首次投递前 Hub 中断，恢复后沿用原通知 ID；双 Hub 并发确认不产生重复待发记录。 |
| `TestRefundNotificationDeliveryRecovery` | 投递或回执中断后沿用同一 ID 和正文重试，耗尽后不发第四次。 |

更完整的故障场景见[退款通知验收指南](specs/005-mock-refund-notification/quickstart.md)。

本地演示不代表真实支付渠道或生产部署验收。
