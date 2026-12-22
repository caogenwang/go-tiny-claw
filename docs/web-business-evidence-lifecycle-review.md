# Web 只读业务：证据生命周期评审

2026-12-22，评审基线为 PostgreSQL schema v6。**仍然禁止直接按事件时间删除行。** [v7](../internal/platform/storage/migrations/007.sql) 实现了按完整业务轮次归档、回收热配额及私有准备快照。下文第一节保留原始问题；其余说明针对独立 PostgreSQL 和合成 Mock 数据，不代表生产保留政策。

**启用与停用。** 归档由 v7 引入，当前程序要求显式迁移至 v9。迁移不清理任何数据，旧结果不补造私有快照。`runtime.business_archive` 默认 `false`，仅允许在 `runtime.business_mock=true` 时打开。打开后[后台任务](../cmd/web/runtime.go)每 5 秒尝试推进一轮；关闭后仍可读已归档任务，但不再推进归档、退役或任务去重键回收。停用不会还原原始证据。不要让旧版程序连接升级后的库。

**处理异常。** 归档遇错暂停，核对数据库中的归档标记、用量、原始区间、分配和配额后再重启清理。不能根据超时认定回滚，也不能重放模型。若需恢复原始数据，应使用此前独立备份；未验证物理备份恢复。

## 一、v6 评审发现

