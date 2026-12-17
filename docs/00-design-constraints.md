# 00 · 设计约束：极简 harness 的八条不变量

> 这份文件是 `go-tiny-claw` 重构成「可迁移极简 harness」的**唯一验收标准**。
> 施工路线见 `../../deepseek-harness/notes/go-tiny-claw-roadmap.zh.md`，当前修复状态见 [`../BASELINE.md`](../BASELINE.md)。
>
> 规则：先读它再改内核。与它冲突的改动，先改这份文件并说明理由——不允许"代码先走一步"。

---

## 0. 目标与非目标

**目标**：一个业务无关的 agent 内核，约 4 千行。换业务只改三个注册点，不改内核。

**目标是"完备"，不是"强大"。** 完备的判据是第 3 节的八条不变量，全部可测；功能多少不是判据。

### 非目标（第一版明确不做）

| 不做 | 理由 |
|---|---|
| 多租户、配额、审计 | 内核交付的是库，不是服务 |
| Web / Desktop / IDE 界面 | 内核不内嵌 UI；输出通道通过 `Reporter` 外挂。一个薄 Web 入口（`cmd/web`）只用到 `Reporter` + 引擎 `Inbox` 两个通用接口，不进内核 |
| MCP、LSP、computer-use、browser-use | 都是新工具来源，用注册点接入即可，不需要内核知道 |
| 向量检索 | 当前规模 grep/find 足够；先证明需要 |
| OS 级沙箱（容器 / seatbelt） | 第一版做路径 + 命令级隔离，剩余风险写进安全文档 |
| 跨进程 / 跨产品的子 agent | 保留 `subagent` 一个工具位，不实现多种实现 |
| 与会话格式的向后兼容迁移 | 见 §2.5：第一个外部用户之前允许改格式，之后再冻结 |

---

## 1. 结构：一个根，四个派生

```text
                     ┌──────────────┐
   一次任务 ─────────▶│  Event Log   │  只追加，唯一真相源
                     └──────┬───────┘
                            │
        ┌───────────────┬───┴────┬──────────────┐
        ▼               ▼        ▼              ▼
  deriveMessages   trace      metrics       replay/eval
   （模型输入）    （归因）   （成本/延迟）   （回归）
```

四条派生规则：

1. **派生是只读的纯函数**：输入事件切片，输出结果；不读时钟、不读文件、不调模型。
2. **不允许双写**：没有任何数据同时存在于事件日志之外（trace 文件、内存计数器都是派生产物，丢了可以重算）。
3. **模型可见的内容必须来自事件**。代码里不存在"拼好了但没记"的输入。
4. **写事件成功才继续**。追加失败视为致命错误，不是警告。

---

## 2. 事件模型

格式在这里冻结。改动它需要 §2.5 的流程。

### 2.1 事件信封

```go
type Event struct {
    Seq  int64           `json:"seq"`  // 会话内单调递增，从 1 开始，不跳号
    Type string          `json:"type"` // 判别式，见 2.2
    TS   time.Time       `json:"ts"`
    Data json.RawMessage `json:"data"` // 按 Type 解析
}
```

`Seq` 连续不跳号是**崩溃恢复的判据**：读到第 N 条后进程被杀，重读必须得到 1..N。

### 2.2 十一种事件

| Type | 写入时机 | 必需字段 | 消费方 |
|---|---|---|---|
| `session/start` | 会话创建 | `id`, `workdir`, `model`, `format_version` | 模型可见（工作区路径进提示） |
| `system/prompt` | 系统提示构建或变化时 | `content`, `hash` | 模型可见 |
| `turn/start` | 每轮开始 | `turn` | 仅投影 |
| `user/message` | 外部输入进入 | `content` | 模型可见 |
| `assistant/message` | 模型回复到达 | `phase`(`thinking`\|`action`), `content`, `tool_calls[]`（可为空）, `usage`（可为空） | 模型可见 |
| `assistant/error` | 模型调用失败 | `turn`, `phase`(`thinking`\|`action`), `error_kind`, `error` | 仅投影 |
| `tool/result` | 单次工具执行结束 | `call_id`, `name`, `output`, `is_error`, `error_kind`, `duration_ms` | 模型可见 |
| `policy/decision` | 策略判定 | `call_id`, `decision`(`allow`\|`deny`\|`ask`), `reason` | 仅投影（拒绝理由通过 `tool/result` 回给模型） |
| `context/compacted` | 压缩发生 | `before_tokens`, `after_tokens`, `dropped[]`, `summary`(可选) | 仅投影；`summary` 模型可见（作为一条消息注入） |
| `turn/end` | 每轮结束 | `turn`, `reason`(`continue`\|`model_stopped`\|`max_turns`\|`error`\|`budget`), `checkpoint`(可选) | 轮次字段仅投影；当前任务历史被裁剪时可派生检查点参考消息，不代表恢复授权 |
| `session/end` | 会话结束 | `reason`, `usage`(`prompt_tokens`, `completion_tokens`) | 仅投影 |

**`assistant/message` 带 `phase`，思考与行动各写一条。** 行动请求的输入里包含刚产生的思考消息，只记最终回复就重建不出当时的输入。两段都到达模型，因此两段都是事件。

**`usage` 只记 token，不记金额。** 单价会变，金额是 token × 现价算出来的派生指标；把金额写进事件等于把某天的价格固化成事实。

