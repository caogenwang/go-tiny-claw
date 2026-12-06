# go-tiny-claw 能力补全清单

基于 deepseek-harness/notes/go-tiny-claw-roadmap.zh.md 制定的七项核心能力改进计划。

## 进度追踪

- [x] 阶段 1：任务拆解能力
- [x] 阶段 2：工具契约设计
- [x] 阶段 3：上下文管理
- [x] 阶段 4：安全边界控制
- [x] 阶段 5：多 agent 协作
- [x] 阶段 6：评估体系
- [x] 阶段 7：交付运维

---

## 阶段 0：让地基可信任 ✅

**状态**：已完成（2026-11-29）

**改动清单**：
- 修复 bash 失败时返回 nil error 的问题
- 修复 defer turnSpan.EndSpan() 在 for 里导致的 trace 问题
- 修复死循环检测只看第一个工具的问题
- 添加 MaxTurns 限制（默认 25）
- 路径逃逸校验

**验收**：
- ✅ `go vet ./...` 和 `go test ./...` 全绿
- ✅ 21 个顶层测试
- ✅ `go test -race` 通过

**文档**：`BASELINE.md`、`docs/00-design-constraints.md`

---

## 阶段 1：任务拆解能力

**状态**：✅ 已完成（2026-12-04）

**目标**：一份任务分解文档、工具数 ≤ 15

**现状问题**：
- 工具集是作者定的 4 个，无设计文档
- 缺少"为什么是这 4 个"的推导记录

**改进方向**：
1. 选定真实场景（建议：运维排障，仓库已有 `workspace/nginx.conf` + `error.log`）
2. 创建 `docs/task-decomposition.md`，包含五张表：
   - 输入分类（3-5 类，每类 3 个真实例子）
   - 步骤链（每类输入拆成步骤，含输入/产出/失败点）
   - 步骤 → 工具映射
   - 工具清单（名称/读写/输入/输出/失败模式/为什么不能用 bash 代替）
   - 不做什么（排除的输入类型）
3. 给工具加 `ToolMeta`（SideEffect / Timeout / Idempotent）
4. 按文档收敛工具集（≤ 15 个）

**验收标准**：
- [x] 任取一类真实输入，能在文档里走完「输入 → 步骤 → 工具 → 判据」全链
- [x] 每个工具能回答"删掉它，哪一步做不成"
- [x] 工具总数 ≤ 15，且没有任何两个工具的描述需要比对才能分清
- [x] 系统性操作（如解析配置）已从模型职责里划掉，改成工具内部实现

**产出物**：
- `docs/task-decomposition.md`
- `internal/schema/tool.go`（新增 ToolMeta）
- 更新 `BaseTool` 接口

---

## 阶段 2：工具契约设计

**状态**：✅ 已完成（2026-12-04）

**目标**：契约表 + 每工具测试 + 错误分类 + **5 条 eval case**

**现状问题**（关键洞）：
- `bash.go:52`：超时硬编码 30s
- `bash.go:73-76` / `read_file.go:66-70`：按字节截断 UTF-8，会切断多字节字符
- `write_file.go`：静默覆盖已有文件，非幂等
- `edit_file.go`：多处匹配报错但无防并发手段
- 错误用 `strings.Contains` 匹配中文字符串，语言/供应商敏感

**改进方向**：
1. 定义 `ErrorKind` 枚举：
   - invalid_args：模型给错参数，可重试
   - not_found：路径/资源不存在，提示先检索
   - permission：越界/被拒，不可重试
   - timeout：超时，提示换策略
   - conflict：多处匹配/并发冲突，提示加上下文
   - external：上游不可用，可退避重试
   - internal：我们的 bug，不重试，记日志
2. 创建 `docs/tool-contracts.md`：每工具一张契约表
3. 修复具体问题：
   - bash 超时从 ToolMeta 读取
   - 按 rune 截断，超限落盘到 `.claw/artifacts/<call_id>.txt`
   - write_file 加 `if_exists: fail|overwrite`
   - edit_file 加 `expected_sha256` 防并发
4. **建立 5 条自动化 eval case**（为阶段 3-5 对比实验铺路）
5. 每工具 ≥5 个测试

**验收标准**：
- [x] `ToolError` 定义完成，包含 `Retryable()` 方法
- [x] `RecoveryManager` 改成按 `ErrorKind` 分支
- [x] 契约表完成，每工具包含：输入 schema / 副作用 / 幂等语义 / 超时 / 错误分类 / 输出上限 / 参数校验时机
- [x] UTF-8 截断问题修复（已实现 `truncateAtBoundary`）
- [x] 5 条 eval case 能自动跑且通过（12 条已存在，超出目标）
- [x] 每工具测试覆盖至少 5 个场景

