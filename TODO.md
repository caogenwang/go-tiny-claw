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
- [ ] 阶段 15：Web 多用户与高并发改造。步骤 5 功能开发完成，真实供应商验收待办：会话创建和任务提交/查询/取消已通过真实 PG 与本地模拟模型端到端验收。[步骤 6](docs/web-event-replay.md) 已接通并实测安全分页历史、会话任务列表和实时 SSE；[步骤 7 工作台](docs/web-workspace-ui.md)已接通授权语料、私有会话创建、本人会话列表与重新选择。授权取回、重启保留新鲜附件并清理过期附件、完整性故障后停监听并持有许可，均已通过真实 Web 子进程验收。使用回环模拟模型，不代表真实供应商的用量与硬边界已验收。详见[步骤 5 记录](docs/web-durable-runs.md)。

## Web 垂类业务下一步（2026-12-22）

基线：[v9 隔离验收](docs/web-business-adapter-development-plan.md)。酒店、报销仅操作合成 Mock 数据；25/25 通过不代表线上供应商或生产恢复已验收。按以下顺序推进，每项交付后记录复验结果。

1. [ ] **P0 业务记录中心**：按当前主体分页查询酒店和报销记录，支持状态筛选和详情；源任务退役后仍能找到保留中的工作流，撤权后不显示原数据。
2. [ ] **P0 异常处理和审计**：列出长期未知记录，按原意图显式核对并记录结果；无回执、错载荷、重复点击和重启均不补发，不提供强制成功入口。
3. [ ] **P0 备份与恢复演练**：在独立库恢复工作流、回执、授权和发送指纹，核对恢复点之后的交易；无法确认发送历史时禁止写入。验证旧版本兼容与恢复流程。
4. [ ] **P0 生命周期治理**：统计未知记录占用及永久指纹增长，明确告警、保留和人工处置规则；清理绝不能重新授予发送资格。
5. [ ] **P1 线上模型接入**：分别验证普通聊天与业务后端的服务端输入硬限、输出、用量和隐私边界；业务增加独立受信 HTTPS 配置、密钥及分阶段结构化输出验证，不能复用聊天凭据。
6. [ ] **P1 真实模型联合验收**：覆盖模型、Web、PostgreSQL、Chrome、用户确认和异常对账；只读模型不得获取写工具，外部调用单独授权。
7. [ ] **P1 第三业务接入**：从测试专用会议室适配器扩展到实际 Web 链路；验证路由、工具白名单、DTO、工作台及普通聊天回归，减少新增业务的硬编码点。
8. [ ] **P1 平台验收与发布**：补齐会话隔离、预算、终态、迁移和标准 OpenAPI 校验，按全新下载路径复验部署、升级与恢复。
9. [ ] **P2 生产化评审**：单独评审企业身份、供应商、费控审批、监控告警和数据保留，批准前不接真实交易。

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

## 阶段 15：Web 多用户与高并发改造

**状态**：步骤 1 静态验收、步骤 2/3 核心回归通过；用户确认步骤 4 已提交并要求继续步骤 5。任务/许可基础、预算/槽位、含 OpenAI 后端的 modelcall 21 项、executor/轮边界/Worker、再授权/共享读工具、TraceAllocator 与通用输出 hooks 9 项均已由用户独立完成相应 Go 回归，失败/阻断历史保留于下文。最新 Artifacts/WithArtifacts/Executor opt-in 平台产物适配六文件已由用户独立格式化并完成三包专项及全量 test/race/vet/diff/status；助手核验 bd2z2uesf.txt，新增 12 项全部 PASS（含绑定前故障子场景）。此前助手被阻断记录是历史，本批证据独立；真实 PG 显式关闭，部分其他包缓存，不算实际 Web 验收。实际生产 worker/HTTP/数据库/许可 lifecycle、权威产物清理/取回、真实 PostgreSQL/模型端点/Web 重启尚未完成，v1 503 闸保持（2026-12-07）。最新成功 status 来自本批用户输出（main...origin/main、无暂存条目），是本批代码后的工作树证据，但不是实时远端证明；此后文档同步的 diff/status 重查仍被安全评估服务不可用阻断。提交前仍须审查最新差异/暂存区并先建功能分支。步骤 5 未完成，未暂存提交推送，不进入步骤 6/7。

**当前范围**：只交付里程碑 A——单实例、多用户、只读工具、有界并发、持久任务和安全事件重放。任务级沙盒、多实例和更大规模容量在 A 验收后另出方案，不作为本阶段实施承诺。

**主文档**：[docs/web-concurrency-plan.md](docs/web-concurrency-plan.md)

**评审依据**：[docs/web-concurrency-plan-review.md](docs/web-concurrency-plan-review.md)（保留原评审记录，意见采纳不等于功能修复）

**确定的选择**：Go + PostgreSQL；CLI 保留 JSONL；管理员不可变语料复制到每会话私有工作区；额外拒绝读取平台会话/trace 目录。SSE 使用内容 seq 重放和 run version 状态快照，不引入 outbox、统一投递序号或 SQLite 分支。Web 不开放写/执行/MCP。

**规划产物**：
- [x] 具体方案与 README 入口落盘
- [x] 按评审补齐工作区来源、安全投影、run 区间/用量、重启与显式重开、Provider 接入位置
- [x] 当前范围收敛到七步里程碑 A，后续方向不作为功能承诺
- [x] 环境需求落盘：[docs/web-concurrency-environment.md](docs/web-concurrency-environment.md)，方案和 README 添加入口
- [x] 步骤 1 的 OpenAPI、状态映射与设计约束更新完成，标准校验及静态契约检查通过（不代表 Web 实现已接入）