**`turn/end.reason` 多一个 `continue`。** 它回答「这一轮怎么结束的」，只有最后一轮才会取到四个终止值之一；`session/end.reason` 才回答「任务为什么结束」。可选 `checkpoint` 以版本化结构保存目标、约束、带来源引用的已核实事实、假设、进展和下一步；旧 v1 读取器忽略该可选 JSON 字段。它仅供检查与重新规划，不构成原 Run 自动续跑、权限授予或副作用已完成的证明。缺少工具结果应解释为执行结果未知，不能推断工具未执行。

**`system/prompt` 是后补的，原因是实现时撞上了 I2。** 系统提示由业务的分层内容拼成，它同样到达模型，但在最初的十个事件里没有位置——那样「模型看到的一切都能从日志重建」就不成立。它只在内容变化时写一次，`hash` 用于去重，重放时取最后一个 `system/prompt`。

**没有 `tool/call` 事件。** 工具调用是 `assistant/message.tool_calls` 的一部分，`tool/result` 用 `call_id` 指回它。同一个事实只有一个存放处。

**`tool/result` 自带 `name`**，虽然能从 `call_id` 反查。目的是让结果自包含：只读 `tool/result` 就能做工具维度的统计，不必联表。

**工具输出有上限，超限的部分落盘。** 单次结果超过 8000 字节时，执行层把全文写入 `.claw/outputs/<工具>-<纳秒>.txt`，回给模型的是「预览 + 相对路径 + 分页命令」。截断按字符边界进行。工具实现自己不做截断，新增工具自动继承同一条规则。落盘失败必须写在给模型的文本里：静默截断等于丢内容，模型会把预览当成全文。

**`assistant/error` 是独立事件**，不塞进 `assistant/message`。失败的尝试不是回复，混在一起会让 `deriveMessages` 需要判断"这条消息有效吗"，而这个判断正是 bug 的来源。

### 2.2.1 任务级观测（2026-12-16）

在 v1 的已有事件上增加可选字段，不新增事件类型。首轮 `turn/start.run_id` 标识执行区间；`session/end.run` 记录 ID、起止时间、实际耗时、`status` 和 `finish_reason`。首轮前被阻止的任务可以只有结束记录。原 `reason` 和累计 `usage` 不变，例如平台调用预算耗尽时旧 `reason=error`，新记录为 `limited / call_budget`。`completed / normal` 表示模型正常停止，不证明产物验收通过。

- `assistant/message.models`、`assistant/error.models` 保存合并前的逐次 Provider 调用。空正文思考随同轮行动落盘；摘要随 `context/compacted.model` 落盘，摘要降级也保留尝试。计数单位是 Provider 方法调用，包括被预检拒绝的方法调用，不代表实际 HTTP 请求或重试次数。
- `tool/result.observation` 用轮次与请求下标生成 `call_ref`，不依赖并发返回顺序。子调用嵌入父工具的 `children`，汇总次数和 Token 时只计一次；并行耗时不能直接相加。`tool_count` 统计请求，策略拒绝（`tool_denied`）、未注册且查找失败（`tool_not_executed`）与执行错误（`tool_errors`）分开计数。可恢复的工具错误不决定整个任务的终态。
- `DeriveRuns` 只返回有结束证据的任务，旧事件仍可派生原会话指标。`provider` 表示每次都有输入与输出，`partial` 只汇总已知字段（仅有缓存计数也算部分用量），`unavailable` 表示无已知计数。仅在所有用量完整、价格已知且无未定价缓存用量时估算费用。会话预算、Web 区间统计与额度结算继续使用原口径。
- 新增指标不复制正文、工具参数、原始调用 ID 或错误原文。原始 Session 仍含重放内容，整份本地 Trace 仍可能包含工作目录。Web 只使用可信执行绑定提供的 Run ID 作关联标签；归属、事件范围、资源关闭和最终状态由平台确认，公开历史与 SSE 不导出内部观测字段。

### 2.2.2 任务检查点与只读恢复

- 首轮 `turn/start.config` 可记录模型安全标识、思考开关、预算和压缩策略；`PromptSeq` 指向当时的 `system/prompt`，不复制正文。检查历史技能时，须在当前授权目录内重新解析完整依赖集合，逐项核对 ID、版本、摘要、激活方式与工具可用性。历史配置和绑定不授予权限。
- 以请求事件序号和调用下标识别操作，按 `call_id` 配对同批回执。`TaskState` 包括最后一个检查点之后的操作。检查点只接受本次 Run 已提交的用户输入、成功工具结果及其可信存储回执 `tool/result.artifact_ref` 作为来源；不解析正文中的引用。读取仍须由平台检查当前授权、归属、封存和保留期。
- `tool/result.observation.effect_unknown` 是失败时的执行边界证据。策略拒绝、查找失败或中间件在分派前拦截为 `false`。有副作用的工具一旦被分派，失败时为 `true`，即使错误分类是 `denied`。旧日志或自定义注册表缺失证据时，失败按未知处理。成功回执也不等于外部事务已提交。
- 本地 Harness 阻止复用未结束、有未配对调用或副作用不明的任务。`-inspect-task` 只读已提交的 JSONL 前缀，不修复日志、不执行工具。当前 Run 被裁剪时，启用 `RestoreTask` 才派生一条用户级检查点参考消息；摘要模型、公共重放和 Trace 不应携带检查点正文。

### 2.2.3 产物验证与修复

