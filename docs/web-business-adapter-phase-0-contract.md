# Web 业务适配器 · 阶段 0 契约与人工验收

**状态：阶段 0 技术探针与迁移草案，未接入运行服务。** 设计依据见[通用方案](web-business-adapter-development-plan.md)及[差旅细则](web-travel-intent-development-plan.md)；这里落实[第四轮评审](web-travel-intent-development-plan-review-4.md)的三处接缝。阶段 0 只用脚本 Provider、合成资料和隔离测试资源。现有 [OpenAPI](web-openapi.json) 仍是已实现契约；下文是增量提案，不表示接口已可用。

## 1. 阶段 1 迁移草案（待审，不执行）

字段、约束、领取与回退的细化见[阶段 1 存储评审稿](web-business-adapter-phase-1-storage-review.md)。

| 位置 | 拟新增或复用 | 约束 |
| --- | --- | --- |
| `web_sessions`、创建幂等 | 新增 `kind`（`chat` / `business`）、可空 `conversation_id`；按类型区分创建记录 | 旧行默认 `chat`，沿用 workspace journal、术语和指纹；`business` 不生成普通 journal 或挂载语料。会话、对话和主体必须同租户同用户；服务端决定类型和目录。轻量创建的结果与幂等索引同事务持久提交，不伪造普通 journal。 |
| `web_business_conversations` | 服务端生成的对话 ID、租户、用户、创建时间 | 属主复合约束及分页索引；ID 只分组，不提供授权或模型历史。普通列表默认排除业务行。 |
| `web_runs` | 新增 `mode`、`stage`、`parent_run_id`、`capability`、`capability_version`、受限 `binding`、授权版本和预算/根截止；复用 `before_seq`、`start_seq`、`end_seq` | 父子须同会话与主体，`(parent_run_id, stage)` 唯一；服务端才能派生。活跃查询有按阶段/状态的索引，不重作事件格式或计量字段。 |
| `web_business_drafts`、`web_business_results` | 草稿引用/版本/消费状态，按 Run 存公开结果（含 `schema_version`） | 草稿绑定主体、对话及能力版本；同事务条件消费。公开投影和操作权限分离，不存原始候选、OCR 或调试信息。 |
| `web_business_grants` | 主体、能力命名空间、资源键、版本绑定（差旅映射到材料、规则版本）、单调 `grant_version` 与是否撤权 | 阶段 1 建通用比较接口，阶段 2 注入合成报销授权。选单、`Resolve`、执行和发布从同一可信记录核对；正文留在精确匹配版本的 fixtures。撤权再授权不能复用版本。 |
| 业务限额和临时分配记录 | 主体/实例的持久预留，执行目录与 trace 分配权 | 创建/接受前原子预留，属主和执行代际从受信一侧写入。与普通工作区及 `TraceAllocator` 分开。临时记录安全回收后释放；阶段 0–3 的持久记录不因完成释放。 |

- **启动扫描有界。** 普通盘点按 `kind = 'chat'` 排除轻量行，保留 32 的原上限与普通创建恢复约束。业务只盘点非终态 Run（含排队项）与未回收的临时分配，以共享队列和业务分配硬上限分别限定扫描规模；不扫描、计数或逐个验证旧业务会话来决定能否启动。持久配额只用于准入，达到它仍允许重启和授权读取。使用索引及 `limit + 1` 检测活动集合异常，不吞掉归属错误或静默跳过记录。
- **固定锁序。** 终态事务按 `queue_guard → session → run → grant`，同一授权记录上验证版本后持锁至提交。撤权/改版只锁 `grant`，不在同事务访问会话/Run 写锁；若以后需要触发取消，用独立事务按标准顺序处理。撤权先提交：旧绑定不发结果；终态先提交：允许已授权的先行提交，随后读取按当前授权禁止取旧结果。
- **边界与回退。** 不包含归档、生命周期 TTL、用量快照或事件删除。阶段 1 前评审编号和 DDL，确认表约束、旧指纹、先核验再启用开关。只在获批的独立测试库演练升级/回退；关闭入口、排空或取消后再回退。旧二进制不能识别轻量行时，只能恢复独立测试库快照或做经过评审的兼容清理，不直接启动旧二进制或操作当前运行库。

## 2. 执行器接缝

```go
// 示意，均为平台内部类型，不是 HTTP DTO。
type ClaimedRun struct {
    // 保留原 Owner、SessionID、Binding、Prompt、WorkDir、Model。
    BeforeSeq int64 // 与领取事务写入现有 before_seq 的值相同。
    // 新增持久的模式/阶段、能力版本、宿主绑定与预算。
}
Finalize(ctx context.Context, claim ClaimedRun, evidence run.CompletionEvidence,
    pending *PendingBusiness) (run.Snapshot, error)
```

