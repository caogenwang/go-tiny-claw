# 01 · 交付计划：从能跑循环到能用的 agent

> 「可用」的目标与验收在这里，「改成什么样算对」在 [00-design-constraints.md](00-design-constraints.md)，怎么测在 [testing.md](testing.md)。
> 本文件只记录**顺序、产出、进度**，不重复前两份的规则。

## 一、验收：什么叫「可用」

五条，缺一条不算做完。前两条决定它是玩具还是工具。

| # | 验收 | 判据 |
|---|---|---|
| U1 | 一条命令在任意目录跑真实任务 | 不需要预置 `AGENTS.md`/skills 也能工作 |
| U2 | `kill -9` 之后能续跑 | 重开同一会话，上下文与已完成的步骤都在 |
| U3 | 每次结束都能说出原因 | 模型停、轮数耗尽、出错、预算耗尽，四者可区分 |
| U4 | 有硬预算 | 轮数 + token + 墙钟三闸，超限有明确事件 |
| U5 | 评估可对比 | ≥10 条用例，harness 轨道与模型轨道分开 |

## 二、阶段

### 阶段 A：换根 —— 事件日志（3–5 天）

| 任务 | 产出 |
|---|---|
| 事件信封与十一种事件 | `internal/session/event.go` |
| JSONL 追加写、读取、崩溃恢复 | `internal/session/log.go` |
| `DeriveMessages`：全仓唯一构造消息序列处 | `internal/session/derive.go` |
| 循环改为读写事件 | `internal/engine/loop.go` |
| 删除 `Session.history` | `internal/context/session.go` |

**验收**：I1、I7 通过；`bench` 通过率不下降。
**风险**：换根期间通过率会抖。对策是先固定用例与模型，只比前后。

### 阶段 B：可用性 —— 契约、预算、溢出（3–5 天）

| 任务 | 解决 |
|---|---|
| `ErrorKind` 闭集接入工具契约 | 失败可分类，重试与审批有依据 |
| 工具输出落盘 + 返回指针 | `read_file` 8KB 截断会丢内容 |
| 三闸预算（轮数 / token / 墙钟） | 长任务无声烧时间 |
| `turn/end.reason` 四值 | U3 |

**验收**：I3、I4。

### 阶段 C：装配与安全（3–5 天）

| 任务 | 状态 | 解决 |
|---|---|---|
| `policy` 层，默认拒绝（工具声明副作用，内核判定，写 `policy/decision`） | 已完成 | 现在 CLI 是 YOLO，危险命令靠正则黑名单 |
| `Business{Role, Playbook, Dynamic, Tools, Policy}` + `Run()` | 已完成 | 三个注册点落地，U1 |
| `cmd/claw`、`cmd/agentops` 退化为两个 Business | 已完成 | 验证注册点是否够用 |

**验收**：I5、I6；接一个新业务时内核目录 `git diff` 为空。

### 阶段 D：评估（持续）

| 任务 | 状态 | 解决 |
|---|---|---|
| 用例扩到 ≥10 条 | 已完成 | U5；`internal/eval/cases.go` 内置 11 条 |
| 分 harness 轨道 / 模型轨道 | 已完成 | 避免把模型上限误读为 harness 缺陷；`Track` + `Report.ByTrack` |
| 通过率基线进 testing.md | 已完成 | 改动有对照；两轮 6/11，harness 4/4、model 2/7 |

### 阶段 E：上下文分层 + 压缩（事件化）

| 任务 | 状态 | 解决 |
|---|---|---|
| 压缩改为 token 触发 + 锚点保护（`CompactPolicy`） | 已完成 | 字符数阈值不可解释；早期关键结论会被压掉 |
| 压缩结果写 `context/compacted` 事件，主循环接入 | 已完成 | 压缩是「模型看到过」的一部分，必须可重建（I1） |
| 技能两段式 + `AGENTS.md` 摘要（渐进披露） | 已完成 | 常驻提示词随项目无限膨胀；`List()` 只回名字+触发条件，正文按需 read_file |
| `read_file` 加行号区间 | 已完成 | 大文件只能整读 + 落盘，定位在文件后半段必漏 |
| `reminder.go` 迁移到策略判定 | 已完成 | 「同参重复失败」是策略，不是提示注入；`repeatFailures` 同参连续失败 ≥3 由 decide 拒绝，走 policy/decision |

**验收**：压缩后的消息序列可从事件前缀重建（I1 延伸）；压缩决策有 `context/compacted` 事件可投影；eval 通过率不降。

### 阶段 F：指标与 trace 派生（I8）

原先 trace 靠 `StartSpan`/`EndSpan` 手工埋点、指标靠 `CostTracker` 只打日志，两者都活在事件日志之外：trace 文件丢了无法重算，计数器与日志两份账。本阶段把 trace 与指标都改成事件切片的纯函数，删掉全部手工埋点。

