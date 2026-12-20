# 基于 go-tiny-claw 的垂类 Agent 与固定业务流程接入方案

**结论：Agent 负责理解需求、提取证据和解释候选；业务代码负责规则和状态迁移。** 首版只做仓内 CLI 的酒店推荐和报销预审，不引入持久状态机。后续若需要确认、等待和提交，再由业务层增加独立状态机；不改 Agent 内核，不先引入通用 DAG 平台。

本文是设计与实施建议，不代表报销流程、企业系统连接器或审批已实现。首版范围以第 13 节为准，任务拆分与验收见 [Mock 双业务 MVP 开发计划](travel-demo-development-plan.md)。

## 1. 上一轮总结：垂类适配分三档

| 需求 | 最小接入 | 边界 |
| --- | --- | --- |
| 换领域术语、SOP、输出模板 | 在可信本地工作区放 `.claw/skills/<name>/SKILL.md`，CLI 用 `/<name>` 显式触发 | Skill 只指导模型，不能授予工具权限或保证执行顺序。通用 CLI 仍注册 Bash、写文件等工具，只用脱敏样本做方法验证 |
| 必须查新数据源 | 加一个结构化只读业务工具；已有可信 stdio MCP 时可先通过 CLI 验证调用 | 身份、租户、对象级权限和输出范围由服务端绑定与校验；不让模型传任意 SQL、URL、命令或调用者身份 |
| 需要独立入口、固定权限、预算和验收 | 仓内加薄入口，装配 `business.Business` 和 `harness.Options`，复用 `harness.Run` | 参考 `cmd/reviewer/main.go` 的装配方式，不照搬 Bash。位于 Go `internal/` 的包不是对外 SDK |

`Business` 管业务指引、工具和执行策略；`Options` 管模型、会话、预算、授权 Skill 快照和可选的产物验证。现有 `VerificationPlan` 可检查 JSON 语法及顶层字段，**不验证编号、金额、制度版本或证据真实性**。需要业务语义时，由垂类代码另做独立校验。参考 [`Business`](../internal/business/business.go)、[`Harness`](../internal/harness/harness.go)、[`VerificationPlan`](../internal/harness/verification.go) 和 [Skill 契约](skills-manifest.md)。

## 2. 谁来掌握流程

| 组件 | 负责 | 不负责 |
| --- | --- | --- |
| Workflow / 报销状态机 | 记录当前状态、验证事件与角色、选下一步、持久化人工等待、协调外部提交与恢复 | 不解释自然语言，不把模型回答当作业务事实 |
| 确定性业务代码 | 核验申请人与差旅单关系、票据重复、金额与币种、适用规则版本；使用定点金额和已配置规则 | 不因模型的置信度而忽略校验；无法判定的例外交人工 |
| Agent / Harness | 整理候选字段及证据，解释缺项，生成供人工看的摘要；每次只完成一个有界任务 | 不改流程状态、不选审批人、不审批、不提交、不决定是否付款 |
| 现有报销系统（若已有） | 正式单据、审批链、财务处理及结果的权威来源 | 不因接入 Agent 而重建第二套审批链 |

**优先接现有流程，而不是替换它。** 若企业系统已经有正式审批，只新增「材料预审 → 申请人确认 → 向原系统送单 → 同步/查询状态」的外层流程。经理和财务审批仍在原系统完成。若确实没有流程，且业务方明确给出角色与审批规则，再在独立业务层增加持久审批节点；不把它塞进 Prompt 或工具回调。

## 3. 可落地的最小状态机：差旅报销

本节描述持久确认阶段的目标状态机，**不属于只读 MVP**。首版就地返回草稿、补件或复核结果，不建立持久业务实例，也不进入 `awaiting_confirmation`。后续对接真实系统时，上游需支持按稳定业务引用查单，审批链仍由上游负责。

| 当前状态 | 谁推进、凭什么推进 | 下一状态 |
| --- | --- | --- |
| `draft` 草稿 | 申请人提交本次材料版本；服务端验证申请人与材料归属，冻结输入快照，记录规则版本 | `prechecking` |
| `prechecking` 预审中 | 规则代码读结构化数据，必要时调用一次有预算的 Agent 提取；对候选字段、证据引用、金额等独立校验 | 缺项 → `needs_materials`；不可核实、规则例外或技术失败 → `needs_review`（分别记录原因码）；校验通过 → `awaiting_confirmation` |
| `needs_materials` / `needs_review` | 申请人补材料，或有权限的人员给出可审计的纠正信息；产生新版本、重新校验，不以口头确认跳过规则 | `prechecking`；提交前也可显式取消 |
| `awaiting_confirmation` 待确认 | **申请人**核对金额、明细、附件和目标系统并确认所见版本；服务端复核版本、授权与内容摘要，同事务记确认和提交意图 | `submitting` |
| `submitting` 提交中 | 提交 Worker 执行前重新核验身份授权及版本，只发送已确认载荷。经核实已建单，保存外部单号 | 有凭证 → `submitted`；明确未写入且业务驳回 → `needs_review`；结果不明确 → `submission_unknown` |
| `submission_unknown` 结果未知 | 按原业务引用向下游对账，或由授权人员核对 | 找到且匹配 → `submitted`；未证实 → 保持未知。只有确认未写入且下游幂等契约允许时，才可使用原键重新执行；不自动换键补发 |
| `submitted` 已送单 | 原系统提供审批、退回或财务状态，本系统只按可信结果投影 | 已送单不是已审批，更不是已付款；提交后取消/撤回走原系统正式流程 |

