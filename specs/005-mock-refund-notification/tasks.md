---
description: "Mock 退款结果通知的分阶段实施任务"
---

# Tasks: Mock 退款结果通知

**Input**: [规格](spec.md)、[计划](plan.md)、[决策依据](research.md)、[数据模型](data-model.md)、[HTTP 契约](contracts/notification-http.md)、[验收指南](quickstart.md)

**Prerequisites**: [自定义需求清单](checklists/refund-notification.md)已获评审认可。本文只拆任务；未执行的任务保留 `[ ]`。没有提交、推送、PR、合并或部署授权。

**Tests**: 按规格的可测验收场景及项目宪章编排。先用定向测试证明缺失行为，再实现，要区分业务失败与环境或编译失败；新测试名称和文件是规划目标，当前不可当作已存在。

## Format: `[ID] [P?] [Story] Description`

- `[P]` 表示满足所属阶段依赖后，可以与同组任务并行，且不共用写入文件。
- `[US1]`、`[US2]`、`[US3]` 对应规格中的三个 P1 故事；每项路径相对仓库根目录。

## Phase 1: Setup（复用现有工程与隔离环境）

- [X] T001 核对 `scripts/check-db-foundation.py`、`.github/workflows/ci.yml` 与 `deploy/Dockerfile.migrate` 的现有测试注册、迁移清单、运行角色和镜像输入；在 `specs/005-mock-refund-notification/quickstart.md` 记录本轮定向入口、必跑映射及隔离资源准备方式，不记录凭据。

## Phase 2: Foundational（阻塞故事的公共基础）

- [X] T002 [P] 在 `internal/postgres/refund_notification_schema_test.go` 增加迁移与约束测试：按退款 ID 唯一、退款属主与原支付匹配、仅成功结果、登记次数范围、合法状态，以及既有支付待发表与退款数据不变；验证隔离运行角色仅有必要权限。
- [X] T003 [P] 在 `internal/app/refund_notification_config_test.go` 增加配置矩阵：两类开关独立、退款默认关闭、显式地址才允许共址、缺失地址或密钥时报错；验证跨类型检查仍拒绝不同接入方共用通知密钥，不复用支付 API Key，不泄露配置值。
- [X] T004 在 `migrations/00006_create_refund_notifications.sql` 新增退款待发表，落实“对 Hub 退款 ID 施加唯一约束”“通知的接入方、退款单号及原支付必须与同一退款记录匹配”，保存不变身份、`SUCCEEDED`、当前尝试及 `PENDING`、`CONFIRMED`、`EXHAUSTED` 状态；预留可缺省的脱敏失败类别，登记次数不得超过三次，支持到期读取，不改旧支付表。依赖 T002。
- [X] T005 在 `deploy/Dockerfile.migrate`、`scripts/check-db-foundation.py`、`scripts/test_check_db_foundation.py` 及 `tests/refund_integration_helpers_test.go` 接上当前迁移清单、镜像验收、隔离资源和运行权限。同步 `MIGRATION_SQL_NAMES`、`IMAGE_KEY_FILES`、本地源码清单及受影响断言，保留历史迁移恢复用例的旧基线语义，不给旧镜像重贴新标签。依赖 T004。
- [X] T006 在 `internal/app/refund_notification_config.go` 实现独立的退款目的地址配置，保留现有支付配置契约；只允许显式端口的直连回环地址。同一接入方共用通知密钥，只启用退款也能配置；配置加载失败明确报错且不回退旧地址，启动接线留在 T021。依赖 T003。

**Checkpoint**: 新迁移、配置边界及测试环境就绪；公共基础不单独对外交付。

## Phase 3: User Story 1 - 收到本方退款成功通知 (Priority: P1)

**Goal**: 本方首次可靠确认成功可产生并收到类型明确的退款通知，不改变原支付通知。

**Independent Test**: 启用／未启用、同号的两个接入方、签名有效但关联错配，以及分别配置或显式共址的测试都可独立运行。覆盖 FR-001、003–005、008 和 SC-001、002、005 的常规路径。

### Tests for User Story 1