- `PendingBusiness` 是受信执行器提交的有界数据：绑定主体、会话、Run/执行代际和 `(before_seq, end_seq]`，业务候选仅允许已校验的 DTO / 草稿 / 派生描述，或固定的平台诊断，不携带原始事件。Harness 返回后、关闭 Session 前计算；已耗尽预计算时限不得开始第二轮计算。
- 在事务中重新验证归属、区间和 `end_seq == head`、授权、取消及队列条件；存储层用真正的关闭证据和 `Completion` 判定。只有符合条件的 `Succeeded` 才发布业务内容；其他终态不写结果。状态/绑定或提交 ACK 不可靠按现有停止领取/恢复规则处理，不生成 `unavailable` 掩盖。
- 正常工具路径不变；零工具路由，有版本的子 Run 只从可信工厂创建一次协商好的只读实例，不接受另传 `Business.Tools`。`TraceDir` 用于私有路径校验，Harness 用 `TraceOutput` 不写盘、`SpillOutput` 拒绝溢写；仍须保存真实事件。公开回放按服务端的 Run 阶段过滤，真实用户发言保留，派生提示、业务 assistant 正文与私有输出不公开。父子可以看同一轮会话，下一轮只带受信草稿。
- **阶段 1 本地规则（尚未接入队列或终态事务）。** [根预算](../internal/platform/run/business_budget.go)从首次持久接收的时间计算绝对截止，预分配互不借用的父子 token 和调用次数；子 Run 不因父 Run 的报告用量少或未知而增加额度。派生与领取都要检查截止，已到期不得启动模型；排队过期后的存储收尾仍待接入，不能补造 Harness 事件。[发布判定](../internal/platform/run/business_publication.go)只在锁内确认绑定、事件区间及 `Completion` 之后使用；它不读取授权记录、不写结果或派生 Run，也不替代授权与事务验证。

## 3. 对外增量

沿用会话创建、Runs 提交、GET 和 SSE。业务会话用 `mode: "business_auto"`，创建响应含 `conversation_id`；补问的新会话传回该分组，Run 请求只传 `prompt`、模式和适用的 `selection_ref` / `context_version`。`202` 只保证已持久接收；一次用户提交至多一个服务端子 Run。前端按 Run 状态通知重新 GET，刷新不重跑；普通默认参数、CSRF、错误与幂等规则不变。

`business_result` 是按 `kind` 区分的对象：通用 `routed.data.child_run_id` 指向已提交的子任务；明确选中的能力结果同时返回 `capability`、`capability_version`、`schema_version`；没有选中能力则省略前两项。`schema_version` 是公开投影版本，不决定调用哪个适配器。无可发布业务内容时，在可信 `Succeeded` 事务中使用不指明能力的通用提示：

```json
{"business_result":{"schema_version":1,"kind":"unavailable","data":{"reason":"authorization_changed"}}}
```

| 优先级 | `data.reason` | 触发及页面文案 |
| --- | --- | --- |
| 1 | `canceled` | 取消先于终态提交，但 `Completion` 仍为 `Succeeded`。「已取消，未生成业务结果。」 |
| 2 | `authorization_changed` | 有 `selection_ref` 但历来未授权、撤权、引用失效或绑定版本改变，统一用此原因。不区分单据存在性。「所选资料不可用，请刷新后重新选择。」完全没选单仍走 `needs_input`。 |
| 3 | `precheck_failed` | 预计算超时或未得到可靠证据。「未能核验结果，可重新发起。」不是无房或缺件。 |

`unavailable` 的 `data` 不允许其他字段；不展示业务卡片、不派生、不自动重试。读取仍须具有该 Run 的访问权；原有业务投影另重验当前业务授权。实际 `Failed` / `Interrupted` / `Canceled` 沿用既有终态和原因。阶段 1 随实现同步 `Snapshot.Validate`、OpenAPI、补充契约、案例与字段测试；不在阶段 0 修改已实现接口的规范。

## 4. 阶段 0 参数提案（仅隔离 Mock）