| 任务 | 状态 | 解决 |
|---|---|---|
| `DeriveTrace(events)`：Session → Turn-N → LLM.* / Tool.* 的 Span 树 | 已完成 | trace 是派生产物，丢了可从日志重算（I8） |
| `DeriveMetrics(events, model)`：调用数、token、工具、轮数、金额 | 已完成 | 指标只从事件算，不另存计数器 |
| 删除 `StartSpan`/`EndSpan`/`AddAttribute` 手工埋点（loop、registry、CLI） | 已完成 | 双写会不一致，丢一次就永久丢失 |
| 删除 `CostTracker`（只打日志的观测） | 已完成 | 不存在只打日志不写事件的观测 |
| trace 落盘移到 `harness.Run`：跑完从日志派生并写文件 | 已完成 | 所有入口统一产出，引擎不再耦合观测 |

**验收**：`DeriveTrace`/`DeriveMetrics` 是纯函数，固定事件序列得到固定结果；trace 文件是派生序列化，删除后可从日志重算；引擎、registry、CLI 里再无手工 Span。

### 阶段 G：摘要式压缩（有损，可重建）

阶段 E 的压缩是**丢弃式**：保留最近 `RetainTurns` 轮，更早的轮整体丢弃。它保证上下文有界且可重建，但会丢掉「早期仍然重要的事实」——比如第 2 轮定下的技术决策，到第 20 轮还需要时已经没了。本阶段把丢弃升级为「摘要 + 保留最近 N 轮」。

| 任务 | 状态 | 解决 |
|---|---|---|
| `context/compacted` 增加可选 `summary` 字段（摘要正文 + 被它替换的 seq 区间） | 已完成 | 纯丢弃丢早期关键结论；摘要保留事实但更短 |
| 压缩触发时调一次 LLM 生成结构化摘要（已完成 / 进行中 / 待办 / 关键决策） | 已完成 | 丢弃无法回答「第 2 轮定了什么」 |
| `DeriveMessages` 遇 `summary` 跳过被替换 seq、把摘要作为一条消息注入 | 已完成 | 摘要也是模型可见输入，必须可重建（I1） |
| 摘要调用失败或超预算时降级为纯丢弃（`context/compacted` 不带 `summary`） | 已完成 | 摘要失败不能让任务崩 |
| eval 加「长任务记住早期决策」用例 | 已完成 | 验证摘要真的保住了关键事实 |

**验收**：压缩后模型输入 = 系统提示 + 摘要 + 最近 N 轮；摘要可从 `context/compacted.summary` 重建（I1 延伸）；摘要失败降级不崩；长任务 eval 用例通过。

### 阶段 H：迁移判据可测 + 第三个业务

前七个阶段把内核做「完备」，本阶段证明它「可迁移」：四条迁移判据（[00 号文档 §5](00-design-constraints.md)）从口号变成会失败的测试，并用一个真实业务走通三个注册点。

| 任务 | 状态 | 解决 |
|---|---|---|
| `internal/archtest`：内核源码搜不到业务词汇、不导入业务连接器 | 已完成 | 判据 2「grep 内核」从人工检查变成测试 |
| `harness.Options` 无业务字段（反射检查） | 已完成 | 判据 4「下掉业务不加 flag」可测 |
| 新增第三个业务 `cmd/reviewer`（只读代码审查） | 已完成 | 判据 1「接新业务内核 diff 为空」的具体证据；三种策略（全开 / 审批 / 只读）都由三个注册点表达 |
| `BenchmarkRunner.WithBusiness`：跑分器可换业务 | 已完成 | 判据 3「新业务第一天就能跑 eval」 |
| 清理内核里的业务词汇（「报告」等） | 已完成 | 让判据 2 的检查真正为空 |

**验收**：`go test ./internal/archtest/` 通过；新增 `cmd/reviewer` 的改动不触碰内核目录（`git diff` 为空——业务词汇清理是独立的重构改动，单独提交）；`cmd/reviewer` 能装配并跑 eval。

### 阶段 I：Web 聊天入口（可选）

前八阶段把内核做「完备」并证明「可迁移」，本阶段加一个薄 Web 入口，验证内核只靠两个通用接口（`Reporter` + 引擎 `Inbox`）就能撑起一个交互式前端，而不必把 UI 塞进内核。

| 任务 | 状态 | 解决 |
|---|---|---|
| 引擎 `Inbox`：运行期输入在轮边界落成 `user/message` | 已完成 | 「运行中插话」仍是唯一真相、可重建（I1/I2） |
| `cmd/web`：HTTP + SSE + 单文件页面 | 已完成 | 对话框、中途插话、停止、刷新续接 |
| 停止 = cancel context；刷新 = 重放同一份 JSONL | 已完成 | 不新增服务端状态，续接靠事件日志（I7） |

**验收**：`go test ./cmd/web/` 通过；`cmd/web` 能装配并在本地模型上完成「发消息→收回复→中途插话→停止→刷新续接」；内核未新增 UI 词汇（`internal/archtest` 仍绿）。

