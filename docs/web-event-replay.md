# 第 6 步：事件历史与实时重放

[第六步交付回顾：做了什么、为什么这样做、用户得到什么](web-event-replay-explained.md)。

**2026-12-09 进度：分页历史、会话任务列表和实时 SSE 已接通。** 历史入口是 `GET /api/v1/sessions/{sid}/events`。例如 `?after_seq=0&limit=5` 最多扫描五条持久事件，不保证显示五项。登录者只能读取自己的会话；有语料时必须仍可使用该会话固定的快照。`GET /api/v1/sessions/{sid}/runs` 也已开放，供断线后刷新当前任务；`GET /api/v1/sessions/{sid}/stream` 在同一连接上交付公开内容与状态。第六步结束时，语料列表、会话列表仍为 503；语料列表随后在[第七步首批](web-workspace-ui.md)开放。接口字段沿用 [Web API 契约](web-api-contract.md)和 [OpenAPI](web-openapi.json)，没有新增数据库表、内核事件或第二份会话历史。

## 读一页时发生什么

1. [HTTP 入口](../cmd/web/history.go)在身份、归属与参数检查后取得读取名额，并检查当前语料授权。没有当前授权或找不到匹配快照时不返回历史。服务实例同时最多两个历史页读取/发送，不排队。
2. [PostgreSQL 读取](../internal/platform/storage/history.go)在同一个只读可重复读事务内取得本人会话的高水位、连续源事件及所需的 run 终态。每页默认 100、最大 500 条；先看长度，对本页源 payload 总量限 32 MiB，必要时返回较短的连续页。单条即超限则拒绝，不截断、不跳过。终态用量另用既有 `runUsage` 扫描该 run 区间；上述字节数不是整个查询或进程内存上限。
3. [投影](../internal/platform/replay/project.go)仅构造公开字段：用户／行动正文、受控工具元信息、轮次进度、固定错误提示、经确认的结束状态。不转发系统提示、思考正文、工具参数／输出、原始错误或 `session/end` 的会话累计用量。未知事件不公开。过长或非简单标识的调用 ID 转为稳定摘要，调用与结果仍可关联。用户／行动正文原样属于公开内容，并不作任意敏感字符串脱敏保证。
4. [游标](../internal/platform/replay/page.go)按已安全扫描的源序号推进。若第 1 条是私有初始化事件，`limit=1` 可以返回 `items=[]`、`next_seq="1"`、`has_more=true`；下一页用 `1`，不能因空页退出。超出高水位返回 `400 cursor_out_of_range`。已落盘的 `session/end` 若还未确认终态，游标停在它之前，返回 `Retry-After: 1`；客户端稍后用同一 `next_seq` 再读，不紧循环。不为缺少结束事件的中断任务编造内容。
5. 事务结束后才编码并发送，再查一次授权，设置 30 秒写入期限；慢客户端不占数据库连接。读失败不伪造成功空页。

## 已验证与未验证

- 投影和 HTTP 单测覆盖公开字段、过滤后空页、int64 游标、无效数据、结束屏障、过载，以及读取中撤权后不发送。
- `TestPostgresHistoryPage` 在真实的隔离测试 schema 验证两个 run 的用量没有混算、待确认结束不前移、终态只返回本次区间用量、其他身份不能探测高水位，缺失源事件不返回部分成功。首次未设置 DSN 的运行跳过；随后启用项目测试库单独运行通过。
- `TestPostgresWebOutputProcess` 用实际 Web 二进制、真实 PostgreSQL 和回环模拟模型测试：初始化空页仍推进；从下一页读到工具状态、行动回复和终态，没有泄露工具参数和原文输出；越界游标 400、同租户另一用户 404。该用例继续验证原有附件和重启场景。本批启用上述测试后，全量 `go test -count=1 ./...`、`go test -race -count=1 ./...` 和 `go vet ./...` 通过。

## 6B 共享内容追赶器

两个浏览器窗口跟看同一任务，不需要各自轮询整段历史。[追赶器](../internal/platform/eventstream/hub.go)先登记订阅，再从该连接的排他游标读取。相同租户、用户和会话才可共享读取与缓存。落后连接只取自己缺的区间，缓存没有时按原游标读库，不跳到最新位置；一个连接不再取下一页，其他连接仍能前进。最后一个订阅退出会取消该组读取，旧读取实际退出前不启动同组替代者。