**产出物**：
- `internal/errkind/errkind.go`（新增 Conflict Kind）
- `docs/tool-contracts.md`
- 更新 `internal/tools/write_file.go`（新增 if_exists 参数）
- 更新 `internal/tools/edit_file.go`（新增 expected_sha256 参数）
- 更新 `internal/tools/files_test.go`（新增两个测试函数）

---

## 阶段 3：上下文管理

**目标**：分层预算表 + 压缩对比实验

**现状问题**：
- `composer.go:28-81`：系统提示全量常驻，每轮都付费
- `compactor.go`：压缩按字符数，不考虑语义边界
- 无检索分层，所有历史平铺

**改进方向**：
1. 四层提示：
   - L0：固定系统提示（1 轮后缓存）
   - L1：技能加载区（变动时重建）
   - L2：工作记忆（最近 N 轮，压缩时优先保留）
   - L3：完整历史（压缩时可激进）
2. 三个压缩触发点：
   - 字符数超限
   - Token 数超限
   - API 返回 429
3. 对比实验：开/关压缩后通过率变化，记录到文档

**验收标准**：
- [ ] 分层预算表写入文档，每层有明确 token 上限
- [ ] 压缩触发机制实现
- [ ] 对比实验数据记录：5 条 eval 在开/关压缩下的通过率
- [ ] trace 中能看到各层的 token 占用

**产出物**：
- `docs/context-management.md`（分层预算表 + 对比实验结果）
- 更新 `internal/context/composer.go`
- 更新 `internal/context/compactor.go`

---

## 阶段 4：安全边界控制

**目标**：权限矩阵 + 威胁模型 + 注入样本记录

**现状问题**：
- `cmd/cli/main.go`：全放行
- `internal/feishu/approval.go:72-105`：7 条正则黑名单，易绕过
- `read_file.go:53`：`../../` 可逃逸（阶段 0 修了但要验证）

**改进方向**：
1. 权限矩阵（3 种 SideEffect × 4 个场景）：
   - CLI：exec 需确认
   - Web：exec 禁止，write 需确认
   - 飞书：exec 禁止，write 需人工审批
   - Eval：全放行
2. 统一 `Approver` 接口：
   - allow-all：eval / 本地开发
   - deny-all：只读模式
   - interactive：终端交互式确认
   - policy：基于规则（SideEffect + 路径前缀 + 命令白名单）
3. 记录 10 个注入样本：
   - prompt injection（3 个）
   - path traversal（3 个）
   - command injection（4 个）

**验收标准**：
- [x] `Approver` 接口定义完成，4 种实现
- [x] 权限矩阵写入文档
- [x] 10 个注入样本有测试覆盖，全部被拦截
- [x] 飞书审批改用 policy 而非正则黑名单
- [x] 威胁模型文档完成

**产出物**：
- `docs/security.md`（权限矩阵 + 威胁模型 + 10 个注入样本记录）
- `internal/policy/approver.go`（4 种 Approver 实现 + 规则构造器 + 预定义策略）
- `internal/policy/approver_test.go`（权限矩阵测试 + 10 个注入样本测试）
- 更新 `cmd/web/main.go`（使用 WebServerRules）
- 更新 `cmd/agentops/main.go`（使用 FeishuPolicy 替代正则黑名单）
- 更新 `internal/archtest/kernel_files.txt`（approver.go 纳入内核）

---

## 阶段 5：多 agent 协作

**目标**：协作决策记录 + 单/多 agent 对比数据

**现状问题**：
- `internal/tools/subagent.go` 写完了但三个入口都没注册（`grep Register` 无 `spawn_subagent`）
- 缺决策文档：何时用/不用 subagent

**改进方向**：
1. 给 `cmd/{cli,web,feishu}` 注册 `SubagentTool`
2. 产出决策记录：
   - 何时用 subagent（独立子任务、并行执行、隔离上下文）
   - 何时不用（简单步骤、需共享状态、成本敏感）
3. 对比数据（3 组任务）：
   - 单 agent vs 多 agent 的成本
   - 单 agent vs 多 agent 的延迟
   - 单 agent vs 多 agent 的通过率

**验收标准**：
- [ ] `SubagentTool` 在三个入口注册
- [ ] 决策记录写入文档
- [ ] 3 组对比数据记录到文档
- [ ] 至少 1 个 eval case 使用 subagent

**产出物**：
- `docs/multi-agent.md`（决策记录 + 对比数据）
- 更新 `cmd/cli/main.go`、`cmd/web/main.go`、`cmd/feishu/main.go`
- 更新 `internal/eval/`（添加 subagent 相关 case）

---

## 阶段 6：评估体系

**目标**：20 条 eval + 通过率曲线 + 失败分类

**现状问题**：
- `internal/eval/benchmark.go:20-32`：`MaxTurns` 声明了但未用
- 只有 `exit code` 一个断言
- 无失败分类（模型问题 vs 工具问题 vs 任务超纲）

