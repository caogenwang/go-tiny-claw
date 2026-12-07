# 基线：阶段 0 的范围契约与验收记录

> 这份文件记录「哪些已知问题在哪个阶段修、哪些明确不修」，是整条施工路线的范围契约。
> 每个阶段结束时更新一次；路线本身见 `../deepseek-harness/notes/go-tiny-claw-roadmap.zh.md`。
> 目标架构与验收标准见 `docs/00-design-constraints.md`。两者冲突时以它为准，并回改本文件。

## 阶段 0 的界定

阶段 0 只做一件事：**把「引擎的行为」和「引擎的 bug」分开**。

此后任何一次「改设计 → 重跑 eval → 看通过率」的变化，都能归因到设计本身，而不是底层噪声。不带这一步做后面任何实验，都无法区分「我的设计变好了」和「这个 bug 恰好被绕开了」。

## ARCHITECTURE.md §8 十六个问题的归属

| # | 问题 | 状态 | 落在哪 |
|---|---|---|---|
| 1 | bash 失败不被识别为错误 | ✅ 已修 | 阶段 0 |
| 2 | `defer turnSpan.EndSpan()` 写在 `for` 里 | ✅ 已修 | 阶段 0 |
| 3 | `lastToolCall` 只在 `idx == 0` 赋值 | ✅ 已修 | 阶段 0 |
| 4 | 主循环没有最大轮数限制 | ✅ 已修 | 阶段 0 |
| 5 | 子智能体未接线 | 待修 | 阶段 5 |
| 6 | 路径未校验，可 `../../` 逃逸 | ✅ 已修 | 阶段 0 |
| 7 | 工具清单顺序不稳定 | ✅ 已修 | 阶段 0 |
| 8 | 飞书消息手工剥 JSON，解析脆弱 | 待修 | 阶段 4（与审批路径一并改） |
| 9 | Session 只在内存，无持久化 | ✅ 已修 | 阶段 A：事件日志落在 `.claw/sessions/<ID>.jsonl`，同一会话可续跑 |
| 10 | 成本单位混用（`TotalCostCNY` 却打印 `$`） | ✅ 已修 | 阶段 A：金额由 token × 价格表派生，统一按 ¥ 打印 |
| 11 | `cmd/agentops` 工作区路径依赖 `os.Getwd()` | 待修 | 阶段 7（入口装配） |
| 12 | `TestCase.MaxTurns` 声明但未使用 | ✅ 已修 | 阶段 0 已接线；阶段 A 起每轮上限也写进 `turn/end.reason` |
| 13 | `cmd/claw` 注释与实参不符（Thinking 开关） | 待修 | 阶段 3（Plan Mode 条件注入） |
| 14 | 零测试文件 | ✅ 已起步 | 阶段 0 起持续 |
| 15 | `spawn_subagent` 把失败当成功返回 | 待修 | 阶段 5 |
| 16 | ClaudeProvider 的 `required` 类型断言 | 待修 | 阶段 2（工具 schema 生成） |

「待修」不等于「欠债」：每一项都绑定到后面某个阶段，因为那里才第一次真正需要它。没被任何阶段需要的（#9）在这张表里明确记为不修。

## 阶段 0 的改动

| 文件 | 改动 | 为什么 |
|---|---|---|
| `internal/tools/bash.go` | 非零退出码、超时、无法启动都返回 `error`；失败时仍返回已捕获的输出；`command` 为空直接拒绝 | 原实现永远 `return (msg, nil)`，`IsError` 恒为 false，死循环检测与报错救援对 bash 全部失效 |
| `internal/tools/registry.go` | 工具失败时把输出拼进返回文本；`Register` 维护注册顺序，`GetAvailableTools` 按序返回 | 只传 error 会丢掉 stderr；map 遍历顺序随机会让工具清单抖动、影响供应商提示词缓存 |
| `internal/tools/paths.go`（新增） | `ResolveInWorkDir`：拒绝绝对路径、拒绝越界、逐级拒绝符号链接 | 四个工具里三处裸 `filepath.Join`，`../../` 可逃逸 |
| `internal/tools/{read,write,edit}_file.go` | 改用 `ResolveInWorkDir` | 同上 |
| `internal/engine/loop.go` | 轮次体抽成 `runTurn`，`turnSpan` 的 `defer` 落在函数内；新增 `maxTurns`（默认 25，`WithMaxTurns` 可调）与 `ErrMaxTurnsExceeded`；死循环检测改为整批失败聚合 | Turn Span 时长失真、主循环可无限烧 token、检测只看批内第一个工具 |
| `internal/engine/reminder.go` | 拆出 `Reset()`，由主循环在「整批全部成功」时调用 | 让「连续失败」的语义对齐到整批，而不是一条特定消息 |

