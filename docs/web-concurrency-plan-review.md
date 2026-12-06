# Web 多用户与高并发改造方案评审

- 评审日期：2026-12-06。
- 评审对象：[web-concurrency-plan.md](web-concurrency-plan.md)（2026-12-06 版本，尚未提交）。
- 对照依据：[00-design-constraints.md](00-design-constraints.md)、[docker-sandbox.md](docker-sandbox.md)，以及 `cmd/web`、`internal/harness`、`internal/session`、`internal/policy`、`internal/provider` 的当前源码。
- 本文只记录评审意见，不修改原方案，也不代表任何意见已处理。

## 1. 总体结论

方案的方向和顺序正确：先修正确性，再做单实例多用户，最后做多实例。内核、服务、调度、执行四层的职责划分符合设计约束中的 I2、I6，以及“内核交付的是库，不是服务”的定位。

原方案 §2 引用的 8 处代码位置均已核对，与当前源码一致：`cmd/web/main.go:78/167/199/238/267/287`、`internal/harness/harness.go:61`、`internal/session/log.go:15/84/118`。

方案的主要缺口集中在步骤 3 的隔离边界和步骤 1 的契约定义。步骤 1 冻结契约之前，需要先处理下文 §2 和 §3 的问题。

## 2. 高优先级：步骤 3 会直接出现的隔离问题

### 2.1 会话产物位于 Agent 可读的工作区

**现状**

- 会话日志写在 `WorkDir/.claw/sessions/<sid>.jsonl`（`internal/harness/harness.go:80`）。
- trace 写在 `WorkDir/.claw/traces`（`internal/observability/trace.go:148`）。
- Web 策略放行 `read_file`（`internal/policy/approver.go:203`）。
- `ResolveInWorkDir`（`internal/tools/paths.go:19`）只拦截越界路径和符号链接，不拦截 `.claw/`。

**后果**：多个会话或用户映射到同一个工作区时，用户 B 的 Agent 可以通过 `read_file .claw/sessions/<A 的 sid>.jsonl` 读到 A 的完整对话。原方案步骤 3 只规定“模型凭证、认证配置不能放在工作区”，没有覆盖会话产物。步骤 4 改用 PostgreSQL 后，trace 和工具输出落盘仍然写在工作区，这个问题依然存在。

**建议**：二选一，在步骤 3 写明：

- 一个工作区只属于一个隔离主体，不跨主体共享；或者
- Web 策略禁止读取 `.claw/sessions`、`.claw/traces` 等平台产物目录，并补充越权测试用例。

### 2.2 历史接口原样返回内部数据

**现状**：`handleSession`（`cmd/web/main.go:238`）全量返回内核事件。目标接口 `GET /api/v1/sessions/{sid}/events` 仍描述为返回“持久会话事件”。

内核事件中有两类内容不应直接展示给用户：

- `session/start.workdir`：宿主机绝对路径。非 Docker 部署时可能暴露租户目录结构。
- `system/prompt`：完整的 L0 与 Playbook 正文。

**建议**：在步骤 1 规定事件接口返回投影，并给出允许的事件类型和字段白名单，与原方案 §4 “不泄露内部路径”的约定保持一致。

### 2.3 工作区的来源未定义

Web Agent 只读，工作区由服务端分配，但方案没有工作区的创建、上传、同步或删除接口。用户能读到什么内容，决定了隔离单位是用户、会话还是工作区，也决定了 §2.1 采用哪种修法。

**建议**：步骤 1 之前确定工作区与用户、会话的对应关系（见 §6 待决问题 1）。

## 3. 中优先级：步骤 1 需要补齐的契约

### 3.1 run 与内核事件的对应关系

**现状**

- 每次 `harness.Run` 都写一条 `session/end`（`internal/engine/loop.go:240-290`），所以同一会话会有多条 `session/end`。
- 内核事件没有 run 标识。
- `Session.Usage()`（`internal/session/writer.go:230`）累加整个会话的用量，不是单次 run 的用量。

**后果**：步骤 5 的配额计算和步骤 1 的“内核结束原因映射”都需要单次 run 的数据，目前无法得到。

**建议**：run 表记录 `start_seq` 和 `end_seq`，按这个区间计算单次用量和结束原因。内核不需要引入 run 概念。

