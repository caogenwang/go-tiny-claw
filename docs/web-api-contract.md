# Web API 契约与平台状态语义（里程碑 A）

- 日期：2026-12-06；来源：[开发方案](web-concurrency-plan.md)。
- 历史验证（最新状态见下方接线说明）：步骤 1 静态验证、步骤 2/3 核心回归通过；用户确认步骤 4 已提交并要求继续步骤 5。许可夹具修复后，用户已完成 scheduler 专项、全量 test/race/vet 和 diff/status；任务/许可基础回归通过，真实 PostgreSQL 未取得专项证据。共享预算/调用槽位已通过用户后续专项及全量 Go 回归；含 OpenAI 后端/控制层增量的 modelcall 全部 21 项及全量 Go 回归已通过用户执行；用户随后已完成 executor 初版 14 项、run/storage 非数据库专项与全量 test/race/vet/diff/status，全部通过；所有 PostgreSQL 用例因测试凭证未配置而跳过。之后的轮边界终态解释与 Worker/coordinator 增量尚未验证，最新记录见持久任务文档。保持公开字段、状态与 HTTP 形状；轮边界结束记录的有限解释见 §7。当前 [持久任务基础与验证记录](web-durable-runs.md)不等于完整交付；**目标 v1 成功处理、数据库生命周期、真实执行器、Provider 输出/流关闭及预算接入与安全事件尚未接通**，503 闸保持。真实 socket 测试不等于实际进程或生产认证验收，身份边界见 [身份与私有工作区](web-identity-workspaces.md)。
- 字段、类型、HTTP 响应与错误 code 的权威定义：[web-openapi.json](web-openapi.json)，OpenAPI 3.1。本文补充其无法仅靠 Schema 表达的事务和跨字段规则；冲突时先修订契约，不让实现另立定义。
- [web-contract-cases.json](web-contract-cases.json) 是虚构的验收输入，不是运行记录。Go 静态检查见 `docs/web_contract_test.go`。
- 不创建第二份手写 Postman collection、不绑定或发布工作区。步骤 1 仅建立契约；随后身份/存储/持久任务基础按步骤落盘，不以这些基础代替完整认证部署、执行器、HTTP 或 SSE 验收。

### 当前接线状态（2026-12-09）

创建会话、提交/查询/取消任务、下载输出、分页历史 `listEvents`、会话任务列表 `listRuns` 和会话事件流 `streamSession` 已接入实际 runtime。`listCorpora` 和 `listSessions` 均已开放。本地首页可以创建、分页找回并选择本人当前有权访问的会话，但还不能查看历史任务。详见[工作台操作与验证](web-workspace-ui.md)及[步骤 6 重放记录](web-event-replay.md)。

### 早期接线记录（2026-12-07）

以上验证过程保留为历史；最新 Artifacts 12 项已由用户独立通过，完整证据见中央记录。此后实际 cmd/web 的固定 runtime/permit/PG/保守完整启动核验/allocator-aware Worker/HTTP 停接入与实际 join 源码已落盘，新增 16 项顶层测试；用户独立完成本批 14 文件格式化、五包专项及全量 test/race/vet/diff/status，助手核验 b9rflv23m.txt，新增 15 项非 PG PASS、PG 四个子场景 SKIP，不沿用旧结果，不算 SQL 或完整应用验收。主/摘要使用同一有界 Backend，压缩默认关闭。v1 成功处理仍返回 503，不伪造 201/202，不更改公开 DTO/状态/SSE 或恢复阻断规则。pending 创建占位保留并拒绝启动，不自动接管/释放；创建及任务 HTTP 成功协调、占位恢复/释放、生产认证/安全投影和实际应用验收仍待完成。[生命周期说明](web-runtime-lifecycle.md)区分源码、fixture、真实 PG 与应用证据；未启动实际应用或模型。

后续 connect.go 凭证父目录别名补强及 1 项非 PG 测试源码已落盘：规范化父目录再拒绝可读根深层别名，不改变 HTTP/OpenAPI/TLS 或读取真实凭证。历史：助手两文件验证链被安全评估服务不可用阻断，未启动。用户随后独立完成两文件 gofmt、凭证专项及全量 test/race/vet/diff/status，完整链通过，新加 1 项 PASS，不沿用首批 b9rflv23m.txt；累计 17 项生命周期测试中 16 非 PG 已通过，PG 显式关闭，不能称 SQL 或完整应用验收。详细范围见[中央记录](web-durable-runs.md)。

## 1. 范围与身份

保持 Go + PostgreSQL，CLI 默认 JSONL。本机 PostgreSQL 17.12 开发/测试库已准备，安装证据见环境清单；Go 数据库适配与通知/恢复集成仍待实现验收。MySQL 不改变数据库选型。只承诺单实例、多用户、只读工具与有界资源，不开放写入、执行、MCP、上传、删除、任意路径或模型端点配置。