### 环境准备（清单已落盘，实际状态待验收）
- [x] 本机 PostgreSQL 17.12 与独立持久卷、隔离开发/测试库及专用账号/schema 已准备；容器内认证、建表/写入/回滚与跨库 CONNECT 权限验证通过（仅安装验收，不代表 Go 集成）
- [ ] 应用运行环境可直连数据库，通知/会话许可连接不局限于 transaction pooling
- [ ] 语料、私有工作区和平台状态目录分别准备，非 root 身份权限正确
- [ ] 小型脱敏语料、版本、两组虚构身份与授权关系准备
- [ ] 模型端点和工具调用分开验证；容器数据库网络与单实例运行方式明确
- [ ] 非敏感连接/目录信息登记，凭证不写入仓库或聊天，实际连通性结果单独记录

### 步骤 1：契约与设计约束（静态验收通过，用户确认已提交推送）
- [x] 契约定义：语料来源、会话私有工作区、事件类型/字段白名单和错误 DTO
- [x] 契约定义：before/start/end seq、单次已记录用量、累计预算换算和 usage 完整性
- [x] 契约定义：重启中断、recovery_required 阻断、显式确认重开与幂等语义；更新设计约束
- [x] OpenAPI 3.1、虚构正反案例与 Go 静态检查测试已编写并通过本步检查（不代表真实 HTTP 验收）
- [x] 标准验证入口 `scripts/web-contract-check.sh` 与独立依赖 `requirements-web-contract.txt` 已验证；独立环境依赖安装、shell 语法与完整脚本执行成功
- [x] JSON/引用/Schema 案例检查与标准 OpenAPI 校验通过；越权、产物泄露、过滤游标、两个 run 用量与恢复失败案例的静态契约一致性检查通过
- [x] `go test ./docs -count=1`、全量 Go test/race/vet 与本步相关已跟踪差异的 `git diff --check` 通过；记录完整输出退出码 0（验收记录更新后仍需提交前差异检查）
- [x] 用户确认本步已提交推送并要求进入步骤 2；本会话 Git 查询仍受阻，提交 ID/分支/远端状态未独立核验（后续提交仍须审查工作树、选择本步差异并先建功能分支）

**本步产物**：[API 与状态契约](docs/web-api-contract.md)、[OpenAPI](docs/web-openapi.json)、[案例](docs/web-contract-cases.json)、`docs/web_contract_test.go`。静态检查不替代后续真实 HTTP/数据库/隔离测试；schema 子集检查不冒充标准 OpenAPI 元 Schema 校验。

### 步骤 2：资源回收与 HTTP 基础（回归通过，用户确认已提交）
- [x] 实现：关闭非空 Result.Session，合并 Close error；取消期间不放行下一任务，失败/取消不自动续跑 Inbox
- [x] 实现：有限运行预算与累计 token checked-add；请求方法、体积、严格 JSON、Unicode 正文和安全错误 DTO；历史读取错误不返回成功空列表
- [x] 实现：有界 Inbox/SSE、慢订阅者断开、单次写/flush 期限、心跳和 SIGINT/SIGTERM 收尾；默认回环监听
- [x] 测试编写并执行：成功/失败/取消/关闭失败、请求边界、实际 harness 时长/取消、真实本地 HTTP socket 与重复运行资源检查
- [x] 关闭非空 Run 结果、取消/退出资源释放测试执行通过
- [x] HTTP 方法/请求体/预算/读失败/安全 DTO 与旧本地聊天回归执行通过
- [x] SSE 单次写期限/退订、真实本地 socket 与资源回归测试执行通过（非容量测量，未记录具体 FD/goroutine 数值）
- [x] 格式化、`go test ./cmd/web -count=1`、全量 test/race/vet 及本次已跟踪差异格式检查通过；部分未改包使用 Go 测试缓存，验收记录更新后仍需提交前差异检查
- [x] 用户确认步骤 2 已提交并明确授权进入步骤 3；助手未独立核验提交 ID、分支或远端推送，不将先前工作树输出当作最新状态
- [ ] 第二步远端推送状态独立核验；不影响用户已明确授权的第三步文件开发

**本步说明**：[资源回收与 HTTP 基础](docs/web-http-foundation.md)。暂时保留旧共享历史/思考/广播仅用于本地回归，不代表身份隔离或安全事件重放已完成；未修改内核。