### 3.2 单实例重启时 `running` 任务的处理

租约和 fencing 在步骤 9 才实现，但步骤 5 的验收“重启不丢排队任务”只覆盖 `queued`。

**建议**：步骤 5 增加规则，启动时把本实例遗留的 `running` 和 `cancel_requested` 任务标为 `interrupted`。这要求步骤 5 就记录执行者实例 ID。

### 3.3 `interrupted` 之后如何继续

API 草案没有恢复语义。需要明确：

- 会话处于 `interrupted` 后，是否允许直接提交新 run；
- 新 run 续跑时，`DeriveMessages` 会为孤儿工具调用补一条“未执行”结果，但该工具可能已经执行过。这一点应提示给用户，不能静默续跑。

### 3.4 模型限流包装的接入位置

设计约束 §4 规定 `WrapProvider` “只给评测加计数与打点用”。

**建议**：在服务层包装好主 Provider 和 `SummaryProvider` 后，再传入 `harness.Options`，不借用 `WrapProvider`。原方案步骤 5 应写明这一点。

### 3.5 取消“运行中插话”属于行为变更

当前实现会把运行中收到的消息放进 Inbox（`cmd/web/main.go:140`），新契约改为排队。这个取舍合理，但应写进步骤 7 的迁移说明，让前端行为变化有据可查。

## 4. 中优先级：可简化的设计

### 4.1 统一投递游标与 outbox

步骤 6 要求内核事件和平台通知共用一个投递游标，并要求 outbox 与事件在同一事务内提交。这意味着 PostgreSQL 适配器的 `Append` 必须同时写 outbox。

**单实例里程碑 A 的更简方案**

- SSE 按 `(session_id, seq)` 直接从事件表重放；
- run 状态单独维护版本号；
- `LISTEN/NOTIFY` 只用于唤醒读取。

这样可以省掉 outbox 表及其游标过期处理。

**如果保留 outbox**：写明“写 outbox 是平台适配器内部的行为，内核存储接口不暴露该概念”。步骤 9 的 fencing 版本同样在构造适配器时注入，不进入存储接口签名。

### 4.2 承诺范围

步骤 8 到 10 的工作量和不确定性都明显高于步骤 1 到 7。

**建议**：本方案只承诺里程碑 A；里程碑 B 在 A 验收后另出方案，避免同时维护两份可能过期的描述。

## 5. 低优先级

- **增量读取的范围**：除 API 外，内核也在每轮多次全量读取日志，包括 `LastSystemPrompt`、`Usage` 和压缩（`internal/session/writer.go:110/135/222/231`、`internal/session/compact.go:111`）。步骤 4 的“增量读取”应覆盖这些调用。
- **工作区级并发**：规则 2 “不同会话可并行”在只读阶段成立。以后开放写入时，并发单位应为工作区，建议在规则 8 旁边加一句说明。
- **MockProvider 判断准确**：`internal/provider/mock.go:22` 的 `idx` 和 `Calls` 没有加锁，原方案步骤 10 的说法成立。
- **提交约定**：原方案 §7 “每步提交并推送”中的推送是否需要每次确认，应与仓库现有习惯保持一致。

## 6. 待决问题

1. **工作区归属**：一个用户一个工作区、一个会话一个工作区，还是多个用户共享只读语料目录？决定 §2.1 和 §2.3 的修法。
2. **里程碑 A 的存储选型**：如果只做单实例，SQLite 配合 §4.1 的简化方案部署成本更低；如果确定要做步骤 9，现在选 PostgreSQL 可以避免再迁移一次。

## 7. 处理建议顺序

| 顺序 | 意见 | 落到原方案的位置 |
|---|---|---|
| 1 | 回答 §6 待决问题 | §1、§2 架构职责 |
| 2 | §2.1、§2.2 隔离与事件投影 | §3 规则、§4 约定、步骤 3 |
| 3 | §3.1–§3.3 run 区间、重启处理、恢复语义 | §3 任务生命周期、步骤 1、步骤 5 |
| 4 | §3.4、§3.5、§4.1 接入位置与简化 | 步骤 5、步骤 6、步骤 7 |
| 5 | §4.2、§5 范围与细节 | §5 里程碑、步骤 4 |
