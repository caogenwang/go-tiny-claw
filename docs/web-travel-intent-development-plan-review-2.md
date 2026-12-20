# 第二轮评审：Web 层差旅业务接入方案

评审对象（修订后）：

- [web-business-adapter-development-plan.md](web-business-adapter-development-plan.md)（通用接缝方案，下称「接缝方案」）
- [web-travel-intent-development-plan.md](web-travel-intent-development-plan.md)（差旅专项方案，下称「差旅方案」）

上一轮评审：[web-travel-intent-development-plan-review.md](web-travel-intent-development-plan-review.md)。评审基线：`03996c2`，两份文档仍未提交。评审日期：2026-12-20。

**结论：上一轮的意见都已采纳，但修订引入了一个阻断问题。** 为了隔离模型历史，修订版改为「每次用户提交新建一个业务会话」。现有平台对整个实例最多只允许 32 个工作区，有执行记录的会话又不能删除。按这个设计，全实例累计 32 条业务消息之后，所有用户都无法再创建任何会话，包括普通聊天；服务重启时还会直接启动失败。会话策略需要在阶段 0 重新决定。另有两处接缝需要写明：终态事务里谁来核验业务结果，以及派生 Run 的提示词从哪里来。

## 1. 上一轮意见的处理情况

| 上一轮意见 | 处理 | 说明 |
| --- | --- | --- |
| 1.1 执行器只放行 `read_file` | 已采纳 | 接缝方案 §2 写明：按 `(capability, version)` 冻结工厂，每个 Run 只构造一次工具实例并逐一比对身份，平台门禁与适配器白名单取交集，普通聊天保持原路径。 |
| 1.2 普通聊天和业务共享模型历史 | 已采纳，但引入新问题 | 选择了独立业务会话，并且每次提交新建一个。见本文 2.1。 |
| 1.3 酒店查询由模型填写 | 已采纳 | 差旅方案 §2.1 新增 `BoundBusiness`，工具只接受 `{}`，核验时比对绑定查询，CLI 装配保留不变。 |
| 1.4 阶段 1 需要迁移 | 已采纳 | 接缝方案 §4 列出迁移内容、回退方式，审批节点提前到阶段 1 之前。 |
| 1.5 无 Harness 的终态 | 已采纳 | 选择方案 A：路由作为零工具 Harness Run，在终态事务中派生子 Run。父子唯一键、预算拆分、根截止时间和取消竞争都有约束。 |
| §2 实施细节 | 已采纳 | 包括按能力注入 `VerificationPlan`、按 Run 关闭预览、按 `(before_seq, end_seq]` 区间取证、archtest 扩展到 `internal/platform`、前端改为「新增」卡片注册、同步更新 `Snapshot.Validate`。 |
| §3 两份文档不一致 | 已采纳 | 差旅方案只使用 `business_*` 字段，阶段编号直接引用接缝方案的 0–4。 |

## 2. 新发现的问题

### 2.1 （阻断）「每次提交新建会话」会撞上全实例 32 个工作区的硬上限

接缝方案 §1 和差旅方案 §1 都规定：每条用户消息（包括补问回复）创建一个新的业务会话，并且不默认删除已执行的记录。现有平台在三处不允许这样做：

- **创建上限是全实例共享的 32 个，不按用户计算。** `workspace.DefaultLimits()` 写死 `MaxWorkspaces: 32`，`MaxManagedBytes / MaxWorkspaceBytes` 算下来也是 32（[`internal/platform/session/copy.go:23-24`](../internal/platform/session/copy.go)）。创建会话时达到上限就返回 `ErrQuota`（[`internal/platform/session/workspace.go:252`](../internal/platform/session/workspace.go)）。Web 装配直接使用这组默认值（[`cmd/web/runtime.go:183`](../cmd/web/runtime.go)），没有配置项可以调整。
- **重启时会话数超过上限会导致启动失败。** 启动时按同一个上限盘点数据库里所有会话，超出就返回 `ErrQuota`（[`internal/platform/storage/startup_workspaces.go:17`](../internal/platform/storage/startup_workspaces.go)、`startup_workspaces.go:56-57`，调用处在 `cmd/web/runtime.go:205`）。
- **有执行记录的会话不能删除。** 删除前的检查要求 `head == 1`，并且没有恢复标记和语料（[`internal/platform/storage/session_delete.go:39-41`](../internal/platform/storage/session_delete.go)）。跑过 Run 的业务会话永远无法回收。

后果是：全实例累计 32 条业务消息之后，所有用户都不能再新建会话，普通聊天也一样。接缝方案 §1 说「专用会话照常计入主体资源限额」，但实际上平台没有按主体计算的会话限额，只有这个全局上限。

**建议：** 阶段 0 先在下面几种做法里选一种，写进契约和迁移草案：