| 限额 | 建议测试值 | 约束 |
| --- | --- | --- |
| 普通工作区 | 32 / 实例（不变） | 不计入轻量业务会话。 |
| 业务持久会话 | 64 / 实例、48 / 主体 | 含空会话和已结束会话；至少一个测试主体可连续创建超过 32 个。对话数不超过会话数；每个会话预留最多两个 Run。这里的主体为 `(tenant_id, user_id)`。 |
| 持久载荷预算 | 4 MiB / 业务会话、256 MiB / 实例 | 这是业务序列化载荷的预留上界，不是 PostgreSQL 实际占盘量；预留包含真实事件和完成事务的空间。阶段 1 要验证最大可接受输入及真实终态能落盘且不越界，不能靠截掉事件。 |
| 并发/队列 | 沿用当前 `queue_limits` 和模型槽位 | 父子顺次运行，派生转换父任务资格；不重置根预算。 |
| 临时业务目录 | 8 组 / 实例、2 组 / 租户；每组一个 work 和一个 trace | 数字仅供隔离验证；业务不落盘 trace/spill。每组仅在停机/关闭及属主确认后释放；不借普通配额。 |

新建请求在业务持久配额满时拟用 `429` 加稳定业务错误码，不承诺等待即可恢复；安全的原请求幂等重放及授权读取不受影响。配额数值和配置上界须在阶段 1 获批前确认；阶段 0–3 如需重置，必须单独授权并仅操作合成数据测试库。

## 5. 人工验收

| 验收项 | 当前结果及边界 |
| --- | --- |
| 工具与真实 Harness | **离线通过。** [执行器探针](../internal/platform/executor/business_phase0_test.go)覆盖零工具路由、双只读工具实例、不合规的工具与参数、父子 Run 的真实事件和独立计量、下一轮不继承历史。使用脚本 Provider 与内存 Store，不是生产工具准入或 HTTP/存储路径。 |
| trace 与普通聊天 | **离线通过。** 父、子 Run 分别使用私有 trace 目录；禁写的 trace/spill 不落盘。用夹具模拟业务目录槽位耗尽，以真实普通授权器和 `TraceAllocator` 执行一次普通 `read_file` Run；不据此判定生产配额和启动恢复已通过。 |
| PostgreSQL 容量与起始序号 | **隔离库实测通过。** [SQL 探针](../internal/platform/storage/business_phase0_integration_test.go)使用连接级临时表，验证普通计数不含业务、业务达到夹具上限（40，非 §4 拟定值）后的有界活动盘点，以及父子领取写入的 `before_seq` 与取证区间。新事务模拟启动时的盘点；不验证实际重连、并发准入、持久化或 Web 重启。 |
| PostgreSQL 授权并发 | **隔离库实测通过。** 在独立库预置 `phase0_lock_fixture.lock_rows` 后，用两个实际连接观察到终态等待授权行；撤权和改版两种情形均验证了授权变更先提交时不发布旧绑定。该结果不代替生产事务或公开读取的回归。 |
| 契约确认 | **待人工确认。** 核对 §1–4 的迁移与回退范围、有限启动扫描、锁序、安全结果码和容量。阶段 0 没有可点击的业务入口。 |

离线复跑（显式禁用数据库和 Web 进程集成测试；预期执行器三项 `PASS`、数据库三项 `SKIP`）：

```sh
env CLAW_POSTGRES_TEST_DSN_FILE= CLAW_BUSINESS_PHASE0_TEST_DSN_FILE= CLAW_WEB_PROCESS_TEST= \
  GOWORK=off GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local \
  go test -race ./internal/platform/executor ./internal/platform/storage \
  -run '^TestBusinessPhase0' -count=1 -v -timeout=90s
```

本轮全仓离线 `go test ./... -count=1 -timeout=120s` 和执行器、存储、文档、架构四包的 `go vet` 均通过；两者使用同样的空数据库及 Web 测试环境变量。契约链接、JSON 示例、新文件格式和空白检查通过。

数据库项需要单独批准，并只用可丢弃的本机 PostgreSQL 17 库、专用库名及登录角色 `claw_business_phase0`、独立回环端口和临时口令。探针仅接受权限为 `0600` 的私有 DSN 文件，见源码中的连接约束；不接受当前运行服务的配置。获准且夹具就绪后，用上述同一命令的存储包，将 `CLAW_BUSINESS_PHASE0_TEST_DSN_FILE` 指向这份文件；三项均实际执行并通过才计入数据库验收。

**人工复跑记录（2026-12-21）：** 执行器离线竞态测试三项通过；随后在隔离 PostgreSQL 17.12 上运行存储探针，三项通过、无跳过（含撤权和改版子用例）。

**技术验收已通过，契约签收待确认。** 实际 Web 重启、生产代码下的队列/取消竞争、事务发布和迁移回退仍待后续阶段验证，不能用探针结果替代。隔离库的夹具测试许可不等于迁移许可；在契约确认和隔离库迁移单独获批前，不执行迁移或开启业务模式。
