# 创建支付正确性 k6 测试（首版 distinct_orders）

本目录回答的问题是：**在固定到达率下，创建支付的计划、HTTP 201 响应和数据库事实是否逐单严格一致？** 它不是性能基准，不产出容量、P95/P99 或性能回归结论，也不启动 Stress、五轮基准、CPU 掩码或监控栈。

完整入口只有：

```text
tests/benchmark/run-k6.sh correctness --migrate-image IMAGE [OPTIONS]
tests/benchmark/correctness/
```

`run_payment_create.py`、`compose.benchmark.yaml` 和既有性能基准路径保持不变；本目录只复用它们的稳定环境设施：`deploy/compose.yaml`、`deploy/compose.test.yaml`、固定 PostgreSQL 镜像、迁移镜像、`migrations/` 和当前工作树的应用构建。`run-k6.sh` 首版只接 correctness，不提供 smoke/trial/stress 子命令。

## 1. 固定协议

首版场景为 `scenario=distinct_orders`：

| 阶段 | 到达率 | 时长 | 计划订单数 |
|---|---:|---:|---:|
| `r50` | 50 RPS | 30s | 1500 |
| `r200` | 200 RPS | 30s | 6000 |

- 每个计划内支付迭代只调用一次 `POST /api/v1/payments`，不批量、不循环、不自动重试；调度边界空转迭代在发 HTTP 前返回（见 3.1）。
- 每个阶段使用不同的固定前缀；订单号为“前缀 + 8 位十进制序号”，例如 `c50<run_id>00000000`。因此全运行订单号不同。
- 金额从 `scenarios/distinct_orders/spec.py` 的已知 Mock 成功整数列表中按序号轮换；当前 Mock 永远成功，金额不参与结果选择。币种固定 `CNY`。
- 第一档 1500 笔全部通过严格审计后，才启动第二档；任何一档未通过就停止，不补跑、不重试。
- 不使用 k6 thresholds 代替业务判定。k6 正常退出只表示脚本执行结束；通过与否由场景审计按精确集合决定。

## 2. 目录结构与扩展方式

```text
tests/benchmark/correctness/
├── README.md
├── run_correctness.py                 # 编排：环境、阶段迭代、审计、清理
├── test_run_correctness.py            # 编排器/入口/信号聚焦测试
└── scenarios/
    └── distinct_orders/
        ├── spec.py                    # 场景常量、计划生成、k6 参数
        ├── scenario.js                # k6 逐迭代请求与受控记录
        ├── audit.sql                  # 三张业务表的全量只读快照
        ├── audit.py                   # 计划/HTTP/DB 严格比较
        ├── fixtures.py                # 确定性测试夹具
        ├── test_audit.py              # 纯函数反例
        └── test_audit_db.py           # 一次性真实 PostgreSQL 反例
```

首版**不做目录扫描或动态加载**。场景在 `run_correctness.py` 顶部显式导入并在 `SCENARIOS` 注册；新增场景必须显式添加导入和注册项，并提供该场景的 `spec.py`（计划生成与 k6 参数）和 `audit.py`。公共编排只按计划的阶段列表迭代，失败即停止，不硬编码币种、金额、前缀或阶段数量。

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
- **HTTP 请求**：k6 `http_reqs` 计数；一迭代一笔时它必须等于计划数。
- **调度缺失**：`dropped_iterations` 大于 0，或起发数小于计划数。
- `dropped_iterations` 在 k6 v2.4.0 零丢弃时可能缺省；只有起发、完成、逐单记录数和调度边界都精确可解释时才允许推断为零。否则按缺失指标失败。

k6 的 `constant-arrival-rate` 在 `duration` 边界或调度追赶时可能多发一个迭代。该迭代会被显式计入 `payment_boundary_skipped`，并在发起任何 HTTP 之前直接返回；它不产生支付记录、不会进入计划/HTTP/数据库订单集合。边界空转最多 1 个，超过 1 个即失败；这不是比例容差，也不改变 1500/6000 的支付计划。

**不接受名义上的 0.5% 容差。** 计划数、起发数、完成数、HTTP 请求数、HTTP 201 集合、数据库订单集合必须逐项精确相等。

### 3.2 HTTP 逐单检查

每个计划订单必须恰好有一条 201 响应记录，并满足：

- `business_order_no` 与计划完全一致；
- `payment.amount` 等于该序号的计划金额，`payment.currency = CNY`；
- `payment.result = SUCCEEDED`，`confirmed_at` 非空；
- `payment_id`、`request_id` 均为 UUIDv4；`payment_id` 在所有响应中唯一；
- 无 `issues`、无业务错误、无传输错误；
- 响应 JSON 可解析，且每迭代只有一行受控记录。