1. **阻断：清理中间事件会使已有结果不可读。** [runUsage](../internal/platform/storage/usage.go#L39)按 `(before_seq,end_seq]` 检查连续性及 Run 归属。[详情](../internal/platform/storage/runs.go#L273)在读取结果前就会失败，列表及新连接的状态窗口同样受影响。[HistoryPage](../internal/platform/storage/history.go#L51)先扫描原始行，单改用量没有用。[完成校验](../internal/platform/storage/completion.go#L105)还依赖同一检查，不能把缺行解释成已归档。
2. **阻断：清事件不能恢复新增能力。** [创建配额](../internal/platform/storage/business_admission.go#L117)统计预算行，空会话创建时已预留。即使没有 Run 也能耗尽主体 48、实例 64。预算被 [Run、创建记录及跨会话草稿](../internal/platform/storage/migrations/006.sql#L79)引用，删预算会违反外键；放开计数而不限制归档存量又会失去持久容量上限。
3. **阻断写操作：展示数据不足以重建可信载荷。** [酒店投影](../cmd/web/business_hotel.go#L275)缺完整查询、报价 ID 和容量，[报销投影](../cmd/web/business_expense.go#L135)不含完整 Scope。不得从网页、模型文本或金额反推经核验的输入。旧结果没有可信冻结记录时只能查看。
4. **高：过期可能造成持续重连或误报空历史。** `after_seq == head` 时[无需扫描任何行](../internal/platform/storage/history.go#L93)；而 [EventSource](../cmd/web/ui/workspace.js#L472) 对多数错误安排重连，浏览器 `onerror` 不能直接读 HTTP 错误正文。必须显式区分过期、权限变化、游标越界、确实损坏和暂不可用。
5. **高：旧键和草稿可能恢复写入资格。** [创建重放](../internal/platform/storage/business_admission.go#L97)依赖会话行，[受理重放](../internal/platform/storage/business_admission.go#L212)依赖原 Run。空会话的 `accepted_at` 为 NULL；若只排除计数，不封闭首次受理和草稿消费，旧会话仍可能执行。

**实测依据。** `bash scripts/web-business-e2e.sh` 中的 [TestPostgresBusinessEvidenceGap](../internal/platform/storage/business_evidence_integration_test.go#L16) 在独立随机 schema 以视图遮蔽 seq 2，保留末尾 `turn/end`、`session/end` 及原表。活动任务 `FinalizeBusinessRun` 拒绝不完整区间，恢复可见后才可完成。终态后分别在完整、遮蔽、恢复条件下调用 `GetRun`、`GetRunDetail`、`ListRuns`、`RunWindow`（空 known）、`HistoryPage`（从 0）及 `RunUsage`。遮蔽时六处均返回 `session.ErrCorrupt`；恢复后均可读，无用量仍为 `unknown` 和两个 null。三次新增均因主体满额返回 `ErrQuota`。这是无归档标记的反例，不是清理成功验收或 HTTP 状态码实测。

## 二、v7 时间与数据边界

数据库时间达到期限后才有资格被扫描。访问和重放不延期；对外行为以对应事务提交为界。清理关闭、存在积压、冷容量不足或安全检查未通过时，实际保留可能更久。SQL 删除不表示备份或存储介质已擦除。

| 对象 | 期限与起算 | 到期后的行为 |
| --- | --- | --- |
| 从未受理的空会话 | 创建起 24 小时 | 持锁重查无 Run、无受理记录、仅初始化事件；封闭首次提交并释放热配额。若受理先提交，切换到完整会话策略 |
| 原始事件、模型候选、工具回执、未消费草稿 | 本轮所有 Run 终态后，以最晚 `finished_at` 起 24 小时 | 草稿失效，停止原始历史回放；仅在核验、固化与安全条件满足后清理。未解决的恢复问题单独保留，不能以年龄代替核对 |
| 公开历史 | 用户正文随原始事件到期；任务状态、父子关系、结果、区间和用量自同一终态起 7 天 | 正文过期仍可查授权卡片，卡片到期后从列表移除，详情对所有主体均为 404。不得从 `web_runs.prompt` 恢复正文 |
| 创建与受理幂等 | 各自成功起至少 24 小时，且在资源可见期内继续保留 | 保留期内同主体同键同指纹重放原 201/202，异指纹冲突。资源关闭后仅返回原引用或过期错误，不重新排队；保留最小去重记录至关闭后 30 天 |
| 退役创建键 | 整轮退役起 720 小时 | 仅保留主体、部署、原会话 ID、键、指纹和截止时间。同指纹返回 404、异指纹返回 409；回收后再用同键只能创建新会话。受理键绑定旧会话，不单独迁出 |

所有读取和重放先验身份、归属；变更操作另验 Origin 与 CSRF。卡片仍经 [readBusinessResult](../internal/platform/storage/business_results.go#L205) 比较当前授权及冻结的资源、规则和授权版本。撤权或再授权不能恢复旧卡片，返回 `unavailable/authorization_changed`；归档不保存可跳过该检查的响应缓存。

## 三、存储与失败恢复

1. [ArchiveBusiness](../internal/platform/storage/business_archive.go) 只处理本部署的业务预算。旧行默认未归档，普通聊天不参与。每个事务最多推进一个会话，父子同进退，同时回收已到期的退役键。尚无独立的只读预检报告。
2. 沿用 `queue_guard → session → run` 锁序，按固定顺序锁定父子，重查部署、主体、阶段、终态、区间拼接与 head。拒绝排队、运行、取消中、`recovery_required`、未释放分配、未确认提交或外部意图仍依赖原始证据的会话。活动子任务阻止归档已完成的父任务。草稿消费与归档须在同一锁序下互斥。
3. 归档前从原始区间核对序号、归属、事件内容、结果与父子关系。保存会话 head、Run ID/版本/阶段/终态/原因、区间、冻结授权引用、结果版本、固化时间与用量。沿用 [UsageAccumulator](../internal/platform/run/usage.go#L57)：明确报告 0 是 `partial`，没有记录是 `unknown/null`；不从累计 `session/end` 推算。无执行区间的取消或排队过期不得虚构区间。非法值、断序或归属不符阻断归档。
4. 同一事务内固化用量，保留授权所需的 `session/start` 与原 head，清掉其余事件、prompt、草稿及绑定，再复核整轮。子任务绑定以零长度 bytea 满足 v6 非空约束，不能作为 JSON 输入。热配额先过滤归档行再 `LIMIT`（主体 48、实例 64）；冷配额含退役键（主体 1920、实例 2560）。冷槽满时不删证据、不提前释放热名额。容量按记录数与字段大小约束，不是 PostgreSQL 物理磁盘配额。
5. 失败按会话和归档版本核对。提交前故障整笔回滚；ACK 不明时用新连接读取标记、全套快照、原始事件和配额。已完成则幂等结束，完整原态才可重新尝试，混合状态停清理待核对。不得重跑模型、二次释放或按目录年龄强删。卡片期满后按外键顺序清理，先迁出幂等引用，再处理跨会话草稿和结果，最后处理 Run、预算、会话及无引用分组。

## 四、读取契约

- `GetRun`、`GetRunDetail`、`ListRuns`、`RunWindow`、`RunUsage` 在同一授权快照中仅为已归档业务终态读取固化值。快照缺失、错版本或错区间仍报损坏。普通聊天、活动任务和未归档任务沿用事件；`FinalizeRun` 与 `FinalizeBusinessRun` 始终强制原始证据校验。不得以归档标记掩盖损坏。
- 历史分页及 SSE 握手先验证归属与游标。超过原 head 仍为 `400 cursor_out_of_range`；已归档且游标合法（含 0、旧检查点、恰好等于 head）返回 `410 evidence_expired`。不伪造空页、补事件或重置序号。列表分页游标的 `cursor_expired` 语义不变。
- SSE 延续 `Last-Event-ID` 的会话绑定和优先级。已建立的连接复查归档状态，过期发送一次无 id 的 `stream_error/evidence_expired` 后关闭。客户端停止重连，清掉正文、预览及补问上下文，仅重读获授权任务和卡片。握手失败或断线时用历史 GET 判别过期和撤权，再决定是否退避重连。
- 公开契约见 [OpenAPI](web-openapi.json) 和[案例](web-contract-cases.json)。旧版客户端不能处理过期时保持清理关闭。

## 五、隔离验收结果与后续边界

2026-12-22，v7 版[联合验收脚本](../scripts/web-business-e2e.sh) 在新建 PostgreSQL 17 容器中执行 21/21 项顶层测试，无跳过。时间边界通过调整测试记录模拟，未修改系统时钟。测试包的竞态检查不覆盖单独构建的 Web 进程。

- [x] [v6 升级](../internal/platform/storage/replay_listener_integration_test.go#L214)：注入 DDL 冲突后版本、校验和及表结构整体回滚。重试成功，旧聊天仍可授权；按 v6 列复制的已发布父子任务仍可查看子卡片，归档标记和私有准备依据均为空。
- [x] [归档前后](../internal/platform/storage/business_archive_integration_test.go)：父子详情、列表、状态窗口、用量、显式零与未知；无标记缺口、父子错链、快照错版均拒绝。排队取消和超时保持无事件、未知用量；活动子任务、未释放分配和待恢复会话不归档。
- [x] 并发与故障：首次受理和草稿消费分别与归档竞争；两级冷配额满时不释放热配额；主体满额后释放一席，8 个新增请求只有一个成功。覆盖事务回滚、丢失提交确认、重复扫描、退役键重放及到期后创建不同 ID 的新轮次。
- [x] [真实 Web 和 Chrome](../internal/platform/storage/business_process_test.go#L227)：在线收到一次无 id 的过期错误，正文清除且授权卡片仍可读。另用浏览器中断首次握手，暂挂实际重连至归档提交，检查真实握手和历史 GET 均为 410，随后无重连或重复 POST。关闭清理重启仍可读，撤权再授权仍不可见。HTTP 验证旧游标、越界、跨主体和退役后的 404；结果和私有快照同时移除。
- [ ] 未做独立物理备份还原或已提交迁移降级。Chrome 全局离线模拟未稳定触发已建立连接断开，实测断线范围为首次握手中断与重连，不等同于物理断网。

## 六、私有准备依据

[酒店](../cmd/web/business_hotel.go#L275)仅为已核验推荐保存查询及完整报价；[报销](../cmd/web/business_expense.go#L164)仅为可提交的预审草稿保存 Scope、金额及审批引用。宿主在授权且发布成功的同一事务保存 `preparation_v1`（上限 4096 字节），随结果退役。公开卡片、列表、SSE 均不返回该字段。旧卡片不补造。

酒店 Mock 预订（v8，默认关闭）复用 [NewBooking](../internal/travel/hotel/booking.go#L26)，在准备、确认、首次提交时核对报价和取消期限。确认绑定 Web 主体、快照版本和唯一意图；发送前持久化 `submission_unknown`，丢响应或重启后仅查询原意图。写意图、审计与回执独立于原始事件，聊天和模型无权推进状态。真实下单、审批和支付均不在范围。

已准备实例在源任务退役后仍可通过 API 按原酒店子任务 ID 查询。未知记录保留并计入限额，不能通过清理证据获得新的发送资格。容量、回收条件和操作契约见 [Web API](web-api-contract.md#酒店-mock-预订v8)。

## 七、v8 隔离专项（2026-12-22）

- [迁移](../internal/platform/storage/replay_listener_integration_test.go#L216)：在第二张新表注入同名冲突，第一张表、版本和校验和一同回滚。移除冲突后升级成功，原 v7 卡片和私有快照保持不变。
- [预订](../internal/platform/storage/booking_process_test.go)：Chrome 完成准备、确认和提交，重启后页面恢复不重发。六个并发 HTTP 提交只有一条回执。存储驱动模拟首次提交已落库但确认丢失，原请求不发送，重复提交和对账后仍为零回执。
- 回执写入失败时保持未知；回执已写入但本地完成失败时，重启并退役源任务后，原任务返回 404。载荷不符的回执不能推进状态，恢复原载荷后 GET 仍为未知，显式对账才返回原订单号。[完整回归状态](web-business-adapter-development-plan.md)单独记录。

## 八、v9 报销隔离专项（2026-12-22）

- [升级](../internal/platform/storage/replay_listener_integration_test.go#L218)：发送指纹表重名时，新增列、版本与校验和一同回滚。移除冲突后升级，原酒店成功记录、未知记录与回执保留，旧记录不加授权。
- [真实进程测试](../internal/platform/storage/submission_process_test.go)：两个预审各发三个并发请求，阻断本地完成事务。只有一个请求得到发送资格，账本一张回执；重启后载荷不匹配仍未知，恢复后由 Chrome 显式对账完成。另测首次进入未知后撤权，记账前复核拒绝，零回执。
- 账本写失败后退役源任务，仍能按原授权查询未知状态，撤权后均返回 404。已撤权的未知实例仍占容量，不因重授自动恢复。与任务去重不同，[报销发送指纹](web-api-contract.md#报销-mock-提交与对账v9)没有到期机制，实例回收也不释放。此策略仅用于合成 Mock 数据，不代表真实报销保留政策。
