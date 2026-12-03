---
description: "Mock 全额退款实现任务"
---

# Tasks: Mock 全额退款

**Input**: [规格](spec.md)、[计划](plan.md)、[研究](research.md)、[数据模型](data-model.md)、[HTTP 契约](contracts/http-api.md)、[验证指南](quickstart.md)

**Tests**: 规格明确要求可独立验收的双 Hub、Mock 和 PostgreSQL 证据。先写每个故事的测试并确认它因缺少预期行为失败，再接入功能；不得把未匹配、跳过或仅编译当作通过。

**Organization**: 三个故事均为 P1，按主流程 → 并发 → 恢复组织。US1 可在隔离环境演示，但不能单独作为首版发布；首版必须通过 US2、US3 和跨故事门禁。

## Format: `[ID] [P?] [Story] Description`

- `[P]` 只标同一阶段、前置满足后可独立编写且文件互不重叠的任务；不代表其验证可跳过集成依赖。
- `[US1]`、`[US2]`、`[US3]` 对应规格故事；未标故事号的是共享基础或交付验收。
- 路径从仓库根起算；退款专用文件为计划新增，沿用现有 Go、PostgreSQL、鉴权和验收入口。

## Phase 1: Setup (Shared Infrastructure)

**Purpose**: 先确定现有夹具、执行方式和验证范围，不重建工程或新增依赖。

- [x] T001 按 `specs/004-mock-full-refund/quickstart.md` 核对 Go 1.27.4、隔离 PostgreSQL、运行标签和现有数据库必需项入口 `scripts/check-db-foundation.py`，记录实际命令和跳过条件；不得连接共享库或记录 DSN。
- [x] T002 在 `tests/refund_integration_helpers_test.go` 先编写共享 integration 夹具，复用 `tests/dual_hub_payment_idempotency_test.go` 的双进程和独立连接方式；等待 T007 提供临时库及受限运行角色后再实跑。两台 Hub 使用受限运行角色，与独立查证连接指向同一退款专用临时库，不回退到原验收库。准备两方已支付及未成功样本，按原支付和退款 ID 独立读取已提交事实。不得依赖固定睡眠、外部服务或进程内共享内存裁决，不逐条删除退款终态来回收夹具。

## Phase 2: Foundational (Blocking Prerequisites)

**Purpose**: 建立两个持久事实、退款边界和版本接入。完成后才能依赖它们接入故事。

