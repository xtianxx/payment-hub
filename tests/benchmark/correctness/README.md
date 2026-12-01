# 创建支付正确性 k6 测试（distinct_orders / same_order_concurrency / same_order_amount_conflict）

本目录回答的问题是：**在固定到达率下，创建支付的计划、HTTP 201 响应和数据库事实是否逐单严格一致？** 它不是性能基准，不产出容量、P95/P99 或性能回归结论，也不启动 Stress、五轮基准、CPU 掩码或监控栈。

完整入口只有：

```text
tests/benchmark/run-k6.sh correctness --migrate-image IMAGE [OPTIONS]
tests/benchmark/correctness/
```

`run_payment_create.py`、`compose.benchmark.yaml` 和既有性能基准路径保持不变；本目录只复用它们的稳定环境设施：`deploy/compose.yaml`、`deploy/compose.test.yaml`、固定 PostgreSQL 镜像、迁移镜像、`migrations/` 和当前工作树的应用构建。`run-k6.sh` 首版只接 correctness，不提供 smoke/trial/stress 子命令。

## 1. 固定协议

### 1.1 `distinct_orders`

| 阶段 | 到达率 | 时长 | 计划订单数 |
|---|---:|---:|---:|
| `r50` | 50 RPS | 30s | 1500 |
| `r200` | 200 RPS | 30s | 6000 |

- 每个计划内支付迭代只调用一次 `POST /api/v1/payments`，不批量、不循环、不自动重试；调度边界空转迭代在发 HTTP 前返回（见 3.1）。
- 每个阶段使用不同的固定前缀；订单号为“前缀 + 8 位十进制序号”，例如 `c50<run_id>00000000`。因此全运行订单号不同。
- 金额从 `scenarios/distinct_orders/spec.py` 的已知 Mock 成功整数列表中按序号轮换；当前 Mock 永远成功，金额不参与结果选择。币种固定 `CNY`。
- 第一档 1500 笔全部通过严格审计后，才启动第二档；任何一档未通过就停止，不补跑、不重试。
- 不使用 k6 thresholds 代替业务判定。k6 正常退出只表示脚本执行结束；通过与否由场景审计按精确集合决定。

### 1.2 `same_order_concurrency`（同单同参）

| 阶段 | 内容 | 时长 | 计划量 |
|---|---|---|---:|
| `pair_warmup` | 5 对/秒的同单同参 `http.batch` | 4s | 20 对（40 POST） |
| `mixed` | 背景 200 个不同订单 POST/秒 + 探针 5 对/秒 | 30s | 6000 个背景订单 + 150 对（300 POST） |

- 背景和探针在 `mixed` 中两个 k6 场景同时启动；背景 200 RPS 不含探针，聚合约 210 个 POST/秒。它不是性能基准，不设延迟/吞吐阈值。全运行计划 6170 个订单、6340 个 POST；mixed 阶段 6300 个 POST/30s。
- 探针每对通过 `http.batch` 同时发送两个相同订单、相同金额和币种的 POST；只证明 k6 客户端并发发送，不声称服务端每对请求实际在支付入口重叠；入口屏障由独立测试另做。
- 入口屏障的确定性补充在 `tests/us2_concurrency_test.go` 的 `TestUS2Concurrency/retry_before_release`：首单在 `REGISTERED` 提交后持握，同单同参重试在放行前完整收到并核验为 `200 UNKNOWN`，随后首单 `201 SUCCEEDED`、`GET` 以同一支付 ID 返回 `SUCCEEDED` 且真实 Mock 恰一次；该子测试只补因果顺序，不替代 k6 的分布统计。该确定性复用路径要求响应不带 issue（不出现 `MOCK_RESULT_UNCONFIRMED`）。它有意不写入 `us2.json` 的固定场景报告，结果以顶层测试结果和 `scenarios/us2/retry_before_release` 下的独立产物为准；持握耗时在放行前记录，超过首单注册预算时以持握耗时断言失败（更长的卡顿会先触发屏障超时）。
- 每对必须恰有一个 201、一个 200；两个响应同 `payment_id`，各自 `request_id` 唯一。201 必须 `SUCCEEDED`；200 允许 `SUCCEEDED` 或 `UNKNOWN`（可带受控的 `MOCK_RESULT_UNCONFIRMED`）。UNKNOWN 不要求必现，审计记录分布。
- 每个订单最终 DB 只有一笔订单、一笔 Mock 交易和正确的创建确认记录；本轮成功事实下不允许额外渠道/处理记录。额外交易会被只读 SQL 全表检查捕获。
- 审计分别校验 warmup、background、probe 的起发/完成/请求计数和 dropped；混合阶段另用逐迭代时间戳证明 background 与 probe 实际时间窗重叠，并证明 warmup 早于 mixed。不使用合计掩盖任一角色缺失。

