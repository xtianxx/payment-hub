# HTTP Contract: Mock 全额退款

**状态**：Mock 全额退款发起和查询已实现。演示与验收入口见[验收指南](../quickstart.md)。

这两个入口不更改[支付契约](../../001-mock-payment/contracts/http-api.md)或支付结果通知。复用 Bearer API key、`request_id` 和脱敏错误响应。接入方身份只从认证得到。

## 入口和数据

| 方法 | 路径 | 要求 |
|---|---|---|
| `POST` | `/api/v1/refunds` | JSON 仅含 `payment_id`（Hub 原支付 UUID）和 `refund_order_no`（接入方退款单号） |
| `GET` | `/api/v1/refunds/by-order-no/{refund_order_no}` | 只查当前接入方；单号不存在或仅在他方存在都返回同一无记录响应 |

`refund_order_no` 沿用业务订单号字节规则：1–64 位 ASCII 字母、数字、短横线或下划线，区分大小写、不裁剪；路径解码后按同一规则校验。请求拒绝缺少、重复或未知字段，以及客户端提供的金额、币种或接入方。业务响应不返回他方数据。

正常包装为 `request_id` 和 `refund`。退款对象含 `refund_id`、`payment_id`、`refund_order_no`、`amount`（整数分）、`currency`、`result`、`registered_at` 和可空的 `confirmed_at`，时间为 UTC RFC 3339。`result` 仅 `UNKNOWN`、`SUCCEEDED`、`FAILED`。

## 响应分类

| 情况 | HTTP | 约定 |
|---|---|---|
| 本次登记已可靠提交 | `201` | `Location` 指向按接入方单号查询入口；`201` 不等于退款成功 |
| 读取已登记退款，含同单号重试或登记不明后的可靠读回 | `200` | 返回原退款；重提不调用 Mock。查询遇到 `UNKNOWN` 且主处理仍有效时只读核实一次；主处理结束前未启动核实时不补查 |
| 请求无效或认证失败 | `400` / `401` | 复用通用输入错误与鉴权语义，不披露退款 |
| 发起指定的原支付不存在或不属本方 | `404` | `PAYMENT_NOT_FOUND`；前提是请求未命中本方已绑定的单号冲突 |
| 查询本方无记录 | `404` | `REFUND_NOT_FOUND`，不调用 Mock |
| 本方单号改指其他原支付 | `409` | `REFUND_ORDER_NO_CONFLICT`；不披露另传支付的存在、归属或状态 |
| 原支付属于本方但并未成功 | `409` | `PAYMENT_NOT_REFUNDABLE`，不占用单号 |
| 已有 `UNKNOWN` 或 `SUCCEEDED` 退款挡住新请求 | `409` | `REFUND_BLOCKED`；`error` 内带 `existing_refund_order_no` 与 `existing_refund_result`，两者来自同一次裁决，仅向本方返回 |
| 无法可靠裁决本次请求，且没有可可靠返回的退款事实 | `503` | `REFUND_UNAVAILABLE`；不能用该错误推断交易没发生 |

业务拒绝或基础设施错误用 `request_id + error{code,message}`，与 `refund` 互斥。已可靠裁决的业务拒绝使用对应状态码，即使没有退款对象也不转为 `503`。只有能够可靠返回已登记退款、且本次确有下表中的处理问题时，才按上述 `201`/`200` 规则附带非空 `issues`。每个问题含 `code` 和脱敏的 `message`；没有问题则省略 `issues`。`503` 只用于既无可靠裁决、又无可返回退款事实的情形，不带 `refund` 或 `issues`。

| 问题代码 | 适用边界 |
|---|---|
| `REFUND_REGISTRATION_INDETERMINATE` | 登记提交回执不明，但读到了可可靠返回的同一退款；不恢复发起资格，不返回 `201`。 |
| `MOCK_REFUND_UNAVAILABLE` | 本应执行的 Mock 发起或核实因主处理结束未启动；或已启动但超时、取消、不可用，或返回有效但非确定的结果。正常查无 Mock 交易不属于此项；响应无效或失败证据不足归下项。 |
| `MOCK_REFUND_RESULT_INVALID` | Mock 响应无效、必需字段缺失或错配，或虽声称失败但未证明以后不会发生退款效果。 |
| `REFUND_CONFIRMATION_UNAVAILABLE` | 匹配的确定结果尚未能可靠保存或读回核实；只返回可确认的已保存状态，不把候选结果当作终态。 |

正常等待或查无 Mock 事实时仍返回 `UNKNOWN`；明确失败是正常的 `refund.result=FAILED`，不是处理错误。首版不使用 `202` 暗示后台执行。

**接入方后续动作**：提交后断线、收到 `503 REFUND_UNAVAILABLE`、或收到 `UNKNOWN`（无论是否带 `issues`）时，保留**原退款单号**，用它查询；若重试发起，必须提交同一原支付 ID 和同一退款单号。暂不可确认、查无记录或等待超时，都不能证明可以换号再退；只有原退款已持久确认为 `FAILED`，才可用新单号重新发起。