- `harness.Options.Verification` 由受信入口声明单个必需产物，不从模型文案、工具输出或超长输出存储回执推断。未配置时 `session/end.run.verification` 为 `not_applicable`，旧日志缺字段不等于通过。已声明但未能检查或读取器不可用是 `unverifiable`；确定性不符合是 `failed`；仅 `passed` 允许按已验证完成。`checks` 是已提交验证次数，不是模型调用数。
- `turn/end.verification` 与检查点一起提交，记录类型、状态、固定错误码、候选行动序号和可选来源序号、缺失字段或实际尺寸。验证 I/O 不持有写锁，提交时再次核对事件前缀；冲突或写入不明不重试。终态、Trace 不复制原始读取错误、文件或验证详情。`-inspect-task` 可查看本次任务最近一次验证和操作回执，不重新读取产物。
- `tool/result.image` 是内置生成工具的结构化元数据，不等于存储 ACK 或访问授权。生成图片验证要求本次 Run 唯一成功生成回执，并由可信读取器核对当前身份、归属、会话、Run 及授权后返回实际字节。没有读取器时不访问 URL、不回退到工作区、不提前封存 Web 资源。
- `turn/end.reason=continue` 上的可修复失败仅经当前 Run 的 `RestoreTask` 派生用户级反馈，不写伪造的用户或工具事件。只允许显式预算内的最终答复修复；不提供工具，收到工具请求也在分派前拒绝。文件或生成图片失败、读取异常和副作用未知不触发修复。开启验证时主行动不流式展示，候选最终答复通过后才报告；原始候选仍保留在私有日志中。

### 2.3 `deriveMessages` 的契约

```go
// DeriveMessages 是唯一允许构造模型输入的函数。
// 纯函数：同样的前缀事件必然得到相同的消息序列。
func DeriveMessages(events []Event, opts DeriveOptions) ([]schema.Message, error)
```

必须满足：

- 遇到不认识的事件 `Type` 直接报错，不跳过（静默跳过会让新事件类型在老代码里无声丢失）。
- `tool_calls` 与 `tool/result` 的配对必须完整；孤儿结果报错，孤儿调用仅在派生消息中补一条“工具结果未记录，副作用状态未知”的提示，不伪造回执。
- 不读时钟、不读文件、不访问网络。

### 2.4 `ErrorKind` 闭集

失败的可分类性（I3）依赖一张固定的表。**新增取值必须同时改这张表和 §2.2**，不允许在代码里临时加字符串。

| `error_kind` | 产生者 | 含义 | 默认处理 |
|---|---|---|---|
| `invalid_args` | 工具 | 模型给的参数没通过校验 | 回给模型，允许改参数重试 |
| `not_found` | 工具 | 目标路径或资源不存在 | 回给模型 |
| `denied` | policy | 策略拒绝（含重复调用、越权） | 回给模型，不重试同一参数 |
| `timeout` | 工具 / provider | 超时 | 允许有限重试 |
| `canceled` | harness | 被调用方主动终止（Ctrl-C、预算闸） | 不重试，立即收尾 |
| `exit_code` | 工具 | 命令非零退出 | 回给模型，附 stderr |
| `conflict` | 工具 | 并发冲突或多处匹配 | 提示重新读取或补充上下文 |
| `rate_limit` | provider | 限流 | 退避重试 |
| `auth` | provider | 凭证无效 | 立即终止，不重试 |
| `context_overflow` | provider | 超出上下文窗口 | 触发压缩后重试一次 |
| `network` | provider | 连接失败 | 有限重试 |
| `internal` | harness | 不应发生的 bug | 终止并报出，不重试 |

`internal` 的存在让「不该失败的东西失败了」和「预期内的失败」永远可区分——这是归因的底线。

### 2.5 格式版本规则

- `format_version` 写进 `session/start`。
- **第一个外部用户之前**：改格式直接改，不做迁移（此时没有别人的日志）。
- **之后**：只允许「新增可选事件类型」和「新增可选字段」。任何破坏性改动必须新增 `format_version` 并在读取时按版本分支，不允许原地改写。
- 这条规则的成本只有在有用户后才显现，所以用一句话代替四个迁移包（对照 dsh 的 `session-format-v0-to-v1` 到 `v3-to-v4`）。

---

## 3. 八条不变量

每条都附带判据。**判据不通过 = 不具备该能力**，不看功能清单。

| # | 不变量 | 判据 | 违反时的症状 |
|---|---|---|---|
| **I1** | 可重建 | 取任意事件前缀，`DeriveMessages` 的输出与当时实际发给模型的消息逐字段相等 | 出问题时无法复现，只能猜 |
| **I2** | 单一真相 | 全仓只有 `DeriveMessages` 内部构造 `[]schema.Message`（`archtest` 强制） | 模型看到过的东西日志里没有；审计失效 |
| **I3** | 失败可分类 | `is_error` 为真时 `error_kind` 必须属于 §2.4 的闭集；空值或集外值被当作 harness bug 报错 | 归因只能到"失败了"，重试/审批策略无法分叉 |
| **I4** | 终止可解释 | 每次 `session/end` 之前必有 `turn/end`；`reason` 覆盖四种取值 | 任务莫名中断，无法区分"模型停了"和"被上限截断" |
| **I5** | 默认拒绝 | 删除全部业务策略后，写/执行类工具一律被拒 | 新业务默认拿到过宽的权限 |
| **I6** | 换业务不改内核 | 接入新业务的 `git diff` 中，内核目录为空 | 内核逐渐长出业务词汇，最后无法复用 |
| **I7** | 崩溃可恢复 | `kill -9` 后重读日志，得到连续 `seq` 前缀；尾部残行被丢弃且不报错 | 一次异常退出毁掉整个会话 |
| **I8** | 指标可追溯 | 任一指标值都能落到一段事件区间；不存在只打日志不写事件的观测 | 成本涨了却查不出是哪一轮 |