### 1.3 `same_order_amount_conflict`（同单不同金额）

| 阶段 | 内容 | 时长 | 计划量 |
|---|---|---|---:|
| `pair_warmup` | 5 对/秒的 100/200 CNY 同单冲突 `http.batch` | 4s | 20 对（40 POST） |
| `mixed` | 背景 200 个不同订单 POST/秒 + 探针 5 对/秒 | 30s | 6000 个背景订单 + 150 对（300 POST） |

- 与同参场景共享同一套阶段、角色计数、受控记录、时间窗和创建投影代码；只通过显式注册把每对两个槽位的金额固定为 `100`/`200`，并按 `seq` 奇偶交替槽位，不预设赢家。
- 每对同一订单号、同一币种（`CNY`）、两个不同金额，用 `http.batch` 同时发送；只证明 k6 客户端并发，不声称服务端支付入口实际重叠。
- 每对必须恰好一个 `201` 和一个 `409`。`201` 必须 `SUCCEEDED`、无 `issues`、`Location` 正确、金额等于该 201 槽位的计划金额；`409` 必须是 `request_id` 加 `error` 包装，`error.code` 恰好为 `PAYMENT_CONFLICT`，无 `payment`、无 `issues`、无 `Location`，不记录 `message` 原文。
- 每个响应 `request_id` 必须是独立 UUIDv4；201 的 `payment_id` 必须唯一。所有计划订单最终只有一条订单、一条 Mock 渠道交易和一条 `ACCEPT_CONFIRMATION` 处理记录；预期 409 不计异常，但任何额外渠道/处理记录都失败。
- 审计只从计划读取 201 对应槽位的金额，**绝不从响应反推赢家金额**。不要求两个金额都至少获胜一次；报告中的 `http_409`、`winner_amounts` 和 `winner_slots` 只展示实际分布。至少用确定性夹具证明 slot 0 和 slot 1 任一都可胜出，避免审计硬编码赢家。
- 该场景同样不是性能基准，不设延迟/吞吐阈值；第一阶段失败时不会启动 `mixed`。

## 2. 目录结构与扩展方式

```text
tests/benchmark/correctness/
├── README.md
├── run_correctness.py                 # 编排：环境、阶段迭代、审计、清理
├── test_run_correctness.py            # 编排器/入口/信号聚焦测试
└── scenarios/
    ├── distinct_orders/
    │   ├── spec.py                    # 场景常量、计划生成、k6 参数
    │   ├── scenario.js                # k6 逐迭代请求与受控记录
    │   ├── audit.sql                  # 三张业务表的全量只读快照
    │   ├── audit.py                   # 计划/HTTP/DB 严格比较
    │   ├── fixtures.py                # 确定性测试夹具
    │   ├── test_audit.py              # 纯函数反例
    │   └── test_audit_db.py           # 一次性真实 PostgreSQL 反例
    └── same_order_concurrency/
        ├── spec.py                    # 并发场景计划与 k6 参数
        ├── spec_conflict.py           # 同单冲突薄注册：只固定场景 ID/模式/金额
        ├── scenario.js                # batch/背景混合、受控记录（两个同单场景共用）
        ├── audit.py                   # 组层 + 创建投影复用严格审计（两个同单场景共用）
        ├── fixtures.py                # 确定性夹具（同参/冲突两种模式）
        ├── test_audit.py              # 同参：201/200、缺失、额外交易、UNKNOWN、时间窗反例
        └── test_audit_amount_conflict.py  # 冲突：201/409、槽位金额、双 201、混合包装反例
```

**不做目录扫描或动态加载**。三个场景都在 `run_correctness.py` 顶部显式导入并在 `SCENARIOS` 注册；新增场景必须显式添加导入和注册项，并提供该场景的 `spec.py`（计划生成与 k6 参数）和 `audit.py`。公共编排只按计划的阶段列表迭代，失败即停止，不硬编码币种、金额、前缀或阶段数量。两个同单场景复用 `distinct_orders/audit.sql` 和其严格 DB/渠道/处理记录审计，只新增组层和创建证据投影；冲突场景的 `spec_conflict.py` 只做薄注册，不复制 `scenario.js`/`audit.py`/`fixtures.py`。