## 三、为什么是这个顺序

每一步都在修上一步暴露、且只有它能修的缺陷：

1. **A 之前加工具/技能/审批，换根时全部重写。** `recovery.go` 已经是这个错误的样本：它把「错误分类」提前用中文报错匹配凑合，现在只能删。
2. **C 的「默认拒绝」必须先有 `ErrorKind`**，否则拒绝理由无法结构化回给模型。
3. **D 的通过率曲线必须先有终止原因**，否则「变差」可能只是撞了轮数上限。

## 四、明确不做

多 agent 编排、飞书多群、MCP、向量检索、OS 级沙箱。这些是「强大」不是「可用」，现在做只会让内核长出业务词汇。

## 五、时间

单人大约 2–3 周。与 00 号文档的 4–6 人周一致——后者含打磨、文档与第二个业务的迁移验证。

## 六、进度

| 阶段 | 状态 | 开始 | 完成 | 证据 |
|---|---|---|---|---|
| A 换根 | 已完成 | 2026-11-30 | 2026-11-30 | I1、I4、I7 测试通过；`context/session.go` 删除；跑分 1/3 与换根前持平 |
| B 可用性 | 已完成 | 2026-11-30 | 2026-11-30 | I3、I4 测试通过；`-max-tokens`/`-max-seconds` 到点写 `budget`；跑分 1/3 与阶段 A 持平 |
| C 装配与安全 | 已完成 | 2026-11-30 | 2026-11-30 | I5 通过（默认拒绝）；四个入口都走 `harness.Run`，内核无业务分支；跑分 1/3 持平 |
| D 评估 | 已完成 | 2026-12-01 | 2026-12-01 | 11 条用例分轨道；两轮 6/11，harness 4/4、model 2/7 |
| E 上下文压缩 | 已完成 | 2026-12-01 | 2026-12-01 | 压缩可重建（I1 延伸）；渐进披露；同参失败走 policy/decision |
| F 指标与 trace 派生 | 已完成 | 2026-12-01 | 2026-12-01 | I8：`DeriveTrace`/`DeriveMetrics` 纯函数；手工 Span 与 `CostTracker` 删除 |
| G 摘要式压缩 | 已完成 | 2026-12-02 | 2026-12-02 | `context/compacted.summary` 可重建（I1 延伸）；摘要失败/超长降级为纯丢弃；eval 加 `test_012` 长任务用例 |
| H 迁移判据 + 第三个业务 | 已完成 | 2026-12-02 | 2026-12-02 | `internal/archtest` 守住判据 2、4；`cmd/reviewer` 零内核改动接入；`WithBusiness` 让新业务可跑 eval |
| I Web 聊天入口 | 已完成 | 2026-12-02 | 2026-12-02 | 引擎 `Inbox` + `cmd/web`；中途插话、停止、刷新续接；内核无 UI 词汇 |

**阶段 H 遗留**：判据 1 已由 `internal/archtest` 的内核文件基线（`kernel_files.txt`）自动守住，判据 3 由 `TestRunSuiteAcceptsCustomBusiness` 单测证明，均随 `go test ./...` 进 CI；`internal/archtest` 现覆盖判据 1、2、4 与 I2 单一真相。判据 1 只守「文件集合」不守文件内容——正常的内核演进（改实现）不触发，只有新增/删除内核文件才要求同步基线。

**阶段 G 遗留**：摘要由一次 LLM 调用生成（结构化四段），失败或摘要不比它替代的内容短则降级为纯丢弃。`EstimateTokens` 默认仍是字符近似，但已抽出 `session.TokenCounter` 注入点（引擎 `WithTokenCounter`）：接入真实 tokenizer 后触发阈值与 before/after 一起走注入实现，内核不依赖具体 tokenizer；届时需按真实计量重新校准阈值。多次压缩会各注入一条摘要，内容可能重叠。

**阶段 C 遗留**：审批通道现有两种实现——飞书卡片（`cmd/agentops`）与 CLI stdin（`cmd/claw` 的 `stdinApprover`），经引擎 `policy.Approver` 注入；业务只要让策略返回 `ask` 即可拿到人工审批，未装配通道时仍按拒绝处理。

**阶段 B 遗留**：压缩仍关闭，`RunSub` 仍自建消息序列（与阶段 A 遗留同因，等阶段 C 把它降级为独立会话）。工具输出落盘只按 8000 字节上限做，没有按 token 估算——等压缩接入（阶段 5）后两者要用同一个计量。

**阶段 A 遗留**：I2（`[]schema.Message` 只允许出现在会话包内）已由 `internal/archtest/single_truth_test.go` 兜底——`RunSub` 已降级为独立事件会话，上下文由 `DeriveMessages` 派生；随之删除了内存压缩（`Compactor`），压缩统一走 `context/compacted` 事件。