### 刻意留在原地的

- **字节截断**（`clipOutput`、`read_file` 的 8000 字节、`registry.truncate`）：会切断 UTF-8 多字节字符，但改法是「按 rune 截断 + 全文落盘」，属于阶段 2 的工具契约，代码内以 `TODO(阶段 2)` 标记。
- **错误类型化**：现在仍是 `fmt.Errorf`。`ErrorKind` 是阶段 2 的中心任务，此处不提前半实现。
- **`RunSub`**：当时未接线也未修，计划在阶段 5 处理；现已降级为独立事件会话（见文末）。

## 验收记录（2026-11-29）

环境：`go1.27.4 darwin/arm64`（`/usr/local/go/bin/go`，未在 PATH 上）。

```text
go build ./...            → 通过
go vet ./...              → 通过
go test -race -count=2 ./...  → 三个有测试的包全部 ok
go test ./... -v          → 21 个顶层测试，44 个含子测试
```

按路线 §4 的四条验收逐条对应：

| 验收项 | 证据 |
|---|---|
| 路径逃逸被拒 | `TestResolveInWorkDir`（10 个子用例，含符号链接逃逸）+ `TestFileToolsRejectEscape`（3 个工具 × 3 种越界） |
| bash 非零退出后 `IsError` 为真 | `TestBashNonZeroExitIsError`、`TestBashFailureThroughRegistry`（后者经完整 Registry 路径，并断言 stderr 与退出码都回到模型） |
| Turn Span 时长不再等于总时长 | `TestTurnSpansCoverOnlyTheirOwnTurn`：轮内工具耗时 40ms、共 3 轮工具 + 1 轮收尾，断言每个有工具的 Turn 时长 `< 根 Span 的一半` |
| 达到 `MaxTurns` 被拦截 | `TestRunStopsAtMaxTurns`（断言 `errors.Is(err, ErrMaxTurnsExceeded)`） |

## 阶段 A 的改动（2026-11-30）

换根：会话状态从内存搬到只追加的事件日志，模型输入只从日志派生。

| 文件 | 改动 | 为什么 |
|---|---|---|
| `internal/session/{event,log}.go`（新增） | 十一种事件的类型与 JSONL 日志：`Append` 落盘并 Sync 后才返回；`Open` 截掉尾部残片；`Read` 校验 seq 连续 | I7 的前提；残片是未确认的写入，不该让整个会话读不出来 |
| `internal/session/derive.go`（新增） | `DeriveMessages`：唯一构造 `[]schema.Message` 的地方；工具结果按 `tool_calls` 顺序排列；未知事件报错；孤儿结果报错、缺失结果补显式说明 | I1、I2；并发落盘的顺序天然不稳定，读回来必须稳定 |
| `internal/session/writer.go`（新增） | `Session` 写入句柄：`Start`/`Resume`/`OpenOrStart`，用量从事件累加 | U2；不再有第二份内存状态 |
| `internal/engine/loop.go` | `Run` 改为「写事件 → 派生上下文 → 调模型 → 执行 → 写事件」；思考与行动各记一条；`turn/end` 与 `session/end` 写入原因；不再用内存 Compactor | 压缩不落事件就无法重建，阶段 5 会以 `context/compacted` 重新接上 |
| `internal/context/session.go` | 删除 | 唯一的结构性改造 |
| `internal/observability/tracker.go` | 不再累计费用，只记单次延迟与用量；新增 `CostCNY` | 金额是派生指标，累计量必须从事件算 |
| `cmd/claw`、`cmd/agentops`、`internal/feishu`、`internal/eval` | 改用 `session.OpenOrStart`，`Run` 接收用户消息 | 三个入口正好验证会话 API 是否够用 |