维护 seam：

- 场景协议、金额、阶段、VU、计划生成、k6 环境变量 → `scenarios/<id>/spec.py`；
- 逐单判定与会话/数据库/处理记录审计 → `scenarios/<id>/audit.py`；
- 环境隔离、迁移、启动、阶段循环、清理 → `run_correctness.py`；
- 入口子命令与参数 → `tests/benchmark/run-k6.sh`。

## 3. 严格判定规则

### 3.1 计划、起发、完成与调度缺失

- **计划**：`rate × duration_s`，首档 1500、第二档 6000。
- **起发**：k6 自定义计数器 `payment_iteration_started` 的计数。
- **完成**：k6 自定义计数器 `payment_iteration_completed` 的计数。
- **HTTP 请求**：k6 `http_reqs` 计数；distinct_orders 一迭代一笔时等于计划数，两个同单场景按每对 2 个 POST 加背景 1 个 POST 分别核对。
- **调度缺失**：`dropped_iterations` 大于 0，或起发数小于计划数。
- `dropped_iterations` 在 k6 v2.4.0 零丢弃时可能缺省；只有起发、完成、逐单记录数和调度边界都精确可解释时才允许推断为零。否则按缺失指标失败。

k6 的 `constant-arrival-rate` 在 `duration` 边界或调度追赶时可能多发一个迭代。该迭代会被显式计入 `payment_boundary_skipped`，并在发起任何 HTTP 之前直接返回；它不产生支付记录、不会进入计划/HTTP/数据库订单集合。边界空转最多 1 个，超过 1 个即失败；这不是比例容差，也不改变 1500/6000 的支付计划。

**不接受名义上的 0.5% 容差。** 计划数、起发数、完成数、HTTP 请求数、HTTP 201 集合、数据库订单集合必须逐项精确相等。

### 3.2 HTTP 逐单检查

`distinct_orders` 和 `same_order_concurrency` 中每个计划订单必须恰好有一条 201 响应记录；`same_order_amount_conflict` 每对另有一条 409，见下文。201 记录必须满足：

- `business_order_no` 与计划完全一致；
- `payment.amount` 等于该序号的计划金额，`payment.currency = CNY`；
- `payment.result = SUCCEEDED`，`confirmed_at` 非空；
- `payment_id`、`request_id` 均为 UUIDv4；`payment_id` 在所有响应中唯一；
- 无 `issues`、无业务错误、无传输错误；
- 响应 JSON 可解析，且每迭代只有一行受控记录。

状态为 0、超时、传输失败、非 201、解析失败都算 HTTP 缺失，不能因为数据库里已有记录而判通过。

`same_order_amount_conflict` 的逐对检查在上述基础上改为：

- 恰好一个 201、一个 409；201 的金额必须等于该 201 槽位的计划金额（100 或 200），不能从响应推断；
- 201 必须无 `issues`、无 `error`，`Location` 指向 201 的 `payment_id`；
- 409 只允许 `request_id` 与 `error`；`error.code` 必须精确为 `PAYMENT_CONFLICT`，不得带 `payment`、`issues`、`Location`，`message` 不进入受控记录；
- 两个响应的 `request_id` 必须各自唯一且为 UUIDv4；409 的 `payment_id` 必须为空；
- 审计另报 `http_409`、`winner_amounts`、`winner_slots`，不要求两个金额都获胜。

### 3.3 数据库逐单检查

`audit.sql` 在 `BEGIN TRANSACTION READ ONLY` 中全量读取 `payment_orders`、`mock_transactions`、`result_handling_records`，不是只从正常订单向外 JOIN。因此以下情况都会失败：

- 同总量漏一单并多一单；
- 计划外订单、其他客户端订单或孤儿订单；
- 额外渠道交易、未按 `platform_reference_id` 反向关联的渠道交易；
- 额外结果处理记录、同一订单多条处理记录；
- 金额互换或币种/状态不一致；
- 响应中的 `payment_id` 与数据库逐单不一致。

对 `same_order_amount_conflict`，每笔计划的预期金额取 201 响应所在槽位的计划金额；如果数据库/渠道/处理记录被输家金额覆盖，`db_amount_mismatch`、`channel_amount_mismatch` 或 `handling_evidence_amount` 会失败。

每笔计划订单还必须满足：

