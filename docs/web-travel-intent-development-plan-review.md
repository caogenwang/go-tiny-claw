# 评审：Web 层差旅业务接入方案

评审对象：

- [web-travel-intent-development-plan.md](web-travel-intent-development-plan.md)（差旅专用方案，下称「差旅方案」）
- [web-business-adapter-development-plan.md](web-business-adapter-development-plan.md)（通用接缝方案，下称「接缝方案」）。差旅方案声明以它为准，所以一并评审。

评审基线：`03996c2`，两份文档都还没有提交。评审日期：2026-12-20。

**结论：方向可行，但阶段 0 低估了平台层的改动量。** 两份文档已经识别出路由用量记账、无 Harness 的终态和预览泄露这三个难点，判断与代码一致。下面几处还没写到：

- Web 执行器目前在代码里硬性只允许 `read_file`，会直接拒绝差旅工具。
- 同一会话里，普通聊天和业务 Run 会共享模型历史。
- 酒店工具的查询参数仍由模型填写，宿主没有绑定。
- 阶段 1 已经需要数据库迁移。

这些点都会影响阶段 0 的契约设计，建议先补进文档，再开始实现。

## 1. 必须在阶段 0 解决的问题

### 1.1 Web 执行器会拒绝所有差旅工具，文档没有说明怎么放开

[`validateEnvironment`](../internal/platform/executor/executor.go) 对 `Authorize` 返回的 `Business` 有三条硬限制：

- 工具多于 1 个就返回 `ErrConfig`（`executor.go:525`）。
- 唯一允许的工具必须名为 `read_file`，且两处都声明为只读（`executor.go:529`）。
- 不管业务自带什么 Policy，都会被替换成「只允许受限 `read_file`」（`executor.go:534`）。

`hotel.Business` 注册的是 `search_hotel_offers`，`expense.Business` 注册了两个工具，两者都过不了这道检查。即使过了，工具调用也会被替换后的 Policy 拒绝。`Environment` 的注释还写明「名称和元数据检查不能证明任意工具实现安全」（`executor.go:51-54`）。

接缝方案只写了「平台执行器可增加通用扩展点」。这里改的是 Web 唯一的工具安全边界，扩展点的设计要写清楚。

**建议：** 阶段 0 写明新的放行规则。例如能力注册表在启动时冻结每个能力的工具实例集合，执行器按 `(能力 ID, 版本)` 取出这组实例，再与 `Business.Tools()` 返回的实例逐个比对身份，而不是只比名字。Policy 使用该能力自己的白名单（`travelrun.ReadOnlyPolicy`），不再统一覆盖成 `read_file`。普通聊天仍走现有分支。验收要包括：伪造同名工具、多注册一个工具、`EnableSubagent=true` 都会被拒绝。

### 1.2 同一会话里，普通聊天和业务 Run 共享模型历史

两份文档都假设一个 Web 会话里可以交替出现普通聊天和业务任务，也都要求路由「不传任意聊天历史」、OCR 和回执「不进入公开历史」。但路由之后的垂类 Harness Run 并不受这个约束：

- 执行器用同一个 Session 续跑（`executor.go:413`，`resumed=true`）。引擎每轮从这个 Session 取最近 20 条消息作为上下文（[`internal/engine/loop.go:36`](../internal/engine/loop.go)、`loop.go:321`），其中包括之前普通聊天的内容和其他业务 Run 的工具回执。
- 反方向的问题更严重。报销 Run 的 `get_expense_materials` 回执（模拟 OCR 原文）会写进 Session。之后在同一会话里发一条普通聊天，模型能看到这段原文，可以把它复述进普通回复。普通回复的 assistant 正文属于公开回放内容（[`internal/platform/replay/project.go:111-142`](../internal/platform/replay/project.go)）。所以「OCR 不进入公开历史」只靠投影控制是守不住的。

**建议：** 阶段 0 在下面两种做法里选一种并写进契约：

- **业务 Run 使用独立会话。** 进入业务助手模式时，由服务端创建或绑定专用会话，不和普通聊天混用。代价是会话列表、配额、删除流程要处理这种会话。
- **保持共享会话，但隔离上下文。** 这需要内核按 Run 裁剪历史，会触碰 `internal/engine` 和 `internal/session`，与「不改 Agent Loop」的约束冲突。

我建议选第一种。验收要包括：普通聊天在业务 Run 之后看不到回执正文，业务 Run 看不到之前的聊天内容。

### 1.3 酒店工具的查询仍由模型填写，宿主没有绑定

差旅方案 §2.1 要求「酒店工具接收的查询必须与这个已校验范围一致，不能在第二次模型调用里改日期、预算、城市或人数」。接缝方案 §2.1 也说 `BuildReadBusiness` 要保证「酒店查询不能偏离绑定条件」，同时又说复用 `hotel.Business`。

现有代码做不到这一点：

