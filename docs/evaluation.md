# 评估体系设计与通过率记录

## 目标

把「Agent 能跑起来」变成「Agent 能被信任」。评估体系是这个转变的量化依据：每次改动后跑一次，看曲线而不是靠感觉。

---

## 固定离线评测：`harness-v1`

`cmd/bench -mock` 只运行本地脚本化 Provider（`mock` / `scripted-v1`），在解析模型端点前返回。无需 API Key，不执行原用例的 Bash 脚本。它衡量的是 **给定模型行为时 Harness 是否执行、记录和拦截正确**，不能衡量模型是否会自己选择正确的动作。

[首轮逐例报告与汇总](harness-baseline-v1.json)（2026-12-17，Go 1.27.4 darwin/arm64）：16 轮预算下 30/30 例、180/180 项判据通过。27 个 Run 正常完成，3 个 Run 正确拒绝不合格产物。`recovery/ambiguous` 与 `recovery/conflict` 即使最终文件正确也必须保留 `needs_review: true`，不等于可以自动重放写操作。

### 复现和对照

从仓库根目录、干净的受信检出运行。下例依赖 `shasum`、`jq` 及已缓存的 Go 依赖。`source` 是调用方提供的索引清单 SHA-256，涵盖模块文件、命令、内核、判卷代码及内置技能的 Git 路径、模式和对象 ID，不包含源码正文。CLI 仅检查格式，不验证工作树；不要用旧指纹标注修改后的代码。正式采集从同一索引导出后编译，文档和报告本身不参与哈希。

```sh
set -eu
export GOWORK=off GOPROXY=off GOTOOLCHAIN=local CLAW_POSTGRES_TEST_DSN_FILE=''
out=$(mktemp -d)
git checkout-index --all --prefix="$out/src/"
src=$(git -c core.quotePath=true ls-files --stage -- go.mod go.sum cmd/bench internal skills | shasum -a 256 | cut -d' ' -f1)
go -C "$out/src" build -o "$out/bench" ./cmd/bench
for run in a b; do
  "$out/bench" -mock -source "$src" -mock-turns 16 > "$out/$run.json"
done
# 预算对照预期退出 1，仍应产生完整报告。基础设施异常不生成部分成绩。
rc=0
"$out/bench" -mock -source "$src" -mock-turns 8 > "$out/c.json" || rc=$?
test "$rc" = 1
jq -e '.summary.total == 30 and .summary.passed == 22' "$out/c.json"
jq -s 'map({source,max_turns,summary,failed:[.results[]|select(.passed|not)|{id,reason,failed_criteria}]})' "$out/"[abc].json
for run in a b; do
  jq -S 'del(.summary.p50_us,.summary.p95_us,.results[].duration_us)' "$out/$run.json" > "$out/$run.stable"
done
diff -u "$out/a.stable" "$out/b.stable"
```

标准输出只含 JSON，诊断日志走标准错误，不要把含临时路径的 stderr 拼入报告。比较时先检查 `suite`、`source`、`provider`、`model`、`max_turns` 和各 ID 的 `allowed_tools`。同配置比较排除时间字段；跨配置应只改一个变量。不要省略 `-mock`：旧入口可调用真实模型、执行 Bash 和生成的代码，必须另行确认模型、预算和隔离环境。

### 任务与判卷

[用例清单](../internal/eval/fixed_cases.go)固定 ID、提示词、初始文件、动作、工具权限、目标文件和验证契约；输入与评分规则共同按 `harness-v1` 版本化。复用双轨用例 001、004、007、020、024 的提示词。每例独立临时工作区、单次 Run，顺序调用，无思考、摘要、子 Agent、采样或额外 Token/时长预算。默认最多 16 轮，仅 `verify/repair` 允许一次无工具修复。仅指定用例可见内置 `architecture-outline`；工具未列入允许清单即拒绝。

| ID 前缀 | 数量 | 核查重点 |
|---|---:|---|
| simple | 4 | 精确答复、读值、UTF-8 写入、局部修改 |
| multi | 4 | 写后回读、拼接、版本修订、分支文件互斥 |
| long | 4 | 逐行读取、求和落盘、连续修订、四组写入回读 |
| skill | 4 | 显式、自动、模型加载和未命中，核对绑定摘要与正文位置 |
| recovery | 4 | 缺文件、越权拒绝、歧义编辑、写入冲突后的回退与副作用复核标记 |
| context | 4 | 历史裁剪后检查实际模型输入中的目标、首条回执证据、技能正文和交付路径 |
| verify | 6 | JSON、缺字段修复、多值拒绝、缺文件、文件内容和伪 PNG 拒绝 |

[判卷器](../internal/eval/fixed.go)逐例检查六项：`permissions` 工具定义与越权分派；`receipts` 工具顺序、错误类别、读值、下轮回传；`workspace` 工作区完整文件集合及字节（不含内部 `.claw`，禁止多写）；`context` 输入、技能及恢复证据；`answer` 私有候选和对外发布是否符合预期；`outcome` 已提交终态、预算、调用数、复核标记及验证代码。任何一项失败都会列入 `failed_criteria`。负例要正确拒绝且不能发布坏答案，不能把任意报错计作通过。

