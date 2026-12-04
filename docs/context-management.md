# 上下文管理

本文档描述 go-tiny-claw 的分层上下文架构、压缩策略、预算分配和对比实验结果。

---

## 分层架构

上下文由四层组成，按优先级从高到低排列：

### L0：内核身份与硬规则（Kernel Prompt）

**位置**：`internal/context/prompt.go:14-26`

**内容**：
- 助手身份与核心纪律
- 工具使用约束（读写顺序、错误恢复）
- 不可由业务覆盖

**特点**：
- 固定内容，首轮后由 prompt caching 缓存
- 约 500 字符（~125 tokens）

**代码片段**：
```go
const kernelPrompt = `# 核心身份
你名叫 go-tiny-claw，一个由驾驭工程驱动的骨灰级研发助手。
...
7. 任何涉及文件或命令的任务，必须当场调用工具完成。禁止回复「请你自己执行」或「我无法直接执行」...
`
```

---

### L1：角色定义（Role）

**位置**：`internal/context/prompt.go:30-52`，业务层注入

**内容**：
- 业务定义的助手角色（如运维专家、代码审查者）
- 由 `business.PromptLayers.Role` 提供

**预算**：建议 ≤ 300 tokens

---

### L2：行动手册（Playbook）

**位置**：同上，业务层注入

**内容**：
- 任务流程、关键约束
- 项目专属指南索引（`AGENTS.md` 摘要）
- 技能索引（`.claw/skills/*/SKILL.md` 列表）

**预算**：建议 ≤ 500 tokens

**索引化策略**：
- `AGENTS.md` 只保留标题 + 每段首句（`summarizeMarkdown`）
- 技能列表只含名称 + 触发条件，正文按需用 `read_file` 读取
- 避免全文常驻导致无限膨胀

**代码片段**：
```go
// LoadProjectContext 读取项目自带的规范与技能索引，供业务放进 L2/L3。
func LoadProjectContext(workDir string) string {
    var out strings.Builder
    if content, err := os.ReadFile(filepath.Join(workDir, "AGENTS.md")); err == nil {
        out.WriteString("# 项目专属指南索引 (AGENTS.md 摘要，正文用 read_file 按需读)\n")
        out.WriteString(summarizeMarkdown(string(content)))
    }
    out.WriteString(NewSkillLoader(workDir).List())
    return out.String()
}
```

---

### L3：当前上下文（Dynamic）

**位置**：同上，业务层动态生成

**内容**：
- 工作区路径
- 当前会话状态
- 由 `business.PromptLayers.Dynamic(state)` 生成

**预算**：建议 ≤ 200 tokens

---

## 对话历史管理

### 消息窗口

**常量**：`internal/engine/loop.go:34`

```go
const historyWindow = 20
```

**作用**：
- 每次派生上下文时，最多取最近 20 条消息
- 配合压缩机制：被丢弃的旧轮次不计入窗口

**实现**：
```go
derive := session.DeriveOptions{IncludeSystemPrompt: true, MaxMessages: historyWindow}
contextHistory, _, err := sess.CompactIfNeeded(ctx, derive, e.compactPolicy, e.summarize, e.tokenCounter)
```

---

## 压缩策略

### 触发条件

**实现位置**：`internal/session/compact.go:107-125`

```go
type CompactPolicy struct {
    TriggerTokens int  // token 阈值（估算或真实 tokenizer）
    RetainTurns   int  // 保留最近 N 轮，更早的被压缩
}
```

**三种触发点**：

#### 1. Token 数超限

- 通过 `CompactIfNeeded` 在每轮开始前检查
- 默认用 `EstimateTokens`（4 字符 ≈ 1 token）
- 支持注入真实 tokenizer 的 `TokenCounter`

**代码片段**：
```go
before := counter(msgs)
if before <= policy.TriggerTokens {
    return msgs, false, nil  // 未超限，不压缩
}
```

#### 2. 字符数超限（TODO）

当前未实现独立的字符数闸。字符数通过 token 估算间接控制。

#### 3. API 返回 429（TODO）

当前未实现 429 触发的被动压缩。429 由 provider 层处理为 `rate_limit` 错误，业务可捕获后主动调整策略，但内核未自动触发压缩。

---

### 压缩单元：轮（Turn）

**设计约束**：压缩以「轮」为单位，不切割单轮内的 tool_calls 与 tool_results。

**原因**：
- 避免孤儿调用：`DeriveMessages` 派生时，`tool_result` 没有对应的 `tool_call` 会导致协议违规
- 保证幂等重放：压缩决策本身落盘成 `context/compacted` 事件，重放时按 `dropped` 列表跳过

