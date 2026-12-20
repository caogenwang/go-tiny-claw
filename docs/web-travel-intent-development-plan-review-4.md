# 第四轮评审：Web 层差旅业务接入方案

评审对象（第三次修订后）：

- [web-business-adapter-development-plan.md](web-business-adapter-development-plan.md)（通用接缝方案，下称「接缝方案」）
- [web-travel-intent-development-plan.md](web-travel-intent-development-plan.md)（差旅专项方案，下称「差旅方案」）

前几轮评审：[第一轮](web-travel-intent-development-plan-review.md)、[第二轮](web-travel-intent-development-plan-review-2.md)、[第三轮](web-travel-intent-development-plan-review-3.md)。评审基线：`03996c2`，文档仍未提交。评审日期：2026-12-20。

**结论：第三轮意见全部采纳，没有新的阻断或重要问题，方案可以进入阶段 0。** 下面三处建议在阶段 0 的契约里写明，不需要再修订一轮方案。

## 1. 第三轮意见的处理情况

| 第三轮意见 | 处理 | 说明 |
| --- | --- | --- |
| 2.1 证据清理后读取路径出错 | 已采纳（推迟） | 阶段 0–3 不清理数据库证据，`recorded_usage` 仍从事件计算。用量固化和归档放到阶段 3 之后单独评审，并列出必须覆盖的读取路径：`GetRun`、`ListRuns`、`RunWindow`、`HistoryPage`、`RunUsage`、`FinalizeRun`，以及 SSE 和游标重连。 |
| 2.2 trace 挤占普通聊天配额 | 已采纳 | 业务 Run 走 `Environment.TraceDir` 的独立目录；传给 Harness 的是不写盘的 `TraceOutput`，再用一个拒绝写入的 `SpillOutput` 防止输出落进默认目录。验收要求同租户的普通聊天在业务配额耗尽后仍能执行。 |
| 2.3 事务内授权缺少同库记录 | 已采纳 | 新增同库的 Mock 授权表，包含资源键、材料版本、规则版本和单调递增的授权版本。材料正文仍来自 fixtures。 |
| 2.4 成功但无结果时页面空白 | 已采纳 | 新增平台生成的 `unavailable` 结果，原因码有三种，并规定了优先级；`Failed`、`Interrupted`、`Canceled` 的 Run 不写这个结果。 |
| 2.5 `before_seq` | 已采纳 | 复用领取事务里写入的 `before_seq`，通过内部的 `ClaimedRun.BeforeSeq` 传给执行器，不新增列。 |
| 第 3 节规模建议 | 已采纳 | 生命周期设计移到阶段 3 之后、阶段 4 之前，阶段 1 的迁移明确不包含归档、TTL 和用量快照。 |

**更正上一轮的一个数字。** 第三轮我按每租户 100 个 Run 估算，说「一天约 50 条业务消息就会耗尽 trace 配额」。修订版指出，分配器同时按租户字节限制容量：`256 MiB / 32 MiB` 等于 8 个保留分配（[`internal/platform/session/trace_allocator.go:289-290`](../internal/platform/session/trace_allocator.go)），封存后保留 24 小时。所以实际情况更严重：每条业务消息最多 2 个 Run，一个租户约 4 条业务消息就会耗尽配额。结论不变，即业务 Run 不能走共享分配器，修订版已经这样处理。

修订版里新写的几处代码事实我都核对过：

- `ClaimNext` 在领取事务中写入 `before_seq = s.head`（[`internal/platform/storage/queue.go:93`](../internal/platform/storage/queue.go)）。
- `SpillOutput` 返回错误时，工具结果被标为错误，只带截断后的预览（[`internal/tools/spill.go:51-56`](../internal/tools/spill.go)、[`internal/tools/registry.go:194-196`](../internal/tools/registry.go)）。`committedResult` 会跳过错误回执，所以截断的预览不会被当成完整证据。
- 使用 `OpenSession` 时，`VerificationPlan` 按远端规则校验，也就是不允许使用 `File`。这与方案中「远端 Session 不用 `File`」一致。

## 2. 建议在阶段 0 契约中写明的点

### 2.1 轻量会话的启动盘点只能扫描有界的集合

阶段 0–3 不清理数据库记录，所以业务会话会一直增加，直到碰到实例硬上限。现在的 `StartupWorkspaces` 会把 `web_sessions` 全表计入上限（[`internal/platform/storage/startup_workspaces.go:44`](../internal/platform/storage/startup_workspaces.go)，查询没有按会话类型过滤）。接缝方案已经要求给轻量会话单独做盘点分支，但没有写它扫描什么。

如果轻量分支也逐个盘点所有历史业务会话，等于把第二轮的阻断问题换了个位置：启动是否成功取决于历史记录总数。

**建议：** 契约里写明两点。第一，普通盘点查询按会话类型排除轻量行。第二，轻量分支只盘点未终结的 Run 和尚未回收的临时目录与 trace 分配。这个集合的大小受执行并发上限约束，与历史记录数无关。实例的「持久记录硬上限」只用于创建时的准入判断，不参与启动盘点。§6 容量验收里的「重启后既有业务仍可读」可以补一句：在业务记录达到实例上限时重启，服务也能正常启动。

### 2.2 授权记录的加锁顺序

接缝方案 §4 要求「终态和撤权/改版通过同一授权记录串行」。`FinalizeRun` 已经按 `queue_guard → session → run` 的顺序加锁（[`internal/platform/storage/completion.go:39-51`](../internal/platform/storage/completion.go)），授权记录应该最后锁。撤权或改版的事务只锁授权记录，不要反过来去锁 Run 或会话，例如撤权时顺手取消进行中的 Run。否则两个事务按相反顺序加锁，会形成死锁。如果以后需要「撤权即取消」，应该另开一个事务，按标准顺序加锁。

建议把这条加锁顺序写进迁移草案，并补一条并发测试：撤权与 `Finalize` 同时发生时，两者都能结束，并且不会发布旧授权下的结果。

### 2.3 路由阶段的授权失败用哪个原因码

`unavailable.authorization_changed` 的定义是「终态发布前确认授权撤销或版本已变」。但路由 Run 在 `Resolve` 阶段就可能失败：用户提交的 `selection_ref` 从来没有被授权过，或者已经失效。这不是「变化」，文档没有说这种情况用哪个原因码。

**建议：** 二选一写进契约。一种是统一用 `authorization_changed`，好处是从结果上看不出单据是否存在，文案改成「所选资料不可用，请刷新后重新选择」。另一种是由路由返回 `needs_input`，提示重新选单。两种都不会泄露单据是否存在，我倾向于前者，因为原因码少一个。

## 3. 文档可读性（次要）

接缝方案 §1.1、§3 和 §4 的段落密度很高。一段话里往往同时包含决策、约束、例外和验收条件，阶段 0 的实现者很难从中提取出明确的接口和检查项。

建议阶段 0 的第一个交付物是一份简短的契约清单，从方案里摘出来即可：新的数据库列和表、`ClaimedRun` 和 `Finalize` 的签名变化、`business_result` 的类型定义、限额参数表。方案本身保留为设计依据。

## 4. 建议的下一步

1. 把第 2 节的三点写进阶段 0 的契约清单，不需要再修订方案。
2. 按接缝方案 §5 开始阶段 0。先做的两项技术验证是：轻量会话的容量和重启，以及执行器按能力放行工具实例。
3. 阶段 1 开始前，提交迁移草案审批，并说明只在独立测试库执行。