- [X] T007 [P] [US1] 在 `internal/notification/refund_message_test.go` 加入六字符串字段、大小上限、签名覆盖事件类型、未知类型不得回退以及旧支付四字段不变的合约测试。
- [X] T008 [P] [US1] 在 `tests/refund_notification_result_test.go` 编排正常成功、持续未知、明确失败、启用前已成功、未启用、两方同号隔离及独立／共用目的地址的场景；核对通知与原单查询一致。加上正确签名但原支付错配、同 ID 正确样本随后可处理的接收测试。

### Implementation for User Story 1

- [X] T009 [US1] 在 `internal/postgres/refund_results.go`、`internal/postgres/refund_notification_outbox.go` 从首次成功确认的条件写入路径创建待发通知，与退款 `SUCCEEDED` 同事务；已确认只读路径、明确失败或未启用不新增记录。存储失败不返回候选终态，不重发渠道退款。依赖 T004、T006、T008。
- [X] T010 [US1] 在 `internal/notification/refund_message.go`、`internal/notification/http_delivery.go` 构造恰好六个字符串字段的 `refund.succeeded` 正文：`notification_id`、`payment_id`、`refund_id`、`refund_order_no`、`event_type`、`result`；结果为 `SUCCEEDED`，单号 1–64 位 ASCII 字母、数字、短横线或下划线。复用原始字节签名和受限 HTTP 发送，不改旧四字段。依赖 T007。
- [X] T011 [US1] 在 `tests/harness/refund_notification_receiver.go` 实现有独立退款关联的 Mock 接收端，按本方退款 ID、退款单号与原支付匹配；严格验签、校验类型和正文，错配不占 ID。正常可靠接收后回显原 ID，保留持久处理证据；共址时旧支付继续按旧契约校验。依赖 T007、T008、T010。
- [X] T012 [US1] 在 `internal/postgres/refund_notification_attempts.go`、`internal/notification/refund_worker.go` 实现已提交退款通知的首发和有效回执结案：先登记再发，不在确认事务内联网。只在 `tests/refund_notification_result_test.go` 的受控测试装配中接通，不从常规 Hub 启动退款投递循环，也不新增公开的投递者开关。依赖 T009–T011。

**Checkpoint**: 正常路径可在受控测试装配中单独演示；常规 Hub 在 T019、T020 完成并通过定向验证前不启动退款投递循环，不由此授权发布。

## Phase 4: User Story 2 - 查回成功和 Hub 恢复后都不漏通知 (Priority: P1)

**Goal**: 在原退款只读查回、结果提交回执不明、首次投递前中断及双 Hub 首次确认竞态下，不丢应发通知也不重发渠道退款。

**Independent Test**: 数据库故障边界、进程重启、双 Hub 两轮竞态各使用独立场景；在后续原单查询前观察数据库。覆盖 FR-001–003、008 和 SC-001。

### Tests for User Story 2

- [X] T013 [P] [US2] 在 `internal/postgres/refund_notification_confirmation_test.go` 注入待发记录写入失败和确认提交回执不明；用独立连接在查单前分别验证「实际已提交：`SUCCEEDED`＋一条原 ID 记录」和「实际未提交：`UNKNOWN`＋无通知」，并核对没有部分提交。复用 `internal/postgres/refund_hooks_test.go` 的停点模式。
- [X] T014 [P] [US2] 在 `tests/refund_notification_recovery_test.go` 新增首次尝试前进程退出后按原 ID 恢复、启用前发起但启用后查回成功，以及双 Hub 一致通知资格、两轮各胜一次的用例。用测试装配限制单投递，不关闭第二个实例的通知资格；独立观测无重复渠道发起。

### Implementation for User Story 2

- [X] T015 [US2] 在 `internal/postgres/refund_results.go`、`internal/refund/query.go` 及 `tests/refund_recovery_harness_test.go` 接通或验证原单查回、有限读回和重启恢复共用首次确认路径；缺失可靠提交证据时沿用原失败语义。只扩展必要的受控测试停点，不新增公开投递者开关或诊断接口。依赖 T012–T014。