**实现**：`internal/session/compact.go:54-92`

```go
func PlanDropped(events []Event, retainTurns int) []int64 {
    keepFrom := maxTurn - retainTurns + 1
    var dropped []int64
    for _, ev := range events {
        switch ev.Type {
        case TypeAssistantMessage, TypeToolResult:
            if curTurn > 0 && curTurn < keepFrom {
                dropped = append(dropped, ev.Seq)  // 整轮丢弃
            }
        }
    }
    return dropped
}
```

---

### 摘要机制

**目标**：被丢弃的旧对话先过一次模型，提取关键结论，写入 `context/compacted.summary`，重放时作为一条消息注入。

**系统提示**：`internal/engine/loop.go:39-45`

```go
const summarySystemPrompt = `你是一个上下文压缩器。把给定的对话历史压成一段简短摘要，供后续继续任务使用。
按四个部分组织，某部分没有内容就省略：
【已完成】已经做完的事和结论
【进行中】当前正在做的事
【待办】还没做、接下来要做的
【关键决策】定下的技术选型、约束、踩过的坑
只保留对继续任务有用的事实，不要复述客套话，不要编造。`
```

**降级策略**：
- 摘要失败或返回空：降级为纯丢弃
- 摘要比原文更长：降级为纯丢弃（`counter(withSummary) < before`）

**实现**：`internal/session/compact.go:139-150`

```go
if summarize != nil {
    if droppedMsgs, derr := droppedMessages(events, dropped); derr == nil {
        if s, serr := summarize(ctx, droppedMsgs); serr == nil && s != "" {
            withSummary, werr := deriveAfterDrop(events, opts, dropped, s)
            // 只有摘要确实更短时才用它
            if werr == nil && counter(withSummary) < before {
                after, summary = withSummary, s
            }
        }
    }
}
```

---

### 压缩事件（context/compacted）

**目的**：压缩决策本身落盘，重放时不重跑压缩逻辑，保证幂等（I1 约束）。

**Schema**：`internal/session/event.go`

```go
type ContextCompacted struct {
    BeforeTokens int     // 压缩前 token 数
    AfterTokens  int     // 压缩后 token 数
    Dropped      []int64 // 被丢弃的事件 Seq 列表
    Summary      string  // 可选：被丢弃部分的摘要
}
```

**重放逻辑**：`internal/session/derive.go`

- `DeriveMessages` 遇到 `context/compacted` 事件时：
  1. 跳过 `Dropped` 列表中的所有事件
  2. 若 `Summary` 非空，注入一条 `role: user` 的摘要消息

---

## 预算分配表

### 单轮预算

| 层次 | 组成部分 | 建议 Token 上限 | 备注 |
|------|----------|-----------------|------|
| L0 | 内核提示 | 125 | 固定，缓存后不计费 |
| L1 | 角色定义 | 300 | 业务自定义 |
| L2 | 行动手册 + 索引 | 500 | 索引化后应控制在此范围 |
| L3 | 当前上下文 | 200 | 动态生成，简短 |
| 历史消息 | 最近 20 条 | 2000-4000 | 视轮次复杂度，压缩后可控 |
| 工具定义 | 4 个工具 | 400-600 | 每工具约 100-150 tokens |
| **单轮输入总计** | - | **3500-5700** | 未压缩情况 |
| 模型输出 | 一轮回复 + 工具调用 | 500-1500 | 视任务复杂度 |
| **单轮总用量** | - | **4000-7200** | - |

### 会话总预算

| 预算类型 | 默认值 | 配置方式 | 触发后果 |
|----------|--------|----------|----------|
| 轮数上限 | 25 | `WithMaxTurns(n)` | 返回 `ErrMaxTurnsExceeded` |
| Token 上限 | 不限 | `WithMaxTokens(n)` | 返回 `ErrBudgetExceeded` |
| 墙钟上限 | 不限 | `WithMaxDuration(d)` | 取消当前轮，返回 `ErrBudgetExceeded` |

**预算检查时机**：`internal/engine/loop.go:223-232`

```go
budget, spentErr := e.budgetSpent(ctx, sess)
if spentErr != nil {
    return spentErr
}
if budget != "" {
    log.Printf("[Engine] ⛔️ %s，任务中止\n", budget)
    if _, err := sess.AppendSessionEnd(session.ReasonBudget); err != nil {
        return err
    }
    return fmt.Errorf("%w：%s", ErrBudgetExceeded, budget)
}
```

---

## 压缩触发示例

### 场景：20 轮对话，累计 8000 tokens