- `payment_orders.result = SUCCEEDED`、`confirmed_at` 非空、金额和币种符合计划；
- `mock_transaction_id` 非空，且存在一行 `mock_transactions`：其 `id` 等于该字段，`platform_reference_id` 等于支付订单 `id`，金额、币种、结果与订单一致；
- 每单恰好一条结果处理记录：`source = PAYMENT`、`result_before = UNKNOWN`、`result_after = SUCCEEDED`、`decision = ACCEPT_CONFIRMATION`，`request_id` 与 HTTP 响应一致，evidence 字段与订单/渠道事实一致且无差异；
- 鲜库全表计数等于计划数；任何计划外行都使全表集合不相等。

数据库快照同时校验 `current_database()` 与 `current_user()` 必须等于本次运行创建的库和用户；审计不会把“连接到了其他库”当成通过。

### 3.4 非干净运行分类

未通过时 `audit.json` 的 `findings` 会给出固定 code 和计数/样本，至少覆盖：

- 调度：`schedule_missing`、`schedule_dropped`、`dropped_metric_absent_not_accepted`、`dropped_metric_malformed`；
- HTTP：`http_missing`、`http_extra`、`http_response_missing`、`http_status`、`http_amount_mismatch`、`http_payment_id_invalid`、`http_payment_id_duplicate`、`http_issues`；
- 数据库集合：`db_missing`、`db_extra`、`db_count_mismatch`、`db_identity_mismatch`；
- 逐单事实：`db_amount_mismatch`、`db_result_mismatch`、`db_payment_id_mismatch`、`channel_missing`、`channel_orphan`、`channel_reference_mismatch`、`handling_missing`、`handling_extra`、`handling_request_mismatch`、`handling_evidence_amount` 等；
- 同单并发组层：`pair_status_set`、`background_status_set`、`group_record_set_mismatch`、`pair_payment_id_mismatch`、`request_id_duplicate`、`payment_id_duplicate`、`time_window_no_overlap`、`stage_order_violation`、`strict_creation_audit_failed`。`strict_creation_audit_failed` 表示创建投影复用的严格 DB/渠道/处理记录审计未通过，具体详细 code 同时列出。
- 同单不同金额冲突：`conflict_error_code`、`conflict_error_missing`、`conflict_payment_present`、`conflict_issues_present`、`conflict_location_present`、`creation_has_error`、`planned_amount_invalid`；这些 code 用于区分错码、双 201、409 混合包装和按槽位计划金额审计失败。

无响应时仍会读取数据库快照并生成上述分类，但绝不会因此判通过。

## 4. 隔离与资源所有权

### 4.1 部署隔离

- 每次运行生成唯一的 Compose 项目：`payment-hub-correctness-<12位 run_id>`。
- PostgreSQL 使用 `deploy/compose.yaml` + `deploy/compose.test.yaml`，仅发布回环端口；`PAYMENT_HUB_TEST_PG_PORT=0` 让 Docker 选择空闲端口，再读取实际端口。不占用固定 55432，也不使用基准 CPU 掩码。
- 数据库名、数据库用户、密码、API key、client_id 每次随机生成。数据库、命名卷、网络均归本次 Compose 项目所有。
- 应用从当前工作树用 `go build` 构建为静态二进制，在宿主机 `127.0.0.1:<动态端口>` 运行；只有 PostgreSQL 在容器中。这样避免要求预先构建应用镜像，同时数据库仍是独立实库。应用不开启 metrics/test-mode。
- 迁移使用本地迁移镜像，启动前核对镜像内 SQL 文件名和 SHA-256 与当前 `migrations/` 一致，并要求 Goose `v3.29.0`；运行前确认数据库三张业务表计数为 0。
- 没有 `--database-url`、`--dsn` 或任何“连接现有库”的参数。凭据只在运行时通过进程环境注入，不写入 `.env`、命令行参数或证据文件。
- 启动前检查同项目容器/卷/网络是否已存在；存在则换新的 run_id，不会清理或复用他人的资源。

### 4.2 清理

正常结束、失败和中断都会执行：

1. 向应用和 k6 进程组发送 `SIGTERM`，超时后 `SIGKILL`；
2. 删除本次命名的迁移容器；
3. 执行 `docker compose ... down -v --remove-orphans`；必要时只按本次唯一项目名/卷名/网络名做定点清理；
4. 校验同项目标签的容器、卷、网络均不存在。