所有 v1 API 都需可信身份 `(tenant_id, user_id)`。同源认证适配器签发不透明 `claw_web_session` Cookie（HttpOnly、SameSite=Strict，生产 Secure），身份和有效期由服务端验证，不能相信 `X-User-ID` / `X-Tenant-ID` 等自报头。认证 bootstrap 同时向页面提供绑定会话的 CSRF token；外部认证/登录过程不属于 Agent API，步骤 3 必须接入，不允许为了跑通而默认为管理员。

每个 POST 和 DELETE 均校验 `Origin` 和 `X-CSRF-Token`，包括取消；不开放跨域 CORS。缺失/失效身份返回 401；认证后的资源越权与不存在同为 404。CSRF/Origin 失败返回 403，不能用 403 表示资源 ownership。SSE 只用同源 Cookie，不在 URL 放长期 token。生产必须 HTTPS；开发身份只在显式本地模式中允许且不能开启远端监听。

授权先于资源读取、幂等响应重放和订阅。列表只列本人/本租户的资源；同一用户的不同会话工作区也相互隔离。错误固定为 `{error:{code,message,request_id}}`，内部路径、SQL、Provider 原始错误、栈和凭证仅留在受控服务端日志，通过 request_id 关联。

## 2. 会话与语料

`corpus_id` 标识一个已发布的不可变快照，不是可自动升级版本的逻辑别名。快照提供展示名和版本；内容、源目录和授权由管理员配置。新版本使用新 ID。创建时再次检查授权与可用性；不传 corpus_id 则创建空工作区。

普通创建 `{}` / `{corpus_id}` 与重开 `{restart_from_run_id, acknowledge_uncertainty:true}` 严格互斥；未知字段拒绝。客户端不能指定 workdir、session ID、租户、模型、Docker 参数、凭证或预算。

创建工作区使用服务端随机 ID，实体复制，无共享硬链接或符号链接；复制入口拒绝源快照中的平台会话/trace、环境凭证文件与未审核内容，限制文件数、大小和总磁盘额度。只有本次管理器新建的目录可在失败时清理，不删除已有用户目录。创建成功必须同时具备已登记的私有工作区、来源版本、初始化 `session/start` 与幂等成功结果，再返回 201。文件系统与数据库不能单事务提交：使用持久创建记录/本次所有权标记完成补偿，步骤 3/4 必须验证崩溃窗口，不能声称跨介质原子事务。

corpora、workspaces、state 使用分离目录。Web read 放行前额外拒绝规范化后的 `.claw/sessions`、`.claw/traces` 及子路径，覆盖 `./`、`..`、别名、分量边界、符号链接和跨会话；数据库替代 JSONL 后也保留规则。目录隔离不等于 OS 强沙盒，CLI 策略不随之收紧。

### 删除从未使用的空工作区

`DELETE /api/v1/sessions/{sid}` 使用同源登录 Cookie 和 `X-CSRF-Token`，请求体必须为空。租户、用户取自服务端认证主体。跨用户、跨租户和不存在的会话均返回 `404 not_found`。

数据库按 `web_queue_guard → web_sessions` 的顺序加锁，与任务接收串行。活动任务返回 `409 session_busy`。有语料来源、恢复阻断、终态任务或额外事件的会话返回 `409 session_not_empty`。只有三个语料字段均为空、无需恢复、从未有过任务、且 `head_seq=1` 与唯一的 `session/start` 初始化事件一致时，才能持久化删除意图。意图生效后，新任务和并发删除返回 `409 deletion_in_progress`。

服务端核对本地工作区所有权和空目录，清理文件系统，再用数据库事务移除初始化事件、创建记录、删除意图和会话。两阶段均确认后返回 `204` 空响应。收尾失败返回 `503 service_unavailable`，保留已有证据并停止接入。启动时在普通工作区盘点前处理未完成的删除。响应丢失时先刷新本人会话列表。

### 明确重开

仅允许引用本人、本租户且状态为 interrupted 的原 run。先检查 ownership；不是 interrupted 返回 409 restart_not_interrupted；未确认不确定性返回 400 invalid_request。重新验证原语料快照：无权使用返回 404 not_found；有权但快照不可用返回 409 corpus_unavailable，不能替换成新版本。

新会话使用原固定快照（或原空工作区来源），不复制原对话、内部日志或运行产生的文件，不自动重提交任务。新会话记录 restart_from_run_id 作为平台审计事实。原会话保持 recovery_required，既有 queued 任务仍可查询/取消，但不继续调度。

### 差旅 Mock：只读业务会话

部署配置 `business_mock:true` 后，`GET /auth/session` 返回 `business_auto:true`。这只开放入口，不授予单据权限。普通聊天与业务会话隔离。所有写请求都沿用身份、Origin、CSRF 和幂等校验。