- **推进依据：**只接收 6A 的公开页。`content` 保持原序号；页尾还有已过滤行才补 `checkpoint`。不缓存原始事件，不越过待确认的 `session/end`。唤醒只传会话 ID，不能创建订阅或推进游标；50 毫秒合并唤醒，每 2 秒对等待新内容的游标补读。没人请求下一页时不查库。
- **资源上限：**每个 Hub 最多 16 组、64 个订阅、每组 8 个；同时最多 2 个读取／编码操作，每次最多扫描 32 条源事件。每组只缓存一个编码正文合计不超过 512 KiB 的区间；大页可交给当前请求但不进入共享缓存。此值不含在途页、客户端正在写的批次或 Go 对象开销，不是进程 RSS 上限。
- **验证：**[组件测试](../internal/platform/eventstream/hub_test.go)和[帧测试](../internal/platform/eventstream/batch_test.go)共 7 项，`-race -count=20` 通过，覆盖并发共享、不同身份和会话、补发、屏障、漏唤醒、慢读者与资源收尾。首次 race 暴露测试读取计数器没有同步；改用原子计数后重跑通过。[真实 PostgreSQL 专项](../internal/platform/storage/eventstream_integration_test.go)用隔离 schema 验证私有初始化只推进游标、另一个用户不能命中缓存、终态确认后才交付结束事件，并从断开前的游标补回；`-race -count=3` 三次通过。启用 PG 与既有 Web 进程用例后，全量 `go test -count=1 ./...`、`go test -race -count=1 ./...`、`go vet ./...` 通过。

上述首批验证使用手动唤醒，不是 `LISTEN/NOTIFY` 验收；以下为随后启用数据库通知的独立实测。

## PostgreSQL 事务通知与断线补读

- **什么时候唤醒：**在写入事件、创建任务或更新任务版本的原事务内，由 [v3 触发器](../internal/platform/storage/migrations/003.sql)发送会话 ID。事务回滚不会交付通知，同事务的相同通知会合并。任务确认终态即使没有新增内容事件，也能唤醒停在 `session/end` 前的读者。通知没有正文、身份、凭证或可直接推进的游标，不能代替授权读取。
- **断线怎么办：**每个 Web 实例的[监听器](../internal/platform/storage/replay_listener.go)从现有 12 个连接名额借用 1 个，不为每条浏览器连接建数据库监听，不持有事务。连接断开后丢弃该物理连接，按 250 毫秒至 5 秒退避重连；每次 `LISTEN` 成功均唤醒已有会话重新检查。断线期间仍能按原游标定时读库。关停等待监听器和共享读取实际退出，再关闭连接池。频道按 schema 区分，但不是权限边界。
- **通知批次的升级要求：**该批二进制只接受 schema v3（本页后续的状态读取批次要求 v4）。既有 v2 应停旧实例后显式调用存储层 `DB.Migrate`，使用已有的专用 schema；普通 Web 启动只检查版本。不要单独执行带模板占位符的 SQL。迁移不重写历史事件，不新增 outbox。本次只在测试夹具创建的隔离 schema 验证，未迁移现有业务库。
- **验证：**[真实 PG 专项](../internal/platform/storage/replay_listener_integration_test.go)核验回滚不通知、同事务通知合并、错误频道或无效载荷不唤醒、v2 存量会话升级后仍可读。仅让测试监听连接因空闲超时断开，保留数据库与写入者；在没有监听连接时提交的事件由定时读取补回，新连接恢复后又收到后续事务通知。[共享重放专项](../internal/platform/storage/eventstream_integration_test.go)已改走真实通知，确认终态才交付结束事件。以上四项 PG 测试及授权／收尾两项 Web 测试均在 `-race -count=3` 下通过。实际 Web 子进程回归、启用 PG 和进程用例的全量 `go test -count=1 ./...`、`go test -race -count=1 ./...`、`go vet ./...` 均通过。

## 断线后刷新任务列表

`GET /api/v1/sessions/{sid}/runs` 返回当前任务快照；不要重新提交 prompt，也不要将列表游标传给 `/events`。例如首次取 `?limit=1`，将返回的 `next_cursor` 原样作为下一次的 `cursor`，直至其值为 `null`。默认每页 50 条，最多 100 条。要看首页之后新建的任务，重新从无游标的首页开始。

- [数据库分页](../internal/platform/storage/run_list.go)按 `(created_at,id)` 降序，固定首页的创建高水位；同一会话的新任务在持锁接收时取得严格递增的创建时间。旧分页不会混入新任务，后续页仍可反映取消等新状态。单页在只读快照内核对归属；已领取任务的 `recorded_usage` 仍从该任务的持久区间核算。页长不限制这些区间的总事件数，不能把任务列表当成高频状态推送器。
- [HTTP 读取](../cmd/web/run_list.go)与历史页共享两个并发名额，读取前和发送前核对当前固定语料授权。[签名游标](../cmd/web/run_cursor.go)绑定身份、操作、会话、高水位、最后一项和首次过期时间；续页不续期。越权资源返回 404，有权资源使用错误游标返回 `400 invalid_cursor`，24 小时到期返回 `400 cursor_expired`。私有 `state/list-cursor.key` 与登录凭据独立，重启保留；既有文件不安全或长度不符时拒绝启动，不覆盖。
- [真实 PG 测试](../internal/platform/storage/run_list_integration_test.go)覆盖同创建时间的分页、时钟落后时接收新任务、翻页期间排队取消、恢复阻断下 queued 仍可见，以及内容高水位不动。该测试与两项 HTTP／游标单测均在 `-race -count=3` 下通过。[实际 Web 子进程](../internal/platform/storage/output_process_test.go)验证重新登录后可跨重启续页，分页终态与单任务查询（含部分用量）逐字节一致，另一个用户不能读取，同一用户也不能跨会话复用游标。启用真实 PG、进程测试与回环模拟模型的全量 test/race 和 vet 通过；未调用真实供应商。