**Checkpoint**: 首次确认只生成一条通知；即使 Hub 重启或提交答复丢失也不需要另起退款。

## Phase 5: User Story 3 - 未获确认时有限重试，接收端只处理一次 (Priority: P1)

**Goal**: 回执未可靠保存时按预算恢复；不超试次、不重复处理、不改变退款终态。

**Independent Test**: 以单个已形成的通知验证及时回执、迟到、收到未保存、接收后丢回执、登记后实发前中断和额度耗尽，分别观察四种证据；按退款 ID 核对已知和未知失败原因的脱敏排查结果。覆盖 FR-003、005–007 和 SC-003、004、006。

### Tests for User Story 3

- [X] T016 [P] [US3] 在 `internal/postgres/refund_notification_attempts_test.go` 验证到期及条件结案、登记或结案提交回执不明、无可靠结束记录时的恢复、第三次截止前收齐但晚保存仍确认；真正迟到时耗尽，两者均无第四次。
- [X] T017 [P] [US3] 在 `internal/notification/refund_worker_test.go` 验证回执必须为原请求的 `200`、JSON、恰一次匹配 ID，明确 4 KiB 请求及 64 KiB 响应边界；覆盖错误媒体类型、空正文、迟到、代理和跳转限制。
- [X] T018 [P] [US3] 在 `tests/refund_notification_delivery_recovery_test.go` 测进程重启及三个故障窗口：登记后未发送、接收端持久处理后未回执、Hub 收齐回执未保存。验证接收端重启仍能去重、有效签名且关联都正确的同 ID 异义拒收、末次已接收但无可靠回执不发第四次，以及三次登记零实发。

### Implementation for User Story 3

- [X] T019 [US3] 在 `internal/postgres/refund_notification_attempts.go`、`internal/notification/refund_worker.go` 完成有限重试及结案：先可靠登记，3 秒从登记起，前次结束后至少等 5 秒、30 秒；结束未知用持久截止点。仅当前未结案尝试可结案一次，及时回执优先、提交不明先读回，恢复不重放原序号或重扣额度，耗尽标记送达未确认。依赖 T012、T016–T018。
- [X] T020 [US3] 在 `tests/harness/refund_notification_receiver.go` 实现持久去重：首次接收事实与 Mock 效果一并保存，重启有效重发只回执，拒收不覆盖。在 `internal/postgres/refund_notification_attempts.go` 与 `internal/postgres/refund_notification_inspect.go` 按退款 ID 提供只读排查，包含通知 ID、登记次数、状态及最近一次可靠获知的脱敏失败类别；原因未知时不猜测或覆写旧值。在 `internal/postgres/refund_notification_inspect_test.go` 验证已知、未知和不泄露场景。不输出凭据、签名或完整报文，不新增公开接口。依赖 T011、T018–T019。
- [X] T021 [US3] 仅在 T019、T020 完成且恢复与去重定向用例通过后，在 `internal/app/business.go`、`internal/app/lifecycle.go` 接通退款通知配置到确认资格、实际地址查找与独立后台循环；支付投递装配保持不变。在 `internal/app/refund_notification_lifecycle_test.go` 验证两个循环独立且随 Hub 退出而停止，不新增公开的投递者开关。依赖 T019–T020。

**Checkpoint**: 三个 P1 故事的正向和关键故障路径分别具备可重复证据。

## Phase 6: Polish & Cross-Cutting Concerns

- [X] T022 [P] 在 `scripts/check-db-foundation.py` 的 `REQUIRED_TEST_PACKAGES` 与 `scripts/ci_checks.py` 的 `DB_REQUIRED_TEST_KEYS` 同步注册新增集成测试根，在 `scripts/test_check_db_foundation.py` 补纳入和缺失均能被识别的断言，核对 `scripts/check-ci-contract.py` 的集合一致性；真实数据库用例沿用 `integration` 构建标签。保留支付通知、退款并发／恢复门禁；`.github/workflows/ci.yml` 的动态汇总继续核对实际事件，不为增加测试根另设 job。
- [X] T023 [P] 在 `specs/005-mock-refund-notification/quickstart.md`、`docs/mock-refund-demo-guide.md` 补上实际配置、测试名和只读查法，注明独立地址／共址、配对镜像来源及资源回收；不把规划产物写成已验证结果。
- [X] T024 执行 `specs/005-mock-refund-notification/quickstart.md` 的定向、数据库门禁和配对镜像验收，回归旧支付通知与退款契约。核对新增场景实际运行、迁移和清理证据，在仓库外记录脱敏命令、退出状态、报告位置，以及未执行或未验证项及其各自原因。依赖 T022–T023 和全部 P1 故事。