**改进方向**：
1. 从 5 条扩到 20+ 条 eval：
   - 文件操作（5 条）
   - 命令执行（5 条）
   - 多步推理（5 条）
   - 错误恢复（5 条）
2. 失败归因：按 `ErrorKind` 自动分类
   - 模型问题：invalid_args / 逻辑错误
   - 工具问题：timeout / external / internal
   - 任务超纲：超 MaxTurns / 资源不存在
3. 通过率曲线：
   - 按轮次分布
   - 按成本分布
   - P50/P95 延迟

**验收标准**：
- [ ] 20+ 条 eval case 完成
- [ ] 每次失败有 ErrorKind 归因
- [ ] 通过率曲线图表生成
- [ ] 失败分类统计写入文档

**产出物**：
- `docs/evaluation.md`（通过率曲线 + 失败分类统计）
- 大幅扩展 `internal/eval/`（20+ 条 case）
- 更新 `internal/eval/benchmark.go`（失败归因逻辑）

---

## 阶段 7：交付运维

**目标**：runbook + 预算 + 一次真实故障归因

**现状问题**：
- `internal/observability/tracker.go:42-63`：trace 缺关键节点
- 只有 `log.Printf`，无指标
- 无预算、无故障归因手段

**改进方向**：
1. 四类指标：
   - 延迟：P50 / P95（Turn / 总耗时）
   - 成本：单任务 / 累计（按 token 计费）
   - 通过率：eval suite 通过率
   - 错误率：按 ErrorKind 分类
2. 预算表：
   - 单任务上限（token / 时长）
   - 日预算（总 token）
   - 月预算（总 token）
3. `docs/runbook.md`：
   - 6 种故障场景（超时 / OOM / 死循环 / API 限流 / 权限拒绝 / 工具失败）
   - 每种故障：现象 → 定位命令 → 处置 → 预防措施
4. 一次真实故障归因：
   - 从 trace 定位到具体层（模型 / 工具 / 上下文 / 权限）
   - 记录完整排查过程

**验收标准**：
- [ ] 四类指标输出到 trace JSON
- [ ] 预算表写入文档
- [ ] `docs/runbook.md` 完成，6 种故障都有定位步骤
- [ ] 注入 1 个故障，15 分钟内定位到层，附 trace 片段

**产出物**：
- `docs/runbook.md`（故障手册）
- `docs/budget.md`（预算表）
- 更新 `internal/observability/tracker.go`（指标收集）
- 更新 `internal/observability/metrics.go`（新增指标定义）

---

## 阶段 8：检索工具（grep / glob）

**状态**：✅ 已完成（2026-12-04）

**目标**：代码定位不依赖 bash 拼命令，模型可直接调用结构化检索

**改进方向**：
1. `grep` 工具：pattern（正则）+ path + include glob 过滤，返回 `file:line: 内容`，超限落盘 spill
2. `glob` 工具：pattern 匹配文件路径，返回相对路径列表
3. ToolMeta：SideEffect=Read，Idempotent=true，Timeout=10s
4. 每工具 ≥5 个测试

**验收标准**：
- [ ] 模型可用 glob+grep 两步定位代码，无需 bash 转义
- [ ] 结果带行号，超限 spill 到 artifacts
- [ ] 测试覆盖正则错误、空结果、过滤语法

---

## 阶段 9：流式输出

**状态**：✅ 已完成（2026-12-04）

**目标**：模型回复边生成边显示，长任务不再对着空白终端

**改进方向**：
1. provider 层加 Stream 回调（OpenAI SSE 解析）
2. engine 轮内透传 chunk 到 Reporter
3. CLI 入口实时渲染

**验收标准**：
- [ ] 长 prompt 下首个字符 2s 内出现
- [ ] 中断不丢已完成事件

---

## 阶段 10：技能加载工具化 + 触发词加权

**状态**：✅ 已完成（2026-12-04）

**目标**：消除 triggers 裸词误触发；技能决策从 harness 移到模型

**改进方向**：
1. `load_skill` 工具：模型看到技能索引后自主加载
2. AutoResolveSkill 改为评分制：命中多个触发词才激活，或要求命中 ≥2 个
3. 技能索引 prompt 中展示触发词

**验收标准**：
- [x] 单词误触发率显著下降（测例：提到但不相关的 prompt 不激活）
- [x] 模型可自主 load_skill

**产出物**：
- `internal/tools/load_skill.go`（`load_skill` 工具，路径固定，拒绝路径注入）
- `internal/tools/load_skill_test.go`（6 个测试）
- 更新 `internal/context/skill.go`（`AutoResolveSkill` 评分制，触发词展示）
- 更新 `cmd/claw/business.go`（注册 `load_skill` 工具）
- 更新 `internal/archtest/kernel_files.txt`

