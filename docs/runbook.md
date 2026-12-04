# 交付运维手册

## 目标

从「能跑」到「能值班」。这份手册记录六种常见故障的定位方法与预防措施，以及四类关键指标的查询路径。

---

## 四类指标

每个会话结束后，`.claw/sessions/<session_id>.jsonl` 和 `.claw/traces/trace_<session_id>_*.json` 包含以下指标：

### 1. 延迟指标

| 指标 | 来源 | 路径 |
|------|------|------|
| 单轮耗时 | trace JSON | `Session.children[].duration_ms` |
| LLM 调用耗时 | trace JSON | `Turn-N.children[].name="LLM.*"` 的 `duration_ms` |
| 工具执行耗时 | trace JSON | `Turn-N.children[].name="Tool.*"` 的 `duration_ms` |
| 会话总耗时 | trace JSON | `Session.duration_ms` |
| P50 / P95 | 聚合计算 | 读所有会话的 trace，按轮次或总耗时排序 |

**查询命令**：

```bash
# 查看最近一次会话的总耗时
jq '.duration_ms' .claw/traces/trace_*.json | tail -1

# 统计某次会话各轮耗时
jq '.children[] | {turn: .name, duration_ms}' .claw/traces/trace_<session_id>_*.json
```

### 2. 成本指标

| 指标 | 来源 | 计算方式 |
|------|------|---------|
| 单次 token 数 | events | `assistant/message` 的 `usage.{prompt_tokens, completion_tokens}` 累加 |
| 单次成本 | 派生 | `DeriveMetrics(events, model).Cost` |
| 累计成本 | 聚合 | 读所有会话 events，累加 token 后套价格表 |

**查询命令**：

```bash
# 查看最近一次会话的 token 消耗
grep 'assistant/message' .claw/sessions/<session_id>.jsonl | \
  jq -s 'map(.data.usage | {prompt: .prompt_tokens, completion: .completion_tokens}) | {total_prompt: map(.prompt) | add, total_completion: map(.completion) | add}'
```

### 3. 通过率指标

| 指标 | 来源 | 计算方式 |
|------|------|---------|
| eval 通过率 | `cmd/bench` 输出 | `Report.ByTrack[track].Passed / Total` |
| 失败分类 | `Report.Failures` | `{ModelError, ToolError, TaskOverscope, ValidationFail}` 四类计数 |

**查询命令**：

```bash
# 跑一次完整评估
go run ./cmd/bench -model glm-4.5-air
```

### 4. 错误率指标

| 指标 | 来源 | 路径 |
|------|------|------|
| 工具失败率 | events | `tool/result` 中 `is_error: true` 的比例 |
| 按 ErrorKind 分类 | events | `tool/result.error_kind` 枚举值分布 |
| 模型调用失败率 | events | `assistant/error` 事件数 / 总调用数 |

**查询命令**：

```bash
# 统计某次会话工具失败次数
grep 'tool/result' .claw/sessions/<session_id>.jsonl | jq -s 'map(select(.data.is_error == true)) | length'

# 按 ErrorKind 分组统计
grep 'tool/result' .claw/sessions/<session_id>.jsonl | jq -s 'group_by(.data.error_kind) | map({kind: .[0].data.error_kind, count: length})'
```

---

## 六种故障场景

### 故障 1：超时（Timeout）

**现象**：

- 会话卡住不返回，或工具执行时间异常长
- trace 中某个 `Tool.*` span 的 `duration_ms` 接近 `ToolMeta.Timeout`

**定位**：

```bash
# 1. 找到最近的会话 ID
ls -t .claw/sessions/*.jsonl | head -1

# 2. 查看工具执行耗时分布
grep 'tool/result' .claw/sessions/<session_id>.jsonl | \
  jq -s 'map({tool: .data.name, duration_ms: .data.duration_ms}) | sort_by(.duration_ms) | reverse'

# 3. 查看是否有 timeout ErrorKind
grep 'timeout' .claw/sessions/<session_id>.jsonl
```

**处置**：

- 短期：在业务层调高 `ToolMeta.Timeout`（如 bash 从 30s → 60s）
- 长期：bash 命令改用分步执行，或拆成 subagent