- **方案 1：轻量业务会话。** 业务会话不分配受管工作区：路由 Run 没有工具，酒店和报销工具也不读写文件。为它单独设一个按主体计算的上限和保留期；超过保留期后清理会话事件，同时保留已持久化的 `business_result` 和用量。代价是：执行器和 `validateEnvironment` 目前要求 `WorkDir` 是一个 0700 的目录（[`internal/platform/executor/executor.go:486-501`](../internal/platform/executor/executor.go)），需要为这类会话提供一个空的专用目录；清理事件以后，「稍晚按原区间复核」只能在保留期内做。
- **方案 2：一个业务对话共用一个会话。** 把同一条补问链（共享 `context_version` 的几次提交）放进同一个业务会话，不再每条消息新建；换业务或开始新话题时才新建。代价是同一条链内的路由 Run 和子 Run 会互相看到历史。同一个主体、同一个业务的上下文共享风险较低，但仍要验证不会跨业务串用。这个方案只是降低会话增长速度，不能替代清理机制。
- **方案 3：调整全局上限。** 把 `MaxWorkspaces` 改成可配置，并新增按主体计算的会话配额。这会改动平台既有的容量和启动契约，需要单独评审。

我建议以方案 1 为主，并在阶段 0 加一个容量验收：在测试库里连续创建超过 32 个业务会话后，普通聊天仍能新建会话，服务重启也能成功。

### 2.2 终态事务里由谁核验业务结果，文档没有写

接缝方案 §3 要求：路由 Run 的终态、草稿或公开结果、子任务入队在同一个终态事务里确认。但 Run 的终态是在 `FinalizeRun` 事务内部才确定的（[`internal/platform/storage/completion.go:59-79`](../internal/platform/storage/completion.go)）：它在加锁后读取 `before_seq` 和会话 `head`，调用 `Completion` 算出 `Succeeded`、`Failed` 或 `Interrupted`。而执行器调用 `Finalize` 之前已经关闭了 Session，现有 `Repository.Finalize` 也只接收 `CompletionEvidence`（`executor.go:48`、`executor.go:271`）。

所以必须决定 `Verify` 在哪里运行：

- **事务外预先计算。** 执行器在关闭 Session 之前，从本 Run 区间算出业务结果，连同区间 `(before, end]` 一起传给 `Finalize`。存储层在事务内检查 `end == head`，并且只在 `Completion` 返回 `Succeeded` 时才写入结果、派生子 Run。
- **事务内回调。** 存储层在事务里读取区间事件，调用纯函数形式的 `Verify`。这样存储层要依赖适配器接口；`Verify` 和 `Project` 必须保证没有 I/O、执行时间有上限，否则会拉长持锁时间。

我建议采用第一种。验收要覆盖：结果已经算出、但 `Completion` 判定为 `Failed` 或 `Interrupted` 时，不写卡片，也不派生子 Run。

### 2.3 派生 Run 的提示词没有定义，而且它会出现在公开回放里

执行器要求 `claim.Prompt` 非空（`executor.go:169`），并把它作为本次 Run 的用户消息写入 Session。公开回放会原样投影 `user/message` 的正文（[`internal/platform/replay/project.go:107-109`](../internal/platform/replay/project.go)）。两份文档只说子任务「沿用同一主体、专用会话、版本化绑定输入」，没有说明子 Run 的提示词是什么。

如果服务端生成一段指令作为子 Run 的提示词，它在公开历史里会显示成用户说过的话。如果复制用户原文，子 Run 又会重新获得自由文本，与「宿主绑定查询」的设计矛盾。

**建议：** 契约里规定，子 Run 使用按能力版本固定的服务端提示词，例如「按宿主绑定条件执行本次只读任务」，并且不包含用户文本。回放对派生 Run 的 `user/message` 要么屏蔽，要么标注为系统任务。补一条验收：公开历史里不出现服务端生成的提示词冒充用户发言。

### 2.4 （次要）版本命名和页面分组

- 接缝方案的注册表以 `(capability, version)` 为键，DTO 里又有 `schema_version`。差旅方案的示例是 `"capability":"hotel","schema_version":1`，没有体现能力版本。建议写明两者的关系：要么 DTO 同时返回能力版本，要么规定 `schema_version` 就是能力版本。
- 「页面可把多次业务请求呈现为连续对话」需要一个分组键。按现在的设计每条消息是一个独立会话，只有补问链能通过 `context_version` 关联起来。如果采用 2.1 的方案 2，这个问题会一并解决；否则要给业务会话增加一个对话 ID，并写进迁移。

## 3. 核对过、与代码一致的修订

- 现有 `tool/result` 投影不含输出正文（`project.go:143-157`），差旅方案 §3 的表述准确。
- 路由 Run 零工具可以直接通过现有 `validateEnvironment`：允许不注册工具。
- 会话 FIFO 和执行器的 `active[SessionID]`（`executor.go:177`）保证子 Run 不会和父 Run 并发执行。Worker 的 `transition` 锁在父 Run 提交终态之前不会领取新任务（`executor.go:256-262`），父子同一会话的排队顺序可以成立。
- 空语料会话不需要语料授权（[`cmd/web/runs.go:87-92`](../cmd/web/runs.go)），「不挂载普通聊天语料」的业务会话能通过提交前的授权检查。
- `expense.Business` 已由宿主绑定 `Scope`，差旅方案 §2.2 复用它是成立的。

## 4. 建议的处理顺序

1. 阶段 0 首先决定会话策略（2.1），把容量验收加进接缝方案 §6，再继续做工具准入和会话隔离的技术验证。
2. 在接缝方案 §3 补上 `Finalize` 的接缝（2.2）和子 Run 提示词的规则（2.3）。
3. 迁移草案根据 2.1 的选择补充保留期或对话 ID 字段，同时统一版本字段的命名（2.4）。