例如，报销人上传一张酒店发票：Agent 给出候选金额、币种与票据页码；代码核对证据归属、发票去重和限额。若缺出差审批号，系统明确进入 `needs_materials`，而不是让模型自行选择是否继续。补件后新版本重新预审；即使金额相同，旧确认也不得给新附件放行。

## 4. Workflow 如何调用现有 Harness

**流程内的调用方向：`业务入口 → Workflow → [规则校验 / 受限的 Agent 节点 / 人工事件 / 提交适配器]`。** 对话 Agent 也可以向 Workflow 查询或发起具体业务请求；不授予模型任意调度或修改状态的权限。双向接口见第 7–8 节。

1. **可信绑定。** Workflow 先确定主体、工作流实例和材料版本，再启动 Agent 节点。Agent 只看到所需的脱敏材料或本次范围内的只读工具；业务身份由宿主绑定，不由提示词或工具参数选择。若输入已结构化且规则能完全判断，直接跳过 Agent。
2. **独立的有界 Run。** 对需要识别的材料，复用 `harness.Run(ctx, business, options)`，使用独立的节点运行记录，设轮数/时长/Token 上限。不注册 Bash、写入、提交或审批工具。模型返回候选字段、合法证据引用和无法核实项；不可用则转人工，不阻塞整个系统，不假装预审通过。
3. **业务代码验收并推进。** 先检查产物结构，再核对证据是否来自该节点获准读取的材料或工具回执、字段类型和确定性规则。写入业务事件和当前状态时带期望版本；如果材料已更新，迟到的旧 Run 结果不生效。可保存 `RunID` 和受控证据引用，方便审计；不复制会话正文做业务账本。操作人员打开证据仍要重新授权。
4. **人工等待不占 Run。** 到 `awaiting_confirmation` 就结束当前执行，持久等待可信事件；恢复时走新事务、新的授权检查，不让模型循环或 HTTP 请求等到第二天。`Policy.Ask` / `Options.Approver` 是单次工具调用的放行点，**不是**有版本、有角色、有超时和审计的跨日业务审批。若确需自建审批，可以在确认与提交之间增加业务方要求的节点：记录已认证的审批人、角色和审批结果，绑定同一载荷版本及摘要，拒绝、过期和改版均不得向前推进。

**Web 的现状。** 当前持久化执行器只允许受限 `read_file`，不装配业务写工具，当前路径也没传 `VerificationPlan`。Web 的队列/终态管理的是一次 Agent Run，不是报销状态。若首版要上 Web，先用既有私有工作区读取授权材料、由服务端装配固定指引，在业务层验收并保存预审结果；新增业务状态及确认入口是另一个增量。正式提交由独立业务 Worker 持受限凭证做，凭证不进模型会话；不必放宽现有 Web 工具白名单。参考 [Web 执行器](../internal/platform/executor/executor.go) 和 [Web 持久 Run](web-durable-runs.md)。

## 5. 最小持久化与恢复契约

从第 6 节第二阶段开始，分别在 `internal/travel/hotel`、`internal/travel/expense` 的领域边界内增加 Go 状态机和独立存储端口。`Transition(snapshot, event) → next state + intents` 是可离线测试的纯逻辑；入口只接受已鉴权事件，领域服务与 Worker 执行 I/O，不在数据库事务里等待模型、人工或外部系统。首版入口统一为 `cmd/travel-demo`；确认和提交入口另行设计，未来复用面明确后再抽通用层，不先做 YAML DSL。

需要持久化时，建议保留三类记录：**实例/版本**（租户、申请人、状态、乐观锁版本、材料与规则版本）；**追加式事件**（执行人或服务身份、旧/新状态、原因、受控证据及关联 `RunID`）；**提交动作**（稳定业务引用、外部幂等键、已确认载荷摘要、执行状态、外部凭证）。生产数据以私有 PostgreSQL 业务表为事实源，经单独审查与显式迁移引入；不要复用 Session JSONL 或覆盖现有 Web Run 终态。

关键故障处理：