**预防**：

- 设计用例时避免长时间阻塞命令（如 `sleep 60`）
- bash 工具内部加超时参数 `context.WithTimeout`

---

### 故障 2：OOM（内存溢出）

**现象**：

- 进程崩溃，退出码 137（SIGKILL）
- 日志显示大量 `read_file` 或 `bash` 输出被 spill 到 artifacts

**定位**：

```bash
# 1. 查看会话日志中 spill 记录
grep 'spill' .claw/sessions/<session_id>.jsonl

# 2. 检查 artifacts 目录大小
du -sh .claw/artifacts/

# 3. 检查单个 artifact 文件大小
ls -lh .claw/artifacts/
```

**处置**：

- 短期：清理 `.claw/artifacts/` 目录
- 中期：在 `read_file` 和 `bash` 中加 `limit` 参数，限制读取行数
- 长期：实现流式处理，避免全文加载

**预防**：

- 文件操作前先检查文件大小（`bash wc -l`）
- 大文件用 `head` / `tail` 分段读取

---

### 故障 3：死循环（Loop）

**现象**：

- 会话一直重复同一工具调用
- trace 中连续多个 Turn 的 `children` 结构相同
- 最终因 `ErrMaxTurnsExceeded` 退出

**定位**：

```bash
# 1. 查看会话结束原因
grep 'session/end' .claw/sessions/<session_id>.jsonl | jq '.data.reason'

# 2. 统计工具调用频次
grep 'tool/result' .claw/sessions/<session_id>.jsonl | jq -s 'group_by(.data.name) | map({tool: .[0].data.name, count: length})'

# 3. 查看最后几轮的 assistant message
grep 'assistant/message' .claw/sessions/<session_id>.jsonl | tail -3 | jq '.data.content'
```

**处置**：

- 检查是否触发死循环检测（`engine.DetectLoop`）
- 检查模型是否正确理解了工具结果

**预防**：

- 工具结果中明确标识「已完成」状态
- prompt 中加入「检查产物后停止」指令

---

### 故障 4：API 限流（Rate Limit）

**现象**：

- `assistant/error` 事件，`error_kind` 为 `external`
- 日志包含 429 或 503 状态码

**定位**：

```bash
# 查看模型调用失败事件
grep 'assistant/error' .claw/sessions/<session_id>.jsonl | jq '.data'
```

**处置**：

- 短期：等待限流窗口过期（通常 1 分钟）
- 中期：在 provider 层实现退避重试（exponential backoff）

**预防**：

- 控制并发会话数（单机部署时用信号量）
- 监控 QPS，接近配额时主动降速

---

### 故障 5：权限拒绝（Permission Denied）

**现象**：

- `tool/result` 事件 `is_error: true`，`error_kind` 为 `permission`
- bash 返回「Permission denied」或 write_file 返回「路径越界」

**定位**：

```bash
# 查看权限相关错误
grep 'permission' .claw/sessions/<session_id>.jsonl | jq '.data'
```

**处置**：

- 检查 workDir 路径是否正确
- 检查 policy 是否正确配置（如 Web 环境禁用 bash）

**预防**：

- 路径校验在工具内部完成（`paths.go` 已实现）
- policy 测试覆盖所有场景（已有 `approver_test.go`）

---

### 故障 6：工具失败（Tool Error）

**现象**：

- `tool/result` 事件 `is_error: true`，但 `error_kind` 不是 `permission` 或 `timeout`
- 通常为 `invalid_args` 或 `conflict`

**定位**：

```bash
# 按 ErrorKind 统计工具失败
grep 'tool/result' .claw/sessions/<session_id>.jsonl | \
  jq -s 'map(select(.data.is_error == true)) | group_by(.data.error_kind) | map({kind: .[0].data.error_kind, count: length})'
```

**处置**：

- `invalid_args`：检查工具 Definition 是否与模型认知一致
- `conflict`：edit_file 多处匹配，提示模型加上下文
- `not_found`：提示模型先用 bash 检查文件是否存在

**预防**：