1. `GET /api/v1/travel/expense-cases` 不接受查询参数，返回 `{"items":[{"selection_ref":"expense.0123456789012345678901234567890123456789012","display_name":"差旅报销单 A"}]}`。示例引用仅示意格式。列表按稳定资源键排序，从当前主体前 64 条允许的授权中筛选可用版本。不缓存，无授权返回空数组；入口关闭或存储不可用返回 503。酒店查询不需要选单。
2. `POST /api/v1/sessions` 提交 `{"mode":"business_auto"}` 得到轻量会话和 `conversation_id`。对该会话 `POST /api/v1/sessions/{sid}/runs`，提交 `{"mode":"business_auto","prompt":"预审选中的报销单","selection_ref":"expense.0123456789012345678901234567890123456789012"}`。正文最多 2048 UTF-8 字节。不接受单据 ID、身份、材料或规则版本。无法确认响应时，按创建、提交各自的原键重试原正文。
3. 未选单的明确预审请求返回 `needs_input`，`missing` 为 `["selection_ref"]`。在原分组新建轻量会话，提交新的明确预审请求、选单引用和 `context_version`；草稿已消费或引用与草稿不匹配返回 `409 business_context_stale`。服务端在接收时冻结选单，不从对话推断单据。
4. `GET /api/v1/runs/{rid}` 读取 `business_result`；父任务 `routed` 时再读取 `data.child_run_id`。`expense_precheck` 的 `data.outcome` 为 `precheck_draft`（已核验金额、审批号及各自引用和从 1 开始的行号）、`needs_materials`（已证实缺件）或 `needs_review`（仅复核原因）。卡片均有 `mock:true`。不返回原始材料，不送审、审批或付款。
5. 撤权或版本变化后，旧引用不能恢复。`unavailable` 的原因分为 `authorization_changed`、`precheck_failed`、`canceled`；实际失败、中断或取消看任务终态，不当作缺件或无房。刷新只读，不重跑。

**隔离测试数据**：仅在另行授权的测试库，由管理员为指定测试主体准备 `web_business_grants` 记录，列为 `tenant_id`、`user_id`、`capability=expense`、`resource_key`、`allowed=true`、正整数 `grant_version`、`resource_version=mock-materials-v1`、`policy_version=mock-rules-v1`。`EXP-1001`、`EXP-1002`、`EXP-1003` 分别代表完整、缺审批号、金额有歧义。版本变更或撤销、重新授权均须递增 `grant_version`。应用不会自动写入授权，也不以模拟数据作为访问名单。