### 判据的测试位置

| 不变量 | 测试 |
|---|---|
| I1 | `internal/session/derive_test.go`：固定事件序列 → 固定消息序列的黄金用例；`internal/engine/loop_test.go`：每次请求实际发出的消息 = 从当时事件前缀派生出的消息 |
| I2 | `internal/archtest/single_truth_test.go`：`[]schema.Message` 只允许在 `internal/session` 内构造，其余代码走 `DeriveMessages`；`RunSub` 已降级为独立事件会话 |
| I3 | 工具契约测试：每个工具每种 `ErrorKind` 至少一例 |
| I4 | `internal/engine/loop_test.go`：断言辞 `turn/end.reason` 与 `session/end.reason` |
| I5 | 策略测试：空策略下写工具被拒 |
| I6 | `internal/archtest/kernel_baseline_test.go`：内核文件集合与 `kernel_files.txt` 基线一致——接业务新增内核文件即失败 |
| I7 | `internal/session/derive_test.go`：尾部残片被丢弃且不报错；`internal/engine/loop_test.go`：续跑接着编号 |
| I8 | 投影测试：从事件算出指标，与运行结果比对 |

---

## 4. 三个注册点

业务只能通过这三个口接入。任何一个需求无法用它们表达，说明**注册点设计错了**——回去改注册点，不要往内核加东西。

```go
// 一个业务提供的全部内容。除此之外，业务代码不进入内核。
type Business struct {
    Name   string
    Tools  func(workDir string) []tools.BaseTool // 1. 这个业务能做什么
    Prompt PromptLayers                          // 2. 这个业务的分层提示，L0 由内核固定
    Policy policy.Func                           // 3. 这个业务允许什么；nil 时内核默认拒绝
}

// 三个可覆盖的层。L0（harness 身份与硬规则）不在其中，业务改不了。
type PromptLayers struct {
    Role     string             // L1 这个 agent 是谁
    Playbook string             // L2 静态方法、技能正文
    Dynamic  func(State) string // L3 随轮次变化的内容，可为 nil
}
```

| 注册点 | 边界规则 |
|---|---|
| `Tools` | 工具自带 schema 与副作用声明（`Spec()`）；超时与输出上限由内核统一施加，不逐工具配置 |
| `Prompt` | 只提供**分层内容**，分层结构与拼接顺序由内核决定；业务不得控制 L0 身份层 |
| `Policy` | 输入是一次调用（含调用 ID、工具副作用、原始参数），输出是 allow/deny/ask + 理由；不得读写会话以外的东西。`ask` 交由装配的 `policy.Approver` 审批（CLI stdin、飞书卡片等），未装配通道时按拒绝处理 |

**装配入口**：

```go
func Run(ctx context.Context, b Business, opts Options) (*Result, error)
```

`Options` 只含运行参数（工作区、模型、预算、轮数上限、会话 ID、Reporter），不含业务语义；`WrapProvider` / `WrapRegistry` 只给评测加计数与打点用。

**实现位置**：`internal/business`（三个注册点的类型）、`internal/policy`（判定与默认拒绝）、`internal/context/prompt.go`（L0 + 分层拼接）、`internal/harness`（装配与执行）。入口只需构造 `Business` 与 `Options`。

---

## 5. 四条迁移判据

「迁移快」必须可测，不用感觉：

1. 接一个新业务，`git diff` 中内核目录为空
2. `grep -r` 内核代码，搜不到任何业务词汇（"运维""工单""报告""飞书"）
3. 新业务第一天就能跑 eval，不需要先改内核
4. 下掉一个业务，内核不需要新增任何 flag

第 4 条最容易被违反，也最值得守：一个 `if business == "ops"` 就宣告迁移性破产。

判据 2、4 由 `internal/archtest` 自动检查（内核源码无业务词汇、不导入业务连接器、`harness.Options` 无业务字段）；判据 1 由 `internal/archtest` 的内核文件基线（`kernel_files.txt`）守住——接业务新增内核文件会让测试失败，迫使改动在业务 PR 里可见；判据 3 由第三个业务 `cmd/reviewer` 与 `BenchmarkRunner.WithBusiness`（`TestRunSuiteAcceptsCustomBusiness`）证明。

---

## 6. 现有代码的命运

以当前工作树为基准：28 个源文件、2721 行。下表覆盖全部文件，没有"其余照旧"。

