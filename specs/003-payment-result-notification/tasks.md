---
description: "支付结果通知实现与验收任务"
---

# Tasks: 支付结果通知

**Input**: [003 规格](spec.md)、[实施计划](plan.md)、[研究](research.md)、[数据模型](data-model.md)、[HTTP 契约](contracts/notification-http.md)、[OpenAPI](contracts/openapi.yaml)、[验收指南](quickstart.md)。

**Prerequisites**: 复用现有 Go 1.27.4、PostgreSQL、支付确认事务及检查入口；只验收一个负责投递的 Hub，不改变现有支付与查单合同。

**Tests**: 规格要求自动化验收。每个故事先写契约与集成用例，再实现并复跑；区分尚未满足的新增行为与已生效的回归保护。受控时钟可验证时间分支，关键恢复场景须经隔离 PostgreSQL、实际 HTTP 与进程重启验证。

**Organization**: 三条故事同为 P1，按规格列出的顺序安排。每条故事用独立数据验收，不依赖其他故事的测试结果；实现依赖见下文。

## Format: `[ID] [P?] [Story] Description`

`[P]` 表示同一批内写入文件不重叠、无未完成的相互依赖。故事任务使用 `[US1]`、`[US2]`、`[US3]`。路径均从仓库根起算，尚不存在的 `.go`、`.sql` 路径为计划新增文件。

## Phase 1: Setup (Shared Infrastructure)

- [x] T001 在 `tests/harness/notification_fixture.go` 定义隔离验收夹具：复用 `tests/harness/postgres.go` 与 `tests/harness/controlled_termination.go` 的启动、停止和重启模式，为后续测试预留独立回环监听、接入方 A/B、独立订单关联及登记／实发／处理效果／持久确认四个观察点；每例隔离数据、端口及临时产物，不复用真实凭据。

## Phase 2: Foundational (Blocking Prerequisites)

- [x] T002 [P] 在 `migrations/00004_create_payment_notifications.sql` 添加 Hub 持久化约束：同一平台支付 ID 最多对应一条通知；通知 ID「唯一、创建后不变；不是支付 ID 或单次 HTTP `request_id`。」归属与业务内容「绑定订单所属接入方；通知 ID、支付 ID、业务单号和确定结果均不可被重投改写。这四项才是对外正文。」投递状态「`待确认`、`已确认`、`重试耗尽`。独立于支付结果，不得据此更新支付订单。」投递进度「已登记的尝试次数（0–3），以及待再次尝试时的最早可投递时间。Hub 不声称可在宕机后精确重建实际发送次数；验收通过独立观测区分尝试登记和实际发送。」原文约束由迁移和后续存储更新共同保障；迁移不补建历史通知。同步 `deploy/Dockerfile.migrate` 的显式复制、`internal/app/app.go` 的迁移状态检查、`scripts/check-db-foundation.py` 的迁移清单与镜像输入和 `tests/benchmark/correctness/run_correctness.py` 的迁移输入；仅同步版本，不改变性能验证协议。
  将 `00004` 纳入 `tests/harness/migration_test.go`、`tests/harness/app_integration_test.go` 和 `tests/image_test.go` 的现有版本断言。正常环境须恰好应用 `1,2,3,4`；配对镜像仍须拒绝未知版本；缺迁移的启动场景仍须失败、不自动建表，且不改变公共 schema 中已有的迁移记录和业务数据。
- [x] T003 [P] 在 `internal/app/notification_config.go` 定义接入方独立的启用、地址和通知密钥配置及其校验：未启用不影响既有配置；启用时只允许 HTTP 字面回环 `127.0.0.1` 或 `::1` 且显式端口，错误配置不投递或退回其他地址；密钥不复用支付 API Key，诊断不输出密钥。实际启动装配见 T010。

## Phase 3: User Story 1 - 接收已确认的支付结果 (Priority: P1) — MVP

**Goal**: 归属接入方能收到首次可靠确认的支付结果；首次投递本身就启用地址限制、验签、订单关联与持久去重，不把安全要求推迟到 US3。

**Independent Test**: 在独立数据库中分别产生成功、明确失败、持续未知及后来确认；只有符合条件的订单各产生一条通知。对照两种查单与四项正文、验证原单重试／并发确认不新增 ID；无需实际查单即可通知。

### Tests for User Story 1

