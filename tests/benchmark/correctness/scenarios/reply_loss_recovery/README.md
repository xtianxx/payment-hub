# reply_loss_recovery k6 场景

本目录的 `scenario.js` 只负责按固定协议发 HTTP 并记录白名单字段。真实应用、
私有 UDS observer、Mock COMMIT 屏障、数据库和逐单审计由
`tests/k6_recovery_test.go` 与 `tests/benchmark/correctness/run_k6_recovery.py`
负责。

## 模式

| `MODE` | 行为 |
|---|---|
| `target` | 单迭代：目标单 POST（201）→ 同参 POST（200）→ 按业务单号 GET（200） |
| `fault` | 单迭代：只发目标单首次 POST；用于第二轮在背景开始前形成 UNKNOWN |
| `mixed` | 背景发往独立背景应用：200 个不同新订单/秒 × 30s（6000 笔）；单 VU 在 10s 时对目标应用发目标单同参 POST（200）和 GET（200） |

`target`/`fault` 的首次 POST 会被 Go 测试在真实 Mock COMMIT 后挂起，并由
`Release(ActionReplyHidden)` 释放，因此响应为 201 UNKNOWN +
`MOCK_RESULT_UNCONFIRMED`。`mixed` 不制造新故障，只验证目标单在背景并发
窗口内恢复；两轮使用不同目标单、不同接入方和独立 observer 代次。

`mixed` 使用两个真实应用实例共享同一个隔离 PostgreSQL：

- 目标应用：`BASE_URL` + `PERF_API_KEY`，test mode on，只连接目标私有 UDS observer。
- 背景应用：`BACKGROUND_BASE_URL` + `BACKGROUND_API_KEY`，test mode off，独立地址、
  接入方和生成凭据，不接 observer。
- 两个应用必须使用不同回环地址；k6 在客户端同时发出背景与目标探针，实际重叠由
  逐请求时间戳证明。该场景不声称两个应用是同一实例，也不声称跨实例事务隔离。

## 记录与摘要

k6 `handleSummary` 写入 `SUMMARY_PATH`，包含：

- `schema = payment-hub.k6-recovery.v1`
- `mode`、`target_order_no`、`target_amount`
- `metrics`：background/probe 计数、`http_reqs`、`iterations`、`dropped_iterations`

每条请求记录同时以 `K6_RECOVERY_RECORD <json>` 写入 k6 console 输出，包含：

- 白名单字段：角色、订单号、计划金额、状态、支付 ID、请求 ID、金额、币种、
  结果、确认时间、issue 代码、Location 布尔、起止毫秒；
- Go 测试解析 console 后与 summary 指标一起审计。

不输出响应正文、错误 message、API key 或 DSN。边界空转迭代在发 HTTP 前返回，
只增加 `background_boundary_skipped`，不写记录。

## 严格判定位置

Go 测试校验：计划/HTTP/DB 逐单集合相等、request_id 唯一、201 payment_id 唯一、
目标单重放不新增 PAYMENT/QUERY 记录、目标 observer 精确付款/查证计数、背景应用
6000 笔独立 HTTP/DB 对账、Mock 渠道事实逐字段匹配，以及第二轮目标重放/查单起止
确实落在观测到的背景请求窗口内（不仅看配置）。背景订单号/金额由
`BACKGROUND_PREFIX + seq` 与 `AMOUNTS[seq % len]` 独立推导，不采用 HTTP 记录反推
预期集合；HTTP 的 amount/currency/business_order_no 同时核对。失败即停止下一轮。

## 清理边界

Go 测试正常路径显式停止目标与背景两个应用，并通过 harness cleanup 再次兜底。
外层 `run_k6_recovery.py` 在 SIGTERM/SIGINT/超时路径按
`PAYMENT_HUB_RECOVERY_RUN_ID` 扫描并终止两个应用与 k6，再杀 go test 进程组并
reap；若仍有残留会记录在清理提示中，不宣称完整清理。若外层入口被 SIGKILL 或
宿主直接强制终止，不保证上述中断清理执行。