- 工具契约文档完整（已有 `docs/tool-contracts.md`）
- 每个 ErrorKind 有对应的 eval case

---

## 预算表

| 维度 | 单位 | 单任务上限 | 日预算 | 月预算 | 说明 |
|------|------|-----------|-------|-------|------|
| 轮次 | Turn | 25（`DefaultMaxTurns`） | - | - | 超出触发 `ErrMaxTurnsExceeded` |
| 耗时 | 秒 | 25 × 30 = 750s | - | - | 假设每轮 30s |
| Token | 个 | 50k（估算） | 500k | 10M | 按 glm-4.5-air 价格 ¥0.15/M 计 |
| 成本 | 元 | ¥0.0075 | ¥0.075 | ¥1.5 | 单任务 50k token 成本 |

**配置方式**：

```go
// 在业务层覆盖 MaxTurns
harness.Run(ctx, biz, harness.Options{
    MaxTurns: 15, // 默认 25
})
```

**监控**：

```bash
# 统计本月累计 token
grep 'assistant/message' .claw/sessions/*.jsonl | \
  jq -s 'map(.data.usage | .prompt_tokens + .completion_tokens) | add'
```

---

## 一次真实故障归因示例

**场景**：用户反馈「eval case test_009_refactor 总是失败」

**排查步骤**：

1. 跑 bench 定位失败：

```bash
$ go test ./internal/eval -run TestRunSuiteDefault -v
>>> ❌ 用例 [test_009_refactor] 失败(validation_failed) | 轮数: 10 | 工具调用: 8
    exit status 1
产物:
  calc.go (60 bytes)
  twice.go (67 bytes)
```

2. 读会话日志找根因：

```bash
$ grep 'tool/result' .claw/sessions/test_009_refactor.jsonl | tail -1 | jq '.data'
{
  "name": "edit_file",
  "is_error": false,
  "result": "文件已更新",
  "duration_ms": 15
}
```

工具执行成功，说明不是 harness 问题。

3. 检查产物：

```bash
$ grep 'func Add' workspace/_bench/test_009_refactor_*/calc.go
# (空输出，说明函数名已改)
$ grep 'Add(' workspace/_bench/test_009_refactor_*/twice.go
return Add(n, n)
# 调用点未同步
```

**结论**：模型只改了定义，没改调用点。

**归因层**：模型错误（`FailureCategory: model_error`）

**改法**：

- 短期：prompt 增加「修改所有调用点」指令
- 长期：升级模型或增加「代码搜索」工具

**trace 片段**：

```json
{
  "name": "Turn-8",
  "duration_ms": 3421,
  "children": [
    {"name": "LLM.Action", "duration_ms": 2100, "attributes": {"prompt_tokens": 1500}},
    {"name": "Tool.edit_file", "duration_ms": 15, "attributes": {"tool_name": "edit_file", "is_error": false}}
  ]
}
```

---

## 附录：指标导出脚本

以下脚本聚合所有会话的指标，输出 CSV 供绘图：

```bash
#!/bin/bash
# export_metrics.sh
echo "session_id,turns,tool_calls,prompt_tokens,completion_tokens,duration_ms,end_reason"
for log in .claw/sessions/*.jsonl; do
  session_id=$(basename "$log" .jsonl)
  turns=$(grep -c 'turn/end' "$log")
  tools=$(grep -c 'tool/result' "$log")
  tokens=$(grep 'assistant/message' "$log" | jq -s '[.[] | .data.usage] | {p: map(.prompt_tokens) | add, c: map(.completion_tokens) | add}')
  prompt=$(echo "$tokens" | jq -r '.p // 0')
  completion=$(echo "$tokens" | jq -r '.c // 0')
  trace=$(ls .claw/traces/trace_${session_id}_*.json 2>/dev/null | head -1)
  duration=$(jq -r '.duration_ms // 0' "$trace" 2>/dev/null || echo 0)
  reason=$(grep 'session/end' "$log" | jq -r '.data.reason // "unknown"' | tail -1)
  echo "$session_id,$turns,$tools,$prompt,$completion,$duration,$reason"
done
```

运行后用 Excel 或 Plotly 绘制趋势图。