- `hotel.Business(source, now)` 不接收已绑定的查询（[`internal/travel/hotel/business.go:23`](../internal/travel/hotel/business.go)）。`searchTool.Execute` 直接解析模型给出的 `SearchQuery`（`business.go:81-86`），`Validate` 只核对回执与本次调用参数是否一致，不与宿主条件比较。
- 酒店提示词还要求模型自己补问缺项、自己换算日期和金额（`business.go:31-34`）。在 Web 方案里，这些工作已经交给路由加服务端归一化。两边同时做，补问结果会出现两个来源。

报销侧没有这个问题：`expense.Business` 接收宿主绑定的 `Scope`，工具参数只能是 `{}`。

**建议：** 酒店包新增一个绑定查询的装配，例如 `BoundBusiness(source, now, query SearchQuery)`。工具参数改成空对象，或要求参数与绑定条件完全相等。提示词删掉补问和换算的说明。`Validate` 增加「回执查询等于绑定查询」这条检查。CLI 继续用现有装配。文档里「复用 `hotel.Business`」的说法也要相应修改。

### 1.4 阶段 1 已经需要数据库迁移，两份文档都写成了以后的事

现有持久层没有地方存放这些新字段：

- `ClaimedRun` 只有 `Prompt`，没有 `mode` 或引用（[`internal/platform/storage/queue.go:23`](../internal/platform/storage/queue.go)）。Worker 拿不到这个 Run 是哪种模式。
- 幂等指纹只对 `prompt` 计算（`internal/platform/storage/runs.go:48`）。`runService.Submit` 的签名里也只有 `prompt`（[`cmd/web/runs.go:21`](../cmd/web/runs.go)）。
- `Repository.Finalize` 只接收固定结构的 `CompletionEvidence`（`executor.go:48`），无法在同一事务里写入业务结果。
- 补问草稿、`business_result` 都还没有表。

所以阶段 1 的只读功能就要求给 `web_runs` 加列，并新增草稿表和结果表。差旅方案只在 §4（写操作）提到「数据库迁移只在明确批准后执行」，接缝方案写的是「生产库迁移不在本计划内」。两处都没有说明阶段 1 本身就需要迁移。

**建议：** 阶段 0 的交付物加上迁移脚本草案，例如 `internal/platform/storage/migrations/00N.sql`，并写明只在独立测试库执行，以及回滚方式。审批节点要提前到阶段 1 开始之前。

### 1.5 无 Harness 的终态：代码现状决定了只有两条路

文档已经指出路由失败或补问时没有合法终态，代码印证了这一点。[`run.Completion`](../internal/platform/run/completion.go) 只认本 Run 区间末尾的 `turn/end` 加 `session/end` 这一对事件，找不到就返回 `Interrupted / persistence_unconfirmed`（`completion.go:43-85`）。用量也是从本 Run 区间的 Session 事件累加出来的（`internal/platform/storage/usage.go:39-73`）。在 Harness 之外直接调用 `group.Main()` 做路由，会同时造成三个后果：

- 终态记成「中断」。
- `recorded_usage` 漏掉路由用量。
- 会话 token 上限计算时 `total` 偏小（`executor.go:392-397`），下一个 Run 的预算会算多。

文档写的候选方案是「平台私有用量记录 + 新的完成证据」。它要同时改 `run.Completion`、`Finalize`、用量聚合和对应的迁移，改动面最大。

**建议：** 阶段 0 至少再比较一种方案：**让路由本身就是一次零工具的 Harness Run，带 JSON `VerificationPlan`。**

- 补问和识别失败会自然产生合法终态，用量也自动进 Session，不需要新的完成证据类型。
- 路由选定业务后，由服务端在同一事务里为同一会话排入一个后续业务 Run。这样仍然是一个 Web Run 对应一个 Harness Run，不需要伪造事件。
- 代价是多一次排队，以及要定义这个服务端派生 Run 的幂等键。路由 Run 的 JSON 也会写进 Session，所以仍要依赖 1.2 的会话隔离和 §2 第 2 条的投影控制。

两种方案的取舍应该写进阶段 0 的结论。

## 2. 实施时要补的细节