Web 业务默认使用脚本模型。本机模型仅能通过受信部署配置选择，客户端不能指定模型。切换业务模型后，如旧会话尚未受理请求且模型标识不匹配，首次提交返回 `409 business_context_stale`，请新建业务会话。已受理请求仍可按原幂等键及原始输入重放。配置和分层测试状态见[验收记录](travel-local-model-acceptance.md#web)。

### 酒店 Mock 预订（v8）

`runtime.hotel_booking` 默认关闭，仅可与 `business_mock:true` 一起开启。开启时 `/auth/session` 增加 `hotel_booking:true`。只模拟下单，不接供应商、支付、审批或模型工具。以下路径以 `/api/v1/travel/hotel-bookings/{rid}` 为前缀，`rid` 是成功推荐的酒店子任务 ID。仅限原租户、原用户、原部署，跨主体或不支持的来源统一 404。全部禁止查询参数；POST 要求同源、CSRF、JSON 对象。

| 操作 | 输入与结果 |
| --- | --- |
| `GET` 根路径 | 只读。未准备为 `not_prepared`；无私有快照的历史卡片为 `unavailable`。不创建实例，不应用回执。 |
| `POST /prepare` | `{}`。每个子任务至多一个实例。比对可信私有快照与推荐字段，复核日期、价格和取消条件。返回 `awaiting_confirmation`、`ref`、`offer` 和 `guests`。 |
| `POST /confirm` | 直接提交上一步 `ref` 对象，只有 `id`、`version`、`snapshot` 三个字段。确认价格、房型、人数、日期与取消条件后，原子保存 `confirmed` 和唯一意图。 |
| `POST /submit` | 同一 `ref`。复核有效期，先提交 `submission_unknown`，只有该次提交得到明确确认才写独立 Mock 账本。匹配回执后返回 `mock_booked` 和 `number`。 |
| `POST /reconcile` | 同一 `ref`。只核对既有意图、实例与冻结载荷；无匹配回执保持未知，绝不补发。已发生的交易可在报价过期后核对。 |

自然幂等键是子任务和冻结引用，客户端不需要另传 `Idempotency-Key`。重放返回当前状态，不替换意图。`409 booking_conflict` 表示引用不符、状态不允许、报价失效或缺少准备依据。响应丢失或 503 后先 GET；未知时只允许核对。提交记录成功但尚未发送即中断时可能一直未知，不能据此认定交易未发生。

记录独立于业务证据。源任务退役后仍可按原子任务 ID 查询和对账；新建预订时回收源任务已退役且最后一次状态更新超过 30 天的非未知记录及其回执。未知记录不自动回收。单主体最多 1920 条，每部署最多 2560 条，满额拒绝新准备，不影响已有预订的处理。

### 报销 Mock 提交与对账（v9）

显式迁移到 [009](../internal/platform/storage/migrations/009.sql) 后，只有同时启用 `runtime.business_mock` 和 `runtime.expense_submission` 才开放。后者默认关闭，与酒店开关独立，开启时 `/auth/session` 返回 `expense_submission:true`。仅处理本地合成材料，不调用真实费控、审批、支付或模型写工具。

路径前缀 `/api/v1/travel/expense-submissions/{rid}`，`rid` 为报销预审的**子任务** ID。拒绝查询参数，POST 要求同源、CSRF、严格 JSON。每次读写均校验原部署、租户、用户、资源、授权代次、材料及规则版本。所有写事务持有授权行共享锁直至提交，独立记账和应用回执也分别复核。撤权、重新授权、版本变化或跨主体统一 404；页面再次查询收到拒绝就清除原金额、审批号与操作引用。没有实时撤权推送。

| 操作 | 输入与结果 |
| --- | --- |
| `GET` 根路径 | 不接受正文。不创建实例、不发送、不应用回执。未准备为 `not_prepared`；没有私有快照为 `unavailable`。 |
| `POST /prepare` | `{}`。只接受已核验草稿。按原版本材料和规则重建并比对私有快照和公开投影。返回 `awaiting_confirmation`、`ref`、`display_name`、`amount` 与 `approval`。金额单位为分，币种 CNY；金额和审批号各带证据引用和行号。 |
| `POST /confirm` | 直接提交 `ref`，仅含 `id`（`ex_` 前缀）、`version` 和 `snapshot`。不接受单据 ID、金额或审批号。确认和唯一意图同事务保存，返回 `confirmed`。 |
| `POST /submit` | 同一 `ref`。先将 `submission_unknown` 与材料发送指纹原子提交，收到明确提交确认后仅该次请求可以写 Mock 账本。成功应用匹配回执后返回 `mock_submitted` 和 `number`。 |
| `POST /reconcile` | 同一 `ref`。只核对原意图、实例及冻结载荷。缺少或不匹配的回执保持未知，重启也不补发。 |

不需要另传 `Idempotency-Key`。同一子任务重复操作不会新建意图或重复发送；缺少依据、旧引用、状态不允许或另一预审已占用同一材料版本时返回 `409 submission_conflict`。响应丢失或 503 后先 GET；若未知，只对账。已提交未知但尚未记账时中断，可能永久未知。撤权后即使重新授权也不能操作原实例。

工作流与酒店共用容量和回收规则。证据归档不等于源任务退役：有效预审的私有准备快照仍在且原授权有效时，归档后可查询 `not_prepared` 并首次 `prepare`。源任务退役后不能首次准备；已准备实例可在原授权仍有效时凭原子任务 ID 走 API，工作台不再从已退役历史找回。`web_mock_submission_keys` 仅保存部署、租户、用户、能力、资源键和材料版本的 32 字节指纹，不含原文、规则或授权代次。指纹不随归档、实例回收、规则变更或重新授权释放，当前没有回收期，每个进入未知的不同材料版本占一行。

## 3. HTTP、错误与幂等

所有 POST 请求体最多 **65536 字节**；有请求体必须是 UTF-8 `application/json`，拒绝压缩 Content-Encoding。先限流、限大小，再严格解码一份 JSON，拒绝重复 JSON 字段、未知字段、尾随 JSON、重复查询参数、非 UTF-8、非法 ID 和游标。prompt 最多 16384 个 Unicode 字符，至少包含一个非 Unicode 空白字符；不裁切原正文来改变幂等指纹。空取消体或 `{}` 均可。

错误分类：400 参数/游标，401 身份，403 CSRF，404 ownership，405 方法并带 Allow，409 恢复/幂等/快照冲突，413 大小，415 媒体/压缩，429 主体额度，500 内部故障，503 全局过载/依赖不可用。响应定义见 OpenAPI。不能将数据库读取失败当作成功空历史。

429、可重试 503 和 409 idempotency_in_progress 带正整数秒 Retry-After，表示建议等待而非恢复保证；recovery_required、同键异请求和快照不可用不带 Retry-After。客户端仅对网络错误、可重试 503 或明确可重试响应使用原键重试，不刷新自动 POST。

### 幂等

创建/重开会话和提交 run 必须带 Idempotency-Key，取消天然幂等，不要求键。

范围与保存期以 OpenAPI `x-idempotency` 为准：身份 + 操作 + 目标会话；成功接收后保存至少 24 小时。服务端校验并展开默认值后规范化 JSON、保留 prompt 正文、计算指纹，不能仅比较键或原始 JSON 字节。身份/CSRF 不进入指纹，但每次重试重新校验。

- 同范围同键同指纹：返回首次持久接收的相同状态码、资源 ID、响应体及原响应存在的 Location；不重新执行。创建会话返回 Session DTO，不虚构不存在的单会话 GET；提交 run 的 Location 指向可查询的 run。接收快照可以仍为 queued，当前状态用 GET 查询。
- 同键不同指纹：409 idempotency_conflict，不覆盖原记录。
- 并发创建尚未完成：有界等待或 409 idempotency_in_progress + Retry-After；不分配第二工作区。
- run 与幂等成功记录在同一数据库事务提交后才返回 202，响应丢失不等于任务未接收。
- 对已经成功接收的 run 重放只读结果，不创建任务，因此原会话后来进入 recovery_required 时仍可返回原接收结果；**新键**提交必须拒绝。
- 撤销语料权限或资源 ownership 后不得借幂等缓存泄露原响应，重新授权失败返回 404。
- 超过保存期的键可能成为新请求；不确定旧结果时先查询已知资源，不能盲目换键自动重试。

## 4. 分页、事件游标和 SSE

普通列表为 keyset 分页，默认 50，最大 100。corpora 按 ID 稳定排序；sessions/runs 按 `(created_at,id)` 降序。签名游标绑定身份、操作、目标资源和首屏创建高水位，避免分页时新插入项挤入；状态是各页读取时的当前快照，不承诺所有页同一事务快照。游标有效期 24 小时，过期明确返回 400 cursor_expired。`next_cursor=null` 表示该次分页已扫描完，受授权过滤影响，空页仍可能有下一页。

对 `listCorpora`，高水位是首屏最高可见 ID。每页返回时检查当前授权，不冻结读者集合。续页期间撤销的项不返回；新获授权的既有项只可能出现在尚未扫描且不超过高水位的区间。重启后目录 ID 集合及固定版本、内容摘要不变可续页，更换其中任一项则返回 `400 invalid_cursor`，调用方应重新读取首页。游标不是授权凭据。

`GET /api/v1/sessions` 复用 Session DTO。读取先约束 `(tenant_id,user_id)`；非空语料必须匹配仍获授权的快照 ID、版本及摘要，再排序分页。因此页项和续页位置均来自本次可见结果。`recovery_required` 是当页数据库状态，不是创建时响应或自动重开的指令。

所有源 seq、run version 通过 **十进制 int64 字符串**传递（最大 9223372036854775807），前端按 BigInt/十进制比较，不按字典序或 JavaScript Number 比较。拒绝负数、前导零、溢出和伪造范围；数字不是身份授权。

历史 after_seq 默认 `"0"`，排他读取。limit 默认 100、最大 500，限制**扫描的原始事件数**。响应 items 是允许展示的子集；next_seq 是已安全扫描到的位置，high_water_seq 是该次读取持久高水位；`has_more = next_seq < high_water_seq`。公开序号可跳号。所有事件被过滤时仍推进 next_seq；不能以 items 为空停止读取。普通聊天不裁剪持久历史；超高水位游标是 400 cursor_out_of_range，不是静默回退。

**业务归档（v7，默认关闭）。** 归属校验优先，非本人返回 404。已归档业务会话的 `/events` 和 `/stream` 握手对合法游标（包括 0、旧检查点及原 head）返回 `410 evidence_expired`，超过原 head 仍为 `400 cursor_out_of_range`。已建立的流发送一次无 id 的 `stream_error`（`error.code=evidence_expired`）后关闭。EventSource 握手失败时通过历史 GET 判别。过期后停止重连、移除正文与预览，重新查询任务和授权卡片，不沿用旧补问版本。

历史过期不改变任务版本、区间或记录用量。已受理的相同请求在资源可见时仍可幂等重放；归档空会话不再接受首次提交。整轮退役后详情返回 404，旧创建键在去重期内同指纹返回 404、不同指纹返回 409。私有准备依据不属于公开 API。

### SSE 帧

帧类型由 OpenAPI `x-sse-frames` 定义：

| event | data | id / 语义 |
|---|---|---|
| content | PublicEvent | `{session_id}:{seq}`；与历史共用投影 |
| checkpoint | `{next_seq}` | `{session_id}:{next_seq}`；推进被过滤事件的扫描位置，不携带正文 |
| run_state | Run | 不写 id；客户端按 run ID/version 取较新快照 |
| reply_delta | `{session_id,run_id,after_seq,reset,text}` | 无 id。按本次模型调用前的持久序号、会话和任务区分预览。首次或重连时 `reset=true` 替换成当前全文，后续追加文本。超过此序号的持久事件优先，取消或失败时丢弃预览。 |
| run_sync | `{session_id,refresh_runs:true}` | 不写 id；连接/重连时分页 GET runs，恢复全部当前状态 |
| stream_error | ErrorEnvelope | 不写 id；响应开始后的安全错误，随后断开 |

Last-Event-ID 必须与请求 sid 一致；存在时优先于 after_seq，但两者格式都要合法。初次连接也可以使用完整的会话绑定 header；无 header 时用 query 游标。run_state 不修改内容 Last-Event-ID。快照流覆盖有界活跃任务和最新终态；不是所有旧终态和中间状态的完整 SSE 重放，run_sync + 分页 runs 用于刷新恢复。

监听/追赶先建立再读取，NOTIFY 仅唤醒，共享有界会话追赶器与定时补偿闭合通知遗漏/补发窗口。缓存只放已提交且已安全投影的内容，不是第二份模型历史。慢客户端断开，浏览器断线不取消任务；每次写/flush 有期限，不能短全局 WriteTimeout 截断正常 SSE。长连接仍需会话有效期/授权撤销检查，失效后关闭。

**不可晚发布已经 checkpoint 越过的事件。** `session/end` 写入时，执行资源可能尚未关闭、平台终态尚未确认。扫描到这种待确认结束事件，游标停在它之前，等待 run 终态事务通知/定时追赶，而不是先把它过滤、推进再补出内容。finalized 后用本次区间与终态投影一次；无完整结束事件的 interrupted 仅靠 run_state/runs 查询解释，不能伪造内核事件。等待要有界退避，不能 has_more 紧循环。

## 5. 白名单与数据安全

PublicEvent 仅含 seq、ts、run_id、type、data。原始 Event.Data 不得直接序列化；schema 中所有公开对象默认拒绝额外字段。只公开：用户正文、action 正文和受控工具调用元信息、工具结果状态/分类、受控 assistant/error、轮次进度与确认后的 session/end 投影。

`session/start`、system/prompt、policy/decision、context/compacted 过滤。当前用户已授权的私有会话可以投影 `assistant/message` 的 thinking 正文，字段严格限制为 phase/content，且不包含 usage 或工具调用。工具 name 从 Web 注册白名单映射（read_file/grep/glob）；未知名称展示 unknown，不透传不受控名字。工具调用仅 call_id/name/requested，requested 不表示已执行。tool/result 默认不展示 output、duration_ms、原始参数或内部错误文本；`artifact:<runID>/<name>` 引用本身不授予下载权限。

**取回附件：** `GET /api/v1/runs/{rid}/artifacts/{name}`。名称仅限 `output_000001.txt` 至 `output_000032.txt`。每次按当前身份检查任务已领取且处于合法终态，再比对会话固定的语料版本、摘要与当前授权。仅返回已登记、封存且未过期的输出；无记录、未领取、未封存、过期或撤权返回 404，授权快照不匹配返回 409。已登记文件与磁盘证据不符不是普通 404，应停止接入并保留现场。

成功响应是完整原始字节（最多 32 MiB），`application/octet-stream`、`Content-Disposition: attachment`、`no-store`、`nosniff`。不接受查询参数、不分页，忽略 Range。无清单、公开链接、宿主路径或 `trace.json` 接口。读盘后、发送前再检查一次 grant；撤权不会收回已经交付的字节。

用户/模型正文仍可能含用户主动输入或模型复述的信息；契约不宣称靠字符串脱敏杜绝所有敏感信息。前端按纯文本或经安全处理的 Markdown 渲染，不信任 HTML。私有源目录、策略和提示不能通过内部元数据主动泄露。

## 6. run 区间、用量与预算

平台记录实例 ID、部署 ID、启动代次、before/start/end seq；只向 API 返回安全区间，不返回实例信息。创建会话初始化 session/start 不算 run 调用。领取后，在会话唯一执行权内、引擎写入前取 before_seq=n；首条本次事件 start_seq=n+1，end_seq 始终是本次已确认提交前缀末尾。queued/未执行的队列取消三个值均 null；领取但还没事件时 before 已知、start/end 为空，不能伪造边界。

同一会话多个 run 的区间不重叠；同会话只允许一个有效写入者。平台适配器构造时绑定当前 run，事件追加、seq 分配、区间和 version 更新同事务；run ID/用户/NOTIFY 不进入内核事件或 Append 签名。不使用会回滚跳号的数据库 sequence 产生内核 seq。

单次已记录用量仅对 `[start_seq,end_seq]` 内 assistant/message.usage 求和，含 thinking 与 action，忽略所有 session/end 累计快照；不拿 Result.Usage 或 Session.Usage 当本次值。无有效 usage 时 completeness=unknown、计数为 null；有可累加 usage 时为 partial（包括明确记录的零），**永远不称完整上游账单**。摘要、失败调用等可能无 usage；负数/累加溢出是数据错误，不能替换为零，超过公开安全整数范围不能无损返回时拒绝投影。

两个连续 run 的例子见案例文件：第一段 10/3、第二段 7/2，第二段不能返回累计 17/5，即使 session/end 快照为 17/5。I8 保证的是已记录值可落回源区间，未知上游消耗不冒充事件派生事实。

Web 每次运行设置有限 maxTurns、maxTokens、maxDuration（服务器配置、用户请求不可提升）。当前内核 MaxTokens 是**会话累计**闸：已记录累计基线 B 加本次额度 Q，checked-add 后向内核传 B+Q，不直接传 Q；会话总额度存在时取更小的剩余额度，剩余额度不足拒绝调度。负数/溢出/未知账目不能用非正数“无限制”绕过预算。

这个累计闸只在调用前检查，可能被单次响应超出，不是硬性账单上限。平台主/摘要 Provider 包装器还需调用槽位、模型输出上限、在途/失败/摘要的保守预留，流式持有槽位直到关闭；无法保守界定未知消费时停止继续调用并给出 budget/执行失败。缺失 usage 不退款为零。步骤 5 验证这些规则，不使用评测 WrapProvider。

## 7. 终态、取消和重启

通用状态转换以 OpenAPI `x-run-transitions` 为准。唯一的队列特例见 `x-business-queue-expiry`：仅受信队列可在业务绝对截止时间到达后将未领取的业务任务置为 `failed / duration_budget`。取消与过期按先提交的终态为准，普通聊天不适用。version 初始 1，状态/区间/已记录用量的可观察变化同事务递增；重复取消/只读 GET 不递增。终态不可覆写，写入关闭后才冻结最终区间/用量。

| 条件（必须属于本次区间/执行器） | 状态 / 原因 |
|---|---|
| 有本次正常 model_stopped 结束记录，资源关闭和区间持久确认成功，无未解释执行失败 | succeeded / model_stopped |
| 本次轮数耗尽且结束记录可解释 | failed / max_turns |
| token/墙钟预算终止且完成收尾 | failed / token_budget 或 duration_budget；无法细分时 budget |
| 本次执行失败已解释，结束记录/区间确认并关闭成功 | failed / execution_error |
| queued 被取消，未领取/调用 | canceled / user_canceled，无事件区间 |
| 业务任务仍在排队时到达根截止时间 | failed / duration_budget，`started_at` 与三个序号均为 null，用量 unknown，无 `session/end` 或业务结果 |
| 取消请求持久化，执行仍未停止 | cancel_requested，reason=null，不允许下一任务执行 |
| 明确用户取消已停止、关闭、确认前缀并提交终态 | canceled / user_canceled；可以没有正常 session/end，但不得伪造 |
| 执行者退出，确认旧进程已停止但无完整结束 | interrupted / executor_lost |
| 完整结束/持久区间或资源关闭无法确认 | interrupted / persistence_unconfirmed；无法持久化时先停止服务，不给成功 ACK |

正常结束必须有本次区间末尾相邻、同原因的 turn/end + session/end。内核轮边界另有两种有限解释：turn/end(continue) + session/end(max_turns) 要求可信执行器明确观察到 ErrMaxTurnsExceeded 且没有冲突预算原因；turn/end(continue) + session/end(budget) 要求可信执行失败及合法预算原因。两种都必须属于本次确认区间、执行已停止、资源关闭已确认，只能映射 failed，不得映射 succeeded，不改写原事件。只有 session/end、旧 run 的 turn/end、缺号或其他原因不一致仍不能证明完整结束。可信控制证据不是 HTTP 输入字段；轮边界解释及真实 harness max_turns/token_budget 已通过用户最新 Go 回归；随后再授权/共享读工具增量已由用户另行通过格式化、四包专项及全量 test/race/vet/diff/status（新增 14 PASS、1 PG SKIP），不等于生产/真实数据库验收，详细状态见持久任务文档。

平台 TraceAllocator 新增的资源 capability、文件清单和封存时间不进入公开 DTO/OpenAPI，也不作为 run 终态事实源；清理必须另行确认权威终态及旧执行停止。该组件已由用户完成三文件格式化、三包专项及全量 test/race/vet/diff/status，新增 12 项测试全部 PASS；未接入旧 harness/Registry 写入或实际 HTTP，不算真实 PostgreSQL或进程重启验收，503 保持；详见 [步骤 5 中央记录](web-durable-runs.md)。此后通用 TraceOutput/SpillOutput hooks 及 9 项测试按设计约束 §9.3 落盘但尚未验证/生产接入；它们不是新 HTTP 字段，有限产物引用目前不表示已有 Web 下载/分页 API，内部错误仍不得透传浏览器。

Run 返回 nil error **不足以成功**；不能用上一段 session/end 解释本次。资源关闭失败或必要结束记录缺失不能标 succeeded。取消/完成竞争用数据库条件转换：完成先确认则迟到取消返回原终态；取消请求先记录后仍可能被已确认正常完成赢得终态，不把 cancel_requested 解释为必将 canceled。预算取消不能被伪装成用户取消。

启动取得固定部署的单实例排他许可并生成唯一代次；许可仅防止重叠启动，不是故障接管租约。确认旧进程已停止后，保留 queued，仅将本部署可确认旧归属的 running/cancel_requested 转 interrupted，并与会话 recovery_required 原子提交；未知归属不擅自改写。失去许可立刻停止调度、取消执行；无法确认执行已停止则拒绝新实例运行，不能仅凭数据库连接断开认为旧进程已死。

中断会话不接受新 run，也不调度已有 queued；查询和取消仍可用。DeriveMessages 补的“未执行”只保证消息配对，不能证明工具没有副作用。重开规则见 §2；不在原会话静默续跑、自动重试或复制对话。不支持多副本、重叠滚动部署、自动跨主机接管。

通用输出扩展最新验证（2026-12-07）：用户另行完成五文件 gofmt、四包专项及全量 test/race/vet/diff/status；助手核验 brwv1gd7f.txt，新增 tools 4/harness 5 共 9 项全部 PASS。TraceOutput/SpillOutput 是外部资源 hook，不是 HTTP 字段；有限引用不代表已有 Web 分页/下载 API，capability/token/清单不进入 DTO，内部错误不透传浏览器。明确关闭真实 PG，完整生产装配未完成，503 保持；详见 [步骤 5 中央记录](web-durable-runs.md)。

平台产物适配最新状态（2026-12-07）：Artifacts/WithArtifacts/Executor opt-in 输出接入已由用户独立完成六文件 gofmt、三包专项及全量 test/race/vet/diff/status；助手核验 bd2z2uesf.txt，新增 12 项顶层测试全部 PASS（含绑定前故障子场景），部分其他包缓存。真实 PG 显式关闭，不算 SQL/实际 Web 验收；结果独立覆盖本批，不沿用上一批通用 hooks 的 9 PASS。固定 `artifact:<runID>/output_000001.txt` 仅是确认保存后的模型历史引用，当前不存在授权产物分页/下载接口；不新增 operation/DTO 字段，不提供 host path 或 capability token，也不扩大 read_file 权限。新 trace 私有文件只派生本 run 确认事件区间，不公开整个 session Span。实际生产 lifecycle 尚未选择/装配新入口，503 保持；错误/额度/迟到 ACK 的停服务语义及资源收尾证据见 [步骤 5 中央记录](web-durable-runs.md)。

## 8. 本步验证与后续交付

静态测试使用 Go 标准库，检查 JSON 解析、引用、23 个 operation 的基本结构、认证/CSRF/幂等声明、Schema 案例、int64 字符串、枚举与终态原因映射、两个 run 的声明式用量例子、SSE frame 定义和公开字段白名单。它实现的是当前契约使用到的 Schema 子集，**不替代标准 OpenAPI 3.1 元 Schema 校验，也不测试 HTTP/投影/调度实现**。

后续 HTTP 验收案例包括 ownership、目录拒绝、内字段过滤、幂等竞争、恢复阻断与重开失败，保存在案例文件。步骤 3/5/6 必须将其变为真实实现测试，不能把本步 Schema 通过当作隔离或恢复通过。

标准校验入口已编写：[scripts/web-contract-check.sh](../scripts/web-contract-check.sh)。它使用独立 Python 环境中的 `openapi-spec-validator==0.7.2` 做标准 OpenAPI 3.1 校验，并严格拒绝重复 JSON 字段和非本地引用；Go 测试继续验证案例及项目特有语义。不安装依赖、不启动服务、不暂存或提交；仅格式化本步 `docs/web_contract_test.go`。该开发依赖不进入 Go/runtime，固定了直接校验器版本，但未锁定所有传递依赖；当前宿主机独立 Python 环境的安装与执行已验证，其他环境兼容性不作承诺。

复现命令（在项目根目录）：

```bash
check_env=$(mktemp -d "${TMPDIR:-/tmp}/claw-web-contract.XXXXXX")
python3 -I -m venv "$check_env"
"$check_env/bin/python" -I -m pip install -r requirements-web-contract.txt
bash -n scripts/web-contract-check.sh
bash scripts/web-contract-check.sh --python "$check_env/bin/python"
```

默认执行标准 OpenAPI 校验、Go 契约检查、全量 test/race/vet 和本步相关已跟踪差异的格式检查；失败即停止。`--contract-only` 可用于快速定位契约问题，但跳过全量 Go 回归，不能据此勾选阶段验收。新建虚拟环境保留，不自动删除或修改既有 Python 环境；依赖安装仍需网络，TLS 校验不关闭。

### 2026-12-06 静态验收记录

用户在本会话执行独立环境安装与完整验证命令；后台任务 `bui64lky8` 完成，完整输出退出码为 **0**。实际通过：

- 独立 Python 环境安装 `openapi-spec-validator==0.7.2`。
- `bash -n scripts/web-contract-check.sh` 与脚本完整执行。
- 标准 OpenAPI 3.1 校验及契约/案例文件严格 JSON 解析。
- 格式化契约测试，执行 `go test ./docs -count=1`。
- `go test ./...`、`go test -race ./...`、`go vet ./...`。
- 本步相关已跟踪差异的 `git diff --check`（本次记录更新后仍需提交前检查，不替代暂存区审查）。

这是契约静态验收及既有 Go 回归证据，不代表新 HTTP 服务、数据库适配、隔离、调度、恢复、SSE、浏览器或真实模型验收。PostgreSQL 的安装验收单独记录。

先前用户提供的 Git 状态为 main、暂存区空、四项待提交；本次提交前的历史/最新差异查询仍被自动权限评估服务不可用阻断，尚未创建分支、暂存、提交或推送。既有契约文件不在先前未提交清单中，不能据此推断其验收或远端提交情况。每步验收后单独提交推送，本次补齐改动推送完成前不进入步骤 2；Docker/MySQL/PostgreSQL 安装改动不混入本步提交。