清理失败时退出码为 5（若正确性本身已失败则保留原失败码并在摘要中记录清理问题）。如果进程被强制杀死，`run-summary.json` 中有本次 `compose_project`、卷名和网络名；请只清理这些具名资源，不要使用 `docker system prune` 等范围过大的命令。

## 5. 前置条件

- Linux/WSL2 本地环境，Docker 与 Compose 可用；入口固定使用 `unix:///var/run/docker.sock`。
- `psql`、与 `go.mod` 一致的 Go、`k6 v2.4.0`、Python 3.9+。
- 本地固定 PostgreSQL 镜像：
  `docker.io/library/postgres:16.15-bookworm@sha256:5983db9a9c6ad225a48a46cfe2e03e6680b1826662befd0465eb05b34cb1c64e`
- 与当前 `migrations/` 匹配的本地迁移镜像，例如 `payment-hub-migrate:load-local`。
- 首次运行前准备 Go 模块缓存；入口以 `GOPROXY=off`、`GOSUMDB=off` 构建，不会联网下载模块。若基础 `go` 版本较旧但本地模块缓存中已有 `go.mod` 选中的工具链，入口会用该本地工具链二进制并以 `GOTOOLCHAIN=local` 构建。

准备迁移镜像（可能访问网络，不是入口的一部分）：

```bash
docker build --platform linux/amd64 -f deploy/Dockerfile.migrate -t payment-hub-migrate:load-local .
```

入口不会自动拉取镜像；镜像缺失时前置检查失败。

## 6. 运行

```bash
# 先确认本地迁移镜像存在
docker image inspect payment-hub-migrate:load-local >/dev/null

# 默认证据目录 /tmp/opencode/payment-hub-correctness
tests/benchmark/run-k6.sh correctness --migrate-image payment-hub-migrate:load-local
tests/benchmark/run-k6.sh correctness --scenario same_order_concurrency \
  --migrate-image payment-hub-migrate:load-local
tests/benchmark/run-k6.sh correctness --scenario same_order_amount_conflict \
  --migrate-image payment-hub-migrate:load-local
```

以上三个场景使用 `correctness`；渠道答复丢失使用第 10 节的 `recovery`；
客户端 HTTP 响应丢失使用第 12 节的 `client-loss`。未知子命令立即退出 2。
完整参数以 `tests/benchmark/run-k6.sh --help` 为准，README 不重复维护第二份参数表。

运行顺序固定：环境准备 → 迁移 → 应用就绪 → 按场景计划依次执行阶段 → 每阶段只读审计 → 最终只读审计 → 清理。第一阶段失败时后续阶段不会启动。

### 退出码

| 退出码 | 含义 |
|---:|---|
| 0 | 场景所有阶段完成且严格审计通过，清理成功 |
| 2 | 前置条件/用法/工具/镜像/隔离环境准备失败 |
| 3 | 测试已执行但正确性未通过（含调度、HTTP、数据库、渠道、处理记录异常） |
| 4 | 编排器内部错误或证据脱敏失败 |
| 5 | 正确性通过但清理失败 |
| 130 | 收到 SIGINT |
| 143 | 收到 SIGTERM；仍执行完整清理 |

终端最后会输出中文摘要和证据目录；未通过时只打印固定 finding code、计数和有限样本，不打印响应正文、Authorization、API key 或 DSN。

## 7. 证据内容与安全

默认证据根目录在仓库外。一次运行通常包含：

```text
<run_dir>/plan.json
<run_dir>/stages/r50/{summary.json,console.log,records.json,db.json}
<run_dir>/stages/r200/{summary.json,console.log,records.json,db.json}
<run_dir>/stages/pair_warmup/...
<run_dir>/stages/mixed/...
<run_dir>/audit-r50.json
<run_dir>/audit.json
<run_dir>/run-summary.json
<run_dir>/logs/{go-build,compose-up,migration,compose-down,...}.log
<run_dir>/app/app.log
```

- `plan.json` 是完整计划；不同场景的计划订单数不同，审计按场景计划逐单比较。
- k6 `summary.json` 只保留调度/计数指标，不复制计划元数据；`console.log` 是逐迭代受控记录，`records.json` 是解析后的记录，不含响应正文或任意业务错误文本。
- `db.json` 是三张业务表全量只读快照。
- `audit.json` 是最终严格审计报告；`run-summary.json` 记录源码 SHA/分支/脏状态、镜像、阶段计数、findings、时间窗和清理状态。
- 证据可能包含业务订单号、支付 ID、请求 ID；这些不是凭据。运行器会对已知的密码、API key、DSN 值做脱敏，并在结束时复查。不要把证据目录提交到仓库或公开。