### 步骤 3：身份、私有工作区与平台目录隔离（核心回归通过，用户确认已提交推送）
- [x] 实现落盘：可信 Cookie/CSRF/Origin 与有界身份会话；生产缺适配器拒绝，虚构身份仅限显式回环模式
- [x] 实现落盘：管理员固定版本/内容摘要/授权清单；分离根目录、私有实体复制、条目/文件/逻辑字节和工作区额度
- [x] 实现落盘：持久工作区创建 journal/所有权证据/补偿接口，不引入第二套会话数据库；真实 PostgreSQL 跨介质验收留在步骤 4
- [x] 实现落盘：Web 只注册受限 read_file，规范化平台路径拒绝、os.Root/链接检查；CLI 与内核未改
- [x] 实现落盘：全局 chat 不再装配，旧路由关闭；v1 先身份/归属/严格输入再依赖闸，尚未开放成功 DTO/201/202/安全 SSE
- [x] 测试编写并执行：身份与跨主体、同用户不同工作区、目录/链接、来源/额度、恢复分支、HTTP 权限与真实回环 socket
- [x] 格式化、编译、专项/全量 test/race/vet 和当时已跟踪差异检查通过；本验收记录更新后仍须提交前再次检查
- [x] 全路径身份/归属边界、私有复制/来源/逻辑额度测试通过；ownership 与数据库恢复使用 fixture/回调，非真实 PostgreSQL 验收
- [x] 平台目录/别名/链接与跨用户及同用户不同会话隔离测试执行通过
- [ ] 生产部署认证适配与真实 PostgreSQL 归属/创建/恢复联调另行记录，不以本地模式或 mock 证明
- [x] 用户确认步骤 3 已提交推送并要求进入步骤 4；不以旧文档或旧工作树输出阻塞开发。提交 ID/最新分支/实时远端未独立核验，第四步交付前仍需查最新差异

**本步说明**：[身份、私有工作区与平台目录隔离](docs/web-identity-workspaces.md)。当前 v1 成功处理受依赖闸阻断；不是可用的多用户聊天或生产 SSO，也不是物理磁盘硬配额/OS 强沙盒。

### 步骤 4：通用存储与增量投影（用户确认已提交，后续全量 Go 回归通过；真实数据库待验收）

**4A 通用内核，独立交付**：[实现与验收边界](docs/web-session-storage.md)
- [x] 实现落盘：通用 Store、StartWithStore/OpenWithStore、JSONL 默认兼容；序号检查/错误后拒写/幂等关闭
- [x] 实现落盘：增量读取覆盖 Messages、LastTurn、LastSystemPrompt、Usage、压缩和 trace；有界事件前缀缓存/失效重建/checked usage
- [x] 实现落盘：OpenSession/TraceDir 通用资源装配，非文件派生不依赖 Path；错误与资源所有权处理
- [x] 测试已编写：存储契约、读取计数、缓存上限、失败前缀、压缩/续跑、无 Path 装配、并发与用量；首次四包内核专项通过
- [x] 设计依据与 kernel_files.txt/BASELINE 已同步，不放宽 I2 或闭集
- [x] 首次全量失败定位与修复落盘：保留 ErrClosed/os.ErrClosed 双分类，Web 关闭失败用例改用真实 Store 错误注入；修复版已随后续全量回归通过
- [x] 用户后续全量 test/race/vet 和当时 diff 检查通过；首次 Web 失败及链中断记录保留，最新差异仍需提交前审查
- [x] 用户确认通用内核 4A 已提交并要求继续 4B；不再以旧未提交记录阻塞开发
- [ ] 4A 提交 ID/实时远端独立核验；提交确认与 Go 回归证据分别记录

**4B PostgreSQL 平台，存储基础 Go 回归通过，真实数据库待验收**：[实现与验收边界](docs/web-postgres-storage.md)
- [x] 存储基础落盘：连续 seq 事务追加、run 区间/version 原子更新、绑定执行归属复核、只读句柄及失败后拒写；编译/非数据库 Go 回归通过
- [x] 持久创建基础接口落盘：身份/来源/幂等占位、session/start 与响应同事务、journal 权威对账；不是 HTTP 创建/恢复全流程验收
- [x] 按 run 区间扫描已记录用量；unknown/partial、负数/溢出/公开安全整数检查；不累计 session/end 快照
- [x] 数据库测试编写：同 expectedSeq 并发、事务中途回滚、连接池关闭重开、文件派生一致、两段用量、锁等待/旧归属/恢复阻断/缺号及对账失败；编译通过，显式真实 PG 执行证据未取得
- [x] 用户已完成驱动模块解析/go.sum、平台格式化、全量 test/race/vet 与当时 diff/status；不代表数据库集成通过，最新具体差异仍待提交前审查
- [ ] HTTP 创建处理、私有配置/连接池生命周期、启动恢复与失败占位释放接入；当前 v1 503 闸保持，不伪造 201/202
- [ ] 真实 PostgreSQL 验收（显式 claw_test 专用账号及本次新建 schema）；未设置测试凭证的 skip 不算通过
- [x] 用户最新确认步骤 4 已提交并要求继续步骤 5；助手未独立核验提交 ID/最新分支/远端，不将此确认等同于 PostgreSQL 联调通过

### 步骤 5：持久任务、预算与单实例重启（实际 Web/PG 接线与产物验收通过；真实模型边界另验）

**本步说明**：[完成了什么、有什么用、验到了哪里](docs/web-durable-runs-explained.md)；[分批验收记录与复现](docs/web-durable-runs.md)。不修改已提交的 001.sql、内核事件/Store 或 CLI 默认行为，不装配 Inbox，不进入步骤 6/7。通用输出资源装配演进按设计约束 §9.3 先行说明，只改既有 harness/tools 文件，具体差异另行审查，不冒称纯平台零内核修改。