- [x] T004 [P] [US1] 在 `internal/notification/http_delivery_test.go` 写 HTTP 投递契约用例：`POST`、`application/json`、恰好四个字符串字段及契约中的标识格式与结果枚举，签名覆盖实际发送的原始字节；及时返回合规确认可结案。
- [x] T005 [P] [US1] 在 `tests/payment_notification_result_test.go` 写真实库场景：成功、明确失败、持续 `UNKNOWN`、未知后核实原交易转确定；样本分别证明两种查单可读性及无需预先查询才能投递。覆盖 Mock 已答但确认事务未提交时无实发、支付响应丢失后用原单参数重试、并发核实和重复查单仅一通知 ID；验证未启用时支付查单不变。

### Implementation for User Story 1

- [x] T006 [US1] 在 `internal/postgres/results.go` 与 `internal/postgres/notification_outbox.go` 接入现有确认事务，在首次写入符合条件的确定结果时将「确定支付结果、最小核实依据和待发通知」同一次提交。写入失败无部分提交；结果不明按既有读回规则同时核对通知，有可靠事实复用原 ID，否则不补建不重付。仅向已提交记录提供快照；`UNKNOWN`、未启用和启用前已确认订单不新建通知。
- [x] T007 [P] [US1] 在 `internal/notification/http_delivery.go` 实现 [HTTP 契约](contracts/notification-http.md)第 1、2、4 节规定的直连 POST、原始 UTF-8 正文 `HMAC-SHA256` 签名、确认校验与从登记截止时间计算的完整响应等待；禁用代理和全部重定向，仅使用订单所属接入方配置；`notification_id` 恰好一次，其他响应字段不参与判断。
- [x] T008 [P] [US1] 在 `tests/harness/notification_receiver.go` 实现隔离接收端：按 HTTP 契约针对原始字节验签，严格四字段解析，查独立订单关联，原子保存首次接收与一次 Mock 效果后才回 `200 application/json`；并发／重启共用持久记录，不新增 Hub 入站路由。逐条落实模型原文：“每个接入方有独立的「业务单号 ↔ 支付 ID」记录，测试在交付待验通知前独立准备，不能从待验正文推导。”；“按本接入方的通知 ID 去重。保存足以比较四项业务内容的事实，不要求保留原始报文字节。”；“按通知 ID 可独立计数的 Mock 效果；与首次接收记录一并可靠保存后才能回确认，不代表真实发货等外部履约。”同 ID 同内容再确认，同 ID 异义或校验失败不确认、不占用新 ID、不覆盖；记录仅随隔离环境清理。
- [x] T009 [US1] 在 `internal/postgres/notification_attempts.go` 与 `internal/notification/worker.go` 实现首次投递闭环，尝试由「通知 ID＋尝试序号」识别；「持久化事实包括序号、登记时间、截止时间，以及可确认时的结束时间与结果（有效确认、未确认及可选的脱敏失败类别）。」首次不额外等待，先可靠提交序号、计数及登记起 3 秒的截止时间再发送；当前且未结束的尝试才可原子保存结束事实及已确认状态。未确认不误记为已确认或支付失败；完整重试和恢复在 US2 补齐。
- [x] T010 [US1] 在 `internal/app/config.go`、`internal/app/business.go` 与 `internal/app/lifecycle.go` 将配置接入确认事务和同一 Hub 进程的异步投递循环；停机先停止／等待投递工作再关闭存储，不让网络等待阻塞支付或查单，不开放新的 Hub 路由。运行 T004、T005 的独立验收。

## Phase 4: User Story 2 - 通信异常时仍能处理一次并核实结果 (Priority: P1)

**Goal**: 以持久事实恢复投递；确认丢失可重发，但 Mock 处理效果只计一次；耗尽后仍能按原单查支付结果。

**Independent Test**: 自己创建符合条件的订单，分别模拟不可用、错误或丢失确认、受控宕机及重启；核对四个独立观察量、不变的通知内容和查单结果，且耗尽后无额外尝试。

### Tests for User Story 2