**已知遗留**（阶段 A 当时）：`RunSub` 仍自建消息序列，I2 的 archtest 待它降级为独立会话后再加——现已完成，见文末「阶段 H 之后」。

### 验收记录

```text
gofmt -l .            → 无输出
go vet ./...          → 通过
go test ./...         → 全部通过（36 个顶层测试，63 个含子测试）
go run ./cmd/bench -base-url http://localhost:1234/v1 -model qwen2.5-coder-7b-instruct-mlx
                      → 1/3，与换根前持平（001 通过；002 撞轮数上限；003 产物只有 1 字节）
```

| 不变量 | 证据 |
|---|---|
| I1 | `TestDeriveMessagesGolden`（固定事件序列 → 固定消息序列）、`TestRequestsMatchDerivedContext`（每次请求实际发出的消息 = 从当时事件前缀派生出的消息） |
| I4 | `TestSessionEndReasons`（`continue`、`continue`、`model_stopped`，且 `session/end` 之前必有 `turn/end`） |
| I7 | `TestLogOpenRecoversTail`（尾部残片被截掉，续写后 seq 仍连续）、`TestResumeContinuesTurns`（续跑接着编号，历史不丢） |

## 阶段 B 的改动（2026-11-30）

三件事：失败有分类、长输出不丢、长任务有闸。

| 文件 | 改动 | 为什么 |
|---|---|---|
| `internal/errkind`（新增） | 失败分类闭集（11 个取值）与携带分类的 `Error`；`Of` 把未分类错误归为 `internal` | I3 的前提；文本匹配不可靠，分类必须随错误对象走 |
| `internal/provider/classify.go`（新增） | provider 错误按 HTTP 状态码分类；400 再看文本识别「上下文超长」 | 各家都用 400 表达多种含义，状态码优先、文本兜底 |
| `internal/tools/{paths,read_file,write_file,edit_file,bash}.go` | 每种失败路径贴分类：参数→`invalid_args`、越界→`denied`、文件系统→`not_found`/`denied`、非零退出→`exit_code`、超时→`timeout` | 工具是失败的主要产地，分类在产生处贴最准确 |
| `internal/tools/registry.go` | 结果统一带 `ErrorKind`；未分类错误落 `internal`；输出超过 8000 字节时落盘 | 执行层是唯一收敛点，新增工具自动继承这两条 |
| `internal/tools/spill.go`（新增） | 预览按字符边界截断，全文写 `.claw/outputs/<工具>-*.txt`，回路径与 `sed` 提示；落盘失败写进回给模型的文本 | 原来的 8KB 截断会静默丢内容，模型以为预览就是全文 |
| `internal/engine/loop.go` | `WithMaxTokens`、`WithMaxDuration`、`ErrBudgetExceeded`；预算到点时 `turn/end` 与 `session/end` 都写 `budget` | U4；可控中止不能被归成崩溃 |
| `cmd/claw` | `-max-turns`、`-max-tokens`、`-max-seconds`；中止与崩溃分开收尾 | 预算必须能从命令行设定，否则等于没有 |
| `internal/session/derive.go` | 读取时校验：失败结果必须有闭集内的分类，成功结果不得带分类，`assistant/error` 同样校验 | I3 在读取侧兜底，写错的事件立刻暴露 |

**`canceled` 是新增的第 11 个取值**：超时可以重试，主动终止不能，混成一个值会让重试策略必然出错。

### 验收记录

```text
gofmt -l .            → 无输出
go vet ./...          → 通过
go test -race ./...   → 全部通过（60 个顶层测试，89 个含子测试）
go run ./cmd/bench -base-url http://localhost:1234/v1 -model qwen2.5-coder-7b-instruct-mlx
                      → 1/3，与阶段 A 持平（001 通过；002 撞轮数上限；003 产物 1 字节）
```