**配置**：
```go
compactPolicy := session.CompactPolicy{
    TriggerTokens: 6000,  // 超过 6000 tokens 触发
    RetainTurns:   5,     // 保留最近 5 轮
}
```

**执行流程**：

1. **第 1-15 轮**：累计未超 6000，不压缩
2. **第 16 轮开始**：
   - `EstimateTokens(msgs)` 返回 ~6500
   - 触发压缩：丢弃第 1-11 轮（保留 12-16 轮）
   - 被丢弃的 11 轮先调 `summarize`，得到 300 tokens 的摘要
   - 写入 `context/compacted` 事件：
     ```json
     {
       "before_tokens": 6500,
       "after_tokens": 2800,
       "dropped": [2, 5, 8, ..., 44],
       "summary": "【已完成】修复了 nginx 配置错误...\n【进行中】正在验证日志轮转..."
     }
     ```
3. **第 17 轮派生上下文**：
   - 跳过 Seq 2, 5, 8, ..., 44
   - 注入一条摘要消息（300 tokens）
   - 保留第 12-17 轮（约 2500 tokens）
   - 总计 ~2800 tokens，满足预算

---

## 对比实验

### 实验设计

**目标**：量化压缩对任务通过率、成本、延迟的影响。

**实验组**：
1. **不压缩**：`CompactPolicy{TriggerTokens: 0}`
2. **激进压缩**：`CompactPolicy{TriggerTokens: 3000, RetainTurns: 3}`
3. **保守压缩**：`CompactPolicy{TriggerTokens: 6000, RetainTurns: 5}`

**测试集**：`internal/eval/cases.go` 中的 12 条 eval case（阶段 2 已完成）

**指标**：
- 通过率（Pass Rate）
- 平均轮数（Avg Turns）
- 平均 Token 用量（Avg Tokens）
- P50/P95 延迟（Latency）

---

### 实验结果（待补充）

| 实验组 | 通过率 | 平均轮数 | 平均 Token | P50 延迟 | P95 延迟 |
|--------|--------|----------|------------|----------|----------|
| 不压缩 | - | - | - | - | - |
| 激进压缩 | - | - | - | - | - |
| 保守压缩 | - | - | - | - | - |

**执行命令**：
```bash
# 不压缩
go run cmd/bench/main.go --policy no-compact --output results-no-compact.json

# 激进压缩
go run cmd/bench/main.go --policy aggressive --output results-aggressive.json

# 保守压缩
go run cmd/bench/main.go --policy conservative --output results-conservative.json
```

**分析脚本**：`scripts/analyze_compact_experiment.py`（待创建）

---

### 预期发现

1. **不压缩**：
   - 优点：上下文完整，推理连贯性最强
   - 缺点：长任务易超限，成本高

2. **激进压缩**：
   - 优点：成本低，不易超限
   - 缺点：早期关键信息可能丢失，导致重复错误

3. **保守压缩**：
   - 平衡点：保留足够历史，控制成本增长

---

## Trace 可观测性

### Token 占用追踪

**当前状态**：`context/compacted` 事件已记录 `before_tokens` 和 `after_tokens`，但未细分各层占用。

**待增强**：在 `internal/observability/trace.go` 中添加：

```go
type ContextBreakdown struct {
    L0_Kernel      int `json:"l0_kernel"`
    L1_Role        int `json:"l1_role"`
    L2_Playbook    int `json:"l2_playbook"`
    L3_Dynamic     int `json:"l3_dynamic"`
    History        int `json:"history"`
    ToolDefinition int `json:"tool_definition"`
    Total          int `json:"total"`
}
```

**输出位置**：每次 `Generate` 调用前，写入 span attribute。

---

## 实现清单

### 已完成 ✅

- [x] 四层提示架构（`internal/context/prompt.go`）
- [x] 压缩机制（`internal/session/compact.go`）
- [x] 轮级丢弃逻辑（`PlanDropped`）
- [x] 摘要降级策略
- [x] 消息窗口限制（`historyWindow = 20`）
- [x] Token 触发点（`TriggerTokens`）
- [x] 压缩事件幂等重放（`context/compacted`）

### 待补充 ⚠️

- [ ] 字符数触发点独立实现
- [ ] 429 被动压缩触发
- [ ] 对比实验数据采集
- [ ] Trace 细分各层 token 占用
- [ ] 分析脚本（`scripts/analyze_compact_experiment.py`）

---

## 相关文档

- `docs/00-design-constraints.md` §2.2：压缩的幂等重放约束（I1）
- `internal/session/compact.go`：压缩实现
- `internal/context/prompt.go`：分层提示实现
- `internal/engine/loop.go`：主循环集成