- [x] T011 [P] [US2] 在 `internal/notification/http_ack_test.go` 写确认契约矩阵：完整及时的 `200`、有效 `application/json`、合法对象且匹配 ID 恰出现一次才通过；区分其他 `2xx`、空／错误正文、错误／缺失／重复 ID、连接中断，以及响应 `Content-Type` 缺失、语法无效、媒体类型错误三类；正确确认即使某个非 `notification_id` 字段重复仍通过。
- [x] T012 [P] [US2] 在 `tests/payment_notification_recovery_test.go` 写 [验收指南](quickstart.md) 场景 1、2、4、5、6 和补充恢复用例：分别验证结果／登记／结案提交不明及实际提交和未提交分支、Hub 首发前或收齐未保存退出、Mock 保存后回确认前退出、暂不可用后恢复、错误确认耗尽；末次及时收齐晚落库与末次迟到分测。并发同 ID 同内容要受控重叠、两个有效确认且仅一个效果；同 ID 异义不覆盖。复核最多三次，间隔至少 5 秒和 30 秒、原截止时间恢复、允许实发为零、已结案不再发、旧尝试不能覆盖以及支付与查单不等待接收端。
  独立验证跨订单乱序：为同一接入方准备两笔不同订单。先确认 A，让 A 的首次投递未获确认且 Mock 尚未接收，进入重试等待；再确认 B，使 B 在 A 重试前完成接收和确认，随后允许 A 重试成功。分别记录支付确认顺序（A → B）和 Mock 首次可靠接收顺序（B → A）。断言两条通知各自关联正确订单、Mock 对每笔订单只产生一次处理效果、两笔查单结果不变；不要求 Hub 按支付确认顺序投递。
- [x] T013 [P] [US2] 在 `internal/postgres/notification_inspect_test.go` 写维护者按支付 ID 只读核对用例：登记次数不等于实发；查到稳定 ID、状态及已知脱敏失败类别，未知不猜测；无密钥、签名、原始错误或完整报文泄露。

### Implementation for User Story 2

- [x] T014 [US2] 在 `internal/postgres/notification_attempts.go` 扩展登记和结案：只处理已到期、无未结束尝试且仍有额度的记录；序号、登记次数及截止原子提交。提交不明先读回，未核实不发送；宕机不退额度、不重用序号。当前且未结束的尝试才可原子保存结束和确认／耗尽／下次时间，结案不明读回尝试与通知两类事实，不重复结案或扣额度。
- [x] T015 [US2] 在 `internal/notification/worker.go` 接入 T014 的重建、等待与重试：没有可靠结束记录按原截止时间结案；第 1 次结束后至少 5 秒才登记第 2 次，第 2 次结束后至少 30 秒才登记第 3 次。及时收齐先处理持久确认，不能被超时抢先结案；迟到不确认；末次等待期间不提前耗尽，结案后仅标记送达未确认；终态不因重启、迟到或重复执行改写。重发用原通知 ID 与相同四项内容，不更新支付结果、不手动补发。
- [x] T016 [US2] 在 `internal/postgres/notification_inspect.go` 暴露维护者内部只读能力，落实模型原文：「可按支付 ID 核对通知 ID、次数、状态和最近一次已知的脱敏失败类别。没有可靠信息就不填写推测，不输出密钥、签名、原始错误或完整报文。」不新增对外接口；运行 T011–T013 的独立验收。

## Phase 5: User Story 3 - 通知只送达归属接入方且可验证来源 (Priority: P1)

**Goal**: 用真实双接入方链路验证隔离，以明确的拒收用例锁定传输、验签、正文和订单归属边界。

**Independent Test**: 分别配置 A/B 并创建同号订单，两端只收到归属通知；拒收样本不产生处理效果，同 ID 正确样本随后仍能接收；启用前已确认不补发，启用后才首次确认可通知。

### Tests for User Story 3

- [x] T017 [P] [US3] 在 `tests/harness/notification_receiver_contract_test.go` 写接收契约防御性测试：缺失、无效或错方签名、正文被改、四字段缺失／多余／重复／类型或格式不符，以及签名正确但支付 ID 和业务单号错配；特别用正确签名的重复字段请求验证拒收发生在正文层。每个拒收样本验证不确认、不占用 ID、不增效果，并以同 ID 的正确请求作正向对照。
- [x] T018 [P] [US3] 在 `tests/payment_notification_isolation_test.go` 写双接入方端到端用例：同号不同支付 ID 各归各方、跨方实发为零、支付请求不能设定投递目的地；禁用不改变查单；旧确定结果无补发，原 `UNKNOWN` 启用后首次确认仍通知。隔离回环样本验显式端口和允许的两种 IP、错误配置不投递、重定向目标收到零请求，以及代理可达独立对照后 Hub 通知代理观察为零。

