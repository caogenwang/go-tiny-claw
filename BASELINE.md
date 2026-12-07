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

## Web 步骤 4B：PostgreSQL 存储基础（2026-12-07，用户最新确认步骤 4 已提交；验收待核验）

依据及验收边界见 `docs/web-postgres-storage.md`。步骤 4B 新增平台层 `internal/platform/storage` 与 `internal/platform/run`，未修改内核文件、事件或基线清单：事务迁移/ownership、绑定执行者的 Store、连续 seq/run 区间/version 原子追加、创建幂等占位/start/响应同事务、journal 对账，以及按 run 区间派生 unknown/partial 用量。新增单测与显式真实 PostgreSQL 测试；数据库用例只允许 claw_test 专用账号及测试本次新建的随机 schema，未配置凭证时明确 skip。

`go.mod` 加入固定候选 pgx/v5 v5.7.6；模块版本查询、格式化/mod tidy/编译/专项/全量 test/race/vet/diff 与 Git 状态被权限评估服务阻断，未执行。原有 go.sum 存在，新增依赖校验项未解析补齐，不称依赖已下载或实现已经编译。助手当时未连接、迁移、重启或重装数据库，未启动应用/模型，未提交推送 4B；用户随后确认步骤 4 已提交并授权继续，不把提交确认当作联调通过。HTTP 创建协调器、失败占位释放、完整启动对账及连接池生命周期尚未接入，现有 503 依赖闸保留。

## Web 步骤 5：持久任务、预算与单实例重启（2026-12-07，组件 Go 回归通过；最新生命周期已接线，首批及凭证别名补强均已通过独立非 PG Go 回归）

**最新生命周期增量**：实际 `cmd/web` 已落盘固定私有 runtime、permit/pool、仅检查版本、已知旧代次恢复、DB 完整有限来源清单与 Manager 双向保守核验、TraceAllocator/WithArtifacts/有界主摘要/Worker 和最后监听 HTTP。Manager 构造也限制全部 state 条目；不调用递归删除 Reconcile，pending 创建或未知证据保留并拒绝。停止先关闭接入/socket，再实际 join handler、Worker、槽位、产物和 Manager，全部确认才 pool→permit；不明确锁存并故障驻留，不把 Done/取消当停止证明。新增 16 项顶层测试；用户已独立完成本批 14 文件 gofmt、五包专项及全量 test/race/vet/diff/status，助手核验完整输出 b9rflv23m.txt。新增 15 项非 PG 全部 PASS，新增 PG 四个子场景 SKIP，不能用父 PASS 证明 SQL；部分其他包缓存，不沿用旧 Artifacts 12 PASS。助手此前 Git 查询/验证链/文档 Agent 被服务不可用阻断仍保留为历史，用户已执行链不能继续记为未执行；当时 main...origin/main、无暂存条目，不是实时远端证据。Compact 零值仍关闭压缩；未运行真实 PG/模型/应用，HTTP 成功处理/占位释放/Prune/下载/生产认证和完整重启未完成，503 保持。完整契约与复现链见 [中央记录](docs/web-durable-runs.md)和[生命周期说明](docs/web-runtime-lifecycle.md)；此后实际 OpenPool 的凭证父目录深层别名隔离补强及 1 项非 PG 测试源码已落盘：父目录规范化后按 inode 祖先拒绝可读根并打开已核验路径，不放宽 TLS。助手两文件验证链被安全评估服务不可用阻断是历史，用户随后独立完成两文件 gofmt、凭证专项及全量 test/race/vet/diff/status，完整链通过，新加 1 项 PASS。专项 storage 0.661s，全量 Web/storage/archtest 1.245s/0.763s/1.207s，race 2.521s/2.199s/2.760s，部分其他包缓存；不沿用首批 b9rflv23m.txt。累计 17 项生命周期测试中 16 非 PG 已通过，PG 显式关闭，不算 SQL 或完整应用验收。以下保留各批历史证据，步骤 5 不标完成。

依据与完整缺口见 `docs/web-durable-runs.md`。此前已验证的增量仅在平台层，不修改内核、CLI、kernel_files.txt 或已提交的 001.sql；最新通用输出扩展另按设计约束 §9.3 记录，不能继续概括成纯平台零内核修改：

