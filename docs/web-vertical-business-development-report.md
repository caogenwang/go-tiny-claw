# Web 垂类业务接入：开发报告与迁入指南

基线：2026-12-22，功能提交 `5828ea2`，Web 二进制要求 PostgreSQL schema v9。本文描述已接线的系统，不把后续规划视为现有能力。首次运行见[部署手册](deployment.md)；HTTP 字段以 [OpenAPI](web-openapi.json) 和[契约补充](web-api-contract.md)为准。

## 1. 结论：业务与普通聊天分路，但共用运行时

**复用了 Agent 平台，没有把业务写进通用聊天。** 普通聊天不会根据关键词切换到差旅；只有用户显式进入 `business_auto` 才走业务路由。业务有独立会话、领域工具和模型后端，不继承普通聊天的历史、`read_file` 或模型凭据。反过来，普通聊天也不注册差旅工具，不解释授权选单，不发布业务操作卡片。

**两者仍有资源和故障耦合。** 它们运行在同一个 Web 进程、PostgreSQL、执行 Worker 和调用槽位下。业务有单独的准入限制、分阶段预算，已有测试验证业务过限时仍能接收并执行普通聊天；这不意味着两个系统有独立的可用性保证。Web 停机、数据库不可用或共享执行设施出现故障，都可能影响两条链路。当前重点应是维持可测的隔离预算与发布边界；如果要独立扩容或独立故障域，需要另做进程、存储、队列和流量设计，不能仅靠工具注册表实现。

| 层 | 共享项 | 分开的部分 |
| --- | --- | --- |
| HTTP 和身份 | 同源 Cookie、CSRF、请求校验、幂等协议、run 查询、历史与 SSE 基础设施 | `business_auto` 显式入场、选单与操作端点；资源、投影、事件均按身份和会话模式校验 |
| 执行环境 | PostgreSQL 主库、执行许可、主 Worker、队列及全局／租户上限 | 普通聊天用私有工作区；业务每轮轻量 Session 和独立执行／trace 分配，`conversation_id` 仅用于分组，不输送原始聊天历史 |
| 模型与工具 | `harness.Run`、调用槽位、取消与终态规则 | 聊天使用 `runtime.model`，可用平台受限的 `read_file`；业务默认脚本模型，Route 不带工具，子任务只带宿主版本化注册的绑定只读工具，不启用通用读写、Skill 或子 Agent |
| 结果 | 持久化 run、状态版本、取消、断线补读 | 普通聊天有实时答复预览；业务只通过授权 GET 发布经复核的结构化结果，原始模型候选、材料、回执和私有准备快照不作为公开结果 |
| 写入 | 共用身份、permit 和事务设施 | 酒店／报销的 Mock 写入由用户显式点击触发，不是模型工具、聊天命令或刷新副作用 |

依赖方向：[`cmd/web`](../cmd/web) 作为装配层可以引用平台和 [`internal/travel`](../internal/travel)；[`internal/platform`](../internal/platform) 与 [`internal/harness`](../internal/harness) 不应倒过来引用差旅。领域包拥有材料、定价、证据复核等业务语义；平台拥有版本化工具注册、任务、限额、授权绑定和原子发布等机制。新增场景首先改装配层与领域代码，而不是给通用循环加特例。

## 2. 为什么按这个顺序接入