| 不变量 | 证据 |
|---|---|
| I3 | `internal/errkind/errkind_test.go`（闭集完整性、`Of` 的包装穿透与兜底）、`internal/tools/errkind_test.go`（每个工具每种分类至少一例）、`internal/session/derive_test.go`（读取时拒绝空分类、集外分类、成功结果带分类） |
| I4 | `TestRunStopsAtTokenBudget`（累计用量到线 → `budget`）、`TestRunStopsAtWallClockBudget`（到点 → `turn/end` 与 `session/end` 都写 `budget`，失败调用记为 `timeout`） |

## 阶段 C 的改动（2026-11-30）

两件事：默认拒绝，以及把「业务」收敛成三个注册点。

| 文件 | 改动 | 为什么 |
|---|---|---|
| `internal/policy`（新增） | `Decision`(allow/deny/ask)、`Call{ID,Tool,SideEffect,Known,Arguments}`、`Verdict`；`Default` 拒绝有副作用的工具，`AllowAll` 供可信入口显式选用 | I5。默认放行 + 黑名单会让新业务一上手就拥有全部权限，且黑名单永远漏项 |
| `internal/engine/loop.go` | `WithPolicy`；执行前判定并写 `policy/decision`；拒绝走 `tool/result` + `ErrorKind=denied`；`ask` 在没有审批通道时按拒绝处理 | 拒绝必须是可解释的失败，模型能据此换策略 |
| `internal/business`（新增） | `Business{Name, Tools, Prompt, Policy}`、`PromptLayers{Role,Playbook,Dynamic}`、`State` | I6：业务只能通过这三个注册点影响行为；`Tools` 是工厂，工作区由装配处给 |
| `internal/context/prompt.go`（替换 `composer.go`） | L0 内核提示词常量 + `Compose(state, layers)` 分层拼接 + `LoadProjectContext` | 提示词顺序由内核固定；AGENTS.md 与技能只是业务可选的 L3 内容 |
| `internal/harness`（新增） | `Run(ctx, Business, Options)`：开会话、建注册表、装配 provider、执行、返回 `Result{Session,Resumed,Usage}` | 装配只在一处；评测钩子（`WrapProvider`/`WrapRegistry`）也不进内核 |
| `internal/engine/loop.go` | `NewAgentEngine` 去掉 `PlanMode` 参数，改由 `WithPrompt` 注入分层提示 | Plan Mode 是业务提示词，不是内核能力 |
| `cmd/claw` | `planModePlaybook` 与 `clawBusiness(planMode)` 移入 `cmd/claw/business.go`；主流程只剩参数解析与 `harness.Run` | 端到端验证注册点够用 |
| `cmd/agentops` | `opsBusiness()` + `opsPolicy`：高危命令挂起飞书审批，结果回到 `policy/verdict`；`opsPolicy` 从 ctx 取 Reporter | 审批属于业务策略，飞书只是一个审批通道 |
| `internal/feishu` | factory 改为 `func(ctx, sessionID, prompt, Reporter) error`，bot 不再持有 workDir/model | 机器人退化成连接器，装配由入口负责 |
| `internal/eval/benchmark.go` | 改走 `harness.Run`，用 `WrapProvider`/`WrapRegistry` 计数 | 跑分与 CLI 走同一条装配路径，指标才可比 |

**`ask` 只接了一个通道**：`policy.Ask` 的定义已就位，但目前只有 `cmd/agentops` 实现了人工审批；其余入口把 `ask` 当拒绝，不会静默放行。

### 验收记录

```text
gofmt -l .            → 无输出
go vet ./...          → 通过
go test -race ./...   → 全部通过（73 个顶层测试，105 个含子测试）
go run ./cmd/bench -base-url http://localhost:1234/v1 -model qwen2.5-coder-7b-instruct-mlx
                      → 1/3，与阶段 B 持平
go run ./cmd/claw -prompt "用 bash 执行 echo hello" -dir <临时目录>
                      → 工具被调度并执行，会话与 trace 落盘，退出码 0
```

| 不变量 | 证据 |
|---|---|
| I5 | `TestDefaultPolicyDeniesSideEffectTools`（默认拒绝写工具）、`TestPolicyGrantsAndReadOnlyDefaults`（授予后执行，只读始终放行）、`TestRunDefaultsToDenyWithoutBusinessPolicy`（从装配层验证：文件根本没落地） |
| I6 | 三个入口（claw、agentops、bench）都只构造 `Business` 与 `Options`；内核无新增 `if business == ...` 分支 |
| I2 | 提示词只在 `context.Compose` 里拼装，`system/prompt` 事件记录最终内容（`TestRunWritesPromptLayers`） |