- **重复点击 / 乱序：** 状态、版本、载荷摘要及角色同时检查；重复的确认事件不增加提交意图，迟到的确认或预审结果不能推进新版。数据库用事务和唯一约束兜住并发。改版只允许在提交意图建立前；进入提交阶段后先对账，不以新版本绕开未知结果。
- **进程在远端成功后崩溃：** 先在本地事务记下不可变的提交意图，再由 Worker 有主地领取；重启发现有过发送可能但无本地凭证时，按原业务引用查询，不能把“没写回数据库”当作“外部没写”。允许安全重试时沿用同一幂等键和同一载荷。若下游既不提供幂等也无法可靠查单，首版保留人工在原系统录入，不开放自动送单。
- **确认后权限变化：** 确认记录证明某人确认过哪个版本，不是永久授权。提交前重查当前权限和工作流归属；撤权就拒绝执行，并记录原因。
- **区分三种成功：** `Run` 正常结束 ≠ 预审合格 ≠ 外部成功建单。Run 终态只说明执行情况；预审合格需要节点产物校验和业务规则证据；建单必须有可信外部单号与可核对回执。Session 检查点只协助定位 Agent 节点，不是审批记录，也不驱动外部写操作的重放。

## 6. 分阶段开发与验收

| 阶段 | 改动范围 | 放行标准 |
| --- | --- | --- |
| 1. 双业务只读 MVP | `cmd/travel-demo`、`internal/travel/{hotel,expense}`、模拟数据源、脚本化 Provider；先酒店后报销，无持久状态机 | 酒店推荐随实际回执变化；报销能从模拟 OCR 中提取有证据的字段并由规则验收；失败不伪装成缺材料或无候选；接入第二条业务不改内核 |
| 2. 持久确认（仍不接真实写入） | 各领域的 Go 纯状态机、独立存储、确认与补件事件、提交意图、Mock Worker | 双击只生成一个意图；错人、过期报价和旧版本均被拒；重启保留待确认状态，不占模型槽位；旧 Run 回报不能推进新版本 |
| 3. 对接原系统 | 先验证沙箱的查单、幂等和回执契约，再接受限提交 Worker，必要时增加只读状态投影 | 模拟「远端成功、本地超时/崩溃」后只对账、不重复建单；重放同键得到同单号；撤权不出站；原系统审批不被绕过。真实环境与写入另行授权验收 |

**第一批交付两条只读纵切，不交付确认或提交。** 先以酒店推荐证明回执驱动的工具链路，再用报销的非结构化材料证明 Agent 的提取价值和内核的可迁移性。具体实施顺序见第 13.4 节。

## 7. 灵活性：固定的是业务关卡，不是每一步动作

Workflow 约束的是**谁、基于哪个版本、满足哪些前置条件，才有权推进状态**。在一个有预算、有限定输入输出的预审节点内，Agent 仍可以多轮读材料、决定先查什么、归并证据、发现重复票据，并建议补件或人工复核。「一个节点」不等于「只调用一次工具」。对话 Agent 也可以先识别意图、追问必要信息，再向 Workflow 发起明确的业务请求。

例如「发票都在附件里，没问题就报了」可以触发预审。Agent 可以整理草稿，但用户还没有看到最终金额、明细和附件，不能把这句话当成对最终载荷的确认。**允许查询、发起和提议；不开放 `set_state`、替人审批或跳过校验的强制提交。**

## 8. 双向接口：派发任务与发出业务请求

### Workflow → Agent：执行有界任务

第一版用仓内 Go 接口，适配现有 `harness.Run`，不必拆微服务或先接 MCP。以下为设计示意，不是仓库中已实现的接口：

```go
// 业务层定义端口，适配器实现模型调用。
type ExpensePrecheckAgent interface {
    Extract(ctx context.Context, task PrecheckTask) (PrecheckResult, error)
}

type PrecheckTask struct {
    TaskID          string
    CaseID          string
    MaterialVersion int64
    RuleVersion     string
    Materials       []MaterialRef // 已授权引用，不是任意路径或 URL
}

type PrecheckResult struct {
    Findings   []CandidateFinding // 候选字段、金额和证据引用
    Missing    []MissingItem
    Unverified []UnverifiedItem
}
```

结果不含 `NextState` 或 `Approved`。Worker 把结果绑定到原任务和材料版本，业务代码校验字段、证据与适用规则，并在更新状态时检查任务仍有效。超时是节点失败，不是缺材料；迟到结果不能推进新版。预审 Agent 只注册获准的读材料工具，不注册发起预审的工具，避免一个节点递归开启新流程。

### Agent → Workflow：查询或发起具体操作

| 对话 Agent 工具 | 模型提供 | 可信服务校验与行为 |
| --- | --- | --- |
| `get_expense_status` | `case_id` | 绑定当前用户和租户，验证单据归属，返回状态、版本及当前可申请的操作 |
| `request_expense_precheck` | `case_id`、刚读取的 `expected_version` | 校验当前授权、状态和版本，按业务规则去重；先持久化任务，再返回受理结果 |

示意回执：`{"status":"accepted","task_id":"precheck_42","case_state":"prechecking","case_version":8}`。`accepted` 只表示已受理，不表示预审通过。版本冲突时先重新查询，不能盲目提交旧请求；状态不允许时返回 `invalid_state`。调用者身份由宿主绑定，模型不填 `user_id`、`tenant_id`，模型工具调用 ID 不作为业务幂等键。这个「发起」操作会持久化任务，应明确按有副作用的工具授权，不能当只读查询放行。