- [x] T003 在 `internal/postgres/refund_schema_test.go` 写真实 PostgreSQL 约束测试 `TestRefundSchema`：单号作用域、防重、原支付归属、整数金额/币种、状态与确认时间约束；包括主键、外键和并发冲突的反例。用与两台 Hub 相同的受限运行角色证明允许正常登记、记录 Mock 结果及确认退款，但不能改写已确认终态或删除退款事实；不得用管理连接代替该角色执行断言。
- [x] T004 在 `migrations/00005_create_refunds.sql` 追加 `refund_orders`。按 `specs/004-mock-full-refund/data-model.md` 保留字段约束：`id`「Hub 退款 UUID；登记前生成，同一个 ID 标识对应的 Mock 退款」；`client_id`、`refund_order_no`「认证接入方与其退款单号，组合唯一；占用后不释放」；`payment_order_id`「原支付 UUID；外键关联原支付，保证接入方归属一致」；`amount`、`currency`「原支付金额和币种快照，整数分，CNY，1–1,000,000 分；登记时从已锁定的原支付复制」；`result`「`UNKNOWN`、`SUCCEEDED` 或 `FAILED`；初始 `UNKNOWN`」；`registered_at`、`confirmed_at`「登记时间及确认时间；只有 `UNKNOWN` 的确认时间为空」。原支付在 `UNKNOWN`/`SUCCEEDED` 中最多一条，允许历史 `FAILED`；不扩展 `payment_orders.result`。
- [x] T005 在同一 `migrations/00005_create_refunds.sql` 追加 `mock_refund_transactions`：`refund_id`「Hub 退款 UUID，唯一；既是幂等键，也是旧请求封存键」；`payment_order_id`、`amount`、`currency`「匹配原退款登记事实，否则既不执行退款、也不提供可被确认的结果」；`result`、`decided_at`「仅 `SUCCEEDED` 或 `FAILED`；提交后不可改写，失败行不能删除以重新开放同 ID」。每笔原支付最多一个成功事实，成功行就是 Mock 持久效果；保留现有支付、通知记录和约束。
- [x] T006 同步 `internal/app/app.go`、`internal/app/migration_state_test.go`、`tests/harness/migration_test.go`、`tests/harness/app_integration_test.go`、`tests/image_test.go`：新版以退款迁移为必需，仍拒绝缺失或未知版本；旧基线镜像作为独立不兼容样本，不放宽旧版规则或篡改迁移账本。
- [x] T007 同步 `deploy/Dockerfile.migrate` 的显式复制清单，`scripts/check-db-foundation.py` 的 `MIGRATION_SQL_NAMES`、`IMAGE_KEY_FILES`、`SOURCE_MANIFEST_EXPLICIT`，以及 `scripts/test_check_db_foundation.py` 和 `tests/benchmark/correctness/run_correctness.py` 的对应清单与预期，不改原有迁移。由数据库验收启动器在现有 PostgreSQL 测试容器内用测试管理连接建库、迁移和删库：为普通退款验收准备本次运行专属的共用临时库，为 T034 另备迁移场景临时库。只将退款数据库验收用例指向其指定临时库；连接配置缺失或库身份不符时直接失败，不回退到原验收库。Hub 进程仅获得受限运行连接，不传入管理凭据。正常结束或失败时停止相关进程、关闭连接并回收本次创建的退款库，在容器销毁前确认均已不存在。保留原库 `FIXTURE_COUNT_QUERY` 的三表范围与 `[0, 0, 0]` 断言；不向运行角色授予清理权限，不为清理放宽终态不可变约束。
- [x] T008 在 `internal/refund/types.go` 定义退款订单、登记裁决、提交不明和 Mock 终态证据的边界；区分已提交登记与仅能可靠读回的记录，区分 Mock 发起和只读核实。字段语义与 T004/T005、`specs/004-mock-full-refund/data-model.md` 对齐。
- [x] T009 在 `internal/refund/validation.go` 实现并集中复用校验：`refund_order_no` 为 1–64 位 ASCII 英文字母、数字、短横线或下划线，区分大小写、不裁剪；校验原支付 UUID。对同步和查询结果统一核对登记前生成的 Hub 退款 ID、原支付 ID、金额和币种；只有确定且匹配的结果可确认，`FAILED` 还须证明未发生且不会再发生退款效果。

**Checkpoint**: 迁移和领域边界可用，真实数据库约束与启动前置条件可直接验证。

## Phase 3: User Story 1 - 发起并查询全额退款 (Priority: P1)

**Goal**: 接入方提交原支付 ID 和自己的退款单号，退自己已成功的原支付，再按单号查同一 Hub 退款。

**Independent Test**: 在隔离库由真实 HTTP 发起并查询；核对同一退款 ID、金额币种、归属和持久效果。无记录与仅在他方存在等价，不核实 Mock；未成功支付、错归属和无效输入不发起。

### Tests for User Story 1

- [x] T010 [P] [US1] 在 `internal/httpapi/refunds_contract_test.go` 写发起与查询契约测试，覆盖严格 JSON 字段、单号解码校验、认证、正常包装及 `201` 的 `Location`、`200` 查询、`400/401`、原支付和退款无记录及不可退等响应。
- [x] T011 [P] [US1] 在 `tests/refund_basic_integration_test.go` 写 `TestRefundBasic`：覆盖成功与明确失败、CNY 整数分原样继承和上下界、不支持额外金额或币种、两接入方可各自使用同单号、跨方不可读取、无记录不调用 Mock；记录登记、发起、核实及持久效果。

### Implementation for User Story 1

