# Payment Hub API 文档

本页是当前 Mock 接入范围的入口。请求字段、响应、错误码、签名和重试规则以各功能的 Markdown 契约为准。OpenAPI 文件是对应契约的机器可读摘要，不是全量接口清单。

## 第一次接入

从[本地演示手册](../mock-refund-demo-guide.md)开始，走一遍 Mock 支付、全额退款和按单号查询。先记住两点：

- **`201` 不等于业务成功。** 发起支付或退款时，`201` 表示新订单已登记；是否成功看响应里的 `payment.result` 或 `refund.result`。
- **通知是 Hub 发给接入方的，不是接入方调用 Hub。** 普通演示默认不发送通知；想核对退款通知时，按[演示手册第 5 节](../mock-refund-demo-guide.md#5-单独启用与核对退款成功通知)单独启用。

## 接入方调用 Hub

业务接口使用 `Authorization: Bearer <API Key>`，只能操作或查询归属当前接入方的订单。

| 方法与路径 | 用途 | 契约 |
|---|---|---|
| `POST /api/v1/payments` | 发起 Mock 支付 | [支付 HTTP 契约](../../specs/001-mock-payment/contracts/http-api.md) |
| `GET /api/v1/payments/{payment_id}` | 按 Hub 支付 ID 查询 | [支付 HTTP 契约](../../specs/001-mock-payment/contracts/http-api.md) |
| `GET /api/v1/payments?business_order_no=…` | 按接入方业务订单号查询 | [支付 HTTP 契约](../../specs/001-mock-payment/contracts/http-api.md) |
| `POST /api/v1/refunds` | 发起 Mock 全额退款 | [退款 HTTP 契约](../../specs/004-mock-full-refund/contracts/http-api.md) |
| `GET /api/v1/refunds/by-order-no/{refund_order_no}` | 按接入方退款单号查询 | [退款 HTTP 契约](../../specs/004-mock-full-refund/contracts/http-api.md) |

[支付 OpenAPI 摘要](../../specs/001-mock-payment/contracts/openapi.yaml)只覆盖上表三条支付操作；退款以 Markdown 契约为入口。

## Hub 通知接入方

Hub 向接入方配置的接收地址发送 HTTP `POST`。这不是接入方调用 Hub 的接口，也不是支付渠道向 Hub 发回调；两类通知都没有固定的 Hub 入站路径。

| 通知 | 契约 |
|---|---|
| 支付结果通知（四字段） | [支付通知契约](../../specs/003-payment-result-notification/contracts/notification-http.md) · [支付通知 OpenAPI 摘要](../../specs/003-payment-result-notification/contracts/openapi.yaml) |
| 退款成功通知（`refund.succeeded`，独立启用、默认关闭） | [退款通知契约](../../specs/005-mock-refund-notification/contracts/notification-http.md) |

要验证签名、重试与恢复，见[支付通知验收指南](../../specs/003-payment-result-notification/quickstart.md)和[退款通知验收指南](../../specs/005-mock-refund-notification/quickstart.md)。

## 运维接口

| 接口 | 用途 |
|---|---|
| `GET /readyz` | 应用监听端口的就绪检查，供部署或负载均衡使用。 |
| `GET /metrics` | 启用指标监听后在独立的监听端口供采集使用。见[观测指南](../observability.md)和[指标契约](../../specs/002-observability-metrics/contracts/metrics.md)。 |