完整路径：**对话 Agent 发起 → Workflow 持久化受理 → Worker 调受限预审 Agent → Workflow 校验并写回 → 对话 Agent 查询解释**。两类 Agent 使用不同的工具集。申请人确认和正式送单仍由可信业务入口处理。当前 Web 工具白名单不包含这些新工具；要开放需单独做服务端装配和授权回归。

## 9. 第二个 Workflow：订酒店

**一个对话入口、多个独立 Workflow、一个共享 Harness。** 对话 Agent 判断用户是在订酒店、查订单还是报销，必要时补问。每个流程有独立实例 ID、状态和完成条件；「就选第二个」要绑定到具体的酒店搜索结果及报价版本，有歧义先澄清。报销继续管理材料、制度和送单；酒店单独管理库存、报价和预订。首版 Go 类型和显式装配即可；流程变多后可用服务端操作目录路由到各处理器，目录不拥有修改流程状态的权力。

| 酒店阶段 | Agent 可以做什么 | 酒店 Workflow 必须保证什么 |
| --- | --- | --- |
| 收集需求 | 从对话提取地点、日期、预算和偏好，补问缺项 | 校验入住/离店日期、入住人数、预算口径，不默默猜测 |
| 搜索与推荐 | 通过 `request_hotel_search` 请求搜索，对获准返回的候选排序、解释取舍 | 从供应商取得真实房态与报价；保存报价 ID、含税总价、币种、取消条款和有效期 |
| 选择与确认 | 定位并按授权保存所选候选；选择不是确认 | 可信入口展示酒店、房型、日期、总价和取消条件；用户确认这一版报价。过期或条款变化必须重新报价、重新确认 |
| 下单与对账 | 通过 `get_hotel_booking_status` 查询并解释「已提交」「确认中」「已订成功」 | Worker 复核授权和已确认载荷，使用稳定业务引用提交；收到可信订单号且确认状态成立才算订成功。超时按原引用查单，不另起一单或换供应商补订 |

酒店确认的是**会过期的交易报价**，报销确认的是**材料及载荷版本**。可以共用身份绑定、版本校验、任务领取、审计和对账机制；不能共用价格有效期、报销限额或业务终态。下单凭证留在供应商适配器。若供应商既不支持幂等也无法可靠查单，首版停在搜索、推荐和跳转供应商确认，不开放自动下单。

两条流程之间传递的是**受权限控制的证据引用**，不是共享状态。酒店订单可以关联同一份差旅申请；报销可把订单作证据，但仍需核验发票、实际支付和适用制度。**预订成功不等于已付款，也不等于可报销。** 如果以后经常需要端到端协调「出差申请 → 订机酒 → 报销」，再加上层差旅流程追踪子流程，不越过各自的确认关卡。

酒店首版用 Mock 供应商走通「自然语言需求 → 结构化候选 → 比较推荐 → 确认前停止」。后续再验过期或变价、重复确认、下单结果未知和重启对账；真实订房和支付不属于首版。用这第二条流程检验共享边界，不为它先搭通用平台。

## 10. 平台选型：任务 DAG 与长生命周期业务流程分开

| 要解决的问题 | 代表平台 | 在本项目里的合适用途 |
| --- | --- | --- |
| 定时批处理、数据依赖和报表 | Apache Airflow、Dagster、Prefect | 每晚导入票据、并行识别、跑规则并生成汇总 |
| Kubernetes 容器任务编排 | Argo Workflows、Flyte | 容器化批量 OCR、评测或训练流水线 |
| 代码式持久执行与等待外部事件 | Temporal、AWS Step Functions | 多个业务反复需要跨天等待、失败恢复、外部调用协调；不局限于静态 DAG |
| 人工任务与业务可读建模 | Camunda、Flowable | 审批人分派、退回补件，以及需要和业务方共同评审的 BPMN 流程 |
| 低代码集成或 AI 流程原型 | n8n、Dify | 快速验证跨系统连接或模型节点；不默认作为财务审批或交易权威账本 |

定时票据批处理适合 DAG；人工确认、退回补件、报价过期后重选和未知结果对账更适合状态机或持久工作流。**当前先用 Go 状态机和 Mock，沿用已有业务系统的权威审批。** 等多个流程都在重复实现持久等待、重启恢复或人工任务分派，再按实际需求评估引擎。引入引擎也不能替代业务鉴权、确认绑定和供应商的幂等契约。

## 11. 对照 infra-sim-agentd：借鉴持久执行，不照搬动态编排

**共同点：由 Agent 理解、取证和提议，由程序授权、推进并核验结果。主要差异：`infra-sim-agentd` 已支持受约束的节点组合和运行时追加；报销和酒店首版只在预定义的业务关卡之间给 Agent 灵活性。** 下文对照的是本地文档与源码所示的 agentd 实现，以及本项目尚未实现的垂类方案，不是两套线上功能的比较。

