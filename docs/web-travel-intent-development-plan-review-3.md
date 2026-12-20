# 第三轮评审：Web 层差旅业务接入方案

评审对象（第二次修订后）：

- [web-business-adapter-development-plan.md](web-business-adapter-development-plan.md)（通用接缝方案，下称「接缝方案」）
- [web-travel-intent-development-plan.md](web-travel-intent-development-plan.md)（差旅专项方案，下称「差旅方案」）

前两轮评审：[第一轮](web-travel-intent-development-plan-review.md)、[第二轮](web-travel-intent-development-plan-review-2.md)。评审基线：`03996c2`，文档仍未提交。评审日期：2026-12-20。

**结论：第二轮的阻断问题已解决，没有新的阻断问题。** 轻量业务会话、事务外预计算加事务内判定、固定派生提示、版本拆分这四项修订都与代码一致。新发现的问题集中在两处：轻量会话和现有平台共用的资源，以及证据清理之后的读取路径。另外，方案的规模已经明显大于业务接入本身。我建议把证据清理和归档推迟到阶段 1 之后。

## 1. 第二轮意见的处理情况

| 第二轮意见 | 处理 | 说明 |
| --- | --- | --- |
| 2.1 全实例 32 个工作区上限 | 已采纳 | 接缝方案 §1.1 选择轻量会话，使用独立的创建、授权、盘点和回收分支，不进入普通工作区盘点，并按主体和实例分别设上限。阶段 0 验收要求连续创建超过 32 个业务会话后普通聊天和重启仍正常。文档还纠正了我上一轮的说法：启动盘点只在超过 32 个时才失败，恰好 32 个不会失败。 |
| 2.2 谁来核验业务结果 | 已采纳 | §3 规定执行器在关闭 Session 前预计算，只把有大小上限的结果和派生描述传给 `Finalize`；存储层在事务内核对 `end_seq == head`，由 `Completion` 判定终态，只有 `Succeeded` 才发布。 |
| 2.3 派生 Run 的提示词 | 已采纳 | 按 `capability_version` 注册固定的中性提示词，不复制用户原文；回放按可信的 Run 阶段屏蔽派生 Run 的 `user/message`。 |
| 2.4 版本命名和分组 | 已采纳 | `capability_version` 和 `schema_version` 分开定义；`conversation_id` 只用于页面分组，不是授权凭据，也不是模型上下文。 |

另外核对了一处：文档说「迟到的取消可能不改变 `Completion` 的终态，但仍阻断发布」。这与代码一致。状态为 `CancelRequested` 时，只要 Run 区间末尾是正常的 `model_stopped` 收尾，`Completion` 仍判为 `Succeeded`（[`internal/platform/run/completion.go:65-69`](../internal/platform/run/completion.go)）。所以「`Succeeded` 不保证有 `business_result`」这条契约是必要的。

## 2. 新发现的问题

### 2.1 证据清理后，现有的 Run 读取路径都会出错

接缝方案 §1.2 规定，证据保留期到期后删除原始事件，并预先把 `recorded_usage` 固化成快照，「历史读取走授权后的快照，不回扫已删除事件」。但现有读取路径全部实时从事件计算用量：

- `runUsage` 按 `web_runs` 的 `(before_seq, end_seq]` 读取事件并逐条累加。读不到事件就无法计算；读到的数量与 `run_id` 计数不一致，会返回 `ErrCorrupt`（[`internal/platform/storage/usage.go:55-66`](../internal/platform/storage/usage.go)）。
- 调用 `runUsage` 的地方包括：`GetRun`（`internal/platform/storage/runs.go:257`）、Run 列表（`run_list.go:80`）、Run 窗口（`run_window.go:79`）、历史（`history.go:64`），以及 `FinalizeRun` 本身（`completion.go:70`）。

文档只写了「走快照」，没有写出这些路径都要改。如果漏改其中一处，已归档会话的 `GET /runs/{rid}` 会返回 `500 internal_error`，因为 `ErrCorrupt` 映射到 500（[`cmd/web/runs.go:162-163`](../cmd/web/runs.go)），或者直接出错。

**建议：** 迁移里给 Run 增加「用量已固化」标记和快照列。`runUsage` 在开头检查这个标记，已固化就直接返回快照，不再读取事件。验收要覆盖上面每一条读取路径，以及 SSE 和事件回放读到已清理区间时的返回结果。

### 2.2 轻量会话的 trace 会占用普通聊天的租户 trace 配额

Web 使用带产物分配器的授权器（[`cmd/web/runtime.go:253`](../cmd/web/runtime.go)）。分配器的默认限额是：每个租户 100 个 Run、全实例 1000 个 Run，封存后保留 24 小时（[`internal/platform/session/trace_allocator.go:32-35`](../internal/platform/session/trace_allocator.go)）。按方案 A，每条业务消息有一个路由 Run，选定业务后还要派生一个子 Run，一条消息最多 2 个 Run。所以一个租户一天大约 50 条业务消息就会耗尽 trace 配额，之后这个租户的**普通聊天 Run 也会因为配额失败**。

接缝方案 §1.1 写了「每 Run 另配私有 0700 trace」「临时 trace/产物按执行回收」，但没有明确说明不走现有的 `TraceAllocator`。这与它自己的原则「耗尽只拦截新业务」相冲突。