## 独立任务状态订阅（内部组件）

- [订阅](../internal/platform/eventstream/state.go)的第一次状态读取只返回 `run_sync`，提示客户端分页刷新任务。后续 `run_state` 是公开 `Run`，每个订阅按任务 ID 和 int64 版本去重。两种帧均没有 SSE `id`，不改变内容游标。如果先前可见的任务已离开窗口，再提示刷新列表，不编造缺失的中间状态。
- [数据库窗口](../internal/platform/storage/run_window.go)最多选 16 个活跃任务（优先正在执行或取消中的任务，其余按队列先后），另选按完成时间倒序的 8 个终态。未变版本只返回标识、复用同一身份和会话的已投影状态；新版本在同一只读事务按原区间核算用量。窗口大小限制任务数，不限制单个已变任务的区间长度。
- 状态与内容共用组、订阅和 2 个读取名额；同组各连接共享状态读取，各自记已收到的版本。两条读取路径独立处理唤醒；没有待取状态的连接就不读状态库。不同身份不共享缓存，入缓存前复查 grant。关闭时等两个读取协程都退出。
- **升级到 v4：**[迁移 004](../internal/platform/storage/migrations/004.sql)只增加队列和最近终态的两个部分索引，不建事件表或 outbox。既有 v2/v3 应停实例后显式执行 `DB.Migrate`，正常启动不迁移。仅在测试夹具的隔离 schema 验证两种升级路径，未改业务库。
- **验证：**[状态组件](../internal/platform/eventstream/state_test.go)三项专项 `-race -count=20` 通过，覆盖重复唤醒、漏通知、数字版本 9→10、慢读者、错误快照和实际退出。[真实 PG](../internal/platform/storage/run_window_integration_test.go)验证取消只改对应任务版本、内容不前进、重订阅刷新、跨用户拒绝、窗口排序及未变版本不重扫用量。上述 PG 用例、撤权复查和两个显式升级用例均 `-race -count=3` 通过。启用 PG 与实际 Web 子进程回归的全量 `go test`、`go test -race`、`go vet` 通过；这不是浏览器 SSE 验收。

## 会话 HTTP 流

- **首次连接或重连：**[处理器](../cmd/web/session_stream.go)先查登录、归属和固定语料授权，再登记订阅并读取第一批内容。越界游标在 SSE 开始前返回 JSON `400 cursor_out_of_range`。首帧总是无 `id` 的 `run_sync`，客户端应分页刷新任务。只有 `content` 和 `checkpoint` 携带 `{sid}:{seq}`。重连以客户端最后收到的 `Last-Event-ID` 为准，不能使用服务端已预取的页尾；无需重新提交任务。
- **写出与退出：**每个连接在发送每个数据帧前复验原登录与固定快照的当前授权（共享缓存命中也不例外），不跨网络写入持有授权锁或数据库事务。每 2 秒复验空闲连接，到登录过期时间主动关闭；正常心跳是 15 秒一次的注释。撤权不会收回已经写出的字节。每帧写入和 flush 共用 5 秒期限；业务读取/授权失败可发无 `id` 的安全 `stream_error` 后关闭，网络写失败直接中止，不追加不完整的帧。
- **连接额度：**单实例网络连接最多 64 条，每租户 16 条，每用户 8 条，不排队。主体超额返回 `429`，全局或共享组暂不可用返回 `503`，都带 `Retry-After`。网络名额持有到最后的写入和该连接的取数协程退出；内容与状态各最多一批在途，在帧边界交替发送。断线只移除订阅，不取消持久任务。
- **证据：**[HTTP 专项](../cmd/web/session_stream_test.go)在回环连接验证响应前拒绝、首帧、重连补发、结束屏障、排队取消不动内容 `id`、过期/登出/撤权、连接限额与关停。慢读者测试观察到服务端真实写超时和名额释放，另一连接仍能接收状态。[实际 Web 进程测试](../internal/platform/storage/stream_process_test.go)使用 PostgreSQL 隔离 schema 和回环模型，观察到排队任务从 v1 到取消 v2、分页内容逐字节未变；中途断开按最后收到的 `id` 重连，后续内容逐项与授权历史相同，包含已确认的结束事件。六项新传输测试 `go test -race -count=3 -run '^TestSessionStream' ./cmd/web` 通过。启用真实测试 PG、`CLAW_WEB_PROCESS_TEST=1` 和 `GOPROXY=off` 后，全量 `go test -count=1 ./...`、`go test -race -count=1 ./...`、`go vet ./...` 均通过；子进程由普通 `go build` 构建。以上是 HTTP 客户端证据，不是浏览器、生产并发容量或真实供应商验收。