| 维度 | `infra-sim-agentd` 现有实现 | 差旅报销 / 订酒店拟议方案 |
| --- | --- | --- |
| 内外两层循环 | Runner 启动 Ducc CLI 实现一次 Agent 运行；外层由 agentd 编排 Case、调度 Job、处理等待、授权与恢复 | 复用 `harness.Run` 执行票据提取或酒店比较，外层各用独立的业务状态机。现有 Harness 主要对应 Runner 所承载的模型运行能力，不等于整套 agentd |
| Agent 的决策范围 | 可选固定 Playbook，也可通过 `AGENTD_CASE` 提议节点序列，或在 `decide` 阶段追加 `next_steps`。动态步骤仍经过契约编译、参数核对、预算与授权检查 | 对话 Agent 可以查询、发起预审或搜索、建议补件或推荐酒店；不动态追加业务节点。补件和重新报价是程序定义的迁移，不是模型改图 |
| 人工确认 | 一个普通动作需要确认时，保存具体 `Pending.Action` 和有效期，确认后用原动作入队；某些已授权的原配置重跑可以直接做 | 报销确认绑定材料版本和所见送单载荷；酒店确认绑定所见报价、含税总价、取消条款和有效期。改版、变价或过期不沿用旧确认，发起流程不等于授权交易 |
| 完成证据 | Dreamland 的任务号和结果是外部事实；Case、Job 和步骤账本分别记录流程、作业与尝试。任务结束不等于评测通过 | 原报销系统负责正式单据、审批和付款；供应商负责预订事实。预审通过不等于送单或付款；发出订房请求不等于预订成功。两条流程只传受权限控制的证据引用 |

**同名不等义。** 本项目的 [`PromptLayers.Playbook`](../internal/business/business.go) 是给模型看的方法说明；agentd 的 `playbooks/*.json` 是会被编译成阶段图的流程定义。我们的业务状态机对应后者的职责，不是多写一段提示词。

### 11.1 用入库和诊断修复对照两类流程

- **入库更接近送单。** `dl_ingest` 看上去只有一个业务节点，其 `Pre` 和 `Lifecycle` 会展开为「查重 → 用户选择 → 发起 → 持久等待 → 读取结果 → 失败时解释」。这些前置和结束条件由程序保证。必须走流程的对话写操作，编不成就不执行，不降级为绕过前置检查的直接写。我们可借这一点：报销的核规则、申请人确认、送单和回执核对，以及酒店的报价核验、确认、下单和查单，都应由程序保障。
- **`diagnose-fix` 说明动态编排何时有价值。** 先固定取日志、定位代码，再根据证据判断修复、原配置重跑、换包验证还是收尾。提议追加的步骤会重新编译并核对动作类别、对象范围和预算；越权、部分推断值或不可撤回动作需要相应的确认。报销补件、报价过期等分支事先可定义，首版没有必要让模型现场生成流程。

### 11.2 两个故障窗口必须分开处理

1. **结果已落库，但流程状态没推进：重放推进，不重做动作。** agentd 校验当前阶段与最新 Job ID，并可在巡检中重新消费已保存的 Job 结果。我们的对应门槛是「当前业务版本 + 当前尝试 ID」：旧材料的预审结果、迟到的旧回调、重复回调都不能推进新版本。业务状态、事件和下一步意图应该在同一事务里写入，避免流程已推进而任务没入队。
2. **外部可能已经执行，但本地没有回执：先对账，不盲目重发。** agentd 某些仿真提交在调用前保存写意图，恢复时按稳定标识查询；零匹配或多匹配不是未执行证据。报销和酒店应验证上游按业务引用查单的可靠性，以及同一幂等键和同一载荷是否真正去重。不能把仿真任务名对账、本地唯一约束或 Worker 租约当作跨系统的严格一次执行保证。证据不足就保留「结果未知」，不换键、不换供应商补单，交给人工核查。

### 11.3 对我们的开发决策

先实现两个显式 Go 状态机，共享 Harness：报销跑到「带证据的预审草稿或缺件提示」，酒店用 Mock 供应商跑到「基于结构化报价候选的推荐，确认前停止」。后续做实持久确认和外部提交，再把反复出现的**确认快照、事务写入提交意图、回调版本校验、未知结果对账**抽成共享机制。优先验收旧材料或旧报价确认、双击、迟到回调、外部成功但回执未存、回执已存但本地推进失败。暂不引入 Playbook DSL 或动态追加；只有出现确实需要按中间证据组合新步骤的业务，再考虑受限计划编译。

本地参照（相邻工作区，路径从本文件目录起算）：

- [架构梳理](../../infra-sim-agentd/架构梳理-2026-12-04.md) §15–17、§19：分层、固定流程、Ducc Runner、授权和恢复。
- [AI loop 与动态组合](../../infra-sim-agentd/docs/agentd-ai-loop-and-agent-lessons.md) §4；[对话写路由](../../infra-sim-agentd/docs/chat-writes.md) §1；[步骤账本](../../infra-sim-agentd/docs/case-step-ledger.md)。
- 实现位置：[`NodeContract` / `Lifecycle`](../../infra-sim-agentd/internal/flow/node.go)、[动态追加](../../infra-sim-agentd/internal/agentd/decide.go)、[流程引擎](../../infra-sim-agentd/internal/agentd/engine.go)、[仿真提交与对账](../../infra-sim-agentd/internal/nodes/action_submit.go)。