| 现有 | 行数 | 命运 | 说明 |
|---|---|---|---|
| `schema/message.go` | 44 | **保留**，补字段 | 加 `Usage`；`Message` 加轮次字段便于投影 |
| `provider/interface.go` | 14 | **保留** | 单方法接口是最干净的设计，无需改动 |
| `provider/{claude,openai}.go` | 284 | **保留**，补用量归一 | 两个实现正好证明接口够用；重试上移到独立层，不放 provider 内 |
| `tools/registry.go` | 135 | **保留**，补契约 | 接口与中间件链形状正确；通过执行边界把正值 `ToolMeta.Timeout` 变成继承父 Context 的 deadline，工具实现须遵守 Context；已补 `Spec().SideEffect` 与输出上限 |
| `tools/paths.go` | 64 | **保留** | 路径收敛是内核级安全不变量，与业务无关 |
| `tools/{bash,read_file,write_file,edit_file}.go` | 410 | **保留实现**，改造契约 | 补 `ErrorKind`；bash 截断改按 rune + 全文落盘；`read_file` 的字节截断同样处理 |
| `tools/subagent.go` | 75 | **保留接口**，降级为示例 | 只留一个入口，不做多实现；`RunSub` 已改为独立事件会话，上下文由 `DeriveMessages` 派生（I2） |
| `context/session.go` | 96 | **已删除** | 阶段 A 完成：唯一的结构性改造，改成 `internal/session` 的事件日志 |
| `context/composer.go` | 87 | **已删除** → `context/prompt.go` | 提示词写死在代码里是"不可迁移"的典型；现在只剩 L0 + 分层拼接，Plan Mode 正文移入 `cmd/claw` |
| `context/skill.go` | 88 | **降级为示例加载器** | 内核不调用它；业务通过 `LoadProjectContext` 把 AGENTS.md 与技能放进 L3 |
| `context/compactor.go` | 85 | **已删除** | 按字符数触发不可解释；压缩改为按 token + 锚点并写 `context/compacted` 事件，`RunSub` 事件化后它再无调用方 |
| `context/recovery.go` | 58 | **删除** | 靠中文报错字符串匹配；`ErrorKind` 替代 |
| `engine/loop.go` | 351 | **保留形状，重写实现** | 退出条件、并发工具、状态外化都对；消息组装移入 `DeriveMessages` |
| `engine/reminder.go` | 66 | **删除** → policy 规则 | 「同参重复失败」是策略判定，不是提示注入；命中后 `decision=deny`，理由经 `tool/result` 回到模型 |
| `engine/reporter.go` | 10 | **保留接口**，改为事件订阅者 | 循环不再手调 Reporter；否则存在"输出过但没记录"的路径，I2/I8 立刻不成立 |
| `engine/terminal_reporter.go` | 47 | **保留为示例订阅者** | 与上一条同改 |
| `eval/benchmark.go` | 140 | **保留骨架**，扩断言 | 沙箱目录 + 校验脚本的机制在；补失败分类与 `MaxTurns` |
| `observability/{trace,tracker}.go` | 143 | **重写** | 手埋 Span 改为从事件派生 |
| `feishu/{bot,approval}.go` | 292 | **已降级为连接器** | 机器人只收发消息与上报；装配由注入的 factory 负责，审批变成 `cmd/agentops` 的 Policy |
| `cmd/{claw,agentops,bench}/main.go` | 232 | **已改为装配函数** | 三个入口正好验证注册点是否够用；内核没有新增任何 `if business == ...` |

关于复用率的准确说法：**现有 2721 行里约 1350 行能留下（50%）**；但新内核约 4000 行，所以**内核里只有约 35% 来自旧代码**，其余是事件日志、策略层、分层上下文这些当前完全不存在的东西。

---

## 7. 决策记录

| 选择 | 放弃的做法 | 理由 |
|---|---|---|
| 只追加事件日志 | 每轮保存完整消息快照 | 快照能恢复状态，但不能回答"为什么"。归因、eval、回放都需要因果链 |
| `tool/call` 不是事件 | 调用与结果各一条事件 | 两处真相必然漂移；`assistant/message` 已经完整记录了调用 |
| `assistant/error` 独立 | 把失败当一条空回复 | 混进去会让 `DeriveMessages` 需要判断有效性，判断逻辑就是 bug 温床 |
| 思考与行动各一条 `assistant/message` | 合并成一条回复 | 两段都进入了下一轮请求；合并后重建不出模型当时看到的输入 |
| 用量只记 token | 把金额写进 `session/end` | 单价会变，金额是 token × 现价的派生指标，不是发生过的事实 |
| trace / metrics 派生 | 运行时双写 trace 与计数器 | 双写会不一致，而且丢一次就永久丢失 |
| policy 在内核 | 每个工具内部自行检查 | 跨工具语义会分叉；"默认拒绝"必须是一处实现 |
| 失败分类是闭集，`canceled` 单列 | 复用 `timeout` 表达主动终止 | 超时可以重试、主动终止不能；混在一起让重试策略必然出错 |
| 分类随错误对象传播 | 每处调用点各自猜测 | `errkind.Of` 是唯一入口，未分类错误落 `internal`，不会空分类写进日志 |
| 三个注册点 | 通用插件系统（事件 + effect + 生命周期） | 插件系统的语义成本远超收益，且正是"极简长成框架"的入口 |
| 默认拒绝由内核判定，业务只授予 | 业务各自写黑名单，内核默认放行 | 黑名单永远漏项；删掉业务策略后写与执行必须自动停下 |
| `ask` 在没有审批通道时按拒绝处理 | 先放行、等审批通道接上再收紧 | 放行一个没人批准的请求，比拒绝一个本该批准的请求贵得多 |
| 冻结事件格式并留版本位 | 先自由演进，出问题再补 | 有用户后每个字段都改不动；成本前置极低 |

---