状态为 0、超时、传输失败、非 201、解析失败都算 HTTP 缺失，不能因为数据库里已有记录而判通过。

### 3.3 数据库逐单检查

`audit.sql` 在 `BEGIN TRANSACTION READ ONLY` 中全量读取 `payment_orders`、`mock_transactions`、`result_handling_records`，不是只从正常订单向外 JOIN。因此以下情况都会失败：

- 同总量漏一单并多一单；
- 计划外订单、其他客户端订单或孤儿订单；
- 额外渠道交易、未按 `platform_reference_id` 反向关联的渠道交易；
- 额外结果处理记录、同一订单多条处理记录；
- 金额互换或币种/状态不一致；
- 响应中的 `payment_id` 与数据库逐单不一致。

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
- 逐单事实：`db_amount_mismatch`、`db_result_mismatch`、`db_payment_id_mismatch`、`channel_missing`、`channel_orphan`、`channel_reference_mismatch`、`handling_missing`、`handling_extra`、`handling_request_mismatch`、`handling_evidence_amount` 等。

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
```

`correctness` 是唯一子命令；未知子命令立即退出 2。完整参数以
`tests/benchmark/run-k6.sh --help` 为准，README 不重复维护第二份参数表。

运行顺序固定：环境准备 → 迁移 → 应用就绪 → `r50` 50 RPS×30s → 只读审计 → 通过后 `r200` 200 RPS×30s → 最终只读审计 → 清理。第一档失败时第二档不会启动。

### 退出码

| 退出码 | 含义 |
|---:|---|
| 0 | 两档均完成且严格审计通过，清理成功 |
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
<run_dir>/audit-r50.json
<run_dir>/audit.json
<run_dir>/run-summary.json
<run_dir>/logs/{go-build,compose-up,migration,compose-down,...}.log
<run_dir>/app/app.log
```

- `plan.json` 是完整计划（7500 条订单），用于逐单集合比较。
- k6 `summary.json` 只保留调度/计数指标，不复制计划元数据；`console.log` 是逐迭代受控记录，`records.json` 是解析后的记录，不含响应正文或任意业务错误文本。
- `db.json` 是三张业务表全量只读快照。
- `audit.json` 是最终严格审计报告；`run-summary.json` 记录源码 SHA/分支/脏状态、镜像、阶段计数、findings、清理状态。
- 证据可能包含业务订单号、支付 ID、请求 ID；这些不是凭据。运行器会对已知的密码、API key、DSN 值做脱敏，并在结束时复查。不要把证据目录提交到仓库或公开。

## 8. 聚焦测试

以下测试不运行真实两档。编排/信号/审计反例不需要应用；k6 受控记录测试只对本地 stub 发 1 次请求；真实数据库反例只启动一次性 PostgreSQL 容器。

```bash
# 编排器：计划、端口、控制台记录解析、环境清理
python3 -B -m unittest discover \
  -s tests/benchmark/correctness -p 'test_*.py' -v

# 场景审计：纯函数反例
python3 -B -m unittest discover \
  -s tests/benchmark/correctness/scenarios/distinct_orders -p 'test_audit.py' -v

# 场景审计：一次性真实 PostgreSQL 反例（需要本地 Docker、psql 和固定 PG 镜像）
python3 -B -m unittest discover \
  -s tests/benchmark/correctness/scenarios/distinct_orders -p 'test_audit_db.py' -v
```

真实数据库反例至少覆盖：

- 干净数据通过；
- 同总量漏一单并多一单失败；
- 金额互换失败；
- 额外渠道记录失败；
- 缺少 HTTP 响应但数据库仍有记录失败，且仍产出数据库计数；
- 额外结果处理记录失败。

真实两档是负责人最终验收步骤，不在本目录的自动聚焦测试中重复执行。

## 9. 限制与未覆盖

- 本测试只证明当前本地隔离环境中的创建支付正确性，不证明吞吐、容量、延迟或生产可靠性。
- 不做 CPU 绑核、五轮重复、Stress 换挡、监控栈或固定 55432 端口；这些仍由性能基准路径负责。
- 应用在宿主机运行、PostgreSQL 在容器中；这不是生产部署拓扑。数据库是独立的、一次性的真实 PostgreSQL 实例。
- 单次运行不能替代统计重复；宿主调度导致的 k6 丢发会按 `schedule_missing` 明确失败，而不是用到达率名义值掩盖。
- SIGTERM 由入口转换为中断退出，`main` 的 `finally` 仍停止 app/k6、删除迁移容器并执行 `compose down -v`；SIGINT 保持 130。
- 证据中的样本只保留有限条；完整逐单差异需要结合 `records.json`、`db.json` 和 `audit.json` 的计数判断。