[汇总口径](../internal/eval/fixed_report.go)：通过率按全部用例，标准符合率按全部判据，误报完成率按已 `completed` 但判卷未通过的比例。恢复率只统计 `recovery` 和 `context`，不表示跨进程续跑成功率。工具错误率分母为请求数减拒绝和未执行数，含主动注入的错误。模型调用按 Provider 方法计。延迟为 `harness.Run` 墙钟微秒，含日志和 Trace，不含准备和判卷，分位数取升序第 `ceil(p × N)` 项。输入、输出、缓存读写各自要求计数完整，单位成功成本为全部可知费用之和除以通过数；缺失数据和零分母记 `null`，不按免费处理。

## 原有双轨用例分类

以下 26 条与离线固定集分别统计。真实模型每个用例至少独立重复三次，逐次留存配置、逐例结果及汇总；当前旧入口每次只跑一轮，不自动满足该采集要求。

### 轨道（Track）

| 轨道 | 含义 | 失败先怀疑 |
|------|------|-----------|
| `harness` | 测 harness 机制：工具调度、失败分类、结果回传 | 内核缺陷 |
| `model` | 测模型能力：跨文件推理、条件判断、代码生成 | 模型能力不足 |

### 能力维度（26 条用例）

| 维度 | 用例 ID | 条数 |
|------|---------|------|
| 文件操作 | 001, 004, 007, 008, 013, 014, 015 | 7 |
| 命令执行 | 006, 016, 017, 018, 019 | 5 |
| 多步推理 | 005, 010, 012, 020, 021, 022 | 6 |
| 错误恢复 | 023, 024, 025, 026 | 4 |
| 代码能力 | 002, 009, 011 | 3 |
| 日志分析 | 003 | 1 |

---

## 失败归因分类

每次失败都归入下列四类之一，便于识别哪层是系统瓶颈：

| 分类 | 常量 | 触发条件 | 改法方向 |
|------|------|---------|---------|
| 模型错误 | `model_error` | 模型给出 invalid_args 或推理链断裂 | 优化 prompt / 升级模型 |
| 工具错误 | `tool_error` | 工具超时、外部不可用、内核 bug | 修工具代码 |
| 任务超纲 | `task_overscope` | 超 MaxTurns / 资源不存在 | 调整 MaxTurns 或任务范围 |
| 验收失败 | `validation_failed` | 产物存在但不符合断言 | 模型逻辑 + 验证脚本联合排查 |

---

## 通过率基线（待真实模型填充）

> 下表是评估框架就绪时的占位记录，每次对真实模型跑 `cmd/bench` 后更新。

| 模型 | harness 通过率 | model 通过率 | 总通过率 | 平均轮数 | 总成本(¥) | 失败归因 |
|------|--------------|------------|---------|---------|-----------|---------|
| glm-4.5-air | 待测 | 待测 | 待测 | 待测 | 待测 | 待测 |
| glm-4-plus | 待测 | 待测 | 待测 | 待测 | 待测 | 待测 |

---

## 通过率曲线设计

运行 `go run ./cmd/bench -model glm-4.5-air` 后，输出格式：

```
模型: glm-4.5-air
总用例数: 26 | 成功数: N | 成功率: X.XX%
平均轮数: Y.Y | 平均工具调用: Z.Z
harness 轨道: N1/12 | model 轨道: N2/14
失败归因: 模型错误=A | 工具错误=B | 任务超纲=C | 验收失败=D
总消耗成本: ¥X.XXXXXX
```

建议每次大版本变更后记录一行到本表，累积三条以上就能看到趋势。

---

## 轮次分布分析

每条 `TestResult.Turns` 对应一次完整任务的 LLM 调用轮次。在实际跑分后，统计：

- **P50 轮次**：50% 的用例在 N 轮内完成
- **P95 轮次**：95% 的用例在 N 轮内完成
- **超时率**：`ReasonMaxTurns` 占比

轮次越低说明模型越「直接」。harness 类用例的 P95 超过 6 轮是警示信号，往往意味着工具错误没被正确归因。

---

## P50 / P95 延迟（待补充）

每条 `TestResult.DurationMs` 是端到端耗时（含模型推理 + 工具执行）。

| 指标 | 目标值 | 说明 |
|------|-------|------|
| P50 | < 15s | 普通文件操作类任务 |
| P95 | < 60s | 多步推理、长任务类 |
| 最大值 | < MaxTurns × 30s | 每轮约 30s 上限 |

---

## 新增用例的标准

新用例必须满足：

1. **单一依赖**：只验证一个必要能力，不捆绑两个独立机制
2. **物理产物**：`ValidateScript` 只看磁盘文件，不猜模型意图
3. **轨道明确**：harness 类失败能定位到内核行；model 类失败先查模型日志
4. **MaxTurns 合理**：文件操作 ≤ 8 轮，多步推理 ≤ 14 轮