| 位置 | 改动与边界 |
|---|---|
| `storage/migrations/002.sql`、`postgres.go` | 增量迁移；保留 v1 原摘要、v2 校验完整前缀，版本与 DDL 同事务 |
| `run/state.go`、`completion.go` | 安全 Run DTO/状态转换、开始/区间/用量证据、B+Q checked-add、基于停止/关闭/本次 ending 的终态派生；不是模型费用硬上限 |
| `scheduler/permit*.go` | 本机 Linux/macOS 固定私有文件排他许可与持久 machine/lock 身份；新 instance/generation，不删除或超时抢占，不支持多副本/网络文件系统 |
| `storage/runs.go`、`queue.go` | 原子幂等接收、有限接收/执行额度、公平领取、FIFO/活跃排斥、取消意图和固定 MVCC 快照 |
| `storage/startup.go`、`completion.go`、`usage.go` | 已知旧归属中断/恢复阻断、未知归属拒绝、条件终态及同事务区间用量；仍需可信执行器提供实际停止/关闭证据 |
| 新增单测、文件锁及 PG 测试 | 幂等/过期/额度/回滚、公平/FIFO/取消、旧代次/未知归属、终态与迁移失败回滚；SQL/ending 为 fixture，文件锁子进程不代表实际 Web 生命周期 |

此前 Read/Edit/Write 成功，格式化、依赖解析、编译、专项/全量 test/race/vet、显式 PG 与最新 Git 查询均未执行或未取得输出；补充测试后的 Git 查询再次受同一权限服务阻断。没有后台 agent、应用/数据库/模型运行、暂存、提交或推送。真实 worker、主/摘要 Provider 输出/调用/未知 usage 预算、取消与许可丢失收尾、HTTP 成功路由/配置/池生命周期/完整启动对账尚未装配。步骤 5 不标完成，不进入步骤 6/7，保持 v1 503 闸；之后须独立验收、检查最新差异和分支后按授权提交推送。

用户随后在本会话执行 mod tidy（pgx/v5 v5.7.6 及依赖）与平台 gofmt，并取得首次全量 test 的各包编译输出。Web/session/harness/engine/archtest/run/storage 等包显示 ok，scheduler 失败于 TestPermitExclusiveAndPersistentIdentity 和 TestPermitRealProcessExitReleasesLock 的首次 Acquire；全量未通过，race/vet/diff/status 因 && 中断未执行。storage 包 ok 不等于真实 PostgreSQL 验收，部分其他包使用缓存。

静态核对本机 Go testing.makeTempDir：返回子目录以 0777 创建，不能保证 0700；许可要求私有目录，已有显式 Chmod(0700) 用例此次未失败。修复仅调整 scheduler 和 PG 许可测试夹具，独立创建 0700 state 子目录，保留不安全目录拒绝测试；生产 Acquire/flock/私有权限约束不变。助手当时的重格式化/专项命令因自动安全评估服务不可用而未执行；后续用户实际重验结果如下，不能继续将旧基础标为修复待验。

**后续验证（2026-12-07）**：用户完成夹具格式化、scheduler 专项、全量 test/race/vet/diff/status，完整链通过。scheduler 专项 0.631s、全量 scheduler/storage 0.232s/0.657s，race scheduler/storage/run/Web 5.168s/3.218s/5.023s/3.135s 均通过，部分其他包使用缓存；该结果也覆盖此前 4A 关闭兼容修复和 4B 非数据库 Go 回归。依赖解析已有执行证据，显式真实 PostgreSQL仍未验收。最近用户 status 为 main 且未显示暂存条目；具体差异、暂存区、提交 ID/实时远端仍须提交前审查。

**预算/槽位基础（后续 Go 回归已通过）**：新增平台 run/call_budget.go/test 和 scheduler/call_slots.go/test。账本由主/摘要共享，可信输入上界与输出上限预留，未知/失败保留、完整成功结算、超界阻断及有限次数；槽位同时检查全局/租户额度，有限等待/取消，Close 不释放活跃 lease。这是执行控制基础，不是 recorded_usage 或模型费用硬上限，不构造第二份模型历史。助手当时的验证尝试因自动安全评估服务不可用未执行；用户随后实际格式化四文件并完成专项、全量 test/race/vet/diff/status。专项 run/scheduler 0.554s/1.056s，全量 run/scheduler/storage 0.191s/0.952s/0.642s，race 2.383s/3.009s/1.470s 均通过，部分其他包使用缓存。预算/槽位基础已有验证证据。

