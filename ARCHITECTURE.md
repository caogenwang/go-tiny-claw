# go-tiny-claw 架构与使用说明

> 本文基于对仓库全部源码（约 2500 行 Go，无 `*_test.go`）的静态阅读整理。
> 整理时环境未安装 Go 工具链，未做编译验证。

## 目录

- [1. 项目定位](#1-项目定位)
- [2. 目录结构](#2-目录结构)
- [3. 分层架构](#3-分层架构)
- [4. 核心运行流程](#4-核心运行流程)
- [5. 模块详解](#5-模块详解)
- [6. 使用方式](#6-使用方式)
- [7. 扩展方式](#7-扩展方式)
- [8. 已知问题与坑](#8-已知问题与坑)
- [9. 一句话总结](#9-一句话总结)

---

## 1. 项目定位

`go-tiny-claw` 是一个从零实现的微型 AI Agent 运行时（Harness），配套极客时间专栏《从零构建 Agent Harness》，作者 Tony Bai。
它不是框架，而是"驾驭层"：负责调度工具、管理上下文、做安全拦截。

| 设计理念 | 在本仓库的落地 |
|---|---|
| Harness over Framework | 手写 ReAct 循环 + 自建工具注册表 / 中间件，不依赖 LangChain 类框架 |
| 极简即是正义 | 只给模型 4 个图灵完备原语工具：`read_file` / `write_file` / `edit_file` / `bash` |
| 状态外部化 | PlanMode 下强制 Agent 把计划写入 `PLAN.md`、进度写入 `TODO.md` |

- Go module：`github.com/caogenwang/go-tiny-claw`（占位符，未替换为真实仓库地址）
- Go 版本：1.25.0
- 主要依赖：
  - `github.com/anthropics/anthropic-sdk-go v1.30.0`
  - `github.com/openai/openai-go/v3 v3.30.0`
  - `github.com/larksuite/oapi-sdk-go/v3 v3.5.3`

---

## 2. 目录结构

```
go-tiny-claw/
├── README.md
├── go.mod
├── go.sum
├── cmd/
│   ├── claw/main.go          CLI 入口（单次任务，终端输出，PlanMode）
│   ├── agentops/main.go      飞书 Bot 服务端入口（HTTP webhook + 审批中间件）
│   └── bench/main.go         自动评测入口（跑测试集并打分 / 算成本）
├── internal/
│   ├── engine/
│   │   ├── loop.go               心脏：手写 ReAct 主循环 + RunSub 子智能体循环
│   │   ├── reporter.go           Reporter 接口（OnThinking/OnToolCall/OnToolResult/OnMessage）
│   │   ├── terminal_reporter.go  彩色终端输出实现
│   │   └── reminder.go           死循环探测与警告注入
│   ├── provider/
│   │   ├── interface.go          LLMProvider 统一抽象（单一方法 Generate）
│   │   ├── openai.go             OpenAI 协议实现（指向智谱开放平台）
│   │   └── claude.go             Anthropic 协议实现（指向智谱 anthropic 兼容端点）
│   ├── tools/
│   │   ├── registry.go           工具注册表 + Middleware 链 + 执行入口
│   │   ├── bash.go               bash 工具（30s 超时、8000 字节截断）
│   │   ├── read_file.go          read_file 工具（8000 字节截断）
│   │   ├── write_file.go         write_file 工具（自动建父目录）
│   │   ├── edit_file.go          edit_file 工具（四级模糊替换）
│   │   └── subagent.go           spawn_subagent 工具（已实现，未接线）
│   ├── context/
│   │   ├── session.go            Session 内存历史 + Token/成本累计
│   │   ├── composer.go           System Prompt 组装器（身份纪律 + PlanMode + AGENTS.md + Skills）
│   │   ├── compactor.go          上下文压缩器（按字符数阈值）
│   │   ├── recovery.go           工具报错分析，注入"系统救援指南"
│   │   └── skill.go              .claw/skills/**/SKILL.md 加载与 frontmatter 解析
│   ├── observability/
│   │   ├── trace.go              基于 context 的 Span 链路追踪 + JSON 落盘
│   │   └── tracker.go            CostTracker 装饰器（Token 计量 + 成本核算）
│   ├── feishu/
│   │   ├── bot.go                飞书事件分发 + Reporter 注入 Context + FeishuReporter
│   │   └── approval.go           危险命令识别 + 审批挂起/唤醒
│   ├── eval/
│   │   └── benchmark.go          BenchmarkRunner 自动评测框架
│   └── schema/
│       └── message.go            统一消息模型（Message/ToolCall/ToolResult/Usage/ToolDefinition）
└── workspace/                模拟"生产服务器"的沙箱工作区
    ├── AGENTS.md             运维红线，会被注入 System Prompt
    ├── nginx.conf            故意写错 `locat` 指令（待修复的靶机）
    ├── error.log             故意制造的错误日志（unknown directive "locat"）
    ├── .gitkeeper
    └── .claw/
        └── skills/
            └── ops_troubleshoot/SKILL.md   Nginx 故障排查 SOP
```

---

## 3. 分层架构

```
                 ┌──────────────┐  ┌────────────────┐  ┌──────────────┐
  入口层          │ cmd/claw     │  │ cmd/agentops   │  │ cmd/bench    │
                 │ (CLI)        │  │ (飞书 Webhook) │  │ (评测集)     │
                 └──────┬───────┘  └───────┬────────┘  └──────┬───────┘
                        └──────────────┬───┴──────────────────┘
                                       ▼
                 ┌────────────────────────────────────────────┐
   引擎层         │  engine.AgentEngine.Run()  手写 ReAct 循环 │
                 │  ┌ Thinking ──▶ Action ──▶ 并发执行工具 ─┐ │
                 │  └──────────── 循环直到无 tool_call ────┘ │
                 └───┬──────────┬──────────┬────────────┬────┘
                     ▼          ▼          ▼            ▼
   支撑层      provider     tools     context      observability
              (LLM抽象)   (Registry)  (会话/压缩)   (Span/Cost)
                     │          │          │
                     ▼          ▼          ▼
              智谱 GLM    中间件审批   Session/Compactor
              (OpenAI/    (feishu)     Recovery/Skills
               Claude 协议)              /AGENTS.md
```

### 各层职责

- **schema 层**：全项目共用的一套中立消息模型。所有 provider 都负责把 `schema.Message` 翻译成对应 SDK 的格式，上层不需要关心底层是 OpenAI 还是 Anthropic 协议。
- **provider 层**：`LLMProvider` 只有一个方法：

  ```go
  Generate(ctx context.Context, messages []schema.Message, availableTools []schema.ToolDefinition) (*schema.Message, error)
  ```

  `CostTracker` 同样实现该接口，用装饰器模式包裹真实 provider，实现"计量不改业务"。
- **tools 层**：`BaseTool` 接口（`Name` / `Definition` / `Execute`）+ `Registry`（注册、下发工具清单、执行、中间件拦截）。每个工具持有 `workDir`，只能在自己的沙箱内运行。
- **engine 层**：唯一拥有"循环"的地方，把 provider、registry、context、reporter 粘合在一起。
- **observability**：基于 `context.Context` 传递 Span，父子关系自动建立；工具并发执行时，多个 Span 会平行挂在同一个 Turn 节点下。

---

## 4. 核心运行流程

### 4.1 一次 Turn 的完整流程（`internal/engine/loop.go`）

1. **构建 System Prompt**：`PromptComposer.Build()` 拼装：
   - 固定身份与纪律；
   - （PlanMode 时）长程任务规范：先嗅探 `PLAN.md` / `TODO.md`，分支 A 新建、分支 B 断点续传；
   - `workspace/AGENTS.md`；
   - `.claw/skills/**/SKILL.md`（解析 YAML frontmatter 的 `name` / `description`）。
2. **取工作记忆**：`session.GetWorkingMemory(20)` 只取最近 20 条消息；
   - 如果首条不是 user 角色，插入一条"系统占位符"修复对话协议；
   - 如果首条是孤儿 tool 结果（tool_call_id 非空），剥掉。
3. **压缩上下文**：`Compactor.Compact()`，阈值 20 万**字符**。超限时：
   - system 消息永远保留；
   - 最近 6 条原样保留；
   - 早期工具输出折叠为一行提示；
   - 早期 assistant 思考折叠为 `...[早期的推理思考过程已折叠]...`。
4. **Phase 1 Thinking（可选，`EnableThinking`）**：不带工具再请求一次模型，得到"内心独白"。
5. **Phase 2 Action**：带工具清单请求，拿到 `Content + ToolCalls`。
   - 思考内容与行动内容拼成一条 assistant 消息写入 Session。
6. **并发执行工具**：每个 `ToolCall` 一个 goroutine → `registry.Execute(ctx, call)`：
   - 查找工具；
   - 依次执行中间件链（飞书审批在此时挂起）；
   - 执行工具；
   - 失败时交给 `RecoveryManager.AnalyzeAndInject()` 注入救援提示。
   - 结果包装成 `role=user, tool_call_id=...` 的观察消息。
7. **死循环探测**：`ReminderInjector` 对 `(工具名 + 参数)` 做 MD5 指纹；同一指纹连续失败 3 次即注入强警告，迫使模型换策略。
8. **无 tool_call → break**；否则进入下一轮。
9. **收尾**：导出 trace 到 `<workDir>/.claw/traces/trace_<sessionID>_<UnixNano>.json`，打印累计 Token 与成本。

### 4.2 三个入口的差异

构造签名为 `engine.NewAgentEngine(provider, registry, enableThinking, planMode)`。

| 入口 | 模型协议 | Thinking | PlanMode | 审批中间件 | Reporter |
|---|---|---|---|---|---|
| `cmd/claw` | 智谱 OpenAI 协议 | 关 | **开** | 无（YOLO） | 彩色终端 |
| `cmd/agentops` | 智谱 OpenAI 协议 | 关 | 关 | **有** | 飞书消息 |
| `cmd/bench` | 智谱 OpenAI 协议 | 关 | 关 | 无 | 无（静默） |

注意：`cmd/claw` 中传的是 `false, true`，即 **Thinking 关闭、PlanMode 开启**，与代码注释"开启 EnableThinking = true"不一致。

### 4.3 子智能体流程（`RunSub`，目前未接线）

- 固定 System Prompt：强制"探路者"角色，必须依靠工具搜集信息，不许猜测。
- 最多 10 轮，超过即报错召回。
- 只使用传入的只读 Registry。
- 一旦某轮没有 `tool_call`，就把该轮文本内容作为"探索报告"返回给主 Agent。
- 每轮强制关闭慢思考，直接预测行动。

---

## 5. 模块详解

### 5.1 schema（统一消息模型）

```go
type Role string // system / user / assistant

type Usage struct {
    PromptTokens     int // 输入 Token
    CompletionTokens int // 输出 Token
}

type Message struct {
    Role       Role
    Content    string
    ToolCalls  []ToolCall
    ToolCallID string   // 非空表示这是一条工具结果消息
    Usage      *Usage
}

type ToolCall struct {
    ID        string
    Name      string
    Arguments json.RawMessage
}

type ToolResult struct {
    ToolCallID string
    Output     string
    IsError    bool
}

type ToolDefinition struct {
    Name        string
    Description string
    InputSchema interface{}
}
```

### 5.2 provider（模型适配）

- `OpenAIProvider`（`NewZhipuOpenAIProvider`）
  - base URL：`https://open.bigmodel.cn/api/paas/v4/`
  - 环境变量：`ZHIPU_API_KEY`（缺失直接 panic）
  - 即使 assistant 的 `Content` 为空也要发送空字符串，否则智谱返回 1214 错误码。
  - 工具通过 `shared.FunctionParameters` 转换。
- `ClaudeProvider`（`NewZhipuClaudeProvider`）
  - base URL：`https://open.bigmodel.cn/api/anthropic`
  - `MaxTokens: 4096`
  - 同样要求 assistant 消息填充空 TextBlock 以规避 1214。
  - **目前没有任何入口调用，属于未接线代码。**

### 5.3 tools（工具层）

`Registry` 接口：

```go
type Registry interface {
    Register(tool BaseTool)
    Use(mw MiddlewareFunc)
    GetAvailableTools() []schema.ToolDefinition
    Execute(ctx context.Context, call schema.ToolCall) schema.ToolResult
}
```

`MiddlewareFunc`：

```go
type MiddlewareFunc func(ctx context.Context, call schema.ToolCall) (allowed bool, rejectReason string)
```

执行顺序：查表 → 中间件链 → 工具 → 包装 `ToolResult`（同时埋 Span：`tool_name`、`arguments`、`output_preview` 前 100 字符、`intercepted`、`reject_reason`）。

各工具参数与限制：

| 工具 | 参数 | 限制 |
|---|---|---|
| `bash` | `command` | 30s 超时；输出超 8000 字节截断；`cmd.Dir = workDir` |
| `read_file` | `path` | 内容超 8000 字节截断；无路径逃逸校验 |
| `write_file` | `path`, `content` | 自动 `MkdirAll` 父目录；权限 0644；无内容大小限制 |
| `edit_file` | `path`, `old_text`, `new_text` | 四级匹配 |
| `spawn_subagent` | `task_prompt` | 已实现，三个入口均未注册 |

`edit_file` 的四级模糊替换（`fuzzyReplace`）：

1. **L1 精确匹配**：唯一命中即替换；命中多处报错。
2. **L2 换行符归一化**：把 `\r\n` 统一成 `\n` 后再试。
3. **L3 TrimSpace 匹配**：去掉首尾空白后再试。
4. **L4 逐行去缩进匹配**：逐行 `TrimSpace` 后滑动窗口比对，要求唯一命中。

### 5.4 context（上下文工程）

- **Session**：内存历史 + `TotalPromptTokens` / `TotalCompletionTokens` / `TotalCostCNY`；`GetWorkingMemory(limit)` 截断并修复协议边缘。
- **SessionManager**：进程内 `map[string]*Session`，全局变量 `GlobalSessionMgr`。**无持久化**。
- **PromptComposer**：拼装 System Prompt，会读取 `<workDir>/AGENTS.md`、遍历 `<workDir>/.claw/skills`。
- **Compactor**：`NewCompactor(200000, 6)` = 20 万字符阈值 + 保留最近 6 条。
- **RecoveryManager**：按工具名 + 报错关键字匹配，追加 `[系统救援指南]: ...`：
  - `edit_file`：未找到 old_text / 匹配多处；
  - `read_file`、`write_file`：no such file or directory / permission denied；
  - `bash`：command not found / 超时 / syntax error。
- **SkillLoader**：解析 `--- ... ---` frontmatter，支持 `name:` / `description:`。

### 5.5 observability（可观测性）

- **Span 模型**：`Name` / `StartTime` / `EndTime` / `DurationMs` / `Attributes` / `Children`。
- `StartSpan` 从 ctx 取父 Span 自动挂载；`EndSpan` 计算耗时；`AddAttribute` 加锁写属性。
- `ExportTraceToFile` 写 JSON 到 `<workDir>/.claw/traces/`。
- **CostTracker**：包裹 provider，记录耗时、输入/输出 Token、成本。价格表：

  ```go
  var PricingModel = map[string]struct{ InputPrice, OutputPrice float64 }{
      "glm-4.5-air": {InputPrice: 0.15, OutputPrice: 0.15}, // 元 / 百万 token
  }
  ```

### 5.6 feishu（ChatOps 与人机审批）

- **事件分发**：`dispatcher.NewEventDispatcher(verifyToken, encryptKey)`，订阅消息接收与已读事件。
- **消息解析**：手工 `strings.TrimPrefix(contentStr, "{\"text\":\"")`，很脆弱。
- **审批口令**：`approve <taskID>` / `reject <taskID>` 直接唤醒挂起协程。
- **并发隔离**：每个群一个 Session（`chatId` 为 key）；`ContextWithReporter` 把专属 Reporter 塞进 ctx，中间件再取出——避免多群并发时 Reporter 串话。
- **危险命令识别** `IsDangerousCommand`：
  - `read_file` 永远放行；
  - `write_file` / `edit_file` 一律需审批；
  - `bash` 正则黑名单：`rm\s+-r`、`sudo\s+`、`drop\s+`、`>.*\.go`、`nginx\s+-s`、`systemctl\s+`、`kill\s+`；
  - 其他默认放行。
- **审批挂起**：`ApprovalManager.WaitForApproval` 向 `pendingTasks[taskID]` 注册 channel 并阻塞读；`ResolveApproval` 写入结果。

### 5.7 eval（评测）

`BenchmarkRunner.RunSuite(ctx, testcases)`：

```go
type TestCase struct {
    ID             string
    Name           string
    SetupScript    string // 准备靶机
    TaskPrompt     string // 交给 Agent 的任务
    ValidateScript string // exit 0 判定通过
    MaxTurns       int    // 声明了但未使用
}
```

流程：建 `<cwd>/workspace/<ID>_<Unix>/` 沙箱 → 跑 Setup → 组装 tracker + engine → 跑 Agent → 跑 ValidateScript → 汇总成功率/总成本。

---

## 6. 使用方式

### 6.1 环境变量

```bash
# 所有入口都必需
export ZHIPU_API_KEY=xxxxxxxx

# 仅 cmd/agentops 需要
export FEISHU_APP_ID=cli_xxx
export FEISHU_APP_SECRET=xxx
export FEISHU_VERIFY_TOKEN=xxx
export FEISHU_ENCRYPT_KEY=xxx
```

### 6.2 CLI：单次任务

```bash
go run ./cmd/claw \
  -prompt "排查 workspace 下的 nginx 故障并修复" \
  -dir ./workspace \
  -session demo1
```

参数：

| 参数 | 默认值 | 说明 |
|---|---|---|
| `-prompt` | 空（必填） | 任务描述 |
| `-dir` | `.` | Agent 物理工作区，各工具的沙箱根 |
| `-session` | `cli_default_session` | 会话 ID（仅进程内有效） |

行为：

- 终端实时打印思考 / 工具调用 / 工具结果 / Agent 回复；
- 结束时打印总耗时、累计花费、输入输出 Token；
- trace 落盘到 `<dir>/.claw/traces/`；
- PlanMode 开启，Agent 会尝试创建/维护 `PLAN.md`、`TODO.md`。

### 6.3 飞书 ChatOps：常驻服务

```bash
go run ./cmd/agentops
```

- 监听 `:48080`，路由 `POST /webhook/event`；
- 需在飞书开放平台配置事件订阅，回调地址指向该路由，订阅 `im.message.receive_v1`；
- 工作区固定为 `<进程 cwd>/workspace`（用 `os.Getwd()` 拼接，换目录启动会错位）；
- 玩法示例（workspace 已内置靶机）：
  1. 群里发："服务 502 了，帮我排查 nginx"；
  2. Agent 加载 `ops_troubleshoot` 技能，`tail error.log` → `read_file nginx.conf`；
  3. 用 `edit_file` 修 `locat` → `location`（需审批，回复 `approve <taskID>`）；
  4. 尝试 `nginx -s reload`（命中黑名单，再次审批）。

### 6.4 Benchmark：回归评测

```bash
go run ./cmd/bench
```

- 每个用例独立沙箱：`workspace/<用例ID>_<时间戳>/`；
- 内置用例：
  - `test_001_edit`：把 `config.json` 的 `version` 从 `v1.0.0` 改为 `v2.0.0`，用 grep 校验；
  - `test_002_code_gen`：读 `math.go` 生成 `math_test.go`，用 `go test` 校验；
- 输出：成功率、总成本、单例耗时与失败原因。

### 6.5 Workspace 约定

| 路径 | 作用 |
|---|---|
| `<workDir>/AGENTS.md` | 自动注入 System Prompt，用于项目级红线 |
| `<workDir>/.claw/skills/<name>/SKILL.md` | 带 frontmatter 的 SOP；`description` 即触发条件 |
| `<workDir>/.claw/traces/*.json` | 每次任务的 span 树（Turn → LLM.Thinking / LLM.Action → Tool.Execute） |
| `<workDir>/PLAN.md`、`TODO.md` | PlanMode 下由 Agent 自建、自维护 |

`SKILL.md` frontmatter 格式：

```markdown
---
name: ops_troubleshoot
description: 当人类报告"服务 502""接口不通"或要求排查 Nginx 错误时，强制加载此技能。
---

# 正文：具体执行指南
```

---

## 7. 扩展方式

| 想做什么 | 做法 |
|---|---|
| 加工具 | 实现 `tools.BaseTool`（`Name` / `Definition` / `Execute`），在入口 `registry.Register()` |
| 加安全策略 | `registry.Use(func(ctx, call) (bool, string))`，可叠加多条，按注册顺序执行 |
| 换模型 | 实现 `provider.LLMProvider`（单方法接口）；或改用现成的 `NewZhipuClaudeProvider` |
| 加输出通道 | 实现 `engine.Reporter`（4 个回调），参考 `TerminalReporter` / `FeishuReporter` |
| 加评测用例 | 构造 `eval.TestCase` 传给 `BenchmarkRunner.RunSuite` |
| 加技能 | 在工作区 `.claw/skills/<name>/SKILL.md` 写 frontmatter + 正文，无需改代码 |

---

## 8. 已知问题与坑

按影响程度排列：

1. **bash 失败不会被识别为错误**
   `BashTool.Execute` 永远返回 `(msg, nil)`，`Registry` 判定 `IsError=false`。
   后果：`RecoveryManager` 中针对 bash 的救援提示（command not found / 超时 / syntax error）与 `ReminderInjector` 的死循环干预**对 bash 全部失效**。
   `read_file` / `write_file` / `edit_file` 返回 `err`，路径正常生效。

2. **`defer turnSpan.EndSpan()` 写在 for 循环内**（`internal/engine/loop.go`）
   所有 Turn 的 span 要等 `Run()` 返回才结束，`duration_ms` 失真。应改为显式 `EndSpan()` 或包一层闭包。

3. **`lastToolCall` / `lastToolResult` 只在 `idx == 0` 赋值**（`internal/engine/loop.go`）
   注释说"本轮最后一个工具"，实际取的是第一个；死循环检测只看批内第一个工具。

4. **主循环没有最大轮数限制**
   只有 `RunSub` 限了 10 轮。主 Agent 理论上可以无限烧 Token。

5. **子智能体未接线**
   `SubagentTool` / `Engine.RunSub` 已完整实现，但三个入口都没有 `Register`，属于可立即启用的闲置能力。

6. **沙箱不是真沙箱**
   `filepath.Join(workDir, input.Path)` 未做路径校验，`../../` 可逃逸，也未检查 symlink。教学可接受，生产必须补。

7. **工具清单顺序不稳定**
   `GetAvailableTools` 遍历 map，每次顺序随机，不利于 prompt 缓存命中，也可能造成输出抖动。

8. **飞书消息解析脆弱**
   手工剥 JSON 字符串，遇到转义字符、富文本、多行消息会解析错误。应使用 `json.Unmarshal`。

9. **Session 只在内存**
   `GlobalSessionMgr` 无持久化，进程重启后历史全丢；CLI 的 `-session` 不能真正"断点续传"，跨进程状态只靠 `PLAN.md` / `TODO.md`。

10. **成本单位混用**
    字段名 `TotalCostCNY` 表示人民币，CLI 打印用 `$`；`eval` 日志同样用 `$`。

11. **`cmd/agentops` 工作区路径脆弱**
    `os.Getwd() + "/workspace"`，从其他目录启动会指向错误位置。

12. **`TestCase.MaxTurns` 声明但未使用**
    评测用例没有真正限制 Agent 轮数。

13. **CLI 注释与实际参数不符**
    `cmd/claw` 注释写"开启 EnableThinking = true"，实际传 `false`。

14. **零测试文件**
    仓库内没有 `*_test.go`；`internal/eval` 是"给 Agent 打分"，不是 Go 单元测试。

15. **`spawn_subagent` 的错误返回语义**
    `return fmt.Errorf(...).Error(), nil` 把失败当成功返回，`IsError` 为 false。

16. **ClaudeProvider 的 required 类型断言**
    仅接受 `[]string`，若工具 schema 用其他形式构造会静默丢失 `required`。

---

## 9. 一句话总结

这是一个**教学性质的最小可用 Agent Harness**：
`engine/loop.go` 是唯一的主循环，`provider` 与 `tools` 通过接口解耦，`context` 决定"喂给模型什么"，`observability` 负责"看清它干了什么"，`feishu` 演示"人在回路"的审批拦截。
三个 `cmd` 分别对应单机、ChatOps、回归评测三种装配形态——真正的产品差异全在装配代码里，而不在引擎里。这正是 README 所说的：**真正的壁垒在于调度工具、管理上下文和安全拦截**。