## 12. Function calling 与 Tool calling：用 Go 查询报销单

**Function calling 通常是 Tool calling 的一种。** 模型按函数契约生成函数名和参数，应用校验并执行函数，再把结果返回给模型。Tool calling 的范围更广，也包括平台托管的网页搜索、文件检索等能力。OpenAI Chat Completions 旧接口把函数放在 `functions`，新接口在 `tools` 中声明 `type: "function"`，通过 `tool_calls` 返回调用请求；工具调用字段仍然可以承载函数调用。

下面用 [项目现有的 OpenAI 兼容 Provider](../internal/provider/openai.go) 同款 `openai-go/v3` 演示一件只读操作：「报销单 `EXP-1001` 到哪了？」示例连接本地 LM Studio，查询的却只是 Go 代码内置的模拟数据，**不连接真实报销系统**。为了突出协议，只处理一轮、一个函数调用；完整的 Harness 可以多轮执行。

### 12.1 完整示例

```go
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/shared"
)

// 真正执行的 Go 函数。这里只读模拟数据。
func getExpenseStatus(caseID string) string {
	if caseID == "EXP-1001" {
		return `{"case_id":"EXP-1001","status":"awaiting_finance_review"}`
	}
	return `{"error":"not_found"}`
}

func main() {
	model := os.Getenv("CLAW_MODEL")
	if model == "" {
		log.Fatal("请设置 CLAW_MODEL 为 LM Studio 中已加载、支持工具调用的模型 ID")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	client := openai.NewClient(
		option.WithBaseURL("http://127.0.0.1:1234/v1"),
		option.WithAPIKey("not-needed"),
	)

	messages := []openai.ChatCompletionMessageParamUnion{
		openai.SystemMessage("你是报销查询助手。用户给出单号时，调用工具查询，不要猜测状态。"),
		openai.UserMessage("报销单 EXP-1001 到哪了？"),
	}

	// 1. 把函数名称和 JSON 参数契约告诉模型，不把 Go 函数本身交给它。
	first, err := client.Chat.Completions.New(ctx, openai.ChatCompletionNewParams{
		Model:    model,
		Messages: messages,
		Tools: []openai.ChatCompletionToolUnionParam{
			openai.ChatCompletionFunctionTool(shared.FunctionDefinitionParam{
				Name:        "get_expense_status",
				Description: openai.String("按报销单编号查询当前状态"),
				Parameters: shared.FunctionParameters{
					"type": "object",
					"properties": map[string]any{
						"case_id": map[string]any{"type": "string"},
					},
					"required":             []string{"case_id"},
					"additionalProperties": false,
				},
			}),
		},
	})
	if err != nil {
		log.Fatal(err)
	}
	if len(first.Choices) == 0 || first.Choices[0].FinishReason != "tool_calls" {
		log.Fatal("模型没有返回完整的工具调用")
	}

	// 2. 校验调用请求，再由 Go 执行。
	assistant := first.Choices[0].Message
	if len(assistant.ToolCalls) != 1 {
		log.Fatal("此示例只处理一次工具调用")
	}
	call := assistant.ToolCalls[0]
	if call.Type != "function" || call.Function.Name != "get_expense_status" || call.ID == "" {
		log.Fatal("未识别的工具调用")
	}
	var args struct {
		CaseID string `json:"case_id"`
	}
	if err := json.Unmarshal([]byte(call.Function.Arguments), &args); err != nil || args.CaseID == "" {
		log.Fatal("工具参数无效")
	}
	result := getExpenseStatus(args.CaseID)

	// 3. 按顺序保留助手的原始调用消息和同一 call.ID 对应的工具结果。
	messages = append(messages, assistant.ToParam(), openai.ToolMessage(result, call.ID))

	// 4. 再请求一次模型，让它根据工具结果生成最终答复。
	second, err := client.Chat.Completions.New(ctx, openai.ChatCompletionNewParams{
		Model:    model,
		Messages: messages,
	})
	if err != nil {
		log.Fatal(err)
	}
	if len(second.Choices) == 0 || second.Choices[0].FinishReason != "stop" || second.Choices[0].Message.Content == "" {
		log.Fatal("模型未返回完整的最终答复")
	}
	fmt.Println(second.Choices[0].Message.Content)
}
```

将代码保存为 `/tmp/function-calling.go`。启动 LM Studio 的本地服务、加载支持工具调用的模型后，从项目根目录运行：

```bash
CLAW_MODEL='你的本地模型 ID' go run /tmp/function-calling.go
```

预期示意：「报销单 EXP-1001 正在等待财务审核。」本地端点和模型必须支持 Chat Completions 的工具消息协议。

### 12.2 协议与业务边界

