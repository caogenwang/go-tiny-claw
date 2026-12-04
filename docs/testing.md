# 测试：四层，各自能证明什么

测试的目标不是"跑通了"，而是**说清楚哪一层的什么结论你已经验证过**。三层缺一层，就有一类问题无法定位。

| 层 | 命令 | 需要什么 | 能证明 | 不能证明 |
|---|---|---|---|---|
| L1 单元 | `go test ./...` | 无 | 路径校验、工具契约与失败分类、三闸预算、Span 边界、事件日志与派生、续跑、迁移判据与单一真相（`internal/archtest`） | 模型会不会正确调用工具 |
| L2 本地模型 | `go run ./cmd/claw -base-url http://localhost:1234/v1 ...`；Web 用 `go run ./cmd/web -base-url ...` | LM Studio 或任意 OpenAI 兼容服务 | 装配、循环、工具调度、错误回传、trace 导出全链路；Web 的中途插话、停止、刷新续接 | 提示词质量、任务完成率 |
| L3 真实 API | 同上，不带 `-base-url` | `ZHIPU_API_KEY` | provider 适配与真实模型的端到端表现 | 可重复性（模型版本会变） |
| L4 跑分 | `go run ./cmd/bench -base-url ...` | 无（可离线） | 改动前后的通过率、轮数、工具调用次数 | 单项任务的失败原因（要靠 trace 和产物判断） |

L2 与 L3 的分工容易搞反：**L2 用来测你的 harness，L3 用来测你的提示词和模型**。本地模型能力弱是常态，不要用它的失败去否定 harness 的装配是否正确。

## L1：单元测试

```sh
export PATH="/usr/local/go/bin:$PATH"   # 本机 go 不在 PATH 上
go test ./... -v
go test -race -count=2 ./...            # 有并发的地方跑两遍
```

零网络、零凭证，CI 与提交前都跑这个。当前 106 个顶层测试、155 个含子测试。

L2/L3/L4 每次运行都会在 `.claw/sessions/<会话ID>.jsonl` 留下事件日志，trace 在 `.claw/traces/`。日志是排查的第一现场：先看 `turn/end.reason` 判断任务是被谁结束的，再按 `seq` 找那一轮的 `tool/result`。续跑同一会话（`-session` 相同）会接着写同一份日志。

工具输出超过 8000 字节时，全文落在 `.claw/outputs/`，模型只拿到预览与路径。模型说"输出被截断"时去那里取原文，不要怀疑工具少跑了。

## L2：本地模型（LM Studio）

LM Studio 提供 OpenAI 兼容端点，harness 不需要任何改动即可接上。

1. 在 LM Studio 里加载一个支持工具调用的模型，启动 Local Server（默认 `http://localhost:1234/v1`）。

2. 先确认端点正常，**不要跳过这一步**——它能区分"服务没起"和"harness 有问题"：

```sh
curl -s http://localhost:1234/v1/models
```

3. 再验证模型本身会发工具调用（把 `MODEL` 换成你加载的模型 id）：

```sh
curl -s http://localhost:1234/v1/chat/completions -H 'Content-Type: application/json' -d '{
  "model": "MODEL",
  "messages": [{"role":"user","content":"读一下 nginx.conf"}],
  "tools": [{"type":"function","function":{"name":"read_file",
    "parameters":{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}}}]
}' | grep -c tool_calls
```

输出 `1` 表示模型和模板都支持；输出 `0` 说明问题在模型侧，与 harness 无关。

4. 跑一次真实任务：

```sh
go run ./cmd/claw -dir ./workspace -plan=false \
  -base-url http://localhost:1234/v1 \
  -model qwen2.5-coder-7b-instruct-mlx \
  -prompt "必须调用 read_file 工具读取 error.log，统计出现次数最多的错误类型，用一行话回答，不要修改文件。"
```

跑完检查三处，缺一处就说明某一环断了：

| 检查 | 位置 | 判据 |
|---|---|---|
| 工具被调用 | 终端 `[🛠️ 调用工具]` | 至少一次，且参数是合法 JSON |
| 错误被回传 | 终端 `[❌ ...]` 或 trace 的 `tool_error` | 失败后模型能看到原因并改策略 |
| 链路完整 | `workspace/.claw/traces/trace_*.json` | Turn 数 = 模型调用次数，各 Turn 时长之和 ≈ 根 Span |

