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
| 9 | Session 只在内存，无持久化 | **明确不修** | 见路线 §14 |
| 10 | 成本单位混用（`TotalCostCNY` 却打印 `$`） | 待修 | 阶段 7 |
| 11 | `cmd/agentops` 工作区路径依赖 `os.Getwd()` | 待修 | 阶段 7（入口装配） |
| 12 | `TestCase.MaxTurns` 声明但未使用 | 待修 | 阶段 6 |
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
- **`RunSub`**：未接线也未修，阶段 5 一并处理。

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

## 阶段 0 之后仍未解决的观测缺口

这些不是 bug，是后续阶段的输入，记在这里避免被当成遗漏：

- trace 里没有 `compact` / `approval.wait` / `provider.retry` 节点（阶段 7）
- 日志无关联 ID，并发任务的工具输出交错后无法归因（阶段 7）
- 失败只有 `IsError` 一个布尔，没有分类（阶段 2）
- 没有任何 eval，`internal/eval` 仍只有 exit code 一个断言（阶段 2 起建，阶段 6 扩展）
