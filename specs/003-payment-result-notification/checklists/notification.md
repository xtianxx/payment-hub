# Notification Requirements Checklist: 支付结果通知

**Purpose**: 在进入 `tasks` 前审阅投递契约与故障恢复要求是否完整、一致且可验收。
**Created**: 2026-12-01
**Feature**: [支付结果通知规格](../spec.md)

**Note**: 本清单由 `/speckit.checklist` 根据当前规格和设计生成，只审查文档中的要求。
**Review Ownership**: 自定义清单由审阅者维护，条目只有在审阅者确认要求质量达标后才勾选。
**Marker Semantics**: `[x]` 表示要求已审阅并满足该条标准，不表示实现完成或应用测试通过。

## Requirement Completeness & Consistency

- [x] CHK001 是否明确写出哪些支付结果会产生通知，以及 `UNKNOWN`、未启用通知和启用前已确认订单的排除规则？ [Completeness, Spec §FR-001, Spec §SC-001, Spec §SC-004]
- [x] CHK002 [HTTP 契约](../contracts/notification-http.md) 与 [OpenAPI](../contracts/openapi.yaml) 在请求方法、媒体类型、字段和响应结构上是否一致？是否明确原始字节验签、重复键拒绝、回显 ID 匹配和时序以 Markdown 为准，且不把待审阅细节写成已确认决定？ [Consistency, Spec §FR-003, Spec §FR-006, Plan §Technical Context]
- [x] CHK003 是否明确要求确定结果、最小核实依据与待发通知一并提交，两种查单可读但不要求实际发起查询？是否写清原单重试或并发确认不新建通知 ID，重投不改 ID 和四项正文，投递故障不改支付结果？ [Clarity, Spec §FR-001–003, Spec §FR-007, Data Model §1]

## Requirement Clarity & Recovery Coverage

- [x] CHK004 是否区分确认及时收齐、确认已可靠保存与截止后才收齐，并明确末次及时收齐但晚保存时，超时不能抢先标记耗尽？ [Clarity, Spec §FR-006, Data Model §2, Quickstart §5]
- [x] CHK005 是否分别定义三个宕机窗口（首次发送前、Hub 收齐未保存、Mock 已保存未回复）及三类提交结果不明（支付确认、尝试登记、尝试结案）的恢复依据？是否写明结案结果与通知终态或下次时间必须一并提交，且旧尝试不能改写终态？ [Recovery Coverage, Spec §FR-002, Spec §FR-006, Spec §SC-002, Data Model §1–2, Quickstart §7]
- [x] CHK006 是否定义登记次数与实际发送次数、重启后使用原截止时间计算重试间隔，以及额度耗尽但实际发送为零的边界？ [Edge Case Coverage, Spec §FR-007, Spec §SC-003, Data Model §2, Quickstart §6]

## Security & Acceptance Criteria

- [x] CHK007 是否规定只向所属接入方预配置的回环地址投递、不经代理、不跟随重定向，并分别定义验签失败、订单错配和同 ID 异义的拒绝边界？是否明确首次接收与 Mock 处理效果一并可靠保存，并发重发或重启后不增加处理效果？ [Security Coverage, Spec §FR-004–006, Spec §SC-004, Data Model §3]
- [x] CHK008 是否为尝试登记、网络实发、Mock 处理效果和持久确认分别规定可独立观察的证据来源，并写清维护者可见信息与脱敏边界？本条只评审证据要求是否写清，不要求功能测试已可运行。 [Measurability, Spec §FR-008, Spec §SC-002–003, Quickstart §7–8]

## Notes

- 不明确或尚待讨论的条目保持未勾选，可加审阅意见。
- `/speckit.implement` 读取清单状态，不修改标记。内置的 [requirements.md](requirements.md) 由 `specify` 和 `clarify` 按独立流程维护。
