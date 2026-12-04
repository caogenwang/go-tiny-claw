# 预算表

## 单任务预算

| 资源 | 上限 | 配置位置 | 超出后果 |
|------|------|---------|---------|
| 轮次 | 25 轮 | `engine.DefaultMaxTurns` | `ErrMaxTurnsExceeded` |
| 单轮耗时 | 60s | `BashTool.Meta().Timeout` | `ErrorKind: timeout` |
| 单任务耗时 | ~750s | `MaxTurns × 30s` 估算 | 自然终止 |
| 单任务 Token | ~50k | 无硬限制，靠 MaxTurns 间接控制 | 成本超支 |
| 单任务成本 | ¥0.0075 | 无硬限制 | 成本超支 |

调整 MaxTurns：

```go
harness.Run(ctx, biz, harness.Options{
    MaxTurns: 15, // 覆盖默认 25
})
```

---

## 日预算

| 场景 | 预估任务数/天 | Token/任务 | 总 Token | 成本 (glm-4.5-air ¥0.15/M) |
|------|------------|-----------|---------|--------------------------|
| 本地开发 | 50 | 50k | 2.5M | ¥0.375 |
| AgentOps（飞书） | 200 | 30k | 6M | ¥0.9 |
| Eval 跑分 | 1 次 × 26 条 | 30k | 0.78M | ¥0.117 |

**日预算上限建议**：500k Token / ¥0.075

---

## 月预算

| 场景 | 日预算 × 30 | 月 Token | 月成本 |
|------|-----------|---------|-------|
| 本地开发 | 2.5M × 30 | 75M | ¥11.25 |
| AgentOps | 6M × 30 | 180M | ¥27 |
| 合计 | — | 255M | ¥38.25 |

**月预算上限建议**：10M Token / ¥1.5（保守模式）

---

## 价格表（`internal/observability/metrics.go`）

| 模型 | 输入价格 (¥/M token) | 输出价格 (¥/M token) |
|------|--------------------|--------------------|
| glm-4.5-air | 0.15 | 0.15 |

更新价格在 `observability.PricingModel` 中修改，不影响历史事件（成本从当前价格重算）。

---

## 实时成本查询

```bash
# 单次会话成本
SESSION=web_default
grep 'assistant/message' .claw/sessions/${SESSION}.jsonl | \
  jq -s '[.[] | .data.usage] | (map(.prompt_tokens) | add) as $p |
         (map(.completion_tokens) | add) as $c |
         {prompt_tokens: $p, completion_tokens: $c, cost_cny: (($p + $c) * 0.15 / 1000000)}'

# 累计成本（所有会话）
grep 'assistant/message' .claw/sessions/*.jsonl | \
  jq -s 'map(.data.usage.prompt_tokens + .data.usage.completion_tokens) | add |
         . as $total | {total_tokens: $total, cost_cny: ($total * 0.15 / 1000000)}'
```