## Dependencies & Execution Order

- T001 → 公共基础。T002 与 T003 独立；T004 → T005，T003 → T006；公共基础全部就绪后进入故事阶段。
- US1 以 T007、T008 两个独立测试起步；T009 和 T010 完成后与接收端汇合到 T012 的受控装配。US2 的 T013、T014 和 US3 的 T016–T018 可分别并行编写独立测试文件，所需 Hub 通过测试装配启用投递，不依赖 T021 的常规装配。US2 实现和 US3 实现按序收敛，以便先证明原退款确认与恢复正确，再扩展投递状态机。
- T019 完成重试落盘，T020 完成持久去重和维护者查询；两者均通过定向验证后才进入 T021 常规装配。T022（脚本）与 T023（文档）写入范围不重叠，在实现接口稳定后并行，最终回归在 T024 收敛。

### Parallel Examples

| 故事 | 可平行的任务 | 后续汇合 |
|---|---|---|
| US1 | T007 协议测试、T008 业务与隔离用例 | T009–T012 |
| US2 | T013 数据库提交断言、T014 进程与双 Hub 场景 | T015 |
| US3 | T016 存储状态边界、T017 回执协议、T018 真实故障与去重 | T019–T020 定向验证，再进入 T021 常规装配 |

## Implementation Strategy

1. **最小本地演示**：公共基础＋US1，只在受控测试装配展示本方退款成功后收到通知，常规 Hub 不提前启用退款投递，现有支付通知不受影响。
2. **完整首版**：补齐 US2 和 US3 的恢复、去重与上限证据；不跳过资金正确性或旧契约回归。失败的验证要定位原因并重跑受影响范围。
3. **交付门禁**：完成 Phase 6 后才报告实现验证结果。不包含公网、真实渠道、生产部署或多实例并行投递。

## Phase 7: Convergence

- [X] T025 [US1] 在 `tests/refund_notification_result_test.go` 的常规 Hub 装配中补真实 HTTP 验收：同一接入方仅开支付且未指定退款地址时，只收到旧四字段支付通知且退款待发记录为零；同时启用并配置不同地址时，各端仅收到其对应类别的通知。依据 US1/AC4–AC5、SC-005、T008（partial）。
- [X] T026 在 `tests/refund_notification_result_test.go` 或 `tests/refund_notification_delivery_recovery_test.go` 用受控接收端阻住退款回执，验证释放回执前仍可完成退款提交、原单查询和独立支付通知的确认；核对投递故障不改变已确认的退款结果，不用固定等待时间推断通过。依据 FR-002、计划第 7 步、T024（partial）。
- [X] T027 [US2] 在退款通知已启用的真实 PostgreSQL 用例内，补测成功后的原参重提与迟到冲突结果；核对原退款 ID、已确认结果和原通知 ID 不变，仍只有一条通知，且不新增 Mock 退款发起。依据 US2/AC3、SC-001（partial）。
- [X] T028 [US3] 补齐退款待发表的持久状态约束，并在 `internal/postgres/refund_notification_schema_test.go` 验证：第三次尝试失败且已结案时，只能是 `EXHAUSTED` 且无下一次尝试时间；仍允许第三次尚未结案为 `PENDING`，不改变旧支付表。依据 T002、T004、FR-006（partial）。
- [X] T029 将 `internal/notification/refund_message_test.go` 的退款通知失败诊断改为只报失败项、字段名或计数，不打印实际或期望签名、完整原始正文或完整解码消息；保留原 HMAC 和正文契约断言。依据 FR-007、计划第 10 步、T024（contradicts）。