**Provider 控制层（原版回归已通过，后端增量待验）**：新增平台 modelcall/provider.go/test；可信 Backend 必须提供完整协议输入上界、实施单次输出上限且不暗中重试，Reply 显式确认完整 usage 与资源关闭。主/摘要 Group 共享预算/槽位和停止上下文；槽位内预检、有限调用期限、保守结算、取消并等待实际返回的 Close，关闭不明确时不放槽并停止全局新接入。不实现 StreamingProvider，不改内核或 HTTP；实际 harness 配合合成后端的成功和 thinking/action 次数闸测试已编写；助手最初的验证命令因自动安全评估服务不可用未执行，用户随后完成原版 11 项专项（0.984s）、全量 test（0.510s）/race（1.743s）/vet/diff/status，均通过。真实 tokenizer、HTTP/SDK、流关闭及费用没有证据。新增 OpenAI 协议后端、本地 HTTP/TLS/关闭夹具与控制层硬错误增量已落盘，但助手 gofmt/专项/全量 test/race/vet/diff/status 未开始执行；旧结果不覆盖新增代码，详见步骤 5 中央记录。真实后端、worker、PG 与 HTTP/数据库生命周期仍待接入/验收；步骤 5 未完成，不进入步骤 6/7，未暂存、提交或推送。

**最新证据与停点补充**：用户随后实际格式化 modelcall、完成含 OpenAI 后端/控制层增量的全部 21 项测试与全量 test/race/vet/diff/status，完整链通过、stderr 空；专项 1.066s，全量 modelcall/archtest 1.186s/0.618s，race 2.391s/1.623s，部分其他包缓存。上述后端待验表述保留为历史时点。之后新增平台 executor/Store tracker/PG 适配、精确归属 ExecutionStatus 及预算终态映射和测试，未修改任何通用内核文件或清单；助手当时的格式化/专项命令未执行，用户随后完成 gofmt、executor 初版 14 项/run/storage 非数据库专项与全量 test/race/vet/diff/status，完整链通过、stderr 空。所有 PostgreSQL 用例因 CLAW_POSTGRES_TEST_DSN_FILE 未设置而跳过。之后仅在平台增加 continue + max_turns/budget 的有限终态解释及真实 harness/拒绝矩阵测试：必须有本次相邻 pair、停止/关闭确认及可信失败/typed 轮数证据，不补写内核事件；本次格式化/回归再次因自动安全评估服务不可用未开始执行，增量待验，初版通过不覆盖增量。未接生产授权 hook/完整 worker，不把 Go 回归算完整交付。统一范围/复现入口见 `docs/web-durable-runs.md`；真实模型/PG/Web 重启和提交仍待完成。

**有界 Worker 增量（2026-12-07，以下为助手验证被阻断的历史时点）**：新增 executor/worker.go/test，独占 Executor 接入、领取前固定容量、单个数据库领取循环、容量为 1 的通知与补偿轮询、领取有限期限/迟到 ACK 不明确停服务；实际 Claim/执行/Store Close 必须 join。Executor.Close 在绑定后委托 Worker，避免漏掉在途领取；Claim 与终态 ACK/本地 active 释放共享短闸，不跨模型调用。postgres.go 只转调已有 ClaimNext，不注册实例或重试。11 项顶层测试配合真实 harness 与合成队列/后端已编写，格式化及回归命令仍因自动安全评估服务不可用未执行，之后屏障补充同样待验。未接生产授权/安全读工具/trace/HTTP/池生命周期，不标步骤 5 完成；503 闸保持，未暂存提交推送。详细契约、证据和复现入口统一见中央记录。

**当前最新状态（2026-12-07）**：用户随后完成轮边界/Worker 七文件 gofmt、executor 26 项/run/storage 非数据库专项及全量 test/race/vet/diff/status，覆盖 Worker 11 项/transition 闸和 Completion 拒绝矩阵，全部通过；PG 明确跳过，不算真实数据库验收。其后新增平台 session/storage/executor 再授权适配、Catalog 并发 grant 更新、ready journal/marker/files 核验与私有空 trace 目录选择，将已有 Web 隔离 reader 移到平台共享，CLI/内核/基线清单/001.sql 未改；新增 15 项测试（1 项显式 PG）。助手的这批验证命令被安全评估服务不可用阻断后，用户另行完成 12 文件 gofmt、四包专项及全量 test/race/vet/diff/status，完整链通过；新增 15 项测试中 14 PASS、1 PG SKIP，不算真实数据库验收。此后新增平台 TraceAllocator/Manager 单个绑定及 12 项测试：持久全局/租户资源预留、受限独占写入、封存/保留和权威终态后的自建资源清理、Close join；助手本批验证尝试被服务不可用阻断，未执行；用户随后另行完成三文件 gofmt、三包专项及全量 test/race/vet/diff/status，助手核验完整输出 bm02qw6vf.txt，新增 12 项测试全部 PASS，不沿用再授权旧结果；PG 仍显式跳过。分配器未接入 harness/Registry 直接写入路径，不宣称已实现全部产物硬配额；HTTP/数据库/许可 lifecycle 与真实运行仍未验收，503 保持，未暂存提交推送。