- [x] T012 [US1] 在 `internal/postgres/refund_orders.go` 实现按接入方单号读取和登记：先判本方绑定，未命中才锁本方原支付并检查已成功；持锁后重读绑定与资格，绑定及占位同一短事务持久生效。仅登记提交成功的赢家获发起权，提交有疑问先返回不可确认，不跨 Mock 持锁。
- [x] T013 [US1] 在 `internal/mock/refund_transactions.go` 实现登记结束后的 Mock 确定结果持久化；独立事务提交成功事实或封存失败，结果写入后才允许确认。先提供按同一退款 ID 只读事实的内部方法，不把查询写成补发或补写。
- [x] T014 [US1] 在 `internal/postgres/refund_results.go` 实现短事务条件推进和已提交赢家读回：锁顺序为原支付再退款行，状态只允许 `UNKNOWN → SUCCEEDED/FAILED`；不覆盖终态或修改原支付，只有已持久确认失败才解除限制。
- [x] T015 [US1] 在 `internal/refund/submit.go` 编排登记、仅赢家一个 Mock 发起、四字段匹配和条件确认；在 `internal/refund/query.go` 实现本方查单与已确认结果直返，保留 US3 所需的未知核实边界。接入共享请求生命周期，不以候选结果冒充已保存终态。
- [x] T016 [US1] 在 `internal/httpapi/refunds.go`、`internal/httpapi/router.go` 实现 `POST /api/v1/refunds` 和 `GET /api/v1/refunds/by-order-no/{refund_order_no}`，复用认证与请求 ID；按 `specs/004-mock-full-refund/contracts/http-api.md` 序列化金额、时间、空确认时间和错误，不改支付或通知入口。
- [x] T017 [US1] 在 `internal/app/business.go` 装配退款仓储、Mock 和用例，经 `internal/app/lifecycle.go` 挂载到真实应用 router；沿用现有池、生命周期和鉴权，在 `internal/app/business_refund_test.go` 核对接线与旧入口不受影响，不新增后台循环或跨进程服务。
- [x] T018 [US1] 运行 `internal/httpapi/refunds_contract_test.go`、`tests/refund_basic_integration_test.go` 的定向验收，核对 `SC-001` 及测试未跳过，记录命令、退出状态和脱敏证据。此阶段只在隔离环境演示已确认退款。

## Phase 4: User Story 2 - 并发和重试不重复退款 (Priority: P1)

**Goal**: 两个 Hub 使用同号或不同号请求不会多次退款；已确认失败之后才允许新单。

**Independent Test**: 从双 Hub 并发同号同支付、同号不同支付、不同号同支付。在登记数、Mock 发起次数和持久效果上分别证明胜负；未知或成功阻挡新单，已持久失败才可主动重提。

### Tests for User Story 2

- [x] T019 [P] [US2] 在 `tests/refund_concurrency_integration_test.go` 写 `TestRefundConcurrency`：用锁等待或进程门控检验三组并发，成功路径分别断言登记、发起和效果恰为一次；覆盖相同单号跨支付争用、已绑定单号改指他方或不存在支付的等价冲突，以及输家不占号。
- [x] T020 [P] [US2] 在 `internal/httpapi/refund_conflict_contract_test.go` 写冲突契约测试：同号不同原支付先按本方绑定裁决；`REFUND_BLOCKED` 只向本方返回同一次裁决的 `existing_refund_order_no` 和 `existing_refund_result`，不得泄露其他接入方。
- [x] T021 [US2] 在 `tests/refund_concurrency_integration_test.go` 写明确失败后重提用例：同号只返回原失败；新号仅在原 `FAILED` 持久确认后主动提交才受理；原失败仍可查，接入方可复用先前未登记的被拒单号。与写同文件的 T019 串行。在 `internal/mock/refund_transactions_test.go` 写 `TestRefundMockTerminalEvidence`，直接用隔离 PostgreSQL 验证同退款 ID 的 `FAILED` 不被迟到成功请求改写，且字段错配不产生退款效果。

### Implementation for User Story 2

