# Mock 双业务 MVP 开发计划

**状态：第 0 项已验证，待用户验收；第 1 项尚未开始。** 以 [接入设计第 13 节](vertical-agent-workflow-design.md#13-mock-双业务-mvp实施方案与迁移验收) 为准。先做酒店推荐，再接报销预审。两条业务使用同一个 `harness.Run`；Mock 只替代业务数据源和离线模型响应，工具执行、回执回填和业务校验都走真实代码。

**首版边界：**只做仓内 CLI 和只读数据。不做持久业务状态机、确认、下单、送审、支付、Web 挂载或运行库迁移，不连接真实业务系统。以后需要确认和模拟提交时，按领域分别增加状态机，不在首版预建通用 Workflow、DSL 或 DAG 平台。

## 0. 固定基线与架构门槛

- [x] 以 `8f743dfe706a0145ccc65b0661d939d4323dc51e` 为本轮内核对照提交。不要使用可能滞后的本地 `main`，也不要用实现完成后的提交替换基线。
- [x] 扩展 `internal/archtest/migration_test.go`：内核不得导入 `internal/travel` 本包或任一子包，按路径边界匹配，保留原有飞书限制；补充酒店、报销相关词汇，英文按词或标识符边界检查，避免误报。新增拒绝路径及近似名称的回归用例。文件清单检查继续保留，但不把它当作内容零改动的证明。
- [x] 跑 `./internal/archtest` 及下文基线检查。业务分支不修改内核源文件、内核文件清单或现有 Web 白名单。

**验收记录：**`GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local go test ./internal/archtest -count=1 -v` 通过（6 项顶层测试，新增 16 个边界子用例）。固定基线检查通过：内核、文件清单及 Web 执行器无跟踪文件差异，无非忽略的新增未跟踪文件。未运行全量测试或模型；酒店实现尚未开始。

## 1. 酒店：先跑通回执驱动的离线闭环

- [ ] 在 `internal/travel/hotel` 定义 `SearchQuery`、`Offer`、`OfferSource` 和查询约束。使用固定日期、时区、时钟和 Mock 报价；金额使用最小货币单位，明确每晚预算与含税总价的口径。入住/离店日期、人数等未给足时先补问，不擅自填默认值；工具参数不合法时不调用数据源。
- [ ] 注册 `search_hotel_offers`。回执含本次搜索引用、报价 ID、报价条件和有效期；区分成功空结果、部分结果与查询失败。推荐绑定同一个搜索引用及其中的报价 ID，验证约束与有效期；展示取自回执的事实，不使用模型复述的价格。部分结果不能被解释成「没有合适酒店」。
- [ ] 在 `cmd/travel-demo` 装配 `-flow hotel`、场景和 Provider。使用专用临时 `WorkDir`、独立 Session 和 RunID，明确轮数、时长、输出预算；先消费结果、再关闭 Session、最后清理临时目录。测试用 `t.TempDir()`。每个工具同时声明 `Spec().SideEffect == false` 和 `Meta().SideEffect == schema.SideEffectRead`，Policy 只放行白名单中已知的无副作用工具；关闭子 Agent、Skill 加载和通用 CLI 工具。
- [ ] 先装配 `VerificationPlan{Kind: "json", RequiredKeys: ..., MaxRepairs: 1}`，最终结构用 `kind` 区分推荐、补问和无候选，业务解码再验证各分支所需字段。只在 `harness.Run` 无错返回、当前 Run 已提交 `completed/passed` 后，从 `session.DeriveTaskState` 取得同一 Run 的 `Verification.ActionSeq`，查找对应无工具调用的行动消息。拒绝缺失、错 Run、未结束、格式修复耗尽或业务语义不成立的候选；不从 Reporter 或历史消息猜最终结果。验证修复轮禁止工具调用，不承担业务重试。
- [ ] 从该 Run 的已提交事件派生证据，按请求与结果配对，仅接收候选前成功返回的完整领域回执。保持工具输出小于内联限制；对超限、截断、超时或失败的回执不认作证据。优先在 Run 结束后扫描事件，不在并发工具中共享可变索引；若确需在工具侧缓存，必须按 Run 隔离并同步，且以 Session 成功结果为准。
- [ ] 在垂类集成测试中实现函数式 Provider：第一轮发工具调用，下一轮按调用 ID 读取实际工具消息，再生成候选。**只换一组报价，推荐 ID 和展示价格必须都随回执变化。** 覆盖缺参数不查询、成功为空、来源不可用、虚构/过期/跨查询报价、返回了结果却在 Registry 被判超时、中间文字不能成为最终结果、一次结构修复成功及修复耗尽。显式检查无越权工具执行。若 CLI 需要免模型演示，确定性 Provider 放在 demo 装配侧而非 `internal/provider`，同样从实际回执生成候选。

## 2. 报销：用非结构化材料证明接入价值

- [ ] 在 `internal/travel/expense` 定义 `MaterialSource`、`RuleSource` 和预审规则；新增 `-flow expense`，不改酒店领域代码或内核。宿主绑定单据、材料版本和适用规则版本，不由模型选择租户、单据范围或文件路径。
- [ ] `get_expense_materials` 返回带稳定行号和材料引用的模拟 OCR 文本，而非预提取的发票字段；`get_expense_rules` 返回明确版本的模拟规则。独立真值只在测试侧保存，不进入工具、提示词或运行时校验器。至少有有据可核、明确缺审批号、文本含歧义三类样本。
- [ ] 模型只产出候选金额、币种、审批号及证据位置。业务代码核对同一 Run 和版本的成功回执、原文位置、规范化字段及规则；例如按证据行核对明确标注的含税总额，不因某个数字在别处出现便认定为金额。高置信度不是证据；无法核实转 `needs_review`，只有材料清单或可核实来源能证明缺项才返回 `needs_materials`；数据源或模型执行错误另行报告。
- [ ] 用函数式 Provider 在同一轮发出两项只读请求，并在后续请求中分别按调用 ID 关联，而非假设完成顺序。测试正确 OCR 草稿、缺审批号、歧义文本、错金额/币种、错误行号、跨单据/跨版本引用、错规则版本、模型或来源失败；验证两条业务看不到对方的工具。运行 race 和基线检查。

## 3. 迁移与验收

- [ ] 用不同实现注入同一 `OfferSource`、`MaterialSource`、`RuleSource`，验证领域结果随输入变化、工具契约不变。替换数据源不改 Loop；新增第二条业务只增加领域代码、测试及薄装配。端口契约验证在本地完成，不冒充已对接真实系统。
- [ ] 分别记录酒店和报销的离线演示输入、结构化输出、失败原因与实际测试命令。若另行运行 LM Studio，只换 Provider，保持 Mock 数据不变；核对不同问法、缺项追问和解释，把本地模型体验与离线链路结果分开记录。未执行则标明跳过。
- [ ] 上述全部完成后，再评估独立的 Mock 确认阶段：冻结报价或材料版本、保持确认事件与提交意图、验证重复确认不双写和结果未知时按原引用对账。该阶段不计入首版完成标准。

### 验证命令

阶段 0 可先执行 `GOPROXY=off go test ./internal/archtest -count=1`。实现对应目录后，从仓库根执行：

```bash
GOPROXY=off go test ./cmd/travel-demo ./internal/travel/... ./internal/archtest -count=1
GOPROXY=off go test -race ./cmd/travel-demo ./internal/travel/... -count=1
GOPROXY=off go test ./... -timeout 120s
```

逐阶段执行以下检查（固定基线到当前工作区，包含已提交、暂存及未暂存的跟踪文件差异；另外检查未跟踪文件）：

```bash
travel_baseline=8f743dfe706a0145ccc65b0661d939d4323dc51e
set -- internal/business internal/context internal/engine internal/errkind \
  internal/harness internal/observability internal/policy internal/provider \
  internal/schema internal/session internal/skills internal/tools \
  internal/platform/executor internal/archtest/kernel_files.txt
git diff --exit-code "$travel_baseline" -- "$@" &&
  untracked=$(git ls-files --others --exclude-standard -- "$@") &&
  test -z "$untracked" &&
  git diff --check "$travel_baseline" --
```

**发布前判定：**换酒店回执，推荐和价格都变；加报销，内核不变；模型输出即使格式合格，也不能把虚构证据、不适用规则、查询失败或未提交的 Run 当成成功。此计划不授权提交、推送、调用真实模型或接入实际业务系统。