**建议：** 写明轻量会话使用独立的 trace 目录，走 `Environment.TraceDir` 这条兼容路径，不经过分配器，执行结束后按 §1.1 的分配记录回收。也可以为业务单独建一个 `TraceAllocator` 实例。验收要加一条：用完业务配额后，同一租户的普通聊天仍能执行。

### 2.3 事务内的授权核对需要 Mock 单据记录也存在同一个数据库里

接缝方案 §3 要求在终态事务内重新核对「可在本事务确认的当前授权/版本」，并说明首版 Mock 应该能通过事务内的可信记录确认。现在的 Mock 单据和材料来自 Go 代码里的 fixtures（`expense.MaterialSource` 的实现），数据库里没有对应的表。§4 的迁移清单也没有列出 Mock 单据目录或授权记录。

**建议：** 迁移草案增加一张 Mock 单据授权表，至少包含主体、`case_id`、材料版本和规则版本。单据选择接口、路由时的 `Resolve` 和事务内的核对都读这张表；材料正文仍然可以来自 fixtures。否则「事务内确认授权」在首版里无法实现。

### 2.4 预计算失败、但 Run 判为成功时，页面没有可显示的结果

按 §3 的规定，预计算超时或出错时，只把空结果交给 `Finalize`；如果 `Completion` 判为 `Succeeded`，这个 Run 就是成功状态但没有 `business_result`。§4 又规定前端「不得推断卡片或子任务」。结果是用户看到任务已成功，却什么都没得到，也没有提示原因。撤权和取消导致的同类情况也一样。

**建议：** 契约增加一个通用的安全结果，例如 `kind: "unavailable"`，`data` 只带原因码，比如 `precheck_failed`、`authorization_changed`、`canceled`。它不包含任何业务内容，不需要核验即可写入，页面据此提示用户重新发起。验收要覆盖每种原因码。

### 2.5 （次要）执行器需要拿到 `before_seq`

预计算必须使用与 `web_runs.before_seq` 相同的起点，否则 `Finalize` 里的区间核对会失败。但 `ClaimedRun` 现在只有 `SessionID`、`Owner`、`WorkDir`、`Model`、`Prompt` 和 `Binding`（[`internal/platform/storage/queue.go:23-30`](../internal/platform/storage/queue.go)）。执行器只在使用产物分配器时才通过 `owned.Head` 取过一次 head（`executor.go:416`）。建议把 `BeforeSeq` 加进 `ClaimedRun`，并写进迁移和契约说明。

## 3. 规模建议：证据清理和归档推迟到阶段 1 之后

修订版为了解决容量问题，在阶段 0–1 里加入了一整套会话生命周期子系统：

- 证据保留期、历史保留期，以及空会话超时这三类 TTL；
- 受锁的归档转换和可重入的清理；
- 用量快照的固化；
- 「证据已过期」时回放返回什么；
- 孤儿目录的盘点。

这部分的复杂度已经超过酒店和报销两个适配器本身，2.1 的问题也全部出在这里。

其实方案 §1.1 已经保证了「轻量会话耗尽只拦截新业务」。只要独立的按主体上限和实例上限是硬上限，**不做清理也不会影响普通聊天和重启**，这正是第二轮阻断问题要求的底线。阶段 1 用的是 Mock 数据加独立测试库，达到上限时拒绝新的业务请求是可以接受的。

**建议：**

- 阶段 0–1 只做：轻量会话的独立创建、授权、启动盘点，独立硬上限，以及按执行回收临时目录和 trace（2.2）。
- 证据清理、归档、用量快照（2.1）和保留期 TTL 放到阶段 3 之后、阶段 4 之前单独评审。因为阶段 4 的冻结快照和审计本来就要独立保留，届时一起设计更合适。
- 阶段 0 的容量验收保留「超过 32 个业务会话后普通聊天和重启正常」，「清理后仍可读卡片」这一条移到后续阶段。

代价是：在后续阶段完成之前，业务记录只增不减，测试环境需要手动重置或调高业务上限。好处是阶段 1 不用改动现有的用量读取路径，迁移草案也会小很多。

## 4. 核对过、与代码一致的修订

- 启动盘点按 `limit+1` 行查询，超过上限才返回 `ErrQuota`（[`internal/platform/storage/startup_workspaces.go:44-57`](../internal/platform/storage/startup_workspaces.go)），文档的纠正是正确的。
- 普通会话的授权会通过 `manager.ReadyWorkspace` 核对 workspace journal（[`internal/platform/executor/authorization.go:99-102`](../internal/platform/executor/authorization.go)）。轻量会话不生成 journal，所以「独立授权分支」是必需的，文档也这样写了。
- 删除事件不会违反外键：`web_events` 引用 `web_runs` 和 `web_sessions`，没有反向引用（`internal/platform/storage/migrations/001.sql:43-51`）。只要会话行和 Run 行保留，清理事件在结构上可行。
- 派生 Run 的 `claim.Prompt` 非空要求（`executor.go:169`）已经由固定提示词满足。

## 5. 建议的处理顺序

1. 决定是否采纳第 3 节的规模建议。如果采纳，从阶段 0–1 的范围和验收清单里移出证据清理和归档，2.1 随之推迟。
2. 在接缝方案 §1.1 写明 trace 不走共享分配器（2.2），并补上对应的验收。
3. 迁移草案补上 Mock 单据授权表（2.3）和 `ClaimedRun.BeforeSeq`（2.5）。
4. 契约增加 `unavailable` 安全结果（2.4）。