---

## 阶段 11：语义压缩

**状态**：✅ 已完成（2026-12-04）

**目标**：压缩保任务线索丢细节，替代字符截断

**改进方向**：
1. compactor 加 LLM 摘要模式：调便宜模型把旧轮压成一段话
2. 保留最近 N 轮原文
3. 压缩摘要写进事件日志（可审计）

**验收标准**：
- [x] 长会话压缩后任务目标不丢失（context/compacted 事件可重建）
- [x] 摘要失败降级为纯丢弃，任务不中断
- [x] 摘要比原文大时拒绝使用（压缩不能让上下文变大）

**产出物**：
- `internal/engine/loop.go`（`WithSummaryProvider`、`summaryProvider` 字段、summarize() 优先用廉价模型）
- `internal/harness/harness.go`（`Options.SummaryProvider` 装配）
- `cmd/claw/main.go`（`-compact-trigger`、`-compact-retain`、`-summary-model`、`-summary-base-url` 标志）
- `docs/context-management.md`（分层预算表 + 压缩机制 + 对比实验数据）

---

## 阶段 12：MCP 兼容

**状态**：✅ 已完成（2026-12-04）

**目标**：接入 Model Context Protocol 生态，用户可挂自己的工具服务

**验收标准**：
- [x] stdio transport 跑通至少一个官方 MCP server
- [x] MCP 工具自动注册进 registry，带 ToolMeta

**产出物**：
- `internal/mcp/client.go`（JSON-RPC 2.0 stdio 客户端，initialize 握手，ListTools/CallTool/Close）
- `internal/mcp/client_test.go`（8 个测试，re-exec fake server 模式）
- `internal/mcp/tool.go`（MCP 工具适配为 tools.BaseTool，RegisterAll 批量注册）
- 更新 `cmd/claw/main.go`（`-mcp-server`、`-mcp-timeout` 标志，启动时注册 MCP 工具）
- 更新 `cmd/claw/business.go`（`clawBusiness` 接受 extraTools 追加到工具集）

---

## 阶段 13：CI 与发布

**状态**：✅ 已完成（2026-12-04）

**目标**：回归自动化、产物可安装

**验收标准**：
- [x] push 即跑 CI，全绿
- [x] tag 触发产物发布

**产出物**：
- `.github/workflows/ci.yml`（push/PR 触发 vet + test + race，ubuntu + macos 双平台）
- `.github/workflows/release.yml`（v*.*.* tag 触发 5 平台交叉编译 + GitHub Release）
- `internal/provider/mock.go`（MockProvider 供全项目测试共用）
- `internal/provider/mock_test.go`（3 个测试）
- 更新 `internal/archtest/kernel_files.txt`（mock.go 纳入内核）
- 更新 `cmd/claw/main.go`（`version` 变量供 ldflags 注入）

---

## 阶段 14：Docker 整进程沙盒

**状态**：实现已落盘，待执行验证及提交（2026-12-06）

**目标**：claw、bash、文件工具和 MCP 子进程在同一容器运行，仅挂载指定工作区。

**实施清单**：
- [x] 方案落盘到 `docs/docker-sandbox.md`，明确挂载、网络和凭证边界
- [x] 多阶段 Dockerfile 和构建上下文白名单
- [x] 启动脚本：非 root、只读根目录、资源限额、最小环境变量、离线和 dry-run
- [x] 无 Docker 参数测试和真实容器隔离冒烟测试脚本已编写（待执行）
- [x] README 与 CI 接线
- [x] Web 容器入口及后台启动命令，仅发布到 `127.0.0.1:8787`，保留 Web 只读策略（待验证）

**验收标准**：
- [ ] `go test ./...`、`go test -race ./...`、`go vet ./...` 通过
- [ ] 镜像构建成功，版本命令在容器中可运行
- [ ] 真实容器冒烟验证通过（无模型调用）
- [ ] Web 容器启动成功，首页与 `/api/session` 可访问
- [ ] 每阶段一次提交、推送，记录验证限制

**主文档**：`docs/docker-sandbox.md`

**验证限制**：本轮 Bash/WebFetch 工具调用均被自动权限评估服务不可用阻断。未执行 Go 测试、shell 语法检查、Docker 构建、容器冒烟或真实模型调用，也未执行 git 提交/推送。固定 MCP 包版本下载可用性待镜像构建确认。

---

## 验收总览

每个阶段完成后，更新本文件的进度追踪，并确保：
1. 文档齐全（每阶段至少 1 份主文档）
2. 测试通过（`go test ./...` 和 `go test -race ./...`）
3. 代码提交推送远端（每阶段 1 次 commit + push）

最终目标：go-tiny-claw 从"能跑起来"变成"能被信任"。