- **最容易漏的是回填消息。** 第二次请求应按顺序包含助手返回的 `tool_calls` 消息，以及 `role: "tool"`、`tool_call_id` 与原调用 ID 一致的结果消息。`assistant.ToParam()` 保留前者，`openai.ToolMessage(result, call.ID)` 生成后者。
- **参数契约不等于安全校验。** 示例仅检查函数名、调用 ID、JSON 是否能解析和单号非空；真实接入还应校验完整参数契约，并用宿主绑定的登录身份验证该用户和租户能否访问此单据。模型提供的单号不是授权。
- **调用请求不等于业务成功。** `get_expense_status` 只读；如果换成第 8 节的 `request_expense_precheck`，会写入任务，应先校验状态、版本、权限和去重条件，持久化后才能返回 `accepted`。`accepted` 也不等于预审通过。工具调用 ID 只用来关联一次模型请求和回执，不是业务幂等键。

## 13. Mock 双业务 MVP：实施方案与迁移验收

酒店和报销目前都没有真实业务系统。首版新增仓内 `travel-demo` CLI：**Mock 业务数据源，离线测试时再用脚本化模型；Agent Loop、工具调度、业务校验都运行真实代码。** 先用酒店跑通一条链路，再用报销证明接入第二个业务不需要改内核。以下是实现计划，不是已经可运行的功能。

### 13.1 边界与目录

| 拟新增位置 | 职责 | 不负责 |
| --- | --- | --- |
| `cmd/travel-demo/` | `-flow hotel\|expense` 选择业务，`-scenario` 选择模拟样本；绑定调用范围、配置 Provider 和预算，调用 Harness 并展示校验后的结果 | 不写模型循环，不在入口实现领域规则 |
| `internal/travel/hotel/` | 酒店需求与报价类型、`OfferSource` 端口、工具与 `Business` 装配、推荐与报价校验 | 不建单，不接支付，不依赖报销包 |
| `internal/travel/expense/` | 材料与规则类型、`MaterialSource` / `RuleSource` 端口、工具与 `Business` 装配、确定性预审规则 | 不送单，不审批，不依赖酒店包 |
| 上述业务包中的 Mock 实现及 `testdata/` | 提供固定报价、材料及规则样本，模拟无结果、不可用等情况 | 不硬编码 Agent 结论；领域代码不直接读取 fixtures |

复用 [`business.Business`](../internal/business/business.go) 注册角色、提示词、领域工具和策略；工具实现现有 [`tools.BaseTool`](../internal/tools/registry.go)，[`harness.Run`](../internal/harness/harness.go) 继续处理模型调用、工具结果回填、预算与 Session。脚本化模型和 LM Studio 通过同一个 [`provider.LLMProvider`](../internal/provider/interface.go) 接口切换。**依赖方向只从业务装配和入口指向现有 Harness；内核不导入任何新领域包。**

- 工具必须同时声明 `Spec().SideEffect == false` 和 `Meta().SideEffect == schema.SideEffectRead`；每条业务用独立的工具名白名单 Policy，只允许已注册、无副作用且名称匹配的工具。装配测试检查工具清单和两处声明。不复用 `AllowAll`，`EnableSubagent` 保持关闭，不装配 Skill 加载、Bash、写文件或业务提交工具。
- CLI 默认用本次运行专用的临时 `WorkDir`，Session 和 trace 留在临时目录而非仓库；先读取结果，再关闭 Session、清理目录。诊断若需要保留文件，应由调用方显式选择专用目录。fixtures 不是生产鉴权的替代；模型不能选择用户、租户、单据范围、文件路径或连接端点。

### 13.2 两条只读纵切

| | 酒店推荐 | 差旅报销预审 |
| --- | --- | --- |
| 用户输入 | 「下周二到周四住北京国贸附近，每晚 600 元以内，要能免费取消」 | 「帮我看看这张差旅单还缺什么，能不能送审？」 |
| 领域工具 | `search_hotel_offers`：校验地点、绝对日期、人数及预算口径，再查询报价 | `get_expense_materials`、`get_expense_rules`：读取宿主绑定的单据及适用规则版本 |
| Mock 回执 | 搜索引用、`offer_id`、入住/离店日期、房型、含税总价、币种、取消条件、报价有效期 | 材料引用和版本、带行号的模拟 OCR 原文，以及独立的规则版本和模拟限额；不预提取发票字段和审批号 |
| 模型候选 | 推荐所引用的搜索和 `offer_id`、理由与取舍，或待澄清项 | 候选金额、币种、审批号及原文证据位置，缺件和无法确认项 |
| 业务验收 | 推荐必须属于本次 Run 中匹配该查询的成功回执，且满足业务约束、报价未过期；金额、条款从回执读取 | 只按本单本版本的原文证据与适用规则核对候选；独立真值只用于测试断言，不作为运行时判定来源。区分预审草稿、`needs_materials` 与 `needs_review` |
| 首版终点 | 推荐、无候选或补问；**没有下单** | 预审草稿、补件清单或复核提示；**没有送单、审批或付款** |