- [x] T022 [US2] 补全 `internal/postgres/refund_orders.go` 的跨支付同号竞争与当前阻挡记录读取：唯一冲突事务退出后重读已提交绑定，不锁胜者的另一支付；新单与终态保存共用原支付锁顺序，只有持久 `FAILED` 开放新号；拒绝不自动排队。
- [x] T023 [US2] 补全 `internal/mock/refund_transactions.go` 的同退款 ID 原子裁决、竞争输家读回和字段身份核对；不可变 `FAILED` 不可被迟到成功反转，原支付成功唯一冲突不能伪造当前退款的失败。
- [x] T024 [US2] 在 `internal/refund/submit.go` 接通同号重提、冲突和当前阻挡分类；在 `internal/httpapi/refunds.go` 按契约映射 `REFUND_ORDER_NO_CONFLICT`、`REFUND_BLOCKED`，两种拒绝均不发起 Mock。
- [x] T025 [US2] 运行 `tests/refund_concurrency_integration_test.go` 和 `internal/httpapi/refund_conflict_contract_test.go` 的定向用例、复核 `SC-002/003` 的三类计数和不占号证据；本阶段通过仍不代表已覆盖恢复窗口。

## Phase 5: User Story 3 - 响应丢失后找回原退款 (Priority: P1)

**Goal**: 处理提交不明、响应丢失、未知核实和迟到旧请求，不凭超时判断失败，不重新发起未知退款。

**Independent Test**: 受控注入登记前后故障、两类响应丢失、错配、超时和迟到请求；从另一 Hub 按原单号查回。未知只在预算有效时核实一次，晚到旧请求在新退款成功前仍只能读回封存 `FAILED`。

### Tests for User Story 3

- [x] T026 [P] [US3] 在 `internal/refund/recovery_test.go` 写同步/查询错配或缺项、非确定失败和 10/3/2/12 秒预算用例，收尾只保存已有证据或读回，不调用 Mock；在 `internal/httpapi/refund_recovery_contract_test.go` 写未核实、查无交易、四类 `issues`、可靠 `404/409` 与 `503` 分支及仅用原单号恢复的契约用例。
- [x] T027 [P] [US3] 在 `tests/refund_recovery_integration_test.go` 写 `TestRefundRecovery`：A 登记后未调用 Mock 即退出；登记已提交但回执丢失与实际回滚对照；接入方没收到 Hub 响应与 Mock 已成功但 Hub 尚未确认对照。另分别注入 Mock 和 Hub 的终态提交回执不明，每一处都对照实际已提交且可读回、以及未能确认已持久化。由 B 按原单恢复，独立查库核对登记、发起、核实及效果，证明不重做 Mock 效果、不报告未持久确认的终态，且 Hub 未持久确认 `FAILED` 前不放行新单；业务响应丢失不能替代数据库提交回执故障。
- [x] T028 [P] [US3] 在 `tests/refund_late_request_integration_test.go` 写 `TestRefundLateRequest`：Mock 先封存旧单失败，Hub 保存前新单被拒；Hub 保存后先释放原 ID 的迟到成功调用，断言读回旧失败且效果 0，再主动重提新单成功，效果恰为 1 且只归新单。

### Implementation for User Story 3

- [x] T029 [US3] 在 `internal/testcontrol/protocol.go`、`internal/testcontrol/client.go`、`internal/app/testmode.go`、`internal/mock/refund_transactions.go` 接入退款专用、仅测试模式的受控阶段门；在 `tests/refund_recovery_harness_test.go` 封装进程退出、响应截断和提交阶段屏障。不得从业务字段或公开路由触发，不暴露凭据或真实场景数据。
- [x] T030 [US3] 在 `internal/refund/budget.go`、`internal/refund/submit.go`、`internal/refund/query.go` 共享 10 秒主处理、最多 3 秒 Mock 子预算及一次 2 秒收尾；用 `internal/mock/refund_transactions.go` 的只读入口核实原单。已确认不查，开始前主处理失效就不查且不当作查无；及时取得的匹配证据才可在收尾内保存。查无、超时、错配或失败证据不足均不开放新单。
- [x] T031 [US3] 在 `internal/refund/submit.go`、`internal/postgres/refund_results.go`、`internal/mock/refund_transactions.go` 补齐三个提交不明分支：登记读回不恢复发起权；Mock 同 ID 只读回原持久事实；Hub 确认只依据有界读回，未核实不宣告新终态，不复做效果。
- [x] T032 [US3] 在 `internal/httpapi/refunds.go` 完成错误分层使 `internal/httpapi/refund_recovery_contract_test.go` 通过：可靠 `404/409` 不转 `503`，只有无可靠裁决且无退款事实才 `503`；有事实按契约附登记不明、Mock 不可用、Mock 结果无效或确认不可用的 `issues`。所有 `UNKNOWN` 的接入建议均保留原单号。
- [x] T033 [US3] 按 `specs/004-mock-full-refund/quickstart.md` 实跑 `tests/refund_recovery_integration_test.go` 和 `tests/refund_late_request_integration_test.go`，独立证明 `SC-003/004/005` 与副作用计数；对照同步与查询路径，不能以同一进程的返回值替代数据库事实。