### Implementation for User Story 3

- [x] T019 [US3] 在 `internal/app/notification_config.go`、`internal/app/business.go`、`internal/notification/http_delivery.go` 和 `tests/harness/notification_receiver.go` 核对并补齐 T017、T018 暴露的隔离缺口：使用按归属接入方装配的配置和订单关联，不从请求推导接收端；启用以首次确认时为准，不引入历史扫描。在已满足契约时保留原实现，不重复实现安全机制；独立跑通 T017、T018。

## Phase 6: Polish & Cross-Cutting Concerns

- [x] T020 在 `scripts/check-db-foundation.py` 的必需结果映射登记 `tests/payment_notification_result_test.go`、`tests/payment_notification_recovery_test.go`、`tests/payment_notification_isolation_test.go` 的测试入口；按 `scripts/check.sh` 的 `--scope db --go "$GO" --cache-dir "$CACHE" --artifact-root "$OUT"` 执行并核对报告里通知场景确实运行且未跳过；另以 `"$GO" test ./internal/notification` 执行 HTTP 契约测试。复验 001 支付与查单及涉及的生命周期；不追加压测、不修改正式基准协议。
  另外复验 `Paired image acceptance (linux/amd64)`，确认迁移镜像与 Hub 对 `00004` 的预期一致。记录数据库集成与配对镜像验收的实际结果；数据库验收通过不能代替配对镜像验收，不新增部署任务。
- [x] T021 在 `specs/003-payment-result-notification/quickstart.md` 同步实际测试名称、入口、三个解析验收细项与证据读取方法；将实际命令、退出码、运行 ID、四个独立观察量、未执行项与原因记录到仓库外 `"$OUT/notification-acceptance.md"`，只记录脱敏事实，不发布或提交原始产物。

## Dependencies & Execution Order

- **Phase Dependencies**: Setup → Foundational → US1 首次投递闭环 → US2 恢复闭环 → US3 全故事隔离验收 → Polish。
- **User Story Dependencies**: US2 复用 US1 的事务、投递和接收端；US3 的契约测试可在 US1 后独立编写，不需要 US2 的恢复数据。T019 统一在 US2 后运行以避免共享路径冲突。
- **Within Each User Story**: 测试先于该故事的实现和最终验收。T006 完成后并行开展 T007、T008；T009 依赖 T006、T007，T010 组装 T006、T007、T009 并使用 T008 验收。T014 → T015 → T016；T020 → T021。

## Parallel Examples

- **US1**: T004 ∥ T005；测试就绪后 T007 ∥ T008。
- **US2**: T011 ∥ T012 ∥ T013；存储和循环按上述依赖顺序接入。
- **US3**: T017 ∥ T018；二者均就绪后做 T019。
- **Shared**: T001 完成后，T002 ∥ T003；不并行编辑共享装配或迁移文件。

## Implementation Strategy

1. **MVP First (User Story 1 Only)**：完成基础和 US1，以正常确认链路演示确定结果首次投递、原单重试不重复通知。安全边界从这一阶段起生效；US1 不是首版功能全部通过。
2. **Incremental Delivery**：完成 US2 的恢复与结案，再完成 US3 的隔离验收；只在三故事独立通过且兼容性验证通过后报告首版闭环。
3. **Parallel Team Strategy**：按上面的测试及独立实现批次分配文件；将共享路径合并到单一写入批次。实施、提交、推送或创建 PR 不由本任务清单自动授权。

## Phase 7: Convergence

- [X] T022 在 `tests/payment_notification_recovery_test.go` 的真实 Hub／PostgreSQL 验收中补测终态后重放：先独立确认 Hub 已持久保存 `CONFIRMED` 且未安排下次自动投递，再用同一隔离数据库、同一接收记录重启 Mock。由测试端重放原通知 ID、四项业务内容和有效签名，断言 Mock 返回有效的同 ID 确认、持久处理效果仍为 1，Hub 仍为 `CONFIRMED` 且登记次数不变。复用数据库必跑入口，不新增 Hub 手动补发能力。依据 `plan.md:111`（第 10 步）及 T012（partial）。