相对日期由宿主提供基准日期和时区，报价校验用可注入时钟；测试固定这些输入，不随当天时间变化。用户没给足搜索条件时，不让模型静默补默认值后查询。业务数据源不可用、模型超时、输出无法解析或无可信证据，应返回执行失败或无法核实，不冒充「没有合适酒店」或「缺材料」。

**首版结果取用：**为每次 Run 装配 [`VerificationPlan`](../internal/harness/verification.go)，使用 `Kind: "json"`、非空 `RequiredKeys`、`MaxRepairs: 1` 和有界预算。修复轮只能修结构，不能补查工具。等 `harness.Run` 无错返回，并确认当前 `RunID` 有已提交的 `completed` 终态且 `Verification == passed`，再读取 Session 事件，通过 `session.DeriveTaskState` 核对同一 Run 的验证记录，用其 `ActionSeq` 精确定位无工具调用的行动消息。**不把 `Reporter.OnMessage` 当最终结果**：它可能收到带工具调用的中间文本，即使候选通过校验，回调也早于 Run 终态。若结构校验通过但类型、分支、证据或规则不成立，业务层拒绝该候选，不由结构补救轮重做业务。

**证据与展示：**只承认本次 Run 内、位于候选之前、已成功落盘且完整的工具回执。首版优先在 Run 结束后从事件构建证据索引，避免自行记录并发结果，也避免把工具 `Execute` 刚返回但被 Registry 判为超时的内容当成功。工具输出限制在内联容量内，拒绝解析截断预览或失败回执；如果后来需要在工具侧保留结构化证据，必须是 Run 私有、并发安全的，并与已记录的成功回执核对。业务层用回执中的规范字段展示价格、取消条款、金额与预审结论；模型候选和解释不是事实源。每次 demo 使用新的 Session 和独立 Run；这些记录只用于本次运行与验收，不是业务账本，不支持跨进程确认或恢复。

### 13.3 可替换的端口

酒店侧示意，`SearchQuery` 和 `Offer` 是业务包定义的 Go 类型：

```go
// Mock 与真实供应商实现同一个接口；不把供应商 SDK 类型带入领域工具。
type OfferSource interface {
    Search(ctx context.Context, query SearchQuery) ([]Offer, error)
}
```

- **Mock → 真实酒店：**新增 `OfferSource` 实现，处理鉴权、调用超时、分页和供应商字段/错误映射，在入口换实现。统一总价口径、报价有效期和取消条件；下游缺乏必要事实时返回不可核实，不补造。先通过只读沙箱与端口契约测试，不能因为能搜索就开放下单。
- **Mock → 真实报销：**新增材料和规则适配器，把当前授权、单据归属及版本检查落实到可信业务服务。字段含义或真实制度有差异时调整领域规则和样本，不改模型循环；正式审批继续由业务系统负责。
- **新增第三条业务：**新增该领域的类型、规则、端口、工具、提示词和一处入口装配；不扩展 `harness.Options`，不在 Agent Loop 增加业务开关。先复制小段装配，观察是否真有重复，再抽共用机制；不建立通用 DAG、工作流 DSL 或插件市场。

### 13.4 开发顺序与验收门槛

| 顺序 | 交付 | 必须验证 |
| --- | --- | --- |
| 0. 架构门槛 | 固定开发基线，扩展 `archtest` 对 `internal/travel` 及子包的导入禁令；领域词表作补充 | 守住依赖方向，比较基线与当前内核文件内容，并检查未跟踪文件，不以文件清单相同代替零改动。 |
| 1. 酒店离线闭环 | `travel-demo` 入口、酒店业务装配、Mock 报价、函数式脚本 Provider、推荐验收 | 同一测试换一组回执后，推荐 ID 和展示价格随之变化；缺参数不查询，成功空结果不等于请求失败，虚构、过期或非当前查询的报价不能通过。 |
| 2. 报销接入同一入口 | 报销装配、模拟 OCR 和规则、独立测试真值；脚本走多工具 | 有证据的草稿与缺审批号分开；金额、币种和证据校验失败不通过；两套工具互相隔离，内核相对基线零改动。 |
| 3. 验证迁移接缝 | 替代只读数据源的端口契约测试，按需另验 LM Studio | 不改工具契约和 Loop 就能换端口实现；本地模型表现与离线链路结果分开记录。 |
| 4. 后续 Mock 确认（不在首版） | 各领域的纯状态机、独立存储、可信确认入口、Mock 提交意图及回执 | 过期报价需要重新确认；补件后旧确认失效；重复确认不生成第二次提交；模拟结果未知时按原引用对账，不让 Agent 重放。 |

函数式脚本 Provider 放在垂类测试或演示装配侧，不改 `internal/provider`。成功路径必须从实际工具消息按调用 ID 读取回执，而非预写成功结论；固定顺序 `MockProvider` 仍可用于注入故障。实现任务、验收用例、核对命令和基线定义统一维护在 [Mock 双业务 MVP 开发计划](travel-demo-development-plan.md)。

首版不改现有 Web 白名单，不接真实报销、库存、订单或支付接口，不迁移运行数据库。两条核心验收是：**换回执，结果随之变化；加业务，内核一行不改。**