### 三道预算闸

`-max-turns`（默认 25）、`-max-tokens`（会话累计输入+输出）、`-max-seconds`（本次运行的墙钟）各自独立，超限以 `max_turns` 或 `budget` 结束并在终端标出，不混成"崩溃"。测长任务时先给一个紧的 token 或墙钟上限，能省掉大量等待：

```sh
go run ./cmd/claw -prompt "..." -max-seconds 90 -max-tokens 200000
```

### 为什么加 `-plan=false`

Plan Mode 会强制模型先创建 `PLAN.md` / `TODO.md` 再动手。小模型读不懂这套规范时，会把它当成"先回答计划"，整轮不调用任何工具。**测 harness 时关掉它**，测外部化机制时再开。

### 本地模型的已知限制

- **需要显式指令**：只说"分析 error.log"，7B 模型会回"请提供文件路径"；写明"必须调用 read_file 工具"才会动。这是提示词强度问题，属阶段 3。
- **一次假设失败就放弃**：模型自己编一个错误串去 grep，结果为 0 就停手，不会退回去换方法。
- **成本显示无意义**：本地模型不在 `PricingModel` 表里，花费恒为 0；输出的 `$` 符号本身是已知缺陷（`ARCHITECTURE.md` #10，阶段 7 修）。

## L3：真实 API

```sh
export ZHIPU_API_KEY=...      # 绝不写进仓库
go run ./cmd/claw -dir ./workspace -model glm-4.5-air -prompt "同样的任务"
```

与环境变量的关系：`-base-url` 缺省读 `CLAW_BASE_URL`，`-model` 缺省读 `CLAW_MODEL`，凭证依次读 `CLAW_API_KEY`、`ZHIPU_API_KEY`。端点仍是智谱而两个 key 都没设时，启动即报错，不会带着空 key 发请求。

### Web 聊天入口（`cmd/web`）

`go run ./cmd/web -base-url http://localhost:1234/v1 -model <模型名> -dir ./workspace`，浏览器打开 `http://127.0.0.1:8787`。它是与 `cmd/claw` 并列的一个入口，不进内核：中途插话经引擎的 `Inbox` 在轮边界落成 `user/message`，运行过程经 `Reporter` 走 SSE 推给前端，刷新后从同一份 JSONL 重放历史（I1）。冒烟检查：发一条消息能收到助手回复、运行中再发一条能看到它被下一轮带上、点「停止」当前轮被取消、刷新页面历史还在。

加 `-thinking` 会在页面上显示模型的思考过程：每轮先跑一次不带工具的思考调用（多一次模型调用），正文落成 `assistant/message`（`phase=thinking`）之后，经可选接口 `engine.ThoughtReporter` 走 SSE 推给前端，渲染成可折叠的「思考过程」；刷新后同样从 JSONL 重放。冒烟检查：发一条消息先看到「思考中…」，随后被思考正文替换，再出现助手回复。

## L4：跑分（可离线）

```sh
go run ./cmd/bench -base-url http://localhost:1234/v1 -model <模型名>
```

内置评测集（`internal/eval/cases.go`）按轨道分组：harness 轨道 4 条，测内核机制（精确编辑、失败分类、错误回传、写后读）；model 轨道 8 条，测检索、生成与归纳（写可编译测试、日志统计、大文件定位、配置推导、跨文件重命名、修边界 bug、长任务记住早期决策等）。报告分别给出两条轨道的通过率，模型不行不会冒充内核不行。

轨道按**失败归因**划分，不按“用到了哪个工具”划分：同一个 `read_file`，在“文件不存在时要拿到可解释的失败”里是 harness 用例，在“从 24KB 输出里定位第 4000 行”里是 model 用例。首轮跑分里 `test_005`/`test_008` 原本挂在 harness 轨道，查会话日志确认落盘与读取都正常、是模型自己编了内容，于是改归 model 轨道——轨道标错比没有轨道更误导。

判卷只跑外部脚本，不看模型自述；每条用例有独立的轮数预算，超预算记为 `max_turns`，与崩溃区分开。报告结果是 `*eval.Report`，含逐条 `TestResult` 与按轨道的 `ByTrack`。