## 阶段 D 的改动（2026-12-01）

把「能不能跑通」从「模型行不行」里拆出来，让通过率能被归因。

| 文件 | 改动 | 为什么 |
|---|---|---|
| `internal/eval/cases.go`（新增） | `Track`（harness / model）与内置 11 条用例 | U5。用例要 ≥10 条才有统计意义 |
| `internal/eval/benchmark.go` | `RunSuite` 返回 `*Report`，按轨道统计 `ByTrack`；`BenchmarkRunner.SandboxRoot` 可指向临时目录 | 模型不行不能冒充内核不行；测试不写进仓库 |
| `cmd/bench` | 改用 `eval.DefaultSuite()` | 用例与判卷收进一处，跑分入口不再手写 |
| `internal/eval/benchmark_test.go`（新增） | 离线测试：判卷只看产物、轨道分离、`max_turns` 归因、用例结构校验 | 跑分机制本身不依赖真实模型就能验证 |

轨道按**失败归因**划分，不按用到的工具划分。首轮把 `test_005`（大文件定位）与 `test_008`（重复读取）挂在 harness 轨道，查会话日志发现落盘提示与读取都正常、是模型自己编了内容，于是改归 model 轨道——轨道标错比没有轨道更误导。

### 验收记录

```text
gofmt -l .            → 无输出
go vet ./...          → 通过
go test -race ./...   → 全部通过
go run ./cmd/bench -base-url http://localhost:1234/v1 -model qwen2.5-coder-7b-instruct-mlx
                      第 1 轮 → 6/11（harness 4/4，model 2/7）
                      第 2 轮 → 6/11（harness 4/4，model 2/7），temperature=0 下无波动
```

| 不变量 | 证据 |
|---|---|
| I8 | `TestRunSuiteSplitsTracks`（模型轨道失败不拖累 harness 轨道通过率）、`TestRunSuiteReportsMaxTurns`（撞轮数上限与崩溃分开）、`TestRunSuiteValidatesArtifacts`（判卷只看物理产物） |

## 阶段 H 之后：I2 单一真相兜底（2026-12-02）

`RunSub` 从「内存里自拼消息序列」改为独立事件会话：它写自己的 JSONL 日志，上下文由 `DeriveMessages` 派生，子智能体的模型输入同样可重建（I1/I2）。摘要器元调用的 `[]schema.Message` 也移入会话包（`session.SummaryMessages`）。随之删除已无调用方的内存压缩 `internal/context/compactor.go`。

新增 `internal/archtest/single_truth_test.go`：AST 扫描全仓非测试 `.go`，`[]schema.Message` 复合字面量与 `make([]schema.Message, ...)` 只允许出现在 `internal/session`，其余代码必须经 `DeriveMessages`。

同批把 token 计量抽成注入点：`session.TokenCounter` + 引擎 `WithTokenCounter`，默认 `EstimateTokens`（字符近似），真实 tokenizer 由此接入而无需改内核；`CompactIfNeeded` 的 before/after 与触发阈值都走注入实现（`TestCompactIfNeededUsesInjectedCounter`）。

审批通道补上第二种实现：引擎新增 `policy.Approver` 注入位（`WithApprover` / `harness.Options.Approver`），策略返回 `ask` 时由它决定放行或拒绝；`cmd/claw` 提供 `stdinApprover`（终端 y/N），与飞书卡片并列，未装配通道时仍按拒绝（`TestDecideAskUsesApprover`、`TestStdinApprover`）。

## 阶段 0 之后仍未解决的观测缺口

这些不是 bug，是后续阶段的输入，记在这里避免被当成遗漏：

- trace 里没有 `compact` / `approval.wait` / `provider.retry` 节点（阶段 7）
- 日志无关联 ID，并发任务的工具输出交错后无法归因（阶段 7）

## Web 步骤 4A：通用内核存储演进（2026-12-06；2026-12-07 用户确认已提交）