## 8. 聚焦测试

以下测试不运行真实两档。编排/信号/审计反例不需要应用；k6 受控记录测试只对本地 stub 发少量请求；真实数据库反例只启动一次性 PostgreSQL 容器。

```bash
# 编排器：计划、端口、控制台记录解析、环境清理
python3 -B -m unittest discover \
  -s tests/benchmark/correctness -p 'test_*.py' -v

# 场景审计：distinct_orders 纯函数反例
python3 -B -m unittest discover \
  -s tests/benchmark/correctness/scenarios/distinct_orders -p 'test_audit.py' -v

# 场景审计：distinct_orders 一次性真实 PostgreSQL 反例
python3 -B -m unittest discover \
  -s tests/benchmark/correctness/scenarios/distinct_orders -p 'test_audit_db.py' -v

# 场景审计：same_order_concurrency 纯函数反例
python3 -B -m unittest discover \
  -s tests/benchmark/correctness/scenarios/same_order_concurrency -p 'test_audit.py' -v

# 场景审计：same_order_amount_conflict 纯函数反例
python3 -B -m unittest discover \
  -s tests/benchmark/correctness/scenarios/same_order_concurrency -p 'test_audit_amount_conflict.py' -v
```

真实数据库反例至少覆盖：

- 干净数据通过；
- 同总量漏一单并多一单失败；
- 金额互换失败；
- 额外渠道记录失败；
- 缺少 HTTP 响应但数据库仍有记录失败，且仍产出数据库计数；
- 额外结果处理记录失败。

真实场景运行是负责人最终验收步骤，不在本目录的自动聚焦测试中重复执行。

## 9. 限制与未覆盖

- 本测试只证明当前本地隔离环境中的创建支付正确性，不证明吞吐、容量、延迟或生产可靠性。
- 不做 CPU 绑核、五轮重复、Stress 换挡、监控栈或固定 55432 端口；这些仍由性能基准路径负责。
- 应用在宿主机运行、PostgreSQL 在容器中；这不是生产部署拓扑。数据库是独立的、一次性的真实 PostgreSQL 实例。
- 单次运行不能替代统计重复；宿主调度导致的 k6 丢发会按 `schedule_missing` 明确失败，而不是用到达率名义值掩盖。
- 同单场景只证明 `http.batch` 客户端并发和 201/200 幂等结果；同单冲突场景只证明 201/409 的金额冲突语义、单订单/单渠道/单处理记录和 201 槽位计划金额审计；两者都不证明服务端支付入口的重叠。同参场景不要求 200 UNKNOWN 必现，冲突场景不要求两个金额都获胜。
- SIGTERM 由入口转换为中断退出，`main` 的 `finally` 仍停止 app/k6、删除迁移容器并执行 `compose down -v`；SIGINT 保持 130。
- 证据中的样本只保留有限条；完整逐单差异需要结合 `records.json`、`db.json` 和 `audit.json` 的计数判断。

## 10. k6 回复丢失恢复（Go 集成测试宿主驱动）

`recovery` 子命令验证 Mock 提交答复丢失后的恢复语义，不判定性能。它复用本目录
的隔离建库/迁移/清理生命周期；真实应用由 `tests/k6_recovery_test.go` 启动和控制，
k6 只作为受控 HTTP 客户端。第二轮使用**两个真实应用实例共享同一隔离 PostgreSQL**：
目标应用 test mode on + 私有 UDS observer；背景应用 test mode off、独立回环地址、
独立接入方和生成凭据。两者不是同一实例，也不声称同实例并发或跨实例事务隔离。

```bash
tests/benchmark/run-k6.sh recovery \
  --migrate-image payment-hub-migrate:load-local \
  --cache-dir /tmp/opencode/payment-hub-k6-recovery-cache \
  --rounds 2
```

- 第一轮：单目标单在真实 Mock COMMIT 后隐藏答复 → 201 UNKNOWN +
  `MOCK_RESULT_UNCONFIRMED`；同参 POST 原单 200 UNKNOWN；GET 原单号 200
  SUCCEEDED；付款调用 1、查证 1、渠道交易 1，DB 恰为首次 `PAYMENT KEEP_UNKNOWN`
  与查单 `QUERY ACCEPT_CONFIRMATION` 两条记录，重放不写记录。
