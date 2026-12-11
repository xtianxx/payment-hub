# Quickstart: Mock 全额退款验证指南

本文件是 Mock 全额退款的本地验收入口。命令示例不是通过证据；验收以当次报告的实际用例结果和资源回收记录为准。

首次体验请先看 [Mock 支付与全额退款：演示与验收](../../docs/mock-refund-demo-guide.md)；本文保留完整的数据库、故障恢复和镜像验收要求。

## 准备和运行

1. 使用仓库 `go.mod` 固定的 Go 版本（当前 1.27.5），准备隔离的本机 PostgreSQL，不挂靠共享或生产库。复用 CI 的数据库启动器：迁移到本分支最新版本，创建独立测试库，只清理本次拥有的资源。不要在输出记录 DSN、密钥或原始响应正文。
2. 用仓库现有入口执行，启动器在一批 `go test -json` 中核对七项退款必需用例的包绑定和通过结果：

   ```bash
   root="$(mktemp -d "${TMPDIR:-/tmp}/payment-hub-refund.XXXXXX")"
   python3 -B scripts/check-db-foundation.py \
     --go "$(command -v go)" --cache-dir "$root" \
     --download-modules --prepare-images --cleanup-owned-resources \
     --artifact-root "$root/artifacts"
   ```

   迁移回退验收固定使用 `74fc63f9b8110bb363e39cf0a081ea7669a7b662`。启动器可从本地已有 Git 对象准备临时独立检出；如果浅克隆没有该对象，须显式提供该 SHA 的干净检出目录（`--refund-baseline-root /absolute/path` 或 `PAYMENT_HUB_REFUND_BASELINE_ROOT`），Git 对象不会联网补取，也不会用当前源码替代。预先供应的目录不会被启动器删除。使用 `--download-modules` 时，启动器在核对固定 SHA 与干净状态后，会用受控 HTTPS/sumdb 为旧基线自身的 `go.mod`/`go.sum` 预取模块；预取使用同源私有副本，不写存活检出，随后仍以离线 `GOPROXY=off` 执行 `go -C <旧检出> build -mod=readonly`。未加该开关时不联网，缺模块即失败。

3. 开发时先在启动器准备好的隔离环境定向运行下列用例，核对目标实际运行且未跳过。旧的 `PAYMENT_HUB_TEST_DATABASE_URL` 只供原验收库，不能作为退款连接的回退配置：

   ```bash
   go test -mod=readonly -race -tags=integration -count=1 -p=1 -v \
     ./internal/postgres ./internal/mock ./tests \
     -run '^TestRefund(Schema|Basic|Concurrency|MockTerminalEvidence|Recovery|LateRequest)$'
   ```

   普通退款用例使用 `PAYMENT_HUB_REFUND_TEST_DATABASE_URL` 和 `PAYMENT_HUB_REFUND_TEST_ROLE`，分别指向 `payment_hub_refund_<run_id>` 和 `payment_hub_refund_run_<run_id>`。库名和角色须与启动器的 `PAYMENT_HUB_TEST_RUN_ID` 对应。迁移恢复另用 `payment_hub_refund_migration_<run_id>`：`PAYMENT_HUB_REFUND_MIGRATION_TEST_DATABASE_URL` 仅供迁移验收夹具维护，Hub 只接收由 `PAYMENT_HUB_REFUND_MIGRATION_TEST_RUNTIME_DATABASE_URL` 提供的受限连接。不要把连接值写入命令记录、报告或日志。

4. 测试夹具从两个真实 Hub 进程调用[退款入口](contracts/http-api.md)，独立查库并记录 `Hub 登记次数 / Mock 发起次数 / Mock 查询次数 / Mock 持久效果`。用受控屏障精确卡住阶段，避免用睡眠推测顺序。开发阶段只跑受影响项；交付前执行适用回归和仓库 CI 门禁。

5. 验收时检查 `db-foundation.json`：`tests.required_test_results` 中七项退款用例均为 `pass`；原库 `tests.fixture_rowcounts` 为 `[0, 0, 0]`；`refund.cleanup` 中普通库、迁移库及运行角色分别确认不存在。取消或失败时也应核对退款资源是否已回收，不能用容器销毁代替；原库三表断言如未执行须明确记录。

   | 包 | 必须实际运行并通过 |
   |---|---|
   | `payment-hub/internal/postgres` | `TestRefundSchema` |
   | `payment-hub/internal/mock` | `TestRefundMockTerminalEvidence` |
   | `payment-hub/tests` | `TestRefundBasic`、`TestRefundConcurrency`、`TestRefundRecovery`、`TestRefundLateRequest`、`TestRefundMigrationRecovery` |

   `TestRefundMigrationRecovery` 依赖启动器生成并校验的固定基线二进制，以及从已验证迁移镜像提取并校验的 Goose，应通过第 2 步运行。Goose 只在迁移场景库运行，启动器结束时回收临时工具。