| 阶段 | 落地内容 | 该顺序解决的问题 |
| --- | --- | --- |
| 离线原型 | [`cmd/travel-demo`](../cmd/travel-demo)：酒店查询与报销预审、冻结确认和 Mock 工作流。可使用确定性场景，不依赖模型或数据库 | 先确定结构化结果、证据和状态机，不把模型速度／波动混入领域规则验证 |
| v6：Web 只读 | 显式 `business_auto`、持久父任务和受限子任务；酒店验证只读路由；报销沿用边界补授权选单、材料／规则绑定和预审投影 | 证明身份、预算、持久化、取消和重启之后，模型仍不能跨业务拿工具或从补问继承聊天上下文 |
| v7：证据生命周期 | [`007.sql`](../internal/platform/storage/migrations/007.sql) 与 [`ArchiveBusiness`](../internal/platform/storage/business_archive.go#L26)：可选上线归档、`410 evidence_expired`、整轮退役与有限配额回收 | 明确公开历史、可报告结果、操作准备依据和容量的不同寿命，避免把事件保留当成权限或恢复机制 |
| v8：酒店 Mock 写 | [`008.sql`](../internal/platform/storage/migrations/008.sql)：从成功推荐冻结报价/日期/人数/取消条件，显式确认、幂等提交、未知对账 | 先在不需要报销式选单的场景验证“已进入未知”和“已产生回执”是两件事；重启不重发 |
| v9：报销 Mock 写 | [`009.sql`](../internal/platform/storage/migrations/009.sql)：复用酒店事务骨架，增加材料／规则版本、金额与审批证据冻结、原授权代次复核、跨预审防重 | 同一材料可有多次只读预审，但不能因此多发；撤权、重新授权或换规则不能复活旧提交资格 |

## 3. 从浏览器事件到可见结果

1. **接入和冻结。** [`platform_http.go`](../cmd/web/platform_http.go) 解析身份和显式模式；创建轻量 Session，提交业务 run 时由 [`CreateBusinessSession` / `AcceptBusinessRun`](../internal/platform/storage/business_admission.go#L77) 校验队列额度、固定模型代次、幂等键和可选补问版本。`selection_ref` 是服务端解析的授权选单，不接收客户端自报单据 ID 或材料版本。创建与提交各有自己的幂等键；数据库确认接收后才返回 202，丢响应先查询或按原键重试原输入。
2. **父任务只做路由。** [`runtime.go`](../cmd/web/runtime.go#L244) 在同一执行器内装配独立业务配置；[`executor.go`](../internal/platform/executor/executor.go#L218) 按 `claim.Business` 分流。Route 使用空能力、无绑定、无工具；候选不是指令，也不能指定函数、主体或业务版本。宿主验证候选，只能补问、报告不支持／不可用，或派生最多一个只读子任务。补问用新一轮轻量会话及有限的结构化草稿版本，不回灌原始聊天消息。
3. **子任务只读取绑定范围。** [`BusinessRegistry`](../internal/platform/executor/business_registry.go#L32) 按精确 `(Capability.Name, Version)` 选 `Factory(ctx, principal, binding)`。工厂重新核验主体和私有绑定，只提供登记且一致地标记为只读的工具。酒店绑定规范化行程；[`expenseRegistration`](../cmd/web/business_expense.go#L78) 绑定原授权代次，读取材料和规则时也核验当前授权。业务阶段使用独立预算与 spec，但执行共用 [`harness.Run`](../internal/platform/executor/executor.go#L533)。
4. **先有证据，再发布。** [`verifyWebTravelBusiness`](../cmd/web/business_hotel.go#L116) / [`verifyAdditionalBusiness`](../cmd/web/business_adapter.go#L18) 用已提交事件的完整区间、run ID、工具名称、参数和 receipt 交叉核验。模型候选必须与事实相符，不能替代事实。由 [`FinalizeBusinessRun`](../internal/platform/storage/business_results.go#L78) 在权威事务里复核并完成终态；只有 `Succeeded` 且证据和授权都成立，才发布投影、补问草稿或子任务。不得因为模型生成了文字，就把失败、取消、撤权或未知发布为成功。
5. **读侧按现时授权投影。** 页面用授权 `GET /api/v1/runs/{rid}` 查父任务，`routed` 时跟 `child_run_id` 查询子任务；结构化 `business_result` 与聊天气泡分离。复用 [`history.go`](../cmd/web/history.go) 和 [`session_stream.go`](../cmd/web/session_stream.go) 的订阅基础设施，不暴露私有证据。归档时停止历史重连，随后的详情及卡片重新授权查询。刷新、切会话、重连都不能重跑业务或重新提交。

### 两条 Mock 写链路怎么共用事务

- 准备：[`business_booking.go`](../cmd/web/business_booking.go) 核验可信报价；[`checkedExpenseDraft`](../cmd/web/business_submission.go#L29) 用原版本材料和规则重建快照，核对金额、币种、审批号、证据行、持久快照和准备时的公开卡片。客户端只能拿到冻结引用 `id/version/snapshot`，不允许客户端重传金额或更改授权。
- 确认和发送：[`advanceMock`](../cmd/web/business_booking.go#L206) 将状态推进到 `awaiting_confirmation → confirmed → submission_unknown → mock_booked / mock_submitted`。`submit` 跨三个短事务：①登记未知和发送资格；②独立 Mock 账本写回执；③只应用精确匹配的回执。必须收到第①步明确提交确认才可执行第②步。缺少或不匹配的回执保持未知；刷新、进程重启或人工对账都不会补发，也不能把未知改成成功。
- 一致性：[`MockWorkflow`](../internal/platform/storage/mock_workflow.go#L35) 在 `scheduler.Permit.Use` 下提交。涉及队列、会话、任务和授权行时维持 `queue_guard → session → run → grant` 的锁序；报销每个写事务都以 `FOR SHARE` 复核并持有原授权行至提交，GET 同样复核范围。撤权或版本变化后返回 404，页面下次查询清旧数据；不是实时撤权推送。
- 防重与保留：同一子任务重复操作复用工作流；不同预审若是同一部署、租户、用户、能力、资源及材料版本，只能占用一次发送指纹。指纹不随工作流回收、换规则或重授释放。源证据退役后，已经准备的记录仍可凭原子任务 ID 查询（报销仍需原授权），但目前没有脱离历史的工作流记录中心。未知不能自动回收；备份和运营不能只看任务表。

## 4. 快速迁入新业务：先做一个只读纵切

以“查会议室余量”为例，先只做 `route → read-only → 授权结果`，不接预订。可直接阅读测试夹具 [`roomAdapter()`](../cmd/web/business_room_test.go#L57) 和 [`TestRoomAdapterSharedHTTP`](../cmd/web/business_room_http_test.go)。夹具用 `meeting_room` v2、固定 `{slot,seats}` 绑定、唯一 `find_meeting_rooms` 工具；投影只从一个匹配回执生成 `{mock,room,capacity}`。重点复制这些边界，不是复制夹具固定用户或常量回执。

| 步骤 | 该改哪里 / 如何判断完成 |
| --- | --- |
| 1. 定义只读领域契约 | 在目标领域包定义受限的输入、版本、查询接口、receipt 和公开 DTO。确定哪些字段来自用户、宿主授权和证据，哪些不能公开。先用合成数据测正常、无结果、不可用和恶意候选，不把“空结果”当成错误兜底。 |
| 2. 实现注册和工厂 | 实现 `executor.BusinessRegistration`，标明固定能力版本、工具白名单与 `Factory`。在工厂核验主体和绑定；工具实例只访问绑定资源，参数不能把范围扩大。名称、定义、Spec 与 Meta 的只读声明要一致。先证明父任务无工具，子任务看不到聊天读工具和其他业务工具。 |
| 3. 做可拒绝的路由与投影 | 在 `webBusinessAdapter.route` 中接真实入口并生成规范绑定，由宿主设置子任务提示与能力版本；`project` 校验工具调用和回执再输出白名单字段。两个能力同时匹配应失败关闭，不以注册顺序选择。不信任模型给出的价格、数量、身份或资源 ID。 |
| 4. 接实际组合入口，而非只跑 fixture | [`travelBusinessWithAdapters`](../cmd/web/business_hotel.go#L61) 可接无需选单的扩展；当前真实启动的 `travelBusinessWithSpec` 不传第三方适配器。需要在真实组合入口显式注册，补路由提示、合成脚本和（如支持）真实模型各阶段结构化输出。`webTravelMockRoute` 和本机模型阶段目前显式认识差旅；注册成功不会自动修改这些逻辑。 |
| 5. 接界面和契约 | 扩展 [`workspace.js`](../cmd/web/ui/workspace.js) 的能力、结果和卡片识别，明确禁用／撤权／过期处理；如新增可见字段或端点，同步 [OpenAPI](web-openapi.json)、[示例](web-contract-cases.json) 和契约测试。不要让 SSR/刷新/重连自动提交。 |
| 6. 跑真实链路 | 在一次性 PostgreSQL + 实际 `cmd/web` + Chrome 中操作。核对数据库、HTTP 和页面一致；检查同实例聊天的工具、历史和容量未被迁入改变。单元与共享 handler 通过，不代表实际运行时装配通过。 |

**需要选单时**：现有额外适配器入口会拒绝 `RequiresSelection=true`。参照报销另接受信选单查询、主体授权代次、资源／策略版本、接收时冻结、执行／终态／查询复核，以及补问版本冲突。不要绕过工厂检查或把授权 ID 作为模型参数。**需要写入时**：读侧先通过，使用专用服务端动作接准备、显式确认、发送资格与对账；设计领域唯一键、冻结合计、撤权语义、未知状态和恢复，所有这些都不是给模型添加一个写工具。真实供应商/审批/支付应另做安全和运维验收，不照搬 Mock 成功状态。

### 最小验收清单

| 层 | 必验反例或场景 | 仓库参照 |
| --- | --- | --- |
| 领域 / 注册 | 多工具、错能力版本、跨绑定、伪造或遗漏 receipt、候选冲突、取消不发布 | [会议室夹具](../cmd/web/business_room_test.go)、[报销投影与冻结测试](../cmd/web/business_submission_test.go) |
| HTTP / UI | 异主体与撤权、Origin/CSRF、同键重放、候选未知字段、旧卡片或旧请求不污染新页、刷新只读 | [共享 handler](../cmd/web/business_room_http_test.go)、[工作台 JS 测试](../cmd/web/testdata/business-workspace.test.mjs)、[契约检查](web_contract_test.go) |
| 真实 PostgreSQL / Web / 浏览器 | 重启与取消、队列公平和容量、父子终态及证据一致、归档、版本升级；有写则注入提交 ACK 丢失、并发防重、错回执、记账前撤权 | [隔离脚本](../scripts/web-business-e2e.sh)、[报销进程验收](../internal/platform/storage/submission_process_test.go) |
| 真实模型 / 运营 | 目标端点和固定模型协议、结构化阶段边界、数据出境和限额；成套备份恢复演练，未知不得重发 | [模型验收边界](travel-local-model-acceptance.md)、[发布待办](../TODO.md) |

## 5. 已验证与尚未验证

- 差旅合成联合验收历史：v7 **21/21**、v8 **23/23**、v9 **25/25** 顶层用例，无跳过。v9 另外单测冻结快照、HTTP 及 JS 竞态场景，执行了全仓 Go 测试、竞态检查、`go vet` 和仓库 Go 契约测试；没有运行标准 OpenAPI 3.1 外部校验器。
- v9 联合四个报销场景：正常、账本已记但终态提交失败、记账前撤权、缺少回执且源任务已退役。并发两次预审只有一个发送资格；篡改或缺少回执保持未知。另测 v8 → v9，不表示已经迁移任何现有运行库。
- 第三适配器仅完成测试版只读执行器和共享 handler 验证；没有接实际 `cmd/web` 的第三适配器配置，也没有真实浏览器联合证据。真实本机模型的既有受控验证不覆盖 v9 业务写、第三适配器或线上业务模型。
- 优先开发记录见 [TODO](../TODO.md)：独立工作流记录中心、未知审计、独立备份恢复和永久键治理；随后再做线上业务模型、真实模型联合验收和第三适配器实链。企业身份、真实预订、审批、支付及生产发布均未验收。