- 第二轮：另一目标单先在目标应用形成 UNKNOWN，再让背景应用以 200 个不同新订单/秒
  × 30s（精确 6000 笔）运行；目标应用只在该实际背景窗口内收到同参重放和查单。
  目标 observer 严格封口 payment=1/query=1；背景 6000 笔由独立 HTTP/DB 对账，
  订单号与金额按 `背景前缀 + seq`、`AMOUNTS[seq % len]` 独立推导，并核对 HTTP
  amount/currency/business_order_no；首轮失败不启动第二轮。
- `--rounds 1` 只跑第一轮，供聚焦小样；完整两轮由负责人最终执行。
- 正常路径停止两个应用；SIGTERM/SIGINT/超时路径由外层入口按恢复 run ID 清理两个
  应用与 k6，再回收 go test 进程组；仍有残留时记录清理提示，不宣称完整清理。
  SIGKILL 或宿主强制终止不保证该中断清理。
- 该路径使用 `k6correctness` 构建标签，不进入既有 `go test -tags=integration`
  与 `check.sh db` 的默认范围；入口失败关闭，缺少迁移镜像、k6 v2.4.0 或隔离
  数据库时不会降级连接现有业务库。

## 11. 本批验收记录

2026-11-29 在本地 k6 v2.4.0、真实应用进程和隔离 PostgreSQL 上执行前四次入口，
均退出 0；2026-12-01 以 Go 1.27.4 在提交 `8ee4556` 的干净工作区补充执行
`client-loss --rounds 2`（应用组件在 Go 测试进程内组装，不使用部署二进制），
同样退出 0。审计和资源清理全部通过。
运行 ID 用于关联仓库外的原始证据；证据不入库，重新运行会生成新的 ID。

| 场景 | 运行 ID | 已验证 |
|---|---|---|
| `correctness --scenario distinct_orders` | `005d2c180fc1` | 50/200 RPS 各 30 秒，分别 1,500/6,000 笔 `201`；计划、HTTP、订单、渠道交易和结果记录逐单一致。 |
| `correctness --scenario same_order_concurrency` | `6669ed339e49` | 20 组小批量、150 组叠加 200 RPS × 30 秒背景；每组一个 `201`、一个 `200`，同一支付 ID，只产生一笔渠道交易；6,000 笔背景订单对账通过。 |
| `correctness --scenario same_order_amount_conflict` | `1740884a51de` | 同样的两阶段调度；170 组均为一个 `201`、一个 `409 PAYMENT_CONFLICT`。两种测试金额分别胜出 96/74 次，持久化金额逐笔等于胜出请求的原始金额；6,000 笔背景订单对账通过。 |
| `recovery --rounds 2` | `feddb4744dc0723b6b9f7ac2f8a485de` | 单笔与带背景两轮均通过。观察器确认每轮目标单各一次付款、一次查证；背景 6,000 笔逐单一致，目标单重试和查单实际发生在背景窗口内。 |
| `client-loss --rounds 2` | `42d6f0c379ffd40efd554098406ed7dd` | 单笔轮与背景轮均通过：目标首单 k6 观察到 `status=0`、`transport_error_code=1220`，代理完整读到上游 `201` 后零字节断连且只吞一次；同单同参重试与查单 `200` 且支付 ID 不变；背景 6,000 笔逐单一致，目标故障、重试、查单落在实际背景窗口内（窗口前/后包围成立，背景边界跳过 1 次，重叠 10 条仅作证据）；6,001 个订单的 Mock `Pay` 各 1 次；清理 0/0/0。 |

同单同参与冲突的背景请求、探针均发往**同一应用实例**；但没有用屏障证明首单
放行之前重试已返回。`recovery` 的故障在背景开始前注入，背景与恢复请求由**不同应用
实例**处理、共享隔离 PostgreSQL；它没有验证高并发中注入故障、同实例恢复，或
客户端没收到 HTTP 响应后的恢复。该 k6 批次未执行跨接入方 HTTP 查单隔离；该隔离
现由 `tests/us3_cross_client_query_test.go` 的 integration 子测试
（`TestUS3Query/cross_client_sequential_query`）覆盖，不属于 k6/基准证据。真实负载
下的中断清理演练、350/400 RPS 或正式五轮基准仍未执行。

## 12. 客户端 HTTP 响应丢失（`client-loss`）