6. 按 [CI 工作流](../../.github/workflows/ci.yml) 验证 `linux/amd64` 配对镜像。新缓存可用 `CGO_ENABLED=1 GOMAXPROCS=2 python3 -B scripts/build-images.py --go "$(command -v go)" --cache-dir "$root/images" --artifact-root "$root/images/artifacts" --prepare-inputs`。检查 `build-execution.json` 和 `validation/*/images.json` 的结果及清理状态。未提交工作区的本地构建与运行验收不等于 CI 的镜像交接预检；后者要求干净提交和专用 Docker daemon，不是发布或部署许可。

## 必须观察到的结果

| 验收 | 控制动作及证据 |
|---|---|
| 金额、归属、空结果 | 成功用例按单号查回同一 ID，核对原支付整数分及币种；覆盖支付金额上下界、指定额外金额/币种的拒绝。用不同接入方构造相同单号及无记录，核对无记录不调用 Mock，复合冲突不泄露目标。 |
| 同单号及不同单号并发 | 两个 Hub 经门控同时发起，成功用例两类都应看到登记、发起、持久效果各 1；不同单号的输家不占号。用绕过业务入口的约束测试确认数据库兜底。 |
| 跨原支付争用同单号 | 同一接入方从两个 Hub 用同一单号指向两笔不同支付。只登记一个赢家；输家读取已提交的绑定后返回冲突，不发起 Mock；独立查库核对失败方的原支付无退款记录。 |
| 先登记后副作用 | 在登记提交后、Mock 调用前让 A 退出；B 查回原 ID 与 `UNKNOWN`，拒绝新单不占号，发起与效果均为 0。对照注入「实际提交但回执丢失」和「实际回滚但无法确认结果」：前者读回原记录也不能调用 Mock；后者当次同样不得调用 Mock，独立查库应无登记。 |
| 迟到失败封存 | 在 Mock 持久保存 `R-001` 的 `FAILED` 后、Hub 保存终态前卡住流程，由 B 提交 `R-002` 并验证拒绝且不占号。放开流程并独立查库确认 Hub 持久 `FAILED` 后，先释放携带原 Hub 退款 ID、按测试指令本可成功的迟到 Mock 调用；此时新单尚未成功，必须读回原失败，独立查库确认原支付的持久退款效果为 0。随后主动重提 `R-002` 并使其成功，确认持久效果恰为 1 且只归属于 `R-002`。迟到注入是 Mock 层故障夹具，不是 Hub 再次发起。 |
| 确认门槛 | 在同一对 Hub 上，用私有测试控制分别向同步发起和只读查询注入四字段逐项错配或缺失、不确定结果及查无交易对照，独立查库证明没有确认或新增持久效果。单独注入四字段匹配但未封存的 `FAILED` 候选，验证原单仍是 `UNKNOWN`，另一 Hub 拒绝新单且不占号、不发起 Mock。已确认终态直返，条件更新测试确认迟到结果不能覆盖终态。 |
| 两类响应丢失 | 分别丢掉接入方响应、以及 Mock 已入库但 Hub 尚未确认时的响应；从另一 Hub 查回同一 ID。已确认退款查询不叫 Mock；未知查询在主处理仍有效时只读尝试一次，不再次发起，两类成功场景各只有一次持久效果。 |
| 主处理与收尾边界 | 双 Hub 用例在查到 `UNKNOWN` 后、开始核实前取消 HTTP 请求，以服务端 `MOCK_REFUND_UNAVAILABLE` 记录确认处理已结束，再释放门控；核对 Mock 查询为零、原单未确认、另一 Hub 拒绝新单。领域和契约用例另检查还能返回响应时的 `UNKNOWN` 与问题代码、有界共享收尾，以及及时与迟到的确定证据；不把未核实当作查无交易。 |
| 迁移失败或回执未交付 | 在迁移场景库分别制造真实 Goose 未应用和已前向应用的结果，模拟两次回执均未交付。先核对账本、退款结构和已存在支付的快照，才决定是否前向重试、是否启动新版；已应用不重复迁移。夹具不手改账本、不清库、不自动向下迁移，也不代表正式环境已获发布批准。 |
| 旧版不兼容与恢复 | 在已完成退款迁移的隔离库保留样例成功、明确失败和未知退款，以基线 `74fc63f` 启动候选进程，确认它因不识别新迁移而拒绝启动；不切换、不改迁移记录、不删数据或约束。用兼容版本模拟前向恢复，比较迁移记录、退款登记、Mock 终态和防重约束；同单号重试仍返回原退款，针对仍受限制的支付换新号仍被拒、不占号，不增加 Mock 发起或持久效果。仅在明确指定且验证兼容的候选旧版存在时，增补成功切回验收。 |

实现者提供实际命令、退出状态和脱敏输出；验收者按[退款评审清单](checklists/refund-review.md)核对进程身份、故障触发、真实用例运行和独立数据库事实。不以本地验收替代远端 `CI gate` 或 `Paired image acceptance (linux/amd64)`；未覆盖真实资金、生产可用性、自动补偿或长期压测。