这是通用内核演进，不是业务接入；依据先行记录于 `docs/00-design-constraints.md §9.1`，说明见 `docs/web-session-storage.md`。用户已确认第三步提交推送，随后确认 4A 已提交并授权继续 4B PostgreSQL 平台适配；修复版回归与远端状态未独立核验。

| 文件 | 改动与边界 |
|---|---|
| `internal/session/store.go`（新增） | 绑定会话的 Head/ReadAfter/expectedSeq Append/Close；JSONL 适配，不携带身份/run/通知 |
| `internal/session/log.go` | 顺序读游标、预期序号检查、Write/Sync 失败拒写、确认末尾与幂等关闭；不是跨进程锁 |
| `internal/session/projection.go`（新增） | 增量元数据、2048 条/4 MiB 逻辑内容前缀缓存、失效重建、checked usage；超限完整读取回退，不缓存模型消息 |
| `internal/session/writer.go`、`compact.go` | 通用创建/打开、句柄所有权、Events(ctx)，保留 CLI API；压缩校验原前缀，不依赖 Path |
| `internal/harness/harness.go` | OpenSession/TraceDir 资源装配、通用 trace 读取、保留运行/用量/关闭错误 |
| `internal/engine/loop.go` | thinking/action 用量合并的负数/溢出检查；累计 MaxTokens 语义不变 |
| `internal/archtest/kernel_files.txt` | 显式纳入两个新增通用文件；不放宽消息单一真相、事件/错误闭集、业务禁入测试 |
| 新增 session/harness Store 测试与 engine usage 测试 | 契约、失败与缓存重建、读取计数、压缩/续跑、无 Path 装配及并发回归；首次内核专项通过，修复版待重验 |
| `cmd/web/chat_test.go` | 2026-12-07 适配幂等关闭：Store 边界实际关闭错误注入，检查错误合并、重复关闭保留错误和资源不可继续使用；保留取消/退出回归 |

**验证记录**：用户在本会话执行首次 gofmt 与内核四包专项成功（session/harness/engine/archtest 为 0.946s/0.823s/2.061s/1.563s）。首次全量 test 失败于 Web 关闭断言：新 ErrClosed 未保留 os.ErrClosed 分类，以及旧测试用重复 Close 模拟失败。修复已落盘，ErrClosed 兼容原分类并用 Store 注入真实关闭错误；修复版格式化与回归尝试仍被权限服务阻断。首次链在全量失败处停止，race/vet/diff/Git 查询没有执行；用户随后确认 4A 已提交，但修复版验证结果与远端状态未独立核验。没有实际应用成功证据。JSONL 普通文件 Write/Sync 不承诺阻塞磁盘的硬期限；远程 Store 适配器须限定操作时间。PostgreSQL 事务/连续 seq/run 区间及真实恢复一致性属于 4B，不能以测试 fixture 或内核变更代替验收。

## Web 步骤 4B：PostgreSQL 存储基础（2026-12-07，开发中）

依据及验收边界见 `docs/web-postgres-storage.md`。本轮只新增平台层 `internal/platform/storage` 与 `internal/platform/run`，未修改内核文件、事件或基线清单：事务迁移/ownership、绑定执行者的 Store、连续 seq/run 区间/version 原子追加、创建幂等占位/start/响应同事务、journal 对账，以及按 run 区间派生 unknown/partial 用量。新增单测与显式真实 PostgreSQL 测试；数据库用例只允许 claw_test 专用账号及测试本次新建的随机 schema，未配置凭证时明确 skip。

`go.mod` 加入固定候选 pgx/v5 v5.7.6；模块版本查询、格式化/mod tidy/编译/专项/全量 test/race/vet/diff 与 Git 状态均被权限评估服务阻断，未执行，go.sum 未生成，不称依赖已下载或实现已经编译。未连接、迁移、重启或重装数据库，未启动应用/模型，未提交推送 4B。HTTP 创建协调器、失败占位释放、旧进程已停止前提下的启动恢复及连接池生命周期尚未接入，现有 503 依赖闸保留。本轮不是完整步骤 4、真实任务、SSE 或生产多用户验收。