## 8. 落地顺序

### 行数预算

预算不是装饰：**超预算就是这个模块在偷偷干别的事**，先找出来砍掉再继续。

| 模块 | 预算（行） | 为什么是这个量级 |
|---|---|---|
| 事件日志 + `DeriveMessages` | 600–900 | 十一种事件的编解码与投影 |
| 循环 | 200–300 | 骨架就是"组装 → 调用 → 执行 → 记录" |
| 工具运行时（注册、并发、契约校验） | 500–700 | 4 个工具的实现另计 |
| 上下文（分层、压缩、锚点） | 500–800 | 压缩是最容易失控的部分 |
| 策略层 | 150–250 | 判定 + 默认拒绝 |
| Provider（接口、重试、用量） | 400–600 | 适配器本身很薄 |
| 装配 | 300–500 | `Run` 与 `Business` 接线 |
| 可观测（全为派生） | 200–400 | 没有任何手埋点 |
| **合计** | **2850–4450** | 与 §0 的"约 4 千行"一致 |

测试另计，预期 8–12k 行：I1–I8 每条都要有独立证据，加上工具契约的矩阵测试。

### 顺序

改根优先，其余按依赖推进。反过来做，每个模块都要返工一次。

| 步 | 内容 | 完成标志 |
|---|---|---|
| 1 | 事件日志 + `DeriveMessages` + 崩溃恢复 | I1、I2、I7 通过 |
| 2 | 循环改为读事件、写事件 | I4 通过；`session.go` 被删除 |
| 3 | 工具契约（`ErrorKind` / timeout / 输出上限 / 副作用） | I3 通过 |
| 4 | 策略层 + 三个注册点 | I5、I6 通过 |
| 5 | 上下文分层 + 压缩（事件化） | `context/compacted` 可派生 |
| 6 | 指标与 trace 改为派生 | I8 通过；`observability` 手埋 Span 删除 |
| 7 | 接一个真实业务 + eval | 四条迁移判据通过 |

> 第 5 步的「压缩」是丢弃式（`context/compacted` 记 `dropped[]`）；摘要式压缩（`context/compacted.summary` + LLM 摘要，保留早期关键结论）已在 [01-delivery-plan.md](01-delivery-plan.md) 阶段 G 落地：`summary` 是可选字段，重放时作为一条消息注入，摘要失败或超长则降级为纯丢弃。

与 `../BASELINE.md` 的关系：BASELINE 记录「已知问题在哪个阶段修」，本文件记录「改成什么样算完成」。两者冲突时以本文件为准，并回改 BASELINE。

---

## 9. Web 平台扩展约束（2026-12-06，目标契约，待实现验收）

依据：[Web 开发方案](web-concurrency-plan.md)、[API 与状态契约](web-api-contract.md)、[OpenAPI](web-openapi.json)。新增的是业务外层契约，不改变 §2 的事件信封、格式版本或 I1–I8。§2.4 补记源码已经存在的 `conflict`，没有新增 ErrorKind 实现或平台错误分类。

1. **内核单一真相与平台事实分离。** 内核事件是模型输入/调用/工具结果的唯一事实源；trace、公开事件、已记录用量与缓存只读派生。平台任务接收、ownership、语料授权、状态版本、恢复确认是平台数据库中的独立事实，不是另一份模型历史，不能回写为平台专用内核事件。HTTP 错误 code 不加入 ErrorKind 闭集。
2. **通用存储迁移先守 I1/I7。** CLI 保留 JSONL；Web 使用 PostgreSQL。后续通用接口只表达创建/打开、追加、增量读取、关闭，不携带租户、run ID、实例代次、通知或租约。平台在适配器构造时绑定 run，连续 seq 的事务追加与 run 区间更新原子提交，NOTIFY 仅平台实现；失败不继续写入或调用模型。可重建的增量派生缓存不成为另一份输入。
3. **run 不等于 session。** 一个会话可包含多个 Run/session-end；创建时初始化 session/start。运行前取 before_seq；首条为 before+1，end 为已经确认提交的本次前缀。用量仅累加本次区间的 assistant/message.usage，不能把累计 Session.Usage、Result.Usage 或 session/end.usage 当作本次值；缺 usage 使用 unknown/partial，不声称完整上游账单。指标仍能追溯到该区间。
4. **预算口径不改变 CLI。** 当前 MaxTokens 是会话累计闸；Web 将已记录基线与本次额度 checked-add 后传入，不能传本次额度直接代替累计上限。平台另控制主/摘要请求的调用槽位、有限输出和未知消费保守预留；在服务层先包装 Provider/SummaryProvider 再传入 Options，不使用评测 WrapProvider。非正数/溢出不能退化为无限制。
5. **私有工作区与默认拒绝。** 管理员不可变语料实体复制到每会话私有目录，不共享硬链接/符号链接，不接受客户端宿主机路径。Web 在 read 放行之前拒绝规范化的 `.claw/sessions`/`.claw/traces`；平台状态和凭证放工作区之外。只读/目录隔离不等于 OS 强沙盒，不更改本地 CLI 策略，也不放宽 Web 写/执行/MCP。
6. **公开投影不是原始日志。** 历史/SSE 共用字段/类型白名单；隐藏系统提示、thinking、原始工具参数/输出和内部路径。公开 seq 允许跳号，扫描游标包含被过滤事件；内核 seq 连续不变。run version 独立同步，不更新内容 Last-Event-ID。待确认的结束事件不能先被 checkpoint 越过再晚公开。
7. **取消与终态需收尾证据。** 浏览器断线不取消任务；cancel_requested 不是已停止。成功须本次结束记录、执行资源关闭和已提交区间确认，不能仅凭 nil error 或上一 run 的结束事件。关闭/持久完成无法确认则中断处理；确认的用户取消可无正常结束事件，但不伪造内核记录。终态条件转换不可被迟到取消覆盖。
8. **单实例重启不是分布式故障接管。** 持有部署排他许可和唯一启动代次；仅确认旧进程退出后处理可归属遗留运行。interrupted 与 recovery_required 持久化，原会话阻止新 run 和已有 queued 调度，保留查询/取消。用户确认后只重开新会话，不复制原对话、不自动重提交/原地续跑；消息配对补出的提示保留工具结果和副作用未知的状态。未知旧执行者未停止则拒绝接管。

