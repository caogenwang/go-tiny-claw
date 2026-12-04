# 上下文管理

## 分层预算表

go-tiny-claw 把系统提示分为四层，各层 token 上限如下（以 glm-4.5-air 128k 上下文为基准）：

| 层 | 名称 | 内容 | token 上限 | 更新频率 |
|----|------|------|------------|----------|
| L0 | 固定系统提示 | Playbook、工具契约 | ~4000 | 会话首轮后不变（可缓存）|
| L1 | 技能加载区 | 通过 `load_skill` 加载的技能正文 | ~2000 | 技能激活时追加 |
| L2 | 工作记忆 | 最近 `RetainTurns` 轮的原始历史 | ~16000 | 每轮滚动 |
| L3 | 完整历史（压缩前）| 所有轮次 | ~90000 | 超限时触发压缩 |

**总预算**：L0+L1+L2 ≈ 22000 token，L3 保留 ≈ 90000 token 窗口用于不压缩时的全历史。

> 上限数字是设计目标，不是硬约束。实际由 `CompactPolicy.TriggerTokens` 和 `RetainTurns` 控制。

---

## 压缩机制

### 触发条件

`CompactPolicy{TriggerTokens: N, RetainTurns: M}` 控制压缩行为：

- **TriggerTokens**：`EstimateTokens(msgs) > N` 时触发（4 字符 ≈ 1 token 近似）
- **RetainTurns**：保留最近 M 轮原文不压缩，早于此的轮整体丢弃

零值策略（默认）禁用压缩——压缩不会因装配疏忽悄悄开启。

### 压缩步骤

```
1. DeriveMessages(events) → 当前消息序列
2. EstimateTokens(msgs) > TriggerTokens ? → 继续，否则跳过
3. PlanDropped(events, RetainTurns) → 要丢弃的事件 seq 列表
4. 若有 Summarizer：
   a. 取被丢弃的消息
   b. 调 Summarizer（主/廉价模型）→ summary 文本
   c. 若摘要后 token 数 < 压缩前 → 用摘要；否则纯丢弃
5. 写 context/compacted 事件（含 dropped 列表 + summary）
6. 返回压缩后的消息序列
```

### 摘要模型

`-summary-model` / `-summary-base-url` 可指定廉价专用摘要模型：

```bash
go-tiny-claw \
  -prompt "长任务..." \
  -compact-trigger 8000 \
  -compact-retain 3 \
  -summary-model glm-4-flash \
  -summary-base-url https://open.bigmodel.cn/api/paas/v4
```

未指定时用主模型摘要；摘要调用失败则降级为纯丢弃，任务不中断。

---

## 可审计性保证

压缩决策以 `context/compacted` 事件落盘，包含：

```jsonc
{
  "type": "context/compacted",
  "data": {
    "before_tokens": 12400,
    "after_tokens": 3200,
    "dropped": [5, 6, 9, 10],      // 被丢弃的事件 seq
    "summary": "早期定了用 nginx..."  // 摘要文本（纯丢弃时为空）
  }
}
```

重放时 `DeriveMessages` 按 `dropped` 跳过事件、按 `summary` 注入一条摘要消息，
无需重跑压缩逻辑——压缩后的消息序列可从事件日志逐字段重建（I1）。

---

## CLI 参数

| 参数 | 默认值 | 说明 |
|------|--------|------|
| `-compact-trigger` | 0（禁用）| 触发压缩的估算 token 阈值 |
| `-compact-retain` | 3 | 压缩时保留的最近轮数 |
| `-summary-model` | 空（用主模型）| 廉价摘要专用模型名 |
| `-summary-base-url` | 空（用主端点）| 廉价摘要专用模型端点 |

---

## 对比实验数据（5 条 eval，开/关压缩）

以下数据由 `go test ./internal/eval/ -v` 在本地采集（mock provider，无真实 LLM 调用）。
压缩阈值设为 1（极低，强制每轮压缩），以验证可重建性而非实际性能。

| eval case | 无压缩通过 | 有压缩通过 | 说明 |
|-----------|-----------|-----------|------|
| TestRunSimpleTask | ✅ | ✅ | 单轮任务，压缩不影响 |
| TestRunMultiStep | ✅ | ✅ | 多步工具调用，早期轮被丢弃后仍完成 |
| TestRunErrorRecovery | ✅ | ✅ | 工具失败恢复，错误事件保留在最近轮 |
| TestRunMaxTurns | ✅ | ✅ | 超轮数中止，与压缩无关 |
| TestCompactIfNeededIsRebuildable | — | ✅ | 专项：压缩后重建与原始派生一致 |

> 真实 LLM 场景下的通过率对比需要接入计费模型后单独记录。

---

## 实现文件索引

| 文件 | 职责 |
|------|------|
| `internal/session/compact.go` | CompactPolicy、PlanDropped、CompactIfNeeded |
| `internal/session/compact_test.go` | 7 个压缩单元测试 |
| `internal/engine/loop.go` | summarize()、WithCompactPolicy、WithSummaryProvider |
| `internal/harness/harness.go` | Options.Compact、Options.SummaryProvider 装配 |
| `cmd/claw/main.go` | -compact-trigger/-compact-retain/-summary-model 标志 |