- **执行器不传 `VerificationPlan`。** `Environment` 没有这个字段，`harness.Options` 里也没设置（`executor.go:409-414`）。而 `travelrun.committedResult` 要求 `Verification.Status == Passed` 且 `Kind == "json"`（[`internal/travel/run/run.go:92-94`](../internal/travel/run/run.go)）。能力描述里要带上验证计划，执行器按能力装配。远端会话可以使用 `File` 为空、`MaxRepairs > 0` 的最终答复验证（[`internal/harness/verification.go:38-46`](../internal/harness/verification.go)）。修复轮会占用调用预算，`MaxCalls` 要把这部分算进去。
- **预览是执行器级别的配置，不能按 Run 关闭。** `Config.Preview` 对所有 Run 生效，并且会把 action 阶段的流式片段推给浏览器（`executor.go:425-431`）。业务 Run 的候选 JSON 会被逐字推出去。需要改成按能力决定：业务 Run 不装配 `Reporter`，或者使用不发布内容的 Reporter。
- **公开回放的泄露面比文档写的窄。** `project.go` 对 `tool/result` 只投影 `call_id`、`name`、`status`、`error_kind`，不包括输出正文（`project.go:143-157`）。真正需要按 Run 控制的是 assistant 的 action 正文，也就是候选 JSON 和中间文字。文档里「回执正文不进入公开历史」现在已经成立，可以把验收重点改成 assistant 正文和预览。
- **`committedResult` 要导出，并改成按区间读取。** 现在它读取整个 Session 的事件，并要求最后一个事件是本 Run 的 `session/end`（`run.go:96-100`）。Web 在 `Finalize` 时这个条件通常成立。但接缝方案要求结果读取和幂等重放都能复核，复核时 Session 末尾可能已经是后续 Run 的事件。建议改成接收 `(before, end]` 事件区间，并由平台存储提供区间读取。`DeriveTaskState` 在遇到 `RunStart` 时会重置操作列表（[`internal/session/checkpoint.go:224-231`](../internal/session/checkpoint.go)），按区间读取不会混进前一个 Run 的回执。
- **平台层没有防反向依赖的测试。** archtest 只禁止内核包导入 `internal/travel`（[`internal/archtest/migration_test.go:60-62`](../internal/archtest/migration_test.go)），`internal/platform/...` 不在检查范围内。接缝方案要求「执行器不反向依赖 `internal/travel`」，应该在阶段 1 把 `internal/platform` 加进这条导入检查。只有 `cmd/web` 的装配层允许导入业务包。
- **前端目前没有卡片渲染注册。** `workspace.js` 只有通用的消息渲染，没有使用 `innerHTML`，这个约束可以保持。接缝方案 §2.1 写的是「前端在 `workspace.js` 使用版本化卡片渲染注册」，读起来像已经存在。建议改成「新增」。
- **`Snapshot.Validate` 和契约测试要同步更新。** `GET /runs/{rid}` 返回前会调用 `snap.Validate()`（`cmd/web/runs.go:126`）。增加 `business_result` 时要同时扩展这个校验、`web-openapi.json` 和 `docs/web_contract_test.go`，否则新字段要么被拒绝，要么绕过了 DTO 校验。

## 3. 两份文档之间的不一致

- 差旅方案 §3 和示例仍然使用 `travel_auto`、`case_id`、`travel_result`，§5 的通关条件也按这套写。文档开头虽然声明「以通用提案为准」，但按这份文档验收时会出现两套字段名。**建议**直接把 §3 改成 `business_auto`、`selection_ref`、`business_result`，把 `kind` 枚举作为 `hotel@1` 和 `expense@1` 的 `data` 类型保留下来，并删掉早期提案。
- 两份文档的阶段编号不一致。差旅方案的「阶段 2：离线端到端与本地模型验收」对应接缝方案的阶段 3，差旅方案的阶段 3 对应接缝方案的阶段 4。接缝方案阶段 2 中「第三个测试适配器」在差旅方案里也没有出现。**建议**差旅方案只保留业务规则，阶段表直接引用接缝方案的编号。

## 4. 核对过、与代码一致的说法

- `202` 只表示持久接收；同一个幂等键配不同请求返回 `409 idempotency_conflict`（`cmd/web/runs.go:153`）。
- 每次提交前都会重查当前语料授权，同键重放也会重查（`cmd/web/runs.go:34-55`）。执行器在调用模型前会再授权一次（`executor.go:333`）。
- 执行器拒绝 `EnableSubagent`（`executor.go:483`），同一会话同时只允许一个活动 Run（`executor.go:177`），补问草稿不会遇到并发执行。
- `expense.Business` 已经由宿主绑定 `Scope`，工具参数只能是 `{}`，模型改不了单据和版本（[`internal/travel/expense/business.go:18-44`](../internal/travel/expense/business.go)）。
- CLI 的提交存储基于本地文件和 OS 用户（`internal/travel/workflowstore`），不适合直接用于 Web。两份文档都要求另建按租户和用户隔离的业务表，判断正确。
- 回放只投影白名单事件类型，未知类型默认不转发（`project.go:98-101`）。

## 5. 建议的处理顺序

1. 修订两份文档：合并契约字段和阶段编号（§3），把 1.1–1.5 的设计决策写进阶段 0 的交付物。
2. 阶段 0 先做两项技术验证：执行器按能力放行工具实例（1.1），以及会话隔离方案（1.2）。这两项决定后面的契约形态。
3. 在阶段 0 内比较两种终态和用量方案（1.5）：「路由作为独立 Harness Run」与「平台私有用量记录」。选定后再写迁移草案（1.4）。
4. 阶段 1 动手前，先给酒店包加绑定查询的装配（1.3），把 `committedResult` 改成按区间读取，并把 archtest 的导入检查扩展到 `internal/platform`（§2）。