静态契约测试：`docs/web_contract_test.go`；它不代表 HTTP/数据库/隔离/恢复或 I1–I8 已通过。通用内核接口扩展在步骤 4 单独提交并同步基线，平台适配另行验收。

### 9.1 步骤 4A：通用存储演进（2026-12-06，实现前约束）

- `session.Store` 只表达 `Head(ctx)`、`ReadAfter(ctx, afterSeq, limit)`、`Append(ctx, expectedSeq, type, data)` 和 `Close()`。存储句柄已经绑定某个会话，连续 seq 的预期值不是 run/身份/通知语义；读取只返回已提交事件，追加确认后才返回新 seq。追加失败或确认结果异常后当前 Session 不再写入，重新打开从权威前缀恢复。
- 通用创建/打开由 `StartWithStore` / `OpenWithStore` 负责 session/start 与格式校验；构造函数接管句柄，包括失败时关闭。关闭幂等并保留第一次关闭错误；关闭后操作返回通用 ErrClosed，同时兼容既有 `errors.Is(err, os.ErrClosed)` 分类。真实关闭失败用 Store 错误注入验证，不以二次 Close 模拟失败。现有 Start/Resume/OpenOrStart 和 Path 作为 JSONL 兼容入口保留；非文件 Store 的 Path 为空，任何内核派生不能依赖它。
- `harness.Options.OpenSession` 是资源装配入口，不是第四个业务语义注册点。默认仍使用工作区 JSONL；外部存储可注入仅打开已有会话的工厂。trace 从会话事件派生，`TraceDir` 可显式设置到工具根之外，未注入时保持 CLI 默认目录。
- 高频元数据从已确认 seq 增量更新；事件前缀缓存有条目和逻辑字节上限，可失效重建。Messages 和压缩始终调用既有 DeriveMessages，不保存或另行构造模型消息。压缩事件仍需原前缀以解释 dropped/summary；超过缓存上限时允许回退到权威存储重建，不裁掉历史来假装等价，不宣称所有大历史查询都是常量成本。
- 用量只统计 assistant/message，忽略 session/end 快照；负数和 int 溢出报错，不变成零或无限预算。平台的区间统计与 unknown/partial 仍由后续平台层处理；CLI 的累计预算含义不变。
- 现有无 context 的 Session 方法保留收尾语义，内部用独立背景 context 做持久操作；远程 Store 适配器必须自行限定每次 I/O 时长。JSONL 保持本地普通文件的 Write/Sync 语义，context 在操作前和记录间检查，不能对阻塞磁盘/Sync 承诺硬期限；不能用遗留后台写协程伪装已经停止。调用方可用 Events(ctx) 取消读取，不能因运行 context 已取消而默默省略结束记录。
- 这是通用内核演进，不是新业务接入；同步 kernel_files.txt，但不放宽 I2、业务词汇/连接器禁入或事件闭集测试。4A 未经编译/test/race/vet 前不能记为验收通过；PostgreSQL、HTTP 持久创建、任务和安全 SSE 不属于 4A 的实现证明。

### 9.2 步骤 4B：平台 PostgreSQL（2026-12-07，开发中）

细化依据先行记录于 [web-postgres-storage.md](web-postgres-storage.md)。平台借用连接池并构造 owner/run-bound Store；内核签名和事件不变。事务采用会话行 → run 行锁定顺序，连续 seq 与区间/version 原子提交；失败写句柄不能重试。创建幂等占位、初始化事件与响应属于平台事务，journal 属于跨介质证据；数据库读失败、commit 不明确或证据不匹配不能当作可删除目录的依据。运行中的全量对账不是合法补偿方式，启动恢复还需旧进程停止/单实例前提。当前只落盘存储基础和测试，HTTP 装配及恢复流程尚未接入，未编译/真实数据库验收，不放开依赖闸或扩大工具权限。

### 9.3 通用派生产物装配扩展（2026-12-07，实现前约束）