用例产物落在 `workspace/_bench/<ID>_<unix>/`（`BenchmarkRunner.SandboxRoot` 可改，测试里指向临时目录）。目录名前缀带下划线是有意的：go 工具链会忽略这类目录，所以产物里即使有编译不过的 Go 文件，也不会影响 `go build ./...`。

### 用跑分做优化的纪律

- 同一提示词必须可复现：provider 默认 `temperature=0`，否则一次通过率和一次失败率说明不了任何事。
- 单次结果不算证据。改动前后各跑两次，看通过率和「工具调用次数」两个数一起动没动。
- **用例要分两类**：靠 harness 机制能赢的（路径校验、错误回传、精确编辑），与靠模型能力的（写可编译代码、多步推理）。混在一张表里，会把模型能力的上限误读成 harness 的缺陷。

## 实测记录（2026-11-30）

环境：`qwen2.5-coder-7b-instruct-mlx`（LM Studio，32k 上下文），`-plan=false`。

```text
5 轮，17.9s，输入 20880 tk
Turn-1  2186ms  read_file(workspace/error.log) → 打开失败，错误回传
Turn-2  1757ms  bash(ls -la)                  → 发现真实文件名
Turn-3  1784ms  read_file(error.log)          → 读到内容
Turn-4 10112ms  bash(grep ...)                → 结果为 0
Turn-5  2133ms  （模型放弃并给出结论）
```

这次运行同时验证了两件事：Turn-1 的失败被完整回传（阶段 0 修的 bash/工具错误链路），以及各 Turn 时长互不覆盖且求和等于根 Span（阶段 0 修的 Span 边界）。任务本身没做完，那是模型能力问题，正是 L4 eval 要量化的东西。

### 跑分基线

同一套用例、同一模型，只改系统提示：

| 版本 | test_001 | test_002 工具调用 | test_003 工具调用 | 通过率 |
|---|---|---|---|---|
| 原始提示 | ✅ 2 | 0（用文字回答，说"我无法直接执行"） | 2 | 1/3 |
| 加「必须当场调用工具，禁止让人类代执行」 | ✅ 2 | 1 | 5 | 1/3 |

| 换根后（事件日志 + 派生上下文） | ✅ 2 | 12（撞轮数上限） | 4（`answer.txt` 仅 1 字节） | 1/3 |
| 阶段 B（失败分类、输出落盘、三闸预算） | ✅ 2 | 12（撞轮数上限） | 4（`answer.txt` 仅 1 字节） | 1/3 |
| 阶段 C（默认拒绝、Business 装配） | ✅ 2 | 12（撞轮数上限） | 4（`answer.txt` 仅 1 字节） | 1/3 |

阶段 D 把用例扩到 11 条并按轨道分开统计，上表的前三列不再够用。新基线（两轮，结果一致，`temperature=0` 下无波动）：

| 阶段 D（11 条，分轨道） | harness 轨道 | model 轨道 | 总通过 |
|---|---|---|---|
| 第 1 轮 | 4/4 | 2/7 | 6/11 |
| 第 2 轮 | 4/4 | 2/7 | 6/11 |

harness 轨道 4 条全过：机制（精确编辑、失败分类、错误回传、写后读）在该模型上确实稳定。model 轨道 7 条只过 2 条（`test_009` 重命名、`test_011` 修 bug），失败形态分为两类——`max_turns`（002 写测试、010 配置推导，模型反复重试没收敛）与 `validation_failed`（003 日志统计、005 大文件定位、008 重复读取，模型没利用落盘提示/自己编内容）。结论与旧基线一致：**瓶颈在任务正确性，不在工具调度**。

阶段 A 换根没有改变通过率，这正是它的目标：换掉结构，行为不变。之后每次优化都以这张表的最后一行作对照。

结论：这条提示把「会不会动手」修好了，没有把「做得对不对」修好。002 仍然没写出 `math_test.go`，003 仍然把 `$max_error`、`""` 这类占位符写进了答案。**7B 模型当前的瓶颈在任务正确性，不在工具调度**，所以下一步要优化的是反馈质量（编译错误怎么回给模型），不是继续加提示。

跑分早期还暴露过一个 harness 自身的问题：`test_002` 的判卷脚本原来只写 `go test ./...`，而空目录下 `go test` 也返回 0，于是「什么都没写」被判为通过。判卷必须显式断言产物存在。