## Phase 6: Polish & Cross-Cutting Concerns

**Purpose**: 将安全验收接入实际门禁，并验证发布边界；不执行正式发布或部署。

- [x] T034 [P] 在 `tests/refund_migration_recovery_integration_test.go` 写 `TestRefundMigrationRecovery`，使用 T007 在同一测试容器内另备的临时库，从迁移 1–4 的状态准备故障与恢复场景，不回滚普通退款测试共用库。按 `specs/004-mock-full-refund/plan.md` 和 `quickstart.md` 验证迁移失败不启用、基线 `74fc63f` 遇新增迁移拒绝启动、不切换或改账本；模拟前向恢复后原单重放、新单拒绝且不占号，不增 Mock 发起或效果。
- [x] T035 [P] 在 `internal/app/logging.go`、`internal/app/refund_logging_test.go` 验证并补齐退款故障追踪：只记录请求 ID、已知 Hub 退款 ID、阶段和有限分类；不记录凭据、DSN、请求或响应原文。若复用指标，标签不得含接入方或订单标识。
- [x] T036 在 `scripts/check-db-foundation.py` 的 `REQUIRED_TEST_PACKAGES` 和 `scripts/ci_checks.py` 的 `DB_REQUIRED_TEST_KEYS` 按相同顺序登记七项退款用例：`TestRefundSchema`（`internal/postgres`）、`TestRefundBasic`（`tests`）、`TestRefundConcurrency`（`tests`）、`TestRefundMockTerminalEvidence`（`internal/mock`）、`TestRefundRecovery`（`tests`）、`TestRefundLateRequest`（`tests`）、`TestRefundMigrationRecovery`（`tests`）。更新 `scripts/test_check_db_foundation.py`、`scripts/test_ci_checks.py`、`scripts/test_check_ci_contract.py` 受影响断言，用单测固定七项的预期包绑定。用 `python3 -B scripts/check-ci-contract.py --go "$(command -v go)"` 核对清单键、顺序和包范围；`--summary db` 仅查看绑定，不作为顺序或实跑证据。带 integration 标签的用例不放入无标签单测门禁，不弱化旧必需项。
- [x] T037 按 `specs/004-mock-full-refund/quickstart.md` 实跑 `scripts/check-db-foundation.py` 的真实数据库验收，用现有 `go test -json` 解析结果证明 T036 的七项根用例均在预期包实际运行并通过；错包、缺失、未运行或跳过不计通过。按 `.github/workflows/ci.yml` 核对适用的格式、vet、支付和通知回归、迁移及配对镜像验收，记录命令、退出状态和未执行边界。分别记录原验收库三表零残留、退款库归属与连接目标，以及正常结束和受控失败后本次创建的退款库均已不存在的脱敏证据；不记录 DSN，不以容器最终销毁代替整库回收验证。
- [x] T038 在 `specs/004-mock-full-refund/quickstart.md` 复核可复跑命令与实际测试名、包路径、脱敏结果和限制一致，写明退款专用临时库的连接配置、运行标识与库名匹配要求及回收验证方式；交接 `specs/004-mock-full-refund/checklists/refund-review.md` 给评审人，不修改复选框。未获单独授权不提交、不推送、不发布。

## Dependencies & Execution Order

```text
Setup T001–T002 → Foundation T003–T009
  → US1 T010–T018 → US2 T019–T025 → US3 T026–T033
  → T034/T035 → T036 → T037 → T038
```