- 依据：步骤 5 独立 TraceAllocator 已验证，但现有 harness 直接导出 trace、Registry 直接 spill，平台无法在写入前施加资源闸。只在既有 harness/tools 文件扩展通用资源装配，不新增内核模块或业务注册点；不改变事件/Store、DeriveMessages、ErrorKind 闭集、CLI 默认行为或内核文件集合。
- `harness.Options.TraceOutput` 接收从已提交事件派生的 Span；非 nil 时完全替代默认文件导出，与非空 TraceDir 互斥，配置错误在打开 Session 前拒绝。读取/导出错误与 run error 合并，保留非空 Result/Session 的调用方关闭责任；不写第二份历史，不把 trace 成功作为 run 完成证明。未注入时保留旧 CLI best-effort 行为。
- `harness.Options.SpillOutput` / `tools.OutputSink` 仅处理超过统一 inline 闸的工具全文；回调返回可记录的有限单行引用，格式/非空/长度核验。Registry 仍负责 UTF-8 预览和明确的全文/预览说明。保存失败标记工具结果错误（既有 internal/canceled/timeout 分类），不透传底层错误/路径，不回退默认写入或重试。平台 sink 必须另外锁存资源错误并阻断后续模型调用，单个 tool/result 错误不自动证明服务已停止。
- 回调是可信资源操作，不是浏览器参数；平台身份、额度与清理协议仅存在外部闭包，不进入 Options 字段/事件。可信装配可将 run ID 作为事件关联标签传入 Options，但它不赋予权限，也不替代平台归属、事件区间或最终状态判定。SpillOutput 接收执行 context；TraceOutput 接收去除运行取消的收尾 context，以便已取消任务仍可导出确认事件；可信适配器必须自行提供有限 I/O 期限，普通文件 Sync/不守约回调仍只能实际 join，不能起 goroutine 超时逃逸。
- 这只是通用输出接入准备，不等于 TraceAllocator 已生产装配，也不保证物理磁盘/RSS 硬上限。引用可否被授权分页取回由外部适配器负责；不宣称已实现 Web 产物读取 API，不开放 Web bash/write/MCP。默认 CLI 原预览/相对路径/分页命令保持。
- 测试须覆盖未注入默认行为、只调用外部 sink 且无默认目录、工具成功/失败的大输出、无效引用/保存错误、取消与并发调用、Trace 参数互斥、读取/导出错误合并及实际回调返回前 Run 不结束。既有 I1–I8/架构测试不放宽；编译/专项及全量 Go 回归另行记录。此通用演进的具体差异在阶段提交前独立审查，不混淆为纯平台零内核改动。
- 实现后证据：用户另行完成五文件 gofmt、四包专项及全量 test/race/vet/diff/status；助手核验 brwv1gd7f.txt，新增 tools 4/harness 5 共 9 项全部 PASS，架构专项通过。详细耗时及边界见 [步骤 5 中央记录](web-durable-runs.md)；明确关闭 PG，不算真实 Web/模型/进程恢复或生产分配器装配验收。
- 后续平台适配状态：Artifacts/WithArtifacts/Executor opt-in 输出接入已由用户独立完成六文件 gofmt、三包专项与全量 test/race/vet/diff/status；助手核验 bd2z2uesf.txt，新增 12 项顶层测试全部 PASS（含绑定前故障子场景），架构专项通过，部分其他包缓存。真实 PG 显式关闭，不算 SQL/实际 Web 验收；本批证据独立，不沿用上一批 9 PASS。仅在平台闭包保留 owner/session/run 和 capability，trace 从同一 Session 的本次确认区间复用 DeriveTrace；写入 fault 停接入与主/摘要调用，实际模型/Store 关闭及写入 join 后 Seal，再 Finalize。此批不另改内核文件/事件/Store，不将引用视为已有授权取回接口，也不声称所有工具文件 Close 或 RSS/物理磁盘硬边界已获证明。完整生产 lifecycle 与真实 PG/Web 重启仍未验收，503 和步骤 5 开发中状态保持。

### 9.4 实际生命周期接线状态（2026-12-07，非 PG Go 回归已通过）

实施契约见[中央记录](web-durable-runs.md)与[生命周期说明](web-runtime-lifecycle.md)。实际 cmd/web 已落盘固定私有 runtime、permit/PG/已知代次恢复、完整有限 DB↔工作区核验、allocator-aware Worker 和 HTTP 停接入/实际 join；不调用递归删除 Reconcile，未知证据/未接受占位保留拒绝。全部请求/领取/执行/模型/Store/产物/Manager 真实收尾确认后才 pool→permit，不明确驻留、不重试放锁；Done/取消/socket Close 不是停止证明。主/摘要共享每 run 的有界 Group，Compact 零值仍关闭压缩，不使用 WrapProvider。新增 16 项测试；用户已独立完成本批 14 文件 gofmt、五包专项及全量 test/race/vet/diff/status，助手核验 b9rflv23m.txt，15 项非 PG PASS、PG 四子场景 SKIP，不沿用旧 Artifacts 12 PASS。真实 SQL 与完整应用尚未验收。此后 OpenPool 凭证父目录别名隔离补强与 1 项非 PG 测试源码已落盘；父目录规范化后按 inode 祖先拒绝读取根深层别名、打开已核验路径，不放宽 TLS、不读取真实凭证。历史：助手两文件验证链被安全评估服务不可用阻断，未启动。用户随后独立完成两文件 gofmt、凭证专项及全量 test/race/vet/diff/status，完整链通过、新加 1 项 PASS，不沿用首批 b9rflv23m.txt；累计 17 项生命周期测试中 16 非 PG 已通过，PG 显式关闭，不算 SQL/完整应用验收。未改内核文件、事件、Store、ErrorKind 闭集或基线清单；HTTP 成功、占位恢复/释放、Prune/下载、生产认证与完整重启仍待，503 保持，不进入步骤 6/7。