`client-loss` 验证的是“服务端已经提交成功、客户端却没有收到任何 HTTP 响应”的
恢复语义，与第 10 节“Mock 提交答复丢失、服务端认为 UNKNOWN”不同。它同样复用
本目录的一次性 PostgreSQL/迁移/清理生命周期，k6 只作为受控客户端；真实应用组件
由 `tests/k6_client_reply_loss_test.go` 在 Go 测试进程内组装：

- `httpapi.NewRouterWithPayments` + `postgres.NewStore` + `payment.Submitter` +
  `payment.QueryService` + `mock.Channel`，参照 `internal/app/business.go` 的真实
  组件关系，不使用部署二进制，也不声称 runtime wiring 验收；
- 一个测试专用的 `mock.Channel` 委托计数器按 `PlatformReferenceID`（支付订单 ID）
  记录每次 `Pay` 调用。数据库渠道交易行数不作为调用次数证据；
- 本地代理只接受固定 `127.0.0.1` 上游、不跟随重定向、不记录 Authorization。
  对目标首单，代理先完整读取上游真实 201 SUCCEEDED，保留脱敏字段和摘要，然后
  不向 k6 写任何响应字节并以连接重置关闭。非 201 响应和目标之外的订单不吞；
  只有第一笔目标 201 被吞，同单同参重试和查单直通。代理证据的 method/path/
  content-type 只记录固定白名单或 `OTHER`，不记录任意请求路径或响应头原文；
  查询参数仍不进入证据。代理内部用同一高精度时钟证明
  `first.response_at <= retry.started_at`，k6 侧只用自身毫秒时间检查请求顺序，
  不混用两种精度；
- 第一轮单笔：k6 必须观察到 `status=0` 的真实连接重置（不是 HTTP 响应、不是
  超时），随后同单同参 POST 返回 200 SUCCEEDED 同一支付 ID，GET 返回 200
  SUCCEEDED；数据库严格校验目标订单、唯一渠道交易、唯一 `PAYMENT
  ACCEPT_CONFIRMATION` 记录及其首次 request_id/证据；
- 第二轮：单笔轮与背景轮复用同一个真实应用 HTTP/支付组件实例；背景轮在同一
  实例内同时接收 200 个不同新订单/秒 × 30s（精确 6000 笔）与目标探针；目标
  故障、重试、查单的 k6 起止时间必须落在实际背景请求窗口内，并由窗口前、
  窗口后的真实背景记录包围；重叠条数只写入证据
  （`background_overlapping_records`），不作为成败条件。背景逐单 HTTP/DB/渠道/处理记录仍复用第 10
  节的严格集合审计；所有 6000+1 个订单的 Mock `Pay` 调用各自精确为 1，目标为 1；
- `--rounds 1` 只跑单笔轮；第一轮失败不启动第二轮。完整 k6+PostgreSQL 运行为
  负责人验收步骤，不进入默认 `go test -tags=integration` 或正式基准；本批已在
  2026-12-01 执行一次 `--rounds 2`，见第 11 节。
- 入口除退出码外还要求 `go-test.log` 出现每个预期顶层测试的 `--- PASS: <测试名>`；
  `go test -run` 无匹配时仍以 0 退出，不能据此记通过。

```bash
tests/benchmark/run-k6.sh client-loss \
  --migrate-image payment-hub-migrate:load-local \
  --cache-dir /tmp/opencode/payment-hub-k6-recovery-cache \
  --rounds 2
```

公开 shell 子命令 `recovery` 固定 `reply_loss`、`client-loss` 固定
`client_reply_loss`，两者都会拒绝手工 `--scenario`（包括 argparse 前缀缩写和
`--scenario=...`），且这两个子命令的 `--help` 不再展示 `--scenario`；顶层
`run-k6.sh --help` 与 `correctness` 帮助仍保留 correctness 的 `--scenario`。
Python 直调 `run_k6_recovery.py` 仍保留 `--scenario`，默认 `reply_loss`，
主要用于显式内部调用。

入口仍固定为 `tests/benchmark/run-k6.sh`；`recovery` 子命令和默认参数行为保持
不变。代理/验收护栏（非 201 不吞、只吞一次、重试放行、零字节断连、不跟随
重定向、拒绝非环回上游）可通过以下聚焦测试单独运行，不需要 Docker、PostgreSQL
或 k6：

```bash
go test -mod=readonly -run '^TestClientReplyLossProxy' -count=1 -v ./tests
```