- [x] 基础落盘：002 增量迁移/v1 原摘要与 v2 完整前缀校验，DDL/版本同事务
- [x] 基础落盘：任务/首次 queued 快照/幂等同事务，24h 过期、所有非终态接收额度、owner 隔离；不等于 HTTP 202 已开放
- [x] 基础落盘：有限执行额度、同会话 FIFO/活跃排斥、持久租户服务顺序、公平领取
- [x] 基础落盘：Linux/macOS 本机固定文件许可、持久机器/许可身份、新实例代次、已知旧归属中断与恢复阻断；未知归属拒绝接管
- [x] 基础落盘：queued 取消与 cancel_requested 分离、固定快照 GET、状态/version/本次 usage 同事务读取、停止/关闭/本次 ending 的条件终态
- [x] 测试已编写：状态/DTO/预算溢出、文件锁/re-exec 子进程、PG 幂等/过期/额度/回滚/公平/FIFO/取消/恢复/终态/迁移失败回滚；修复后的专项/全量 Go 回归通过，显式 PG 证据未取得
- [x] 预算/槽位基础：主/摘要共享保守账本、有限调用次数、未知/失败保留预留、完整成功结算；全局/租户额度原子取得，有界等待/取消/关闭与 lease 所有权；新增四文件已通过用户 Go 回归
- [x] 用户完成预算/槽位 gofmt、run/scheduler 专项及全量 test/race/vet/diff/status；部分其他包使用缓存，不代替真实 Provider/数据库验收
- [x] 平台 modelcall 原版控制层及测试：可信 Backend/Reply、主/摘要共享预算/槽位/停止上下文、有限期限、保守结算、Close 取消并等待实际返回；关闭不明确不放槽、阻断全局新接入，不暴露流式接口；用户 11 项专项及全量 Go 回归通过
- [x] OpenAI 协议后端与测试落盘：明确 max_completion_tokens/n=1/stream=false/store=false，可信端点+模型硬输入 ceiling，HTTP1 新连接、不重试/重定向/代理、不关闭证书验证，有限请求/响应/时间；等待 request/response Close 确认，严格 usage/结束证据
- [x] 控制层增量及测试落盘：输出触顶（含工具参数截断）、后端更早 deadline、协议/响应/调用/用量硬闸停止主/摘要 Group，不被摘要降级绕过；用户回归通过
- [x] 用户完成含 OpenAI 后端/控制层增量的 modelcall gofmt、21 项专项、全量 test/race/vet/diff/status；不代表真实供应商/PG/应用验收
- [x] 单任务 executor 初版/测试落盘：绑定 Store、B+Q、共享 Group 与真实 harness、持久取消探针、实际 Close/join、基础设施不明确停服务；当前授权/强隔离读工具/trace 的生产 hook 未装配
- [x] 平台预算终态映射、精确归属 ExecutionStatus 及单测/显式 PG 测试落盘；不改内核事件
- [x] 用户完成 executor 初版/终态/探针 gofmt、executor 14 项及 run/storage 非数据库专项、全量 test/race/vet/diff/status；所有 PG 用例因未配置测试凭证而跳过
- [x] 轮边界解释契约与平台增量/测试落盘：只允许本次 continue + max_turns/budget 连续相邻 pair + 可信失败/typed 轮数证据 + 停止/关闭确认，不补写内核事件
- [x] 用户完成轮边界增量格式化、专项与全量 Go 回归；真实 harness max_turns/token_budget 与四种解释拒绝矩阵通过；只有 session/end 的预算停止仍保守中断
- [ ] **延后验收：真实模型供应商的输入/输出上限与用量。** 在获得真实端点和调用预算授权后，核验固定模型的硬输入边界、`max_completion_tokens` 输出上限（含推理 token），并对照供应商返回的 usage 与 run 记录。记录模型版本、配置和结果，不记录凭证。本地模拟结果不替代此项，也不阻塞本次代码提交。
- [x] 有界 Worker/coordinator 初版及 11 项顶层测试落盘：领取前容量、独占 Executor、合并唤醒/轮询、Claim 有限期限与停止通知、实际 join、终态 ACK/本地 active 释放闸、不明确不重试
- [x] 用户完成 Worker 与轮边界七文件 gofmt、executor 26 项/run/storage 非数据库专项及全量 test/race/vet/diff/status；覆盖全部 11 项 Worker 与 transition 闸；PG 明确跳过，不算真实应用验收
- [x] 生产再授权适配及共享隔离读工具落盘：DB owner/source/start、ready journal/marker/私有 files、当前 grant/固定 model 核验；trace 只选择已准备的私有空目录，权威故障停服务不 Finalize
- [x] 用户另行完成再授权/共享读工具 12 文件 gofmt、四包专项及全量 test/race/vet/diff/status，完整链通过；新增 14 PASS、1 PG SKIP。助手先前被阻断命令仍是未执行的历史，不算真实 PG/应用验收
- [x] TraceAllocator 组件及 12 项测试落盘：持久全局/租户目录与字节预留、受限独占写入、封存/保留期/权威终态后的自建资源清理、重开拒绝未知证据、Close join；不是旧 harness/Registry 直接写入的硬配额
- [x] 用户完成 TraceAllocator/Manager 绑定三文件 gofmt、三包专项及全量 test/race/vet/diff/status；助手核验完整输出 bm02qw6vf.txt，新增 12 项测试全部 PASS，独立覆盖 context/os.Root 补强；PG 显式跳过，不算实际 Web/进程恢复验收
- [x] 通用输出装配依据 §9.3 与 TraceOutput/SpillOutput/OutputSink 入口及 9 项测试落盘：注入后无旧写入 fallback，明确记录错误/引用；默认 CLI 不变，不新增内核文件或事件
- [x] 用户另行完成通用输出五文件格式化、tools/harness/archtest/executor 专项及全量 test/race/vet/diff/status；助手核验 brwv1gd7f.txt，新增 9 项全部 PASS，独立覆盖静态补强；助手先前被阻断命令仍是未执行的历史，真实 PG 未开启
- [x] 平台产物适配源码及 12 项顶层测试落盘：WithArtifacts 在当前再授权后 Prepare 新能力，Executor 接管错误/迟到回复、一次绑定并传递输出 hooks；故障停止全部本地接入/主摘要调用，本次事件区间派生 trace，实际模型/Store 关闭及写入 join 后才 Seal，再 Finalize；含 foreign/reused/绑定前故障拒绝，未代表验证通过
- [x] 用户完成本批六文件 gofmt、executor/session/archtest 专项和全量 test/race/vet/diff/status；助手核验 bd2z2uesf.txt，新增 12 项全部 PASS（含绑定前故障子场景），独立覆盖本批；真实 PG 显式关闭，部分其他包缓存，不算实际 Web/生产 lifecycle 验收
- [x] 实际服务生命周期源码落盘：固定 runtime/permit/pool/版本检查/已知代次恢复、有限完整 DB 来源清单与保守工作区核验、allocator/WithArtifacts/Worker、最后监听 HTTP；主/摘要固定有界 Backend，压缩仍关闭。源码落盘不等于编译/验收
- [x] 关闭协议及 16 项顶层测试源码落盘：停接入/socket 后实际 join handler/Worker/CallSlots/TraceAllocator/Manager，全部确认才 pool→permit；不明确驻留、不自动放锁；Manager 构造也限制全部 state 条目、不删除未知证据
- [x] 用户独立完成本批 14 文件 gofmt/编译/五包专项/全量 test/race/vet/diff/status；助手核验 b9rflv23m.txt，新增 15 非 PG PASS、PG 四子场景 SKIP，不算 SQL 验收。助手此前命令及文档 Agent 被安全评估服务不可用阻断是历史，不沿用旧 Artifacts 12 PASS
- [x] 后续 OpenPool 凭证父目录别名隔离补强及 1 项非 PG 测试源码落盘：规范化父目录后按 inode 祖先拒绝 corpus/workspace/trace 深层别名，打开已核验路径；不读真实凭证，不连接数据库
- [x] 用户独立完成后续 connect.go/connection_path_test.go 两文件 gofmt/凭证专项/全量 test/race/vet/diff/status，完整链通过、新加 1 项 PASS；专项 storage 0.661s，全量/race storage 0.763s/2.199s，部分其他包缓存。不沿用首批 b9rflv23m.txt，累计 17 项生命周期测试中 16 非 PG 已通过，PG 显式关闭；助手先前阻断是历史，不算 SQL 或完整应用验收
- [x] 实际 cmd/web 启动/HTTP 交互/取消/故障驻留/第二实例排斥/重启验收；使用独立测试 schema 和本地模拟模型，未运行真实任务库或模型
- [x] 2026-12-08 实际 cmd/web 二进制 + 真实 PG（claw_test 独立 schema claw_e2e）+ 本地模拟模型端到端：创建/幂等重放/提交/成功完成、同键异文 409、跨用户 404、排队与运行中取消、其余路由 503、第二实例拒绝启动、SIGTERM 干净退出后重启数据保留、SIGKILL 后 executor_lost 中断/会话阻断/排队可取消/显式重开全部符合契约。故障驻留（收尾不明确时保持进程）未在实际进程中触发验证
- [x] 权威终态清理及授权引用取回；`TestPostgresWebOutputProcess` 实际进程验证当前 grant 下的取回、跨用户拒绝、重启选择性清理和异常后保留现场/持锁驻留
- [ ] 步骤 4 HTTP 创建协调/失败且未接受占位安全恢复与明确释放；真实 PG/实际应用验收前不勾选
- [x] 2026-12-08 createSession 201 源码接线：ReleaseCreation 等待在途提交后删除未提交行或采用已提交响应，ReleaseUncommitted 只删本进程准备且证据完全一致的工作区；不可收尾时保留并停服务。新增 7 项非 PG 测试及 1 项显式 PG 测试（SKIP）；助手本机全量 test/race/vet/diff 通过（PG 显式关闭）。启动时遗留 pending 仍拒绝启动，不自动接管
- [x] HTTP 持久接收成功 202/查询/取消接入；真实 PG 和实际 Web 进程已验收（见中央记录）
- [x] 2026-12-08 submitRun 202/getRun/cancelRun 200 源码接线及 5 项非 PG 测试：每次提交（含同键重放）先读 DB 来源并核对当前 grant/固定快照，重放原字节不重编码，接收/取消成功后合并唤醒 Worker，许可丢失停服务；新增 runtime.queue_limits。助手本机执行全量 test/race/vet/diff 通过（PG 显式关闭）；会话创建/列表/历史/SSE 仍为 503
- [x] 用户执行 mod tidy 与平台 gofmt，取得全部包编译输出；不再把依赖解析标为未执行
- [x] 用户完成许可夹具格式化、scheduler 专项、全量 test/race/vet/diff/status；旧基础修复已验证，不覆盖随后新增的预算/槽位代码
- [x] 2026-12-08 显式 claw_test/claw_test_app 真实 PostgreSQL 17.12：storage 22 项 TestPostgres 顶层测试（含 9 个子场景）全部 PASS、0 SKIP，随机测试 schema 残留 0；带真实 PG 的全量 test 与平台/Web race 通过。仅为 SQL/存储层验收
- [ ] 实际执行器取消/恢复/未知消费验证；SQL fixture 或测试子进程不替代实际 Web 生命周期验收
- [ ] 本步独立验收后检查最新差异/暂存区与分支，再按授权单独提交推送；不混入其他阶段改动

