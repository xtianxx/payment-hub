# reply_loss_recovery k6 场景

本目录的 `scenario.js` 只负责按固定协议发 HTTP 并记录白名单字段。渠道答复丢失
的真实应用、私有 UDS observer、Mock COMMIT 屏障、数据库和逐单审计由
`tests/k6_recovery_test.go` 与 `tests/benchmark/correctness/run_k6_recovery.py`
负责；客户端响应丢失的同进程真实组件、零字节断开代理和逐单审计由
`tests/k6_client_reply_loss_test.go` 与同一 Python 入口负责。

## 模式

| `MODE` | 行为 |
|---|---|
| `target` | 渠道答复丢失单迭代：目标单 POST（201 UNKNOWN）→ 同参 POST（200 UNKNOWN）→ 按业务单号 GET（200 SUCCEEDED） |
| `fault` | 只发目标单首次 POST；用于第二轮在背景开始前形成 UNKNOWN |
| `mixed` | 渠道答复丢失背景轮：背景发往独立背景应用 200 个不同新订单/秒 × 30s（6000 笔）；单 VU 在 10s 时对目标应用发同参 POST（200）和 GET（200） |
| `client_single` | 客户端响应丢失单笔轮：目标单 POST 由本地代理吞掉真实 201 SUCCEEDED，k6 观察连接重置 → 同参 POST（200 SUCCEEDED）→ GET（200 SUCCEEDED） |
| `client_mixed` | 客户端响应丢失背景轮：同一真实应用实例接收 200 个不同新订单/秒 × 30s（6000 笔）直连背景；单 VU 在 10s 时经代理发目标单 POST（首笔被吞）、同参 POST（200）和 GET（200） |

`target`/`fault`/`mixed` 是渠道答复丢失：首次 POST 会被 Go 测试在真实 Mock
COMMIT 后挂起，并由 `Release(ActionReplyHidden)` 释放，因此响应为 201 UNKNOWN +
`MOCK_RESULT_UNCONFIRMED`。`mixed` 不制造新故障，只验证目标单在背景并发
窗口内恢复；两轮使用不同目标单、不同接入方和独立 observer 代次。

`client_single`/`client_mixed` 是客户端 HTTP 响应丢失：服务端照常完成真实
Payment 与 Mock 提交，本地代理完整读到目标首单真实 201 SUCCEEDED 后，不向
k6 写任何响应字节并以连接重置断开。k6 记录必须是 `status=0`、无响应、真实
transport failure；随后的同单同参 POST 和 GET 走代理直通路径，返回 200
SUCCEEDED 和同一 `payment_id`。`client_single` 与 `client_mixed` 复用 Go 集成
测试宿主内的同一个真实 Router/Store/Submitter/Query/Mock 实例；背景直连该
实例，目标经代理进入。单笔轮结束后只清理该轮目标行并重置独立 Mock 调用计数，
同一实例继续承载背景轮，不是两个应用实例。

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
  结果、确认时间、issue 代码、Location 布尔、transport error code、起止毫秒；
- Go 测试解析 console 后与 summary 指标一起审计。

不输出响应正文、错误 message、API key 或 DSN。边界空转迭代在发 HTTP 前返回，
只增加 `background_boundary_skipped`，不写记录。客户端响应丢失轮的目标首次
POST 只记录 `status=0`、无响应和 transport error code，不把代理上游响应内容
当作 k6 已收到 HTTP 响应。

## 严格判定位置

Go 测试校验：计划/HTTP/DB 逐单集合相等、request_id 唯一、201 payment_id 唯一、
目标单重放不新增 PAYMENT/QUERY 记录、目标 observer 精确付款/查证计数、背景应用
6000 笔独立 HTTP/DB 对账、Mock 渠道事实逐字段匹配，以及第二轮目标重放/查单起止
确实落在观测到的背景请求窗口内（不仅看配置）。背景订单号/金额由
`BACKGROUND_PREFIX + seq` 与 `AMOUNTS[seq % len]` 独立推导，不采用 HTTP 记录反推
预期集合；HTTP 的 amount/currency/business_order_no 同时核对。失败即停止下一轮。

客户端响应丢失轮另外校验：目标首次 POST 必须是 k6 真实连接重置
（`error_code=1220`、无 HTTP 状态、非超时）；代理证据必须证明完整收到上游
201 SUCCEEDED、向客户端写出 0 字节、只吞一次；同单同参重试和查单 200 的
`payment_id` 与代理捕获、数据库订单一致；目标订单、唯一渠道交易和唯一
PAYMENT `ACCEPT_CONFIRMATION` 记录按首次动作关联；Mock `Pay` 通过真实
`mock.Channel` 的测试委托计数器按支付订单 ID 精确计数为 1，数据库渠道表行数
不作为调用次数证据。代理内部用同一高精度时钟检查
`first.response_at <= retry.started_at`（以及 retry 到 query 的对应关系），并用
代理交换的 POST/POST/GET 顺序证明因果；k6 侧只用其自身毫秒时间检查请求顺序，
不把高精度代理时间与浮点化毫秒值直接比较。代理证据的 method/path/content-type
只记录固定白名单或 `OTHER`，不记录任意请求路径、query string 或响应头原文。
背景轮还要求目标故障、重试、查单均落在实际 6000 笔背景请求窗口内，并由窗口
前、窗口后的真实背景记录包围；重叠条数只作为 `background_overlapping_records`
证据记录，不作为成败条件。

## 清理边界

渠道答复丢失轮中，Go 测试正常路径显式停止目标与背景两个应用，并通过 harness
cleanup 再次兜底。客户端响应丢失轮中，Go 测试在父测试结束时关闭同一进程内的
HTTP server、取消生命周期、关闭专用连接池并删除本轮客户端行；单笔轮结束后先
删除该轮目标行并重置独立 Mock 计数，再进入同一实例的背景轮。外层
`run_k6_recovery.py` 在 SIGTERM/SIGINT/超时路径按
`PAYMENT_HUB_RECOVERY_RUN_ID` 扫描并终止带该 run-id 的 k6，以及渠道答复丢失轮的
两个应用进程，再杀 go test 进程组并 reap；
若仍有残留会记录在清理提示中，不宣称完整清理。若外层入口被 SIGKILL 或宿主
直接强制终止，不保证上述中断清理执行。客户端响应丢失轮没有独立应用进程，
其 server/pool 随 Go 测试进程一起结束。
