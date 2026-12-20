# Mock 双业务 MVP 开发计划

**状态：第 0 项已提交；第 1 项已快进合入远端 `main`（`fd5dda5`）；第 2 项已推送到远端开发分支（`5422679`）；第 3 项离线迁移验证已完成，待用户验收。** 以 [接入设计第 13 节](vertical-agent-workflow-design.md#13-mock-双业务-mvp实施方案与迁移验收) 为准。先做酒店推荐，再接报销预审。两条业务使用同一个 `harness.Run`；Mock 只替代业务数据源和离线模型响应，工具执行、回执回填和业务校验都走真实代码。

**首版边界：**只做仓内 CLI 和只读数据。不做持久业务状态机、确认、下单、送审、支付、Web 挂载或运行库迁移，不连接真实业务系统。以后需要确认和模拟提交时，按领域分别增加状态机，不在首版预建通用 Workflow、DSL 或 DAG 平台。

## 0. 固定基线与架构门槛

- [x] 以 `8f743dfe706a0145ccc65b0661d939d4323dc51e` 为本轮内核对照提交。不要使用可能滞后的本地 `main`，也不要用实现完成后的提交替换基线。
- [x] 扩展 `internal/archtest/migration_test.go`：内核不得导入 `internal/travel` 本包或任一子包，按路径边界匹配，保留原有飞书限制；补充酒店、报销相关词汇，英文按词或标识符边界检查，避免误报。新增拒绝路径及近似名称的回归用例。文件清单检查继续保留，但不把它当作内容零改动的证明。
- [x] 跑 `./internal/archtest` 及下文基线检查。业务分支不修改内核源文件、内核文件清单或现有 Web 白名单。

**第 0 项验收记录：**`GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local go test ./internal/archtest -count=1 -v` 通过（6 项顶层测试，新增 16 个边界子用例）。固定基线检查通过：内核、文件清单及 Web 执行器无跟踪文件差异，无非忽略的新增未跟踪文件。已核验远端开发分支包含提交 `19dc90c`。

## 1. 酒店：先跑通回执驱动的离线闭环

- [x] 在 `internal/travel/hotel` 定义 `SearchQuery`、`Offer`、`OfferSource` 和查询约束。使用固定日期、时区、时钟和 Mock 报价；金额使用最小货币单位，明确每晚预算与含税总价的口径。入住/离店日期、人数等未给足时先补问，不擅自填默认值；工具参数不合法时不调用数据源。
- [x] 注册 `search_hotel_offers`。回执含本次搜索引用、报价 ID、报价条件和有效期；区分成功空结果、部分结果与查询失败。推荐绑定同一个搜索引用及其中的报价 ID，验证约束与有效期；展示取自回执的事实，不使用模型复述的价格。部分结果不能被解释成「没有合适酒店」。
- [x] 在 `cmd/travel-demo` 装配 `-flow hotel`、场景和 Provider。使用专用临时 `WorkDir`、独立 Session 和 RunID，明确轮数、时长、输出预算；先消费结果、再关闭 Session、最后清理临时目录。测试用 `t.TempDir()`。每个工具同时声明 `Spec().SideEffect == false` 和 `Meta().SideEffect == schema.SideEffectRead`，Policy 只放行白名单中已知的无副作用工具；关闭子 Agent、Skill 加载和通用 CLI 工具。
- [x] 先装配 `VerificationPlan{Kind: "json", RequiredKeys: ..., MaxRepairs: 1}`，最终结构用 `kind` 区分推荐、补问和无候选，业务解码再验证各分支所需字段。只在 `harness.Run` 无错返回、当前 Run 已提交 `completed/passed` 后，从 `session.DeriveTaskState` 取得同一 Run 的 `Verification.ActionSeq`，查找对应无工具调用的行动消息。拒绝缺失、错 Run、未结束、格式修复耗尽或业务语义不成立的候选；不从 Reporter 或历史消息猜最终结果。验证修复轮禁止工具调用，不承担业务重试。
- [x] 从该 Run 的已提交事件派生证据，按请求与结果配对，仅接收候选前成功返回的完整领域回执。保持工具输出小于内联限制；对超限、截断、超时或失败的回执不认作证据。优先在 Run 结束后扫描事件，不在并发工具中共享可变索引；若确需在工具侧缓存，必须按 Run 隔离并同步，且以 Session 成功结果为准。
- [x] 在垂类集成测试中实现函数式 Provider：第一轮发工具调用，下一轮按调用 ID 读取实际工具消息，再生成候选。**只换一组报价，推荐 ID 和展示价格必须都随回执变化。** 覆盖缺参数不查询、成功为空、来源不可用、虚构/过期/跨查询报价、返回了结果却在 Registry 被判超时、中间文字不能成为最终结果、一次结构修复成功及修复耗尽。显式检查无越权工具执行。若 CLI 需要免模型演示，确定性 Provider 放在 demo 装配侧而非 `internal/provider`，同样从实际回执生成候选。

**验收入口（默认离线，不需要 LM Studio）：**

```bash
GOPROXY=off go run ./cmd/travel-demo -flow hotel -scenario recommend
GOPROXY=off go run ./cmd/travel-demo -flow hotel -scenario clarify
GOPROXY=off go run ./cmd/travel-demo -flow hotel -scenario empty
GOPROXY=off go run ./cmd/travel-demo -flow hotel -scenario partial
GOPROXY=off go run ./cmd/travel-demo -flow hotel -scenario unavailable
```

| 场景 | 预期 |
| --- | --- |
| `recommend` | 只读推荐 `mock-basic`；两晚含税总价 `98000` 分（980 元），取消条款来自实际回执 |
| `clarify` | 缺 `guests`，不查询报价 |
| `empty` | 完整查询成功但没有候选，返回 `no_offers` |
| `partial` | 可推荐符合条件的已知报价，同时返回 `partial: true`，不声称搜索完整 |
| `unavailable` | 非零退出；不输出无候选或推荐 JSON |

离线脚本按 Session 内部契约读取带 `ToolCallID` 的用户角色消息；Provider 再负责转换对外协议，未改内核。脚本固定输入但不固定推荐：替换报价后，集成测试验证了推荐变为 `replacement`、含税总价 `85300` 分。演示日期与价格均为合成数据。CLI 提供显式 `-model` 选项用于本地 LM Studio，本阶段未调用模型服务。

**第 1 项验收记录：**定向测试、垂类 `-race`、垂类 `go vet` 和全仓 `go test ./... -count=1 -timeout 120s` 均通过；五个离线 CLI 场景已实跑。相对固定基线，内核、文件清单和 Web 执行器无改动。酒店提交 `fd5dda5` 已推送并核验快进合入远端 `main`。

## 2. 报销：用非结构化材料证明接入价值

- [x] 在 `internal/travel/expense` 定义 `MaterialSource`、`RuleSource` 和预审规则；新增 `-flow expense`，不改酒店领域代码或内核。宿主绑定单据、材料版本和适用规则版本，两只读工具只接受 `{}`，不由模型选择租户、单据范围或文件路径。Mock 范围绑定不等同于生产鉴权。
- [x] `get_expense_materials` 返回材料引用、一基行号对应的模拟 OCR 原文以及审批材料清单，不提供预提取字段；`get_expense_rules` 返回明确版本的模拟规则。独立真值只用于测试断言。
- [x] 模型只产出候选金额、币种、审批号及证据位置。宿主核对同一 Run 的成功回执及版本、明确标注的价税合计、审批号原文和适用规则。无法核实转 `needs_review`，只有权威材料清单明确缺项且原文无冲突才返回 `needs_materials`。缺失成功回执或模型执行失败时，不输出业务结论。
- [x] 离线 Provider 同一轮发出两项只读请求，按调用 ID 关联工具回执。集成测试用同步屏障证明并发，交换工具消息顺序后候选不变。回归覆盖错金额、币种、行号、审批号、单据、材料和规则版本、限额、来源/模型故障、不得由模型改变工具范围及双业务工具隔离。

**验收入口（默认离线，不需要 LM Studio）：**

```bash
GOPROXY=off go run ./cmd/travel-demo -flow expense -scenario draft
GOPROXY=off go run ./cmd/travel-demo -flow expense -scenario missing
GOPROXY=off go run ./cmd/travel-demo -flow expense -scenario ambiguous
GOPROXY=off go run ./cmd/travel-demo -flow expense -scenario materials-unavailable
GOPROXY=off go run ./cmd/travel-demo -flow expense -scenario rules-unavailable
GOPROXY=off go run ./cmd/travel-demo -flow expense -scenario model-error
```

| 场景 | 实际结果 |
| --- | --- |
| `draft`（报销默认） | 退出 `0`；`precheck_draft`，含税 `128560` 分（1,285.60 元，`mock-invoice-1` 第 4 行），审批号 `TR-4107`（`mock-trip-1` 第 2 行） |
| `missing` | 退出 `0`；`needs_materials`，仅列需补 `approval_number` |
| `ambiguous` | 退出 `0`；`needs_review`，`amount_unverifiable`，不会把 OCR 中的 `128S.60` 猜成金额 |
| `materials-unavailable` / `rules-unavailable` | 退出 `1`；提示未取得完整材料或规则回执，stdout 无业务 JSON |
| `model-error` | 退出 `1`；报告模拟模型调用失败，stdout 无业务 JSON |

**第 2 项验证记录：**上述六个场景、报销默认场景及酒店默认推荐均已实跑。定向测试、垂类 `-race`、垂类 `go vet` 和全仓 `go test ./... -count=1 -timeout 120s` 通过。对照固定基线，内核、内核文件清单、Web 执行器及 Web 入口无差异；酒店领域和共用运行适配器也未改动。未运行 LM Studio 或真实业务系统；这里验证的是 Mock 数据上的 Loop、工具及证据闭环，不代表真实模型抽取准确率。

## 3. 迁移与验收

- [x] 将独立的内存目录、OCR 归档与规则源分别注入 `OfferSource`、`MaterialSource`、`RuleSource`，仍使用相同脚本、业务装配、`travelrun.Execute` 与校验器。对照 Provider 实际收到的工具清单，名称、说明和参数 schema 均未变化。
- [x] 复跑第 1、2 项中列出的全部 11 个 CLI 场景，核对结构化结果、失败诊断和退出码。默认酒店输入为北京国贸入住两晚、两人、平均每晚 600 元以内且可免费取消；默认报销输入为预审宿主绑定的模拟单据 `EXP-1001`，核对价税合计和出差审批号。LM Studio 未运行，未测不同自然语言问法或真实模型抽取质量。
- Mock 确认不属于本次只读 MVP 验收范围；后续独立实现与验收见第 4 节。

| 替换项 | 契约测试结果 |
| --- | --- |
| 酒店目录 | 同一查询由推荐 `mock-basic`、总价 `98000` 分，变为 `catalog-twin`、`86420` 分；取消条款也来自新回执 |
| 报销 OCR 归档 | 规则保持不变，金额由 `128560` 分变为 `91025` 分，审批号变为 `TR-92350`，证据改为 `archive-export` 第 1、3 行 |
| 报销规则 | 保持新归档 OCR 不变，切换到限额 `90000` 分的新规则，结果由草稿变为 `needs_review` / `rule_not_satisfied` |

```bash
GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local go test ./cmd/travel-demo -run '^TestTravelMigration' -count=1 -v
GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local go vet ./cmd/travel-demo ./internal/travel/...
```

**第 3 项验证记录：**迁移契约测试、下方三组回归测试、垂类 `go vet` 和全部 11 个 CLI 场景均通过。对照固定基线，内核、文件清单及 Web 执行器无改动。此处验证仓内适配器替换，不代表接入真实系统。

## 4. Mock 持久确认与提交（独立于只读 MVP）

酒店和报销分别拥有业务状态。`prepare` 复用只读 Agent Run，只把核验通过的酒店推荐或报销草稿保存为待确认快照；`show`、`confirm`、`submit` 与 `reconcile` 不调用模型。确认入口要求实例 ID、版本和快照标识一起匹配。改版须按原版本重新运行只读核验，且只能在创建提交意图之前进行。酒店确认和发送前都检查报价及取消条件的有效期；若已确认但未发送的报价失效，本实例不会提交，可重新准备新实例。

确认与唯一提交意图同一次本地提交。执行先持久化 `submission_unknown`，再写独立的 Mock 回执；有匹配回执才进入 `mock_booked` 或 `mock_submitted`。`reconcile` 只按原意图查回执；没有回执或回执不匹配时不会补发。这里的成功仅指模拟预订或模拟送单，不表示真实下单、审批或支付。

从仓库根目录运行（Linux/macOS，`-dir` 须为当前用户拥有的本地目录绝对路径，权限为 `0700`；下面需要 `jq`）：

```bash
export GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local
state_dir=$(mktemp -d)
flow=hotel  # 也可以改为 expense 后从 prepare 重跑
wf() { local action=$1; shift; go run ./cmd/travel-demo workflow "$action" -dir "$state_dir" -flow "$flow" "$@"; }
prepared=$(wf prepare)
id=$(printf '%s\n' "$prepared" | jq -r '.meta.ref.id')
version=$(printf '%s\n' "$prepared" | jq -r '.meta.ref.version')
snapshot=$(printf '%s\n' "$prepared" | jq -r '.meta.ref.snapshot')
wf show -id "$id"
wf confirm -id "$id" -version "$version" -snapshot "$snapshot"
wf confirm -id "$id" -version "$version" -snapshot "$snapshot"  # 沿用原意图
wf submit -id "$id" -lose-response  # 有意非零退出，状态为 submission_unknown
wf reconcile -id "$id"            # 查回原回执，不重发
```

正常提交使用 `wf submit -id "$id"`（不带故障开关）。本机有效 OS 用户和私有目录是演示隔离，不是生产鉴权；目录和文件必须由宿主控制，不应给模型或其他主体直接写入。提交记录不依赖 Agent Session，不接 Web、运行库或真实系统。

**实跑结果：**酒店与报销各完成一次正常提交及一次丢响应后跨进程对账，分别得到 `mock_booked` 和 `mock_submitted`，重复确认与提交未创建新意图。原只读 CLI 的 11 个场景全部通过。集成测试覆盖并发确认和发送、旧快照拒绝、持久化发送标记失败不发送、回写失败按原意图恢复、无回执或载荷不一致不推进。固定基线核验确认内核及 Web 未改动。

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