- **US1**：依赖基础，不依赖后续故事；先运行真实 HTTP 和独立数据库验收。
- **退款夹具**：Setup 的 T002 先编写，真实运行依赖 Foundation 的 T007；T034 使用 T007 另备的迁移场景临时库。
- **US2**：使用 US1 的业务入口、持久记录和夹具；新增并发和冲突证据，而非把保护延后才加入。同原支付防重从基础阶段就是数据库约束。
- **US3**：使用前两阶段的登记、冲突和终态基础；仍可单独按受控场景运行其测试。必须给出提交不明和迟到封存的证据。
- 各故事内，标 `[P]` 的测试可以分别编写；包含同一迁移、仓储、HTTP 文件的实现任务按顺序串行。T034/T035 文件不重叠；后续门禁和交付验收需等待它们及全部故事。

## Parallel Examples

| 阶段 | 可并行工作 | 汇合条件 |
|---|---|---|
| US1 | T010 编写 HTTP 契约测试；T011 编写独立集成测试 | 两份测试就绪后接入服务并完成 T018 |
| US2 | US1 完成后，T019 编写双 Hub 并发场景，T020 编写冲突契约测试，两项可并行 | T021 须等 T019 写完同一测试文件后再开始；测试就绪后共同验收冲突裁决 |
| US3 | T026 编写预算与证据测试；T027 编写跨 Hub 恢复；T028 编写迟到请求场景 | 测试文件不重叠；实际运行等共享故障夹具和编排就绪 |
| 跨故事 | T034 验证迁移回退边界；T035 验证脱敏追踪 | 两项完成后再接入并运行实际门禁 |

## Implementation Strategy

1. **本地演示 MVP**：先完成基础和 US1，证明接入方可给自己成功的支付全额退款，并按单号查回；仅用于隔离验证。
2. **完整首版门槛**：完成 US2、US3 和跨故事验证后才能声称首版成立。尤其要求旧失败封存早于新单成功、不同号不能重复退款、回退不删除事实。
3. **开工前**：由评审人审阅自定义清单的需求质量门禁；实现者不自行勾选。没有真实资金、部分退款、后台补偿、退款通知、中间件引入或部署授权。

## Phase 7: Convergence

- [X] T039 补齐 `internal/refund/recovery_test.go` 的同步发起与查询双路径矩阵：分别覆盖退款 ID、原支付 ID、金额、币种逐项缺失与错配，以及不确定结果；查询另保留查无交易对照。按 `TestRefundRecovery` 的双 Hub 验收核对两条路径均不确认此类候选、已确认终态不降级；用例只经私有测试控制注入，不放宽数据库约束或新增公开入口。来源：FR-005、SC-005、T026/T033（partial）。
- [X] T040 在 `tests/refund_recovery_integration_test.go` 验收四字段匹配、结果看似 `FAILED` 但无封存证明的对照：原单保持 `UNKNOWN`，另一 Hub 主动提交新号被拒且不占号；用独立数据库和观察者分别查证该请求不触发新 Mock 发起、不产生持久退款效果。来源：SC-003、US2/AC3、T033（partial）。
- [X] T041 在 `internal/refund/submit.go`、`internal/refund/query.go` 和退款恢复测试核实证据接收与主处理结束的边界，用确定性时序覆盖及时取得的匹配证据可使用一次共享收尾，而迟到证据不得驱动确认；若复现返回后判定丢弃及时证据则修正。通过真实双 Hub 补核实开始前主处理到期或取消的场景，证明 Mock 核实次数为零、没有补查或放行新号；验证收尾只保存已有证据或读回，维持 10/3/2/12 秒上限。来源：FR-006、SC-004、T030/T033（partial）。
- [X] T042 在迁移专用库补受控的迁移结果不明验收，对照实际已应用但回执未交付与尚未应用；验证在核对迁移账本、实际结构和既有数据前不启用新版退款入口，核验后只走经过审查的前向恢复；不手改迁移账本、不执行向下迁移、不改普通退款验收库。来源：plan: 迁移失败与应用回退／前置门禁（partial）。