### 步骤 6：安全 SSE 与任务状态同步
- [x] [6A 安全分页历史](docs/web-event-replay.md)：实际 `listEvents`、可供 SSE 复用的白名单投影、过滤游标和待确认结束屏障；已通过真实 PostgreSQL 和 Web 子进程专项
- [x] [6B 共享内容追赶器（内部组件）](docs/web-event-replay.md#6b-共享内容追赶器)：分身份／会话共享已投影页，按各自游标补发，通知仅唤醒、定时补读；通过并发专项和真实 PostgreSQL 测试，未开放流接口
- [x] [HTTP SSE](docs/web-event-replay.md#会话-http-流)：复用历史白名单；首帧 run_sync，内容及过滤后的 checkpoint 按源 seq 补发，状态不写 id
- [x] [断线后刷新任务列表](docs/web-event-replay.md#断线后刷新任务列表)：签名分页 `listRuns` 已实测跨进程重启续页、取消可见且内容游标不动
- [x] [独立任务状态订阅（内部组件）](docs/web-event-replay.md#独立任务状态订阅内部组件)：`run_sync` 提示刷新，`run_state` 按 run ID/version 去重，均不推进内容游标；已验真实 PG 的版本变化和重新订阅，尚非浏览器 SSE
- [x] [数据库事务通知与断线补读](docs/web-event-replay.md#postgresql-事务通知与断线补读)：NOTIFY 仅唤醒，共享有界追赶器与定时补偿，无 outbox/统一投递序号；真实 PG 已验回滚不通知、监听断线期间补读及重连后恢复通知
- [x] 断线、通知遗漏、补发竞态、慢客户端与跨用户权限：通知遗漏/竞态见共享追赶器及 PG 专项，网络重连/服务端写超时/撤权见 HTTP 专项；实际 Web + PG 验证排队取消不改变内容，重连逐项对齐分页历史。非浏览器验收

### 步骤 7：前端迁移与 A 验收
- [x] [首批工作台](docs/web-workspace-ui.md)：本地登录、选择授权快照／空工作区、创建私有会话；真实 Chrome + Web + 测试 PG 验证响应丢失后显式重试不重复创建、刷新只读、换用户不沿用结果
- [x] 本人会话列表与重新选择：按当前授权分页，展示固定语料和恢复阻断状态；刷新、选择和翻页只读
- [ ] 在已选会话中展示任务列表、分页投影、任务终态和用量完整性
- [x] 首页说明插话改排队、thinking/工具原始内容不再展示与中断不自动重跑；实际中断重开操作仍待接入
- [ ] 刷新不重提交、旧共享路由无旁路；浏览器完成取消、中断提示与显式重开
- [ ] 并发安全 mock 验证连接/调度与故障；记录环境、延迟、RSS/FD、拒绝率和读取成本
- [ ] 真实模型证据单独记录，mock 不代表上游吞吐或完整账单

**里程碑 A**：
- [ ] 七步逐项验收与 I1–I8 回归通过；单实例限制、隔离、用量边界和恢复失败均可解释

**后续待规划，不属于阶段 15 功能验收**：
- [ ] A 验收后，根据测量和威胁模型另行评审任务沙盒、多实例与规模化容量方案

**交付要求**：已获用户授权开始按七步顺序开发，每个独立验收步骤完成后单独提交并推送；遵循权限模式，不绕过阻断。阶段 14 Docker、本地 MySQL 与其他已有改动独立处理；共享 README/TODO 的本步差异需单独选择，不能全文件暂存带入旧改动。数据库、浏览器、真实模型与 Go 回归证据分开记录。

**当前验证记录**：2026-12-06，步骤 1 的静态验证任务 `bui64lky8` 退出码 0，用户确认已提交推送。步骤 2 用户在本会话实际执行格式化、`go test ./cmd/web -count=1`、`go test ./...`、`go test -race ./...`、`go vet ./...`、`git diff --check` 和状态查询，命令链运行到最后且无错误：Web 专项 1.360s、全量 Web 1.003s、Web race 2.423s 均通过，部分未改包使用测试缓存；真实本地 socket 与资源回归包含在专项测试中，不是实际 Web 二进制/浏览器/模型或容量验收。当时工作树为 main...origin/main、八项步骤 2 待提交文件，不能作为后续提交后的最新状态。用户随后确认步骤 2 已提交并授权第三步。第三步用户随后在本会话执行格式化、专项/全量 test/race/vet、`git diff --check` 和状态查询，命令链全部通过：专项 Web/auth/workspace 为 1.313s/1.047s/1.802s，全量对应 1.317s/0.735s/1.009s，race 对应 2.537s/2.330s/2.465s。真实回环 socket、身份/归属依赖闸与退出测试包含在通过的测试中；不等于实际 Web 进程/浏览器/数据库/模型验收。最新用户工作树输出为 main...origin/main，只显示本步六项已跟踪修改和新增平台代码/测试/文档，未显示 Docker/数据库安装改动。助手 Git 查询仍被权限评估服务不可用阻断；未创建第三步分支、提交或推送，没有后台代理或绕过执行。该段主分支输出仅为第三步提交前的历史证据。用户随后明确确认步骤 3 已提交推送并授权进入第四步；不再将第三步交付视为阻塞。4A 实现/测试已落盘并同步通用内核基线。用户实际执行首次 gofmt 和内核专项，session/harness/engine/archtest 分别通过（0.946s/0.823s/2.061s/1.563s）；全量 test 失败于 Web 关闭兼容测试，后续 race/vet/diff/Git 查询因 && 链中断而未执行。2026-12-07 关闭兼容修复已落盘，但助手重验仍被权限评估服务阻断，助手未取得修复版格式化/重验输出；用户随后确认 4A 已提交并要求继续 4B。2026-12-07，4B 存储/迁移/创建持久接口/区间用量和显式 PostgreSQL 测试已开始落盘；依赖版本查询、Git 状态及格式化/mod tidy/回归命令均被权限评估服务阻断，没有执行；原有 go.sum 存在，新增依赖校验项未解析补齐，当时助手未提交 4B。HTTP 创建/生命周期与启动恢复尚未接入，不关闭现有 503 闸。最新差异、暂存区、提交 ID 与实时远端状态仍待第四步交付前审查。PostgreSQL 安装验收独立保留；真实身份部署、数据库通知、重启持久化与 Go 集成仍待验收。用户最新确认步骤 4 已提交并要求继续；步骤 5 持久任务/002 迁移/许可/旧代次恢复/取消/公平领取/条件终态基础与测试已落盘，另补幂等键过期、全局额度、迁移失败回滚、同代次重复登记核对未知执行者及 DTO 开始/用量证据测试。新一轮 Git status/diff 查询仍因权限评估服务不可用未执行；没有格式化、模块解析、编译、测试或实际数据库/应用结果，没有后台 agent、暂存、提交或推送。完整执行器、Provider 预算与 HTTP/生命周期尚未装配，保持依赖闸和步骤 5 开发中状态。随后用户实际执行 mod tidy（pgx/v5 v5.7.6 及依赖下载）和平台 gofmt；首次全量 test 编译成功，Web 3.703s、session 1.961s、harness 3.814s、engine 3.194s、archtest 0.930s、run 4.270s、storage 1.321s 显示 ok，scheduler 4.666s 失败于首次许可获取的两个用例。race/vet/diff/status 因 && 中断没有执行，storage 包 ok 不等于真实 PG 验收。已核对本机 Go testing.makeTempDir 返回目录用 0777 创建，不能保证私有权限；仅测试夹具新建 0700 state 子目录，保留生产 Acquire/不安全目录拒绝。助手当时格式化两份修复测试及 scheduler 重验仍因自动安全评估服务不可用而未执行，未标通过，也未提交推送。

**后续验证与当前停点（2026-12-07）**：用户随后执行夹具格式化、scheduler 专项、全量 test/race/vet/diff/status，完整链成功；scheduler 专项 0.631s、全量 scheduler/storage 0.232s/0.657s，race scheduler/storage/run/Web 5.168s/3.218s/5.023s/3.135s 均通过。许可夹具修复已验证，历史失败不再代表当前基础状态。最近用户 status 为 main...origin/main，未显示暂存条目，具体差异/实时远端未独立审查。随后新增 call_budget.go/test 与 call_slots.go/test，预算/槽位尚未接 Provider 或 worker；新四文件的格式化/test/race/vet 及最新 Git 检查尝试因自动安全评估服务不可用未执行，不能沿用上一轮通过结果。步骤 5 整体未完成，显式 PostgreSQL与真实执行器仍待验收，未暂存、提交或推送。

**最新验证与开发（2026-12-07）**：用户已实际格式化预算/槽位四文件并完成专项、全量 test/race/vet/diff/status；专项 run/scheduler 0.554s/1.056s，全量 run/scheduler/storage 0.191s/0.952s/0.642s，race 2.383s/3.009s/1.470s 均通过（部分其他包缓存），最新 status 仍为 main...origin/main、未显示暂存条目。随后新增 internal/platform/modelcall/provider.go/test，将可信 Backend 证据、预算、槽位、期限及实际返回前不释放资源的 Close 串联为平台 LLMProvider 适配，包含共享主/摘要与实际 harness 合成后端测试。助手最初的新 package 验证尝试因自动安全评估服务不可用未执行；用户随后完成原版 modelcall 11 项专项（0.984s）、全量 test（0.510s）/race（1.743s）/vet/diff/status，均通过。继而新增 OpenAI 协议后端、严格序列化/解码、本地 HTTP/TLS/关闭夹具及控制层硬错误增量；本次助手 gofmt/专项/全量 test/race/vet/diff/status 仍因自动安全评估服务不可用未开始执行，后续静态补充也尚未验证。新增代码不沿用原版通过结论，具体范围与复现入口见 [步骤 5 中央记录](docs/web-durable-runs.md)。真实端点验收、worker、PG 与 HTTP/数据库生命周期仍待完成；未暂存、提交或推送。

**最新证据与停点补充**：用户随后完成含 OpenAI 后端/控制层增量的 modelcall 全部 21 项测试及全量 test/race/vet/diff/status，完整链成功、stderr 空；专项 1.066s，全量 modelcall/archtest 1.186s/0.618s，race 2.391s/1.623s，部分其他包缓存。之前的“后端待验证”是历史时点，不是当前状态。其后新增 executor/Store tracker/PG 适配、ExecutionStatus 及预算终态映射，助手验证尝试未执行；用户随后实际完成 gofmt、executor 初版 14 项、run/storage 非数据库专项及全量 test/race/vet/diff/status，完整链通过、stderr 空。所有 PG 用例因 CLAW_POSTGRES_TEST_DSN_FILE 未设置而跳过。之后仅在平台落盘 continue + max_turns/budget 的有限解释及真实 harness/拒绝矩阵测试；格式化/回归再次因自动安全评估服务不可用未执行，增量不沿用初版通过结果。只有 session/end 的预算停止仍保守中断，不伪造事件。详细范围及复现入口统一见 [步骤 5 中央记录](docs/web-durable-runs.md)。当前未接完整 worker/可信授权生产 hook，503 闸保持，未暂存提交推送。

**当前最新停点（2026-12-07）**：用户已格式化轮边界/Worker 七文件并完成三包专项、全量 test/race/vet/diff/status，覆盖 executor 26 项（含 Worker 11 项及 transition 闸）与 Completion 拒绝矩阵，全部通过；专项 executor/run/storage 为 1.834s/1.071s/0.671s，race 为 2.266s/2.929s/3.399s，部分其他包缓存。PG 明确未配置而跳过。此后落盘 DB 来源再授权、Manager ready/当前 grant 检查、Catalog 并发管理员授权更新、共享隔离读工具、私有空 trace 目录选择及 15 项测试；助手这批命令被服务不可用阻断后，用户另行完成 12 文件 gofmt、四包专项及全量 test/race/vet/diff/status，完整链通过（新增 14 PASS、1 PG SKIP）。随后新增 TraceAllocator/Manager 单个绑定及 12 项测试，提供持久资源预留、有界独占写入和权威终态后的保留清理；助手本批验证尝试被安全评估服务不可用阻断，未执行；用户随后另行完成三文件格式化、三包专项及全量 test/race/vet/diff/status，助手核验完整输出，新增 12 项测试全部 PASS。此后按设计约束 §9.3 落盘通用 TraceOutput/SpillOutput 入口及 9 项测试，助手格式化/专项/全量验证尝试仍被服务不可用阻断，未执行；用户随后另行完成五文件格式化、四包专项及全量 test/race/vet/diff/status，助手核验 brwv1gd7f.txt，新增 9 项全部 PASS，覆盖静态补强，真实 PG 未开启；此前被阻断属于助手历史尝试。这批确有既有 harness/tools 内核差异，但不改事件/Store/CLI 默认或文件集合。此后 Artifacts/WithArtifacts/Executor opt-in 接入及 12 项顶层测试已落盘，真实传递输出 hooks，写入 fault 停服务，本次事件区间派生 trace，实际模型/Store 关闭及产物 join 后 Seal，再 Finalize；包含绑定前故障拒绝。用户随后独立完成六文件格式化、三包专项及全量 test/race/vet/diff/status；助手核验 bd2z2uesf.txt，新增 12 项全部 PASS，包含绑定前故障子场景。此前助手被阻断是历史，本批结果独立，不沿用上一批 9 PASS；真实 PG 显式关闭，部分其他包缓存。旧 TraceDir 兼容路径仍无分配器字节保证，实际 cmd/web/HTTP/DB/permit/Worker lifecycle、权威清理和授权取回未装配，503 保持，真实 PG/Web 重启未验收，步骤 5 未完成，未暂存提交推送。详见中央记录。

**实际生命周期最新停点（2026-12-07）**：本批实际 runtime/permit/pool/保守完整启动核验/allocator-aware Worker/HTTP 停接入与真实 join 源码已落盘；用户随后独立完成 14 文件 gofmt、五包专项、全量 test/race/vet/diff/status，助手核验完整输出 b9rflv23m.txt，全部检查通过。新增 16 项测试（Web 9、workspace 5、storage 2）中 15 项非 PG PASS，新增 PG 四个子场景 SKIP，不是 16 PASS，不算 SQL 验收；部分其他包缓存。主/摘要共享固定有界 Backend、压缩默认关闭；Manager 构造也限制全部 state 条目并保留未知证据。助手此前命令及文档 Agent 被安全评估服务不可用阻断仍保留为历史，没有后台代理/验证任务；本次结果独立，不沿用旧 Artifacts 12 PASS。用户输出当时 main...origin/main、无暂存条目，助手随后最新 Git 查询仍未启动，不是实时远端证明。此后凭证父目录别名补强两文件及 1 项新测试也已由用户独立完成 gofmt、凭证专项及全量 test/race/vet/diff/status，完整链通过；专项 storage 0.661s，全量 Web/storage/archtest 1.245s/0.763s/1.207s，race 2.521s/2.199s/2.760s，部分其他包缓存。累计 17 项生命周期测试中 16 非 PG 已通过，PG 显式关闭，不沿用首批记录；最新用户输出仍 main...origin/main、无暂存条目，不是实时远端证明。九份文档随后同步结果，未重跑文档同步后的检查。HTTP 成功、占位安全释放/恢复、Prune/授权取回、生产认证和真实 PG/应用重启仍未完成，503 保持，步骤 5 未完成，未暂存提交推送。复现命令及耗时见[中央记录](docs/web-durable-runs.md)，实际应用与模型未运行。

---

## 验收总览

每个阶段完成后，更新本文件的进度追踪，并确保：
1. 文档齐全（每阶段至少 1 份主文档）
2. 测试通过（`go test ./...` 和 `go test -race ./...`）
3. 代码提交推送远端（每阶段 1 次 commit + push）

最终目标：go-tiny-claw 从"能跑起来"变成"能被信任"。