**通用派生产物装配演进（2026-12-07，用户 Go 回归已通过，生产装配未完成）**：设计约束 §9.3 先行记录后，在既有 harness/harness.go、tools/registry.go、tools/spill.go 增加 TraceOutput/SpillOutput/OutputSink 资源 hook，新增 output_test.go/output_sink_test.go 共 9 项顶层测试。未注入保持 CLI 默认 trace/spill，注入时完全替代默认写入、不回退或重试；Trace 参数互斥，错误合并并保留 Result/Session 关闭责任；工具全文引用有界，保存失败明确记录既有错误分类且不透传底层路径/错误。收尾实际 join，Span 仍是整个 session 的派生，不自动成为本 run 归因。确有通用内核实现差异，不改内核文件集合/kernel_files.txt、事件/Store、CLI 默认、OpenAPI 或 001.sql，不放宽架构测试。助手五文件 gofmt/专项/全量验证尝试被服务不可用阻断未执行，后续静态补强当时同样待验，旧分配器结果不覆盖本批。用户随后另行完成五文件格式化、四包专项及全量 test/race/vet/diff/status，助手核验 brwv1gd7f.txt，新增 9 项全部 PASS；专项 tools/harness/archtest/executor 为 0.864s/1.430s/0.562s/2.268s，详细证据见步骤 5 中央记录。明确关闭真实 PG，不算实际 Web/模型/进程恢复或生产输出装配。上述验证时点尚未接平台 hooks；此后新 opt-in WithArtifacts/Executor 接入已通过用户独立 Go 回归，新增 12 项全部 PASS，详见下段。实际 cmd/web 仍未装配生产输出或授权引用读取，503 保持，未提交推送。

**平台产物适配（2026-12-07，用户独立 Go 回归已通过，生产装配未完成）**：新增 `executor/artifacts.go/test`，修改 `executor.go`、`authorization.go/test`，`session/trace_allocator.go` 仅更新接入注释，共六文件，不新增内核源码差异或公开 API。当前再授权后 Prepare 新 capability，Executor 接管错误/迟到返回的资源并拒绝 foreign/reused/已有故障能力；真实传入 TraceOutput/SpillOutput，固定 `trace.json`/`output_000001.txt` 名称与有限 `artifact:<runID>/...` 引用。写入/额度/并发/迟到 ACK 故障锁存并停止新接入及主/摘要调用；trace 从同一 Session 按本次 before_seq 排他区间复用 DeriveTrace。实际 Group/Session/Store 关闭及写入 join 后才 Seal，探针持续到产物收尾，再尝试 Finalize；不明确保留 ready/running 证据，不退款、不重试。12 项顶层测试使用真实私有分配器/隔离读工具及合成 DB/Backend。用户随后完成六文件 gofmt、三包专项和全量 test/race/vet/diff/status；助手核验完整输出 bd2z2uesf.txt，新增 12 项全部 PASS，含绑定前故障子场景。专项 executor/session/archtest 为 7.606s/3.874s/1.360s；全量 executor/archtest 为 5.916s/0.683s，race 为 7.641s/1.602s，部分其他包缓存。完整 && 链到 status，stderr 空；真实 PG 显式关闭，不算 SQL/实际 Web 验收。此前助手被阻断记录是历史，本批结果独立，不沿用上一批 9 PASS；当时 main...origin/main、无暂存条目，不是实时远端证明。旧 TraceDir 兼容路径仍无分配器字节保证；完整 permit/DB/Worker/HTTP lifecycle、权威 Prune/授权取回和真实 PG/Web/重启仍未装配或验收。步骤 5 未完成，503 保持；复现入口见中央记录。
