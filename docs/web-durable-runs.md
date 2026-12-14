# 步骤 5：持久任务、预算与单实例重启

**交付结论（2026-12-08，`cc3a1ea`）：** 第 5 步功能开发完成，真实模型供应商的硬上限与用量待验。先读[功能与作用说明](web-durable-runs-explained.md)；本页保留逐批证据，下文的“未完成”均应结合对应批次阅读。

**历史快照（2026-12-07，当时步骤 5 开发中）：**持久任务/许可、共享预算/有界槽位，以及含 OpenAI 协议后端和控制层硬错误增量的 modelcall 全部 21 项测试，已通过用户执行的专项、全量 test/race/vet/diff/status。用户随后实际格式化并验证可信单任务 executor、绑定执行状态探针及预算终态映射：executor 14 项顶层测试、run/storage 非数据库专项及全量 test/race/vet/diff/status 全部通过；所有 PostgreSQL 用例因 CLAW_POSTGRES_TEST_DSN_FILE 未设置而跳过。用户最新已格式化七份轮边界与有界 Worker/coordinator 增量文件，并完成 executor 26 项顶层测试、run/storage 非数据库专项及全量 test/race/vet/diff/status，完整链通过；本次结果覆盖 transition 闸及全部 11 项 Worker 测试。此后又落盘生产再授权适配与共享隔离读工具，新增 15 项顶层测试（其中 1 项显式 PG）；用户已另行完成这批 12 文件格式化、四包专项和全量 test/race/vet/diff/status，完整链通过；新增 15 项测试中 14 项 PASS、1 项 PG 因未配置连接而 SKIP，不算真实数据库验收。此后 TraceAllocator/Manager 绑定三文件已由用户格式化并完成三包专项及全量 Go test/race/vet/diff/status，助手核验完整输出 bm02qw6vf.txt，新增 12 项测试全部 PASS，PG 仍显式跳过；资源组件未生产装配。通用 TraceOutput/SpillOutput 装配入口及 9 项测试已由用户独立格式化并完成专项/全量 test/race/vet/diff/status，助手核验 brwv1gd7f.txt，全部 9 项 PASS。此后新增平台 Artifacts、WithArtifacts 再授权入口及 Executor 输出接入，六文件已由用户独立格式化并完成三包专项、全量 test/race/vet/diff/status，助手核验完整输出 bd2z2uesf.txt，新增 12 项顶层测试全部 PASS，包含绑定前故障拒绝。助手此前被安全评估服务阻断的尝试保留为历史，当前结果独立覆盖本批，不沿用通用 hooks 的通过记录。此后实际 cmd/web/Worker/allocator-aware 输出及固定配置/池/HTTP 生命周期、保守完整启动核验源码已接线，新增 16 项顶层测试源码；用户随后独立完成本批 14 文件 gofmt、五包专项和全量 test/race/vet/diff/status，助手核验 b9rflv23m.txt；新增 15 项非 PG PASS，新增 PG 四个子场景 SKIP，不算 SQL 验收，结果独立覆盖增量。随后 OpenPool 凭证父目录别名补强及 1 项新测试也已由用户独立完成两文件 gofmt、凭证专项及全量 test/race/vet/diff/status；累计 17 项生命周期测试中 16 非 PG 已通过，PG 显式关闭，不沿用首批结果。真实 PostgreSQL、模型边界、完整应用启停/重启、HTTP 成功协调与占位/权威清理未验收；步骤 5 未完成。用户已确认步骤 4 提交并要求继续；该确认不替代数据库联调或远端核验。

依据：[开发方案](web-concurrency-plan.md)、[API 与状态契约](web-api-contract.md)、[设计约束 §9](00-design-constraints.md)。公开字段与状态转换继续以 `web-openapi.json` 为准，不另立接口。

## 实现前约束

1. 不修改内核事件、Store 或 CLI 默认 JSONL，不开放 Web 写/执行/MCP，不把 run 当作第二份模型历史。
2. 已提交迁移 `001.sql` 保持不变；以显式 `002.sql` 增量推进，校验旧版本摘要后才执行。正常启动只检查版本，不自动迁移、创建数据库或修改账号权限。
3. 任务正文、首次接受快照与幂等记录同事务提交。范围是身份 + submitRun + 会话 + key，至少保存 24h；重放先验证 ownership，再返回首次 queued 快照。重放不创建任务，故恢复阻断不禁止原键重放；新键必须拒绝。服务协调器还必须逐次验证当前语料授权。
4. 所有队列状态操作采用短事务。统一队列闸保护限额与公平性判定，再按会话行 → run 行顺序加锁；事件 Append 仍只按会话 → run 加锁。事务不跨模型调用。
5. 接收额度覆盖全局、租户、用户、会话的非终态任务；领取额度覆盖全局和租户的有效执行者。同会话只领取最早 queued，租户轮询的已服务顺序随领取同事务持久化。数据库是队列事实源，内存仅作有界执行/唤醒资源。
6. 单实例必须同时持有本机进程生命周期的文件排他许可和数据库中登记的本次代次。本地许可文件身份与管理员机器标识长期固定；数据库中旧机器/许可身份不匹配则拒绝接管。数据库断线、超时或 advisory lock 释放不证明旧进程死亡，不提供跨主机接管或滚动重叠启动。
7. 启动恢复只处理已登记旧代次的 running/cancel_requested；中断与会话 recovery_required 同事务提交，保留区间和 queued。未知归属拒绝启动，不自动重试。同代次重复登记仍检查未知归属，但不打断自己的有效执行者。原会话查询/取消可用，重开另建会话。
8. queued 取消不运行模型、区间全空；运行中只持久设置 cancel_requested。重复取消及迟到终态取消不增加 version。真实执行器必须在执行停止、资源关闭和前缀确认后提交终态，不能用 HTTP 200 或 nil Run error 证明完成。
9. 主/摘要 Provider 后续共享有限调用预算及可取消槽位，先包装再注入 Options，不使用评测 WrapProvider。未知 usage 不按零退款；字符估算不是输入 token 硬上界。当前累计预算 B+Q 必须 checked-add，不更改 CLI 语义；该算术函数不是上游费用硬上限。

## 实际 Web 生命周期实施契约（2026-12-07，本批非 PG Go 回归已通过）

本批只接服务资源生命周期，不提前开放 v1 成功响应、安全 SSE 或新前端。管理员私有配置新增 `runtime`，固定部署/机器、数据库凭证文件/schema、独立 trace 根、模型端点/名称/可信输入与输出边界、调用/执行额度；浏览器不能控制这些参数。缺失 runtime 的实际入口拒绝启动，不退回内存/JSONL/SQLite。生产认证仍未配置，仅允许显式回环本地虚构身份。

启动顺序：signal/service context → 固定本机 permit → 私有连接文件/OpenPool → CheckVersion（不迁移）→ StartInstance（仅已知旧代次）→ Manager → 同一数据库快照的有限完整会话/初始化来源清单与创建占位核验 → 文件工作区完整核验 → TraceAllocator → 固定有界 Backend/CallSlots → allocator-aware Authorizer/PostgresRepository/Executor → Worker → 登录适配/HTTP。监听只能在这些依赖就绪后创建。主/摘要 spec 均来自同一个固定有界 Backend，按 run 共享 Group 的账本/槽位/停止上下文；Compact 零值仍关闭压缩，不称已配置专用廉价摘要或已完成压缩验收。

本批启动核验**不调用既有递归删除 Reconcile**。所有 DB 会话均须有匹配本管理器 journal、私有 marker/files 与初始化事件；文件清单亦不得有未知工作区。已提交但未 Confirm 的资源可在完整证据核验后 Confirm；未接受创建占位、无 DB 的 journal、未知目录或来源/模型不匹配均保留并拒绝启动，不按超时接管或删除。Manager 构造阶段也限制全部 state 条目（MaxWorkspaces + 32），不是只限制被接受的 journal；枚举 helper 实际确认文件 Close，超量保留并拒绝，不能在 VerifyStartup 之前无限扫描其他文件。占位安全释放与权威产物 Prune 仍是后续任务，不把这一保守拒绝策略称作自动补偿完成。

| 资源 | 所有者与释放条件 |
|---|---|
| HTTP 接入/活跃请求 | 服务闸；停止立即拒绝新请求，实际请求返回前不能释放数据库 |
| Worker/Executor | 服务 owner；Done 只停接入，Close 同步 join 领取、模型、Store、Artifacts/Seal 与终态操作 |
| CallSlots | 服务 owner；停止不放活跃 lease，join 后 active/waiting 必须为零 |
| TraceAllocator | 服务 owner；执行收尾后 Close，不代替 DB 终态或旧执行停止证据 |
| Manager | 服务 owner；保留原 Close 的取消语义，新增 Join 等待真实复制/确认/核验操作；必须晚于产物收尾关闭 |
| pool/permit | 最外层；HTTP、Worker、产物与创建全部真实 join 且无不明确证据后，按 pool → permit 释放 |

Worker 故障/Done、signal 或监听失败立即停止 HTTP/模型接入。HTTP Shutdown 有限期限，必要时 Close socket，但随后仍实际等待 Serve 和活跃 handler；不能把 socket Close 当 handler 已停止。任一数据库/执行/资源收尾不明确锁存故障，不重试或释放 permit 给另一实例。启动进入数据库阶段后失败同样保守保留权威资源；实际主进程停止监听后保持故障驻留，不通过 log.Fatal/os.Exit 跳过清理或自动放锁。管理员需调查并明确终止旧进程，不能将驻留误认为健康服务。

接线调查同时确认共享 ReadTool 仍忽略 file/root Close 错误。本批补有限 typed 关闭故障及 allocator-aware 产物故障回调：必须等实际两个 Close 返回，关闭不明确立即停止服务/后续模型调用，保留 allocation 与 DB 活跃归属，不能 Seal/Finalize；默认受限工具仍不放宽权限，不透传路径/底层错误。此增量另测，不能沿用旧读工具/Artifacts 通过证明它已验证。

新增本批 16 项顶层测试（Web 9、workspace 5、storage 2；15 非 PG、1 显式 PG）。用户独立执行本批验证链后，15 非 PG 全部 PASS；新增 PG complete/pending/corrupt_source/unregistered 四个子场景均因测试连接未设置而 SKIP，父 PASS 不算 SQL 验收。本批格式化/编译/专项/全量 test/race/vet/diff 已取得独立证据，不沿用旧 Artifacts 12 PASS；实际应用仍未运行。助手此前 Git/status/搜索及文档 Agent 被安全评估服务不可用阻断，未执行或绕过，没有后台代理；未暂存、提交、推送。

### 本批验证入口、历史阻断与用户独立结果

此前 14 文件 gofmt、五包专项及全量 test/race/vet/diff/status 的整条命令被安全评估服务不可用阻断，连 gofmt 也未启动。接续静态核对后新增主/摘要映射与全部 state 条目边界测试，必须验证当前磁盘增量，不能沿用旧输出。该阻断不是用户拒绝、OS/Git 权限不足或数据库权限错误；没有换 shell、提权、修改 settings 或让代理代跑。

以下复现链明确关闭真实 PG；PG 父测试 PASS/子场景 SKIP 不算 SQL 验收。管理员可在会话提示框使用 `!` 执行此命令，输出不包含真实凭证；命令本身不会启动实际应用或模型：

```bash
root=/Volumes/work/github/go-tiny-claw &&
gofmt -w "$root"/cmd/web/{main,http,platform_config,platform_http,runtime_config,runtime,runtime_test}.go \
  "$root"/internal/platform/session/{workspace,startup,startup_test,read_tool}.go \
  "$root"/internal/platform/storage/{startup_workspaces,startup_workspaces_test}.go \
  "$root"/internal/platform/executor/authorization.go &&
CLAW_POSTGRES_TEST_DSN_FILE= go -C "$root" test ./cmd/web ./internal/platform/session ./internal/platform/storage ./internal/platform/executor ./internal/archtest -count=1 -v -timeout=90s &&
CLAW_POSTGRES_TEST_DSN_FILE= go -C "$root" test ./... &&
CLAW_POSTGRES_TEST_DSN_FILE= go -C "$root" test -race ./... &&
go -C "$root" vet ./... &&
git -C "$root" diff --check &&
git -C "$root" status --short --branch
```

历史：在 16 项测试源码补齐、文档同步后，助手再次调用上述 14 文件验证链；安全评估服务仍不可用，助手这次命令未启动，没有后台验证任务，也未绕过阻断。用户随后在本会话独立执行上述完整 && 链，助手核验完整输出 b9rflv23m.txt（982 行，stderr 空）。14 文件 gofmt、五包专项、全量 test/race、vet、diff 检查及 status 均完成，新增 15 项非 PG 全部 PASS；所有真实 PG 用例显式跳过，新增 PG 用例四个子场景 SKIP，不算 SQL 验收。

| 检查 | Web | session | storage | executor | archtest |
|---|---:|---:|---:|---:|---:|
| 专项（-count=1 -v -timeout=90s） | 2.777s | 5.289s | 2.688s | 8.994s | 2.274s |
| 全量 test | 1.780s | 5.405s | 0.549s | 7.912s | 1.530s |
| 全量 race | 3.082s | 7.241s | 2.435s | 8.341s | 3.664s |

全量/race 的部分其他包使用缓存；专项禁用测试结果缓存。vet/diff 无输出，&& 链已到达 status，确认通过；当时 main...origin/main，仅未暂存修改/未跟踪文件，不能当实时远端证据。随后助手的最新 Git 查询仍因安全评估服务不可用未启动，不能将用户已执行链也记为未执行。核验后先同步文档，未重跑文档同步后的检查；随后源码补强的独立待验状态见下一节。配置样例 JSON 尚无独立解析执行证据，真实 PG/模型/应用未运行，未暂存/提交/推送。

### 后续凭证父目录别名补强（2026-12-07，独立非 PG Go 回归已通过）

核对实际启动的 OpenPool 时发现：仅对未解析的路径逐级 Stat，不能识别仓库外的符号链接父目录指向 corpus/workspace/trace 深层目录的情况。connect.go 现先规范化父目录，再按 inode 祖先核验读取根，并打开已核验的路径；最终文件组件仍由 Lstat 拒绝符号链接，打开后的 SameFile 检查保留，不放宽 TLS 或数据库配置约束。

新增 connection_path_test.go 的 1 项非 PG 顶层测试，在三种读取根下覆盖直接路径、深层父目录别名及根别名；要求返回明确的读取根重叠错误，而非任意非 nil 解析/连接错误。另确认工作区外的合法父目录别名仍可进入解析，合成内容故意为非法连接 URL，保证不发起数据库连接；不读取真实凭证，不删除原文件。

上述 b9rflv23m.txt 只覆盖这一补强之前的 16 项生命周期测试版本（15 非 PG PASS、PG 四子场景 SKIP），不沿用为后来修改的 connect.go 或新测试的证明。历史：助手后续两文件 gofmt/凭证专项/Web-storage/全量 test/race/vet/diff/status 尝试被安全评估服务不可用阻断，整条未启动，无后台任务或绕过。

用户随后在本会话独立执行两文件 gofmt、凭证专项（-count=1 -v -timeout=30s）、全量 test/race、vet、diff 检查及 status，完整 && 链到达末尾，stderr 空。TestCredentialsRejectReadableParentAliasesBeforeParsing 及既有 TestCredentialsRejectUnsafeFilesBeforeConnecting 全部 PASS，专项 storage 0.661s；新测试覆盖三种可读根的直接/深层父目录别名/根别名，并确认工作区外合法父目录别名可进入安全解析错误分支。

| 检查 | Web | storage | archtest |
|---|---:|---:|---:|
| 全量 test | 1.245s | 0.763s | 1.207s |
| 全量 race | 2.521s | 2.199s | 2.760s |

部分其他包使用缓存；凭证专项禁用测试结果缓存。用户实际链未额外运行单独 Web/storage 专项，不将助手先前未执行命令中的步骤记为已运行。vet/diff 无输出且链到达 status，确认通过；当时 main...origin/main，仅未暂存修改/未跟踪文件，不是实时远端证明。该独立结果覆盖凭证别名补强，生命周期累计 17 项测试中 16 非 PG 已通过；命令显式清空 CLAW_POSTGRES_TEST_DSN_FILE，PG 仍跳过，不算 SQL 验收。真实模型/完整应用未运行，未暂存/提交/推送；随后仅更新文档，未重跑文档更新后的检查。

只验证这项后续增量并回归，可在会话提示框用 `!` 执行以下链（显式关闭真实 PG）：

```bash
root=/Volumes/work/github/go-tiny-claw &&
gofmt -w "$root"/internal/platform/storage/{connect,connection_path_test}.go &&
CLAW_POSTGRES_TEST_DSN_FILE= go -C "$root" test ./internal/platform/storage -run '^TestCredentialsReject(UnsafeFilesBeforeConnecting|ReadableParentAliasesBeforeParsing)$' -count=1 -v -timeout=30s &&
CLAW_POSTGRES_TEST_DSN_FILE= go -C "$root" test ./cmd/web ./internal/platform/storage -count=1 -timeout=90s &&
CLAW_POSTGRES_TEST_DSN_FILE= go -C "$root" test ./... &&
CLAW_POSTGRES_TEST_DSN_FILE= go -C "$root" test -race ./... &&
go -C "$root" vet ./... &&
git -C "$root" diff --check &&
git -C "$root" status --short --branch
```

### 任务 HTTP 成功路由接线（2026-12-08，非 PG Go 回归已通过）

只开放 submitRun/getRun/cancelRun 三个 operation；createSession、列表、历史与 SSE 继续返回 503。不改 OpenAPI、DTO 或存储事务。

- `cmd/web/runs.go` 的 `durableRuns` 借用 runtime 的 DB/permit/catalog，不拥有、不关闭它们。提交（包括同键重放）先 `SessionAuthorization` 读权威来源，再核对当前 grant 与固定版本/摘要：撤销 404，同 ID 快照变化 409 corpus_unavailable，空语料会话不需 grant；之后才调用 `AcceptRun`。接收不等于执行授权，Executor 仍逐次再授权。
- 202 回写首次持久接收的原始字节和 Location，不重编码；GET/取消返回前再次 `Snapshot.Validate`，非法快照为 500。新任务和成功取消调用 `Worker.Notify`，重放与失败不唤醒。`AcceptRun` 返回 `ErrPermitLost` 时调用 runtime.Stop 停接入。
- 错误映射：404 not_found、409 recovery_required/idempotency_conflict/corpus_unavailable、429 quota_exceeded（Retry-After 5）、ErrCorrupt/ErrReconcile/ErrRunInput 为 500；其余（含 ErrOverload、提交/许可不确定、请求取消）为 503 + Retry-After 1，提示用原键查询或重试。原因只进服务端日志。
- 新增管理员配置 `runtime.queue_limits`（global/per_tenant/per_user/per_session，覆盖所有非终态任务），启动时校验，缺失拒绝启动；样例已补。

新增 `cmd/web/runs_test.go` 5 项顶层测试：202 原字节重放与 prompt 不改写、其余 operation 保持 503 且 ownership/CSRF/非法体不触达服务、错误映射与不泄露原因、`durableRuns` 当前 grant/快照/空语料/许可丢失/唤醒规则、queue_limits 配置校验。服务与 store 均为合成 fixture。助手本机执行 `CLAW_POSTGRES_TEST_DSN_FILE=` 下的全量 test/race、vet、diff --check 全部通过；不是真实 PG、实际应用或浏览器验收。未暂存、提交或推送。

### 会话创建成功路由与未提交占位释放（2026-12-08，非 PG Go 回归已通过）

createSession 现返回 201（首次持久响应原字节，无 Location）；列表、历史与 SSE 仍为 503。不改 OpenAPI、001/002 迁移或公开 DTO。

协调顺序（`cmd/web/sessions.go` 的 `durableSessions`）：重开先 `RestartSource` 校验 interrupted 与固定来源的当前 grant → `BeginCreation` 预留键 → 重放则重新 `SessionAuthorization` + 当前 grant 后返回原字节 → `Prepare` 私有副本 → 核对 grant/快照 → `BindCreation` → 许可检查 → `CompleteCreation` → `Confirm` → 201。

失败收尾，不按超时接管：

- 新增 `storage.ReleaseCreation`：按本次 token `FOR UPDATE` 读取行，等待仍在进行的提交事务结束。已有响应则视为已提交，返回原响应、不删除任何东西；仍未提交则先删除该行（之后不可能再提交），再由调用方释放自己准备的工作区。已绑定 journal 与调用方不一致、行已不属于本 token 或任何错误，都不当作删除证据。
- 新增 `Manager.ReleaseUncommitted`：只删除本进程缓存中、未 Ready、journal 完全一致、`.owner` 匹配且容器内只有 `.owner`/`files` 的工作区；其他情况保留并返回 ErrReconcile。
- `Prepare` 自身清理不完整时现明确返回 ErrReconcile（原先可能只返回原因错误），调用方据此保留预留行。
- 无法确认收尾（release 错误、Prepare 留下证据、许可丢失、提交后 Confirm 失败）时保留行与目录，调用 runtime.Stop 停接入，返回 503 + Retry-After 1；随后启动核验遇到 pending 行会拒绝启动，交管理员调查。收尾使用 `context.WithoutCancel`，浏览器断开不会让键停在 in-progress。
- 错误映射：404、409 restart_not_interrupted/corpus_unavailable/idempotency_conflict、409 idempotency_in_progress（Retry-After 1）、429 quota_exceeded、ErrCorrupt/ErrReconcile 为 500，其余 503。

新增测试：`cmd/web/sessions_test.go` 7 项（真实 Manager/Catalog + 临时目录 + 合成 DB store）：成功提交后 Confirm、失败先删行再删目录且键可复用、提交 ACK 丢失时采用已提交响应且不删目录、不可收尾时保留证据并停服务、重放/重开逐次重新授权、ReleaseUncommitted 拒绝变更或含未知条目的证据、错误映射。`storage/release_creation_integration_test.go` 1 项显式 PG 测试（未绑定/已绑定 pending、已提交三个子场景），本机未配置连接，SKIP，不算 SQL 验收。助手本机执行 `CLAW_POSTGRES_TEST_DSN_FILE=` 下全量 test/race、vet、diff --check 全部通过；未运行实际应用或浏览器，未暂存、提交或推送。

### 首次真实 PostgreSQL 验收（2026-12-08）

上一批以 `aa0581f`（分支 `step5-session-create`）提交后，助手在本机 PostgreSQL 17.12 容器（仅 `127.0.0.1:5432`）上执行显式数据库测试。连接文件放在安装脚本生成的仓库外私有目录，权限 0600，只含主机/库/账号/`sslmode=disable` 及 `passfile` 引用，不含密码；本记录不写私有路径。

- `CLAW_POSTGRES_TEST_DSN_FILE=<私有连接文件> go test ./internal/platform/... ./cmd/web -run Postgres -count=1 -v`：storage 22 项顶层测试全部 PASS，0 SKIP，耗时 5.387s。包括此前一直 SKIP 的启动清单四个子场景（complete/pending/corrupt_source/unregistered）和本批 ReleaseCreation 三个子场景。
- 同一连接下 `go test ./... -count=1` 与 `go test -race ./internal/platform/... ./cmd/web -count=1` 全部通过。
- 用 `claw_test_app` 查询 `claw_it_%` schema 残留为 0，说明每个测试只删除了自己新建的随机 schema。

范围：这是存储层 SQL 证据（迁移、幂等、额度、公平领取、取消、终态、启动恢复、创建释放），用的是测试账号与测试库。不是实际 cmd/web 进程、真实模型或浏览器验收；LISTEN/NOTIFY 与数据库重启持久化仍未验证。

### 首次实际应用端到端验收（2026-12-08）

环境：提交 `957716b` 构建的 `cmd/web` 二进制；本机 PostgreSQL 17.12 测试库 `claw_test`、账号 `claw_test_app`，新建独立 schema `claw_e2e`，用一次性迁移程序显式执行 `Migrate`（应用本身只做 CheckVersion）。corpora/workspaces/state/traces、私有配置、日志都放在仓库外的私有目录，配置权限 0600。模型端点是本地模拟 OpenAI 接口（`127.0.0.1:18788`），不连接真实模型，不读取 API key；使用两个虚构本地身份，`bounds_verified=true` 只针对这个模拟端点。迁移程序源码在构建后删除，仓库没有新增文件。

| 场景 | 结果 |
|---|---|
| 创建会话；同键重放 | 201；重放返回相同 ID 和原字节 |
| 提交任务并等待 | 202 + Location，queued v1 → succeeded/model_stopped，区间 1/2/7，用量 11/3 partial |
| 同键同文重放；同键异文；他人读取 | 202 原 queued 快照；409 idempotency_conflict；404 |
| 模拟端点请求参数 | max_completion_tokens=4096、n=1、stream=false、store=false |
| 同会话先 SLOW 任务再排第二个 | 第二个保持 queued（FIFO）；取消后 canceled、区间为空，重复取消 version 不变 |
| 取消运行中任务 | 先 cancel_requested，约 0.2s 后 canceled/user_canceled；模型调用被取消，没有等满模拟端点的 25s |
| 列表/历史/SSE/语料 | 全部 503 service_unavailable |
| 同一配置启动第二个实例（不同端口） | 未监听，退出码 1，第一个实例继续服务 |
| SIGTERM | 干净退出（未驻留），端口释放 |
| 重启后 | 旧 run 状态/version/区间不变；创建键重放返回原会话；同会话新任务区间接续 7/8/12 |
| SIGKILL 运行中任务后重启 | 被杀任务 interrupted/executor_lost，区间保留到 4；同会话 queued 保持不调度；新提交 409 recovery_required；queued 仍可取消 |
| 显式重开 | 从 interrupted 重开返回 201（带 restart_from_run_id），新会话任务成功；从 succeeded 重开返回 409 restart_not_interrupted |

说明：取消重复请求时，有一次 version 从 6 增加到 7，原因是同时 end_seq 从 4 推进到 5（执行器写入了收尾事件），不是重复取消本身递增。

未覆盖：收尾不明确时的故障驻留没有在实际进程中触发（只有单测覆盖）；LISTEN/NOTIFY、数据库自身重启、浏览器、真实模型、语料复制与产物清理/取回都未验证。内核日志会在服务端输出工作区绝对路径，这只是服务端受控日志，不进入 API 响应。

### 启动时回收已封存产物（分配器与真实 PostgreSQL 专项通过）

清理窗口是 `StartInstance` 和工作区核验之后、启动本代 Worker 之前。候选取自 allocator 自己的有界清单，不枚举用户路径。每个已封存且到期的候选经 `Prune` 重新检查，回调在当前本机 permit 和 PostgreSQL 的同一个只读快照内核对部署登记、owner/session/run、合法终态及已领取的旧实例/代次。排队后直接取消不是领取证据。数据库无记录或不明确不会授权删除；该项及尚未处理的项保留，启动不继续，先前已完成的逐项清理不回滚。

没有在线定时清理，也不会代崩溃的写入者封存 `ready` 目录。在线授权取回和实际进程故障驻留仍待做。用户运行 `-run 'TestPruneExpiredAtStartup|TestPostgresStartupTraceAuthority' -count=1 -v`：两项 allocator 测试均通过，覆盖仅选择到期封存记录、无法确认删除依据时停止并保留文件。`TestPostgresStartupTraceAuthority` 因 `CLAW_POSTGRES_TEST_DSN_FILE` 未设置而跳过；`cmd/web` 已编译但没有匹配用例。随后用示例占位路径重跑 PG 专项，测试夹具在打开连接时 FAIL，未进入权威核验断言；最后通过现有容器的安装标签定位真实 `test-connection.dsn`，用户以 `-count=1` 重跑，`TestPostgresStartupTraceAuthority` PASS（0.19s），无跳过。该测试验证数据库判定，不是实际 Web 进程启动并删除文件的端到端测试。本次没有运行全量回归；此前的 22 项 PG 与 12 个端到端场景不覆盖此增量。启动/停止及配置见[实际 Web 生命周期接线](web-runtime-lifecycle.md)。

### 授权取回、启动清理与实际故障驻留（2026-12-08）

`downloadRunOutput` 只读取登录者本人已领取且终态的任务输出。DB 用只读可重复读事务核对 run、会话 journal 与首条事件，不扫描区间历史；随后核对当前 grant、固定版本和摘要。分配器按不可变封存清单检查文件名、尺寸、私有普通单链接文件和所有权标记，确认文件及目录句柄关闭后才交付正文。未登记或到期为 404；已登记但物理文件异常是服务故障，不伪装成 404。详情见[附件契约](web-api-contract.md#5-白名单与数据安全)。

- 组件专项：分配器 3 项、HTTP 4 项、真实 PostgreSQL 权威读取 1 项均通过。首次全量回归暴露正常 Close 误拒已接入 Prune（`workspace creation busy`）；修正后并发用例各重复 8 次通过。普通关停等待在途清理完成，只有锁存的故障才阻止删除。
- 实际进程：`TestPostgresWebOutputProcess` 在新建的随机 `claw_it_*` schema 上构建并启动 `cmd/web`，使用本地模拟模型、两个虚构用户和一个只读语料快照。两次任务都经真实工具读取、spill、Seal 和数据库终态提交，附件与 15,000 字节输入逐字节相同；同租户另一用户收到 404。
- SIGTERM 干净退出后，仅把一个测试清单的 `SealedAt` 调早 25 小时（不改系统时钟，不伪造 DB 终态）。重启后新鲜输出仍可下载；已到期输出返回 404，清单及目录均已删除。随后改变新鲜输出的私有权限触发完整性故障：HTTP 500、监听关闭、进程仍在、同一许可的独立获取返回 `ErrAlreadyRunning`，文件仍保留。初次进程测试把最后的许可错误期望成 `ErrPermitLost` 而失败；按 flock 的实际契约改正断言后 `-count=2` 两次均通过。
- 标准 OpenAPI 3.1 校验（0.7.2）、严格 JSON、Go 契约测试通过。同时启用真实 PostgreSQL 与显式进程测试后，`go test -count=1 ./...`、`go test -race -count=1 ./...`、`go vet ./...` 及 `git diff --check` 全部通过。进程测试构建的是普通 Web 二进制，不能把父测试的 `-race` 当作子二进制也带有 race 插桩。
- 未连接真实供应商，不证明其输入/输出上限或实际计费。不覆盖数据库本身重启、LISTEN/NOTIFY、浏览器、所有类型的 I/O 故障或生产并发容量。真实回环 HTTP 不是浏览器验收。

复现（现有本机测试容器；不输出凭证、不使用 `claw_e2e`）：

```sh
id=$(docker container inspect --format '{{ index .Config.Labels "go-tiny-claw.postgres-installation" }}' go-tiny-claw-postgres) &&
test -f "$HOME/$id/test-connection.dsn" &&
CLAW_WEB_PROCESS_TEST=1 CLAW_POSTGRES_TEST_DSN_FILE="$HOME/$id/test-connection.dsn" \
  go test ./internal/platform/storage -run '^TestPostgresWebOutputProcess$' -count=1 -v
```

## 已落盘任务/许可基础（以下为较早的分批记录）

| 位置 | 内容与边界 |
|---|---|
| `storage/migrations/002.sql`、`storage/postgres.go` | 增量任务字段、接受记录、队列闸、部署登记和租户服务顺序；v1 保持原摘要，v2 校验完整迁移前缀，DDL/版本同事务 |
| `run/state.go` | 十字段安全 Run DTO、正规 int64 字符串、合法状态转换与事件/开始/用量证据校验；累计预算 checked-add |
| `scheduler/permit*.go` | Linux/macOS 本机私有固定文件的 flock；持久 machine/lock 身份，每次新的 instance/generation；其他平台拒绝，文件替换/权限变化时拒绝操作 |
| `storage/startup.go` | 核对固定机器/许可身份；已知旧代次中断与 recovery_required 原子提交；不同部署、未知执行归属拒绝接管 |
| `storage/runs.go` | 原子接收/幂等、24h 过期、所有非终态任务额度、固定快照 GET、排队取消与运行取消意图区分 |
| `storage/queue.go` | 有限执行额度、同会话 FIFO 与活跃排斥、持久租户公平领取；仅领取，不启动模型 |
| `run/completion.go`、`storage/completion.go` | 必须已确认执行停止；仅依据本次区间的 ending pair、关闭与失败证据条件提交终态；中断设置恢复阻断，不复用前 run 的结束事件 |
| `storage/usage.go` | GET/finalize 共用同事务的 run 区间用量扫描，状态/version/usage 不跨 MVCC 快照 |

### 终态基础不等于执行器已经接好

`FinalizeRun` 的证据来自可信执行器，不是 HTTP 请求字段。`ExecutorStopped=false` 在 I/O 前拒绝；关闭无法确认时只能中断。正常完成必须有本次区间内相邻的 turn/end 与 session/end、原因一致、关闭确认且没有未解释失败。没有本次完整结束记录，不能借前一个 run 的 session/end 宣称成功。

该流程已由本批实际入口源码接线并通过独立非 PG Go 回归，完整应用运行尚未验收：持许可 → 领取 → 逐次再授权 → 绑定 Store/装配预算 → harness → 等待执行停止 → 关闭全部资源 → 确认区间并提交终态 → 才释放同会话执行权。许可不得在执行或收尾仍存活时提前 Close；失去许可后还必须停止调度并取消执行。现有基础 API 不自动保证这些生产生命周期纪律。

## 基础阶段当时尚未交付（最新范围见上方 2026-12-08 记录）

- 本批实际 lifecycle/trace 分配/WithArtifacts/预算接线的真实 SQL、真实端点硬边界及完整应用验收。独立格式化、编译与非 PG Go 回归已通过，覆盖本批 file/root Close 故障增量；本地响应截断不是上游消费上限。
- 实际 Web 进程启动/HTTP 交互/取消/停止/故障驻留/第二实例排斥/重启验收。Worker 与 transition 闸组件此前已通过专项及全量 Go 回归，但合成 Queue/Repository/Backend 不证明最新服务接线或真实 PG。
- 只有 session/end 的预算停止仍保守中断；两种有限 `continue + max_turns/budget` 解释及拒绝矩阵已通过本次 Go 回归，真实 harness 的 max_turns/token_budget 路径已确认 failed 且不改写事件。duration/generic 轮边界目前是解释单测，不扩大为真实应用验收。
- 步骤 4 存储基础的 HTTP 创建协调、失败且未接受占位的安全恢复/明确释放；本批配置/池生命周期和保守完整启动核验源码已接，不等于自动补偿或实际恢复验收。
- HTTP 成功路由接入。依赖未完整接通前，现有 v1 503 闸保持，不返回虚假 201/202。不装配 Inbox 插话，不进入步骤 6/7。

文件许可仅用于受控的本机私有状态目录，不支持网络文件系统、多副本或自动跨主机迁移。许可文件不删除、不按 PID/超时抢占；平台状态目录和机器标识是固定部署配置，不是请求参数。本轮没有修复 CLI 同 session 的跨进程并发写入。

## 测试范围（任务/许可基础 Go 回归通过，真实集成仍待验收）

- 单测：状态矩阵、安全 DTO/开始证据/序号/用量、B+Q 与溢出、终态停止/关闭证据和前 run ending 拒绝、接受响应私有/重复字段拒绝、迁移前缀摘要。
- 文件锁测试：独立 handle 排他、同路径新代次、机器不匹配、取消等待、文件替换及 re-exec 测试子进程排他。不是实际 Web 进程恢复证明。
- 显式 PostgreSQL 测试：同键并发与冲突、主体/全局额度、owner 隔离、24h 过期不改旧 run、任务/键事务回滚、租户公平性/FIFO、运行取消不提前释放额度、已知旧代次/未知归属、终态冻结与当前区间、v1→v2 迁移及同名对象冲突后的 DDL/元数据回滚。
- 数据库 running/ending/关闭证据是明确 fixture，不是实际 harness、模型或完整执行器恢复。未设置 PostgreSQL 测试凭证的 skip 不算数据库验收。

## 2026-12-07 验证与提交记录

此前助手的 Git、Skill、Agent 及格式化/Go test/race/vet/diff 命令被自动权限评估服务不可用阻断，没有执行；没有后台 agent。Read/Edit/Write 成功不能单独证明编译通过。

用户随后在本会话执行验证链：`go mod tidy` 下载 pgx/v5 v5.7.6 及依赖并成功结束，平台 Go 文件 gofmt 已执行，首次 `go test ./...` 已编译所有包。Web/session/harness/engine/archtest/run/storage 等包显示 ok（部分其他包使用缓存），scheduler 失败：`TestPermitExclusiveAndPersistentIdentity` 在首次 Acquire 返回 `single-instance permit unavailable`；`TestPermitRealProcessExitReleasesLock` 的测试子进程首次 Acquire 同样失败。全量测试没有通过，后续 race/vet/diff/status 因 `&&` 中断没有执行。storage 包显示 ok 不等于已取得显式真实 PostgreSQL 验收证据。

静态定位依据：本机 `/usr/local/go/src/testing/testing.go` 的 makeTempDir 用 `os.Mkdir(dir, 0o777)` 创建返回的子目录，权限受 umask 影响，并不保证 0700。生产 Acquire 明确拒绝 group/other 权限；既有测试中的显式 Chmod(0700) 分支在此次输出中没有失败，与该原因吻合。修复只在 scheduler 和 PostgreSQL 测试夹具内用 `os.Mkdir(..., 0700)` 创建独立 state 子目录；保留不安全目录拒绝测试，不修改 Acquire、flock 或生产权限约束。

助手当时尝试格式化这两份修复测试并重跑 scheduler 专项，仍因自动安全评估服务不可用而未执行；在这一时点修复尚未重验。依赖解析已有用户执行证据，不再标为未执行。此后的用户重验结果见下一段。没有实际应用/模型、数据库安装/重启、暂存、提交或推送；真实 PostgreSQL、实际执行器和 Web 进程恢复证据仍待取得。

用户再次执行两份夹具格式化、scheduler 专项、全量 test/race/vet/diff/status，完整命令链到达末尾且 stderr 为空。scheduler 专项 0.631s、全量 scheduler/storage 0.232s/0.657s，race scheduler/storage/run/Web 5.168s/3.218s/5.023s/3.135s 均通过；部分其他包使用缓存。文件权限修复已得到 Go 测试验证，先前失败记录保留，不再标修复待验。文件锁 re-exec 是测试进程，不是实际 Web 恢复；storage 包通过不代替显式 PostgreSQL 专项。

此次用户状态输出为 `main...origin/main`、若干已跟踪修改及步骤 5 新增文件，未显示暂存条目。go.mod/go.sum 和多份步骤 4 存储文件也有改动，来源/具体差异尚未审查，不能仅凭用户步骤 4 提交确认将它们全混入步骤 5。提交前须重新核对差异、暂存区和最新分支，并先建功能分支；目前未提交推送。

### 模型调用预算基础（继续开发，未验收）

现有 OpenAI Provider 的 Generate/GenerateStream 未设置输出 token 上限，流式方法中也未见显式 stream.Close；本轮不修改该内核适配或假装现有接口已经保证资源关闭。先在平台补充共享账本和调用槽位，再接可信有限调用适配器。

- CallBudget 是本次 run 的保守调用额度，不是事件派生用量或第二份账单；主/摘要后续共享同一实例。每次按已验证的输入上界 + 输出上限 checked-add 预留，有限调用次数覆盖未知零用量反复调用的情况。
- 无 usage 或失败调用保留完整预留；完整成功的合法 usage 才可结算退款。负数或超过声明上界意味着界定不可靠，停止后续调用。不能用字符近似提供输入硬上界，也不能把本地截断当成上游输出限制。
- 槽位原子检查全局和租户 active 数，不让等待某租户额度的调用先占全局槽位；等待人数/租户等待人数/时间均有界，可取消，Close 只拒绝新接入并唤醒等待者，不伪称活跃调用已停止。
- 基础预留/槽位的单测不代表实际 Provider、真实 worker 或流关闭已接上；后续适配必须设置上游输出限制，持槽到返回与流关闭确认，拿不到可信消费上界则拒绝继续调用。

已新增 `run/call_budget.go`、`run/call_budget_test.go`、`scheduler/call_slots.go`、`scheduler/call_slots_test.go`。测试代码覆盖共享额度、未知/失败用量保留、成功零用量与调用次数上限、溢出/超界阻断、并发预留/单次结算，以及租户等待不占全局槽、等待额度/取消/期限和关闭不释放活跃 lease。

助手当时尝试新增四文件的 gofmt、run/scheduler 专项 test/race/vet，随后再次尝试包含 diff/status 的验证链，均因自动安全评估服务不可用而未开始执行；在这一时点只有落盘/静态证据。后续用户实际重验结果如下。未接真实 Provider 或 worker，也未暂存、提交、推送。

用户随后实际执行新增四文件 gofmt、run/scheduler 专项、全量 test/race/vet/diff/status，完整链通过且 stderr 为空。专项 run/scheduler 为 0.554s/1.056s，全量 run/scheduler/storage 为 0.191s/0.952s/0.642s，race 为 2.383s/3.009s/1.470s；部分其他包使用缓存。共享预算/槽位基础已验证，仍不代表真实 Provider 或数据库验收。最新用户 status 为 main...origin/main，新增四文件可见、未显示暂存条目。

### Provider 控制层接入约束（继续开发）

- 平台适配只实现 LLMProvider.Generate，不暴露 StreamingProvider 或未持久 chunk；未来后端可内部使用流，但必须明确确认资源关闭后才释放槽位。既有无输出限制的 Provider 不能直接包装冒充有界后端。
- 可信 Backend 必须给出覆盖全部消息/工具协议开销的输入上界，实际实施每次输出限制，遵守取消/期限；一次尝试不含隐藏重试。估计和尝试均须持调用槽位。
- 主/摘要控制器属于同一 run，共享账本、全局槽位与可取消执行上下文；不可界定、预算耗尽、异常用量或调用期限到达时阻断整次 run，避免摘要失败被内核降级后绕过硬闸。
- 只有完整成功、usage 完整且资源关闭确认后才退款；取消/失败/不完整用量保留预留。资源关闭不明确时保留活跃槽位并关闭全局新接入，可信执行器必须停止服务/执行并处理不确定收尾，不能当作成功 Close。
- 控制层 Close 必须停止接入、取消并等待实际调用返回，不另起 goroutine 超时逃逸。无法强迫不守约的后端停止；许可/同会话执行权仍由真实执行器管理，不能因取消或 Close 调用即提前释放。
- 平台错误不会自然改写内核 session/end 为 budget；后续执行器须根据可信控制证据映射平台终态，不能伪造内核事件。真实 HTTP/SDK 后端、worker 与启动恢复继续单独接入/验收。

已落盘 `internal/platform/modelcall/provider.go` 与 `provider_test.go`：可信 Backend/Reply 证据、主/摘要 Group、同步 Generate 适配、槽位内本地输入上界预检、调用期限、预算结算、共享停止上下文、取消并等待实际返回的 Close，以及关闭不明确的全局接入阻断。只实现 LLMProvider，不使用 WrapProvider，不改内核或 HTTP。新增测试覆盖共享预算、未知/不完整/异常用量、独立重试、无边界拒绝、预检与调用期限、迟到成功拒绝、Close 不提前返回/放槽、不明确关闭，以及实际 harness 配合合成后端的成功和 thinking/action 调用次数闸。

助手当时尝试新 package 的 gofmt、专项 test/race、全量 test/race/vet/diff，因自动安全评估服务不可用未执行。用户随后实际格式化 modelcall 并完成 11 项测试、全量 test/race/vet/diff/status；专项 0.984s、全量 0.510s、race 1.743s 均通过，其他部分包使用缓存。测试中的输入上界/输出限制/关闭证据为合成 fixture，包含实际 harness 装配，但不证明真实 tokenizer、HTTP/SDK、流关闭或模型费用。最新用户 status 仍为 main...origin/main、未显示暂存条目；未提交推送。

### OpenAI 协议后端实施边界（本地 Go 回归已通过，真实端点待验）

已加载 API discovery 指导；Orbit 查询、官方参考 WebFetch 与 SDK 搜索命令因自动安全评估服务不可用未执行，没有在线发现/集成结果。只读复用本机固定 openai-go/v3 v3.30.0 的生成契约：ChatCompletionNewParams.max_completion_tokens 包含可见与 reasoning 输出，max_tokens 已弃用；n 必须固定 1，finish_reason=length 表示达到请求输出限制。该契约不是所有兼容端点或模型的支持证明。

- Web 行动阶段使用 `stream=true` 和 `stream_options.include_usage=true`，保留调用槽位直到流关闭。思考和摘要使用 `stream=false`。两种请求均设置 max_completion_tokens/n=1/store=false。不做 max_tokens 自动回退、不自动重试或跟随重定向；请求体不可重放，HTTP/1 独立连接关闭复用及 HTTP/2，避免底层隐藏模型请求重试；不关闭 TLS/证书验证或继承环境代理。
- 输入上界采用管理员核验的固定端点+模型硬输入 ceiling，覆盖消息、工具与协议开销；构造必须显式确认边界已核验。不是 tokenizer、字符近似或本地截断；未核验拒绝，错误管理员声明不能靠代码自行补成真实边界。预留整个 ceiling 的代价是可能较保守地拒绝预算不足请求。
- 请求/响应字节、消息/工具数量和调用时间有限；关闭每个实际响应体，包括失败/过大/非法 JSON/重定向。Close 错误明确返回资源未确认，控制层不放槽。usage 只有两个计数均存在且合法时才完整，明确 0 保留语义；重复字段/尾随 JSON/未知结束证据拒绝。length 中止整次 run，不让摘要降级继续绕过输出闸。
- 后端 HTTP 错误仅保留安全状态与分类，不透传 URL、正文、头或凭证。只编写本地 mock socket/TLS/关闭错误测试，不运行真实模型，不读取真实密钥，不改既有内核 Provider/CLI；真实端点能力、账单、PG、worker 与 HTTP 成功路由仍需独立验收。

已新增 `modelcall/openai.go`、`openai_wire.go`、`openai_test.go`，并增量修改 `provider.go`/`provider_test.go`；以下实现已通过用户本地 Go 回归，实际供应商能力仍须另验：

- `NewOpenAIBackend` 只接受可信部署配置及显式硬边界核验声明；主/摘要共用 Group 后再直接注入 harness。HTTP/1 新连接、不可重放请求、禁用 HTTP/2/重定向/代理/自动压缩；保留证书验证，可注入复制后的可信 CA 池，不新增依赖。
- 序列化已有派生历史及工具定义，不构造新的 schema 消息序列；工具结果保留 tool role/call ID。请求明确设置 max_completion_tokens、n=1、stream、store=false；聚合源字节与最终 JSON 字节有界，不能静默丢弃未知角色或非法工具 schema。
- 成功、状态失败、过大、非法/重复/尾随 JSON 均关闭实际响应体；同时等待 net/http 允许异步执行的请求体 Close 确认，才返回资源证据。Close 错误不返回底层错误原文，资源未确认时不退款、不放槽并停止全局新接入。取消、返回或响应体 Close 本身均不等于请求体 Close 已完成；等待不通过 goroutine 超时逃逸。
- 两个 usage 字段均存在且可解析为整数才完整，零值保留；部分计数不退款且不对外宣称完整。负数/超界由共享账本检查，超大/非整数计数返回硬用量错误。除重复键外，也拒绝 Go JSON 解码的大小写字段别名覆盖，避免用量证据被改写。
- length 优先返回 ErrOutputLimit，即使工具参数已被截断，也不交付部分消息或丢掉输出闸；控制层新增 typed 硬错误识别，后端自己的更早 deadline、协议/响应体边界、输入/调用/用量闸也停止整个 Group，不被摘要 best-effort 降级绕过。普通网络/HTTP 上游错误仍保留预留，不暗中重试；每次独立尝试都需新额度。
- 新增 9 个 OpenAI 顶层测试与 1 个控制层硬错误测试，覆盖本地 HTTP socket 的实际请求参数/工具历史、无重定向/重试、对端断开、TLS 验证/HTTP1、预检/数量/字节闸、usage/结束证据、输出触顶/后端期限，以及 request/response Close 等待与关闭错误。关闭错误和异步关闭使用明确的 RoundTripper 夹具；不是实际 socket Close 错误、真实模型或 Web 进程验收。

历史：助手尝试 modelcall gofmt、专项（90s 测试总期限）、全量 test/race/vet/diff/status，因自动安全评估服务不可用未执行。用户随后实际格式化 modelcall 并完成全部 21 项顶层测试及全量 test/race/vet/diff/status，完整链成功、stderr 为空：专项 modelcall 1.066s，全量 modelcall/archtest 1.186s/0.618s，race 2.391s/1.623s；部分其他包使用缓存。该结果覆盖 OpenAI 协议后端与硬错误增量，不证明真实模型/PG、实际 Web/浏览器或最新 executor 代码。最新用户 status 为 main...origin/main、未显示暂存条目；未暂存提交推送。

### 单个持久领取任务执行器（初版 Go 回归已通过，非完整 worker）

已落盘 `internal/platform/executor/{executor,store,postgres}.go` 及测试，另新增 `storage/execution.go/test` 和显式 PG 测试、增量修改 `run/completion.go/test`。它们位于上述 21 项通过之后，用户已另行实际执行以下初版验证：

- `Executor.Execute` 只接收可信 ClaimedRun；按有界活跃 map 排斥同会话并发。领取前的公平性仍由数据库队列负责，本包不自动 Claim、不装配 HTTP，不拥有 DB 或 permit。
- 有限归属探针核验当前本地许可、DB 登记实例、精确 run 绑定与确认区间；独立有限轮询追赶持久 cancel_requested，持续到模型/Store 清理完成。DB/许可故障立即停所有本地接入、取消执行并关闭新调用槽位。
- 当前 corpus/workspace/固定 model 的再授权仍是可信部署 hook，**尚未生产接通**。工具最多一个受限 read_file，拒绝 Subagent、其他名称/副作用、平台路径；仅 name/meta 检查不能证明任意注入工具安全，实际装配必须复用现有 Web 强隔离 wrapper。私有 TraceDir 与工具根按 inode 祖先验证不重叠；不创建或接管用户目录。
- 绑定 Store 经 OpenWithStore 打开；从事件读取累计 B，checked-add B+Q/会话 ceiling，创建一次共享 CallBudget/Group，直接将 Group.Context/Main/Summary 注入真实 harness；无 Inbox、Approver 或评测 WrapProvider。
- trackedStore 给每次 I/O 有限 context，锁存读取/写入/确认序号故障，Append 不明确不重试。harness 即使返回 nil Result，也保留原 Session/Store 做实际关闭与错误确认；Group/Store Close 不起 goroutine 超时逃逸。
- 成功执行返回后捕获原因，避免清理期迟到取消/期限覆写结果；可信预算证据解释本次合法 ending pair，而不改写事件。普通 caller context.Canceled 不证明用户取消，必须观察持久取消且因该取消停止。
- 所有资源实际停止/关闭后才用独立有限 context Finalize。基础设施或资源未确认时停止服务，跳过终态 ACK，保留 DB 活跃归属用于已验证的启动恢复；不提前释放 permit。Done 只通知停接入，Close 才 join，Done 不是停止证明。
- 测试代码覆盖真实 harness + 合成后端、历史/B+Q、thinking/action 次数闸、持久取消与关闭 barrier、重复会话、停服务 join、清理期间归属探针、迟到取消、输出/期限/调用预算、写入/commit ACK/资源/关闭/finalize 不明确，以及 Store 有界 I/O/连续确认；初版 14 项顶层测试及全量 Go 回归已由用户执行通过，是实际 harness + 合成后端/Store 的证据，不是实际 Web、真实模型或真实 PostgreSQL 证据。
- 初版内核轮边界测试明确确认 continue + max_turns 保守中断；运行中 deadline 的真实 harness 测试已验证 failed/duration_budget。后续两种有限边界解释及测试已通过用户最新 Go 回归，见下文；不补写内核事件，不把初版保守测试通过等同于该路径 failed 验收或步骤 5 完成。

历史：助手尝试 executor/completion/execution 的 gofmt 与专项（90s）时，自动安全评估服务不可用，命令未开始执行。用户随后实际执行格式化、三包专项（-count=1 -v -timeout=90s）、全量 test/race/vet/diff/status，完整链成功、stderr 为空。executor 14 项顶层测试通过（0.876s），run/storage 专项 1.527s/1.169s；全量 executor/run/storage/archtest 为 0.764s/0.656s/0.902s/0.473s，race 为 1.744s/2.833s/1.978s/2.539s；modelcall 及部分其他包使用缓存。TestExecutionStatusRejectsBeforePoolIO 通过；TestPostgresExecutionStatusBindsAuthorityAndCancellation 及其余 PostgreSQL 用例明确因 CLAW_POSTGRES_TEST_DSN_FILE 未设置而 SKIP，父测试 PASS 不算数据库验收。运行中 deadline 已验证为 failed/duration_budget；轮数边界初版测试只验证保守 interrupted，未完成该路径的 failed 验收。最新用户 status 为 main...origin/main、无暂存条目，不是实时远端证明。没有后台 agent、真实 PG/模型/Web 运行或暂存提交推送。下文轮边界增量不沿用本次结果。

### 轮边界终态解释增量（契约先行，用户最新 Go 回归已通过）

不修改内核：engine.Run 在下一轮开始前检查 budget/maxTurns，先前轮次已写 turn/end(continue)，随后直接写 session/end(budget/max_turns)。初版真实 harness 已证实 max_turns 形状；保守 interrupted 测试通过不等于预期 failed 已交付。

本次平台解释仅增加以下两种边界 pair，仍要求两条是本 run 确认区间末尾、连续相邻且 turn>0，实际执行已停止且资源关闭确认：

- continue + max_turns：ExecutionFailed 且可信 MaxTurnsReached（仅 errors.Is(runErr, engine.ErrMaxTurnsExceeded) 生成），BudgetReason 必须为空。
- continue + budget：ExecutionFailed 且 BudgetReason 为 token_budget/duration_budget/budget 闭集中的非空值。

它们只进入 failed 分支；普通模型停止/错误、任意不匹配、旧 run、只有 session/end、缺号、无可信失败或关闭未确认仍不因此获得完成证明。显式持久用户取消原有规则不变。正常 succeeded 仍要求同原因 model_stopped pair。新增真实 harness 的轮边界 max_turns/token_budget 测试及拒绝矩阵，不构造另一份历史、不补写或改写事件、不修改公开 DTO/OpenAPI。此增量后来已由用户另行验证通过，不沿用上面的 14 项通过记录。历史：助手再次尝试四文件 gofmt、三包专项、全量 test/race/vet/diff/status，仍因自动安全评估服务不可用未开始执行；本次 Git 状态/文档定位命令也未执行。最新成功状态证据仍来自用户之前的输出。

### Worker/coordinator 实施契约（组件 Go 回归已通过，生产装配未完成）

- Worker 独占一个尚无活跃执行的 Executor；绑定后拒绝外部直接 Execute 和第二个 Worker。固定容量令牌在 ClaimNext **之前**取得，覆盖正在领取和正在执行的任务，不先领取后等容量。
- 单个领取循环，数据库仍是排队/FIFO/租户公平性事实源；不维护内存任务队列、不再次提交或重试 Claim/Finalize。Notify 仅是容量为 1 的合并唤醒，定时补偿漏通知；不携带任务正文。
- Claim 与 Finalize/本地执行权释放共享短 transition 闸，覆盖终态已 commit、ACK 尚未返回的窗口；否则下一同会话任务可能被 DB 合法领取，却被尚未移除的本地 active 拒绝。闸不跨模型/工具调用，只在实际关闭后串行化短持久操作；ACK 不明确先停服务，不放行新领取。
- 使用调用方提供的服务生命周期 context，不使用浏览器/HTTP 请求 context。每次 ClaimNext 有限期限；任何已开始领取的错误或迟到成功都可能不明确，立即停服务，不重试，不执行不明确任务。
- Done 立即通知停止 HTTP/队列接入，不代表已停止。Worker.Close 必须 join 真实领取、执行和关闭；Executor.Close 在绑定 Worker 后委托同一个 join，不能漏掉在途 Claim。
- 正常退出不把停机诱发的 ErrStopService 当成新的基础设施故障；实际领取、Store、归属或资源不明确仍返回错误。许可/DB 由外层持有，资源不明确时不得提前释放许可或新实例接管。
- PostgreSQL 适配只转调现有 ClaimNext；须由外层先完成许可/实例登记和恢复，再构造 Worker。当前尚未接生产 Authorize/HTTP/池生命周期，不启动实际 Web，不关闭 503 闸。

已新增 worker.go/worker_test.go，增量修改 executor.go 的独占接入/Close 委托/终态 ACK 闸及 postgres.go 的 Queue 适配。11 项顶层测试已编写：容量先于领取、独占执行器、通知/补偿轮询、实际模型返回前不 Close、领取超时/迟到成功/ACK 不明确、服务取消不冒充用户取消、两会话并行、非法/重复领取、配置/已关闭拒绝、Store Close 屏障、终态 ACK/本地 active 释放屏障，以及未知 lease 保留/停止队列。使用实际 harness 配合合成 Queue/Repository/Backend，不是 PG 或实际应用证据。

历史（后续用户验证已通过，详见前一批组件记录）：助手尝试包含上一轮轮边界增量的 gofmt、三包专项及全量 test/race/vet/diff/status，再次因自动安全评估服务不可用未开始执行；之后补充 transition 闸及屏障测试同样未验证。本轮 Git/status/指引定位命令未执行，没有后台 agent、真实 PG/模型/Web 运行、暂存提交推送。初版 14 项通过不覆盖此批增量。

### 生产再授权适配契约（独立 Go 回归已通过，生产装配未完成）

- 再授权先从 PostgreSQL 的 owner 范围查询读取不可变 journal/workdir/model/source，并与 seq=1 的 session/start 核对；不信任 Claim 或浏览器单独提供的来源。Claim 的 owner/session/workdir/model 必须与权威证据完全匹配，model 还须等于部署固定值。
- Manager 在执行前重新读取私有 ready journal、manager 身份及 `.owner`，验证独立私有 files 目录和固定路径；无需等待创建锁，不运行全量 Reconcile，不删除、补写或接管资源。数据库提交但 Confirm 未完成时拒绝执行，留待启动对账。
- Catalog 提供并发安全的管理员 grant 更新；每次执行读取当前 grant，撤销/版本或摘要不匹配拒绝。空语料只允许空版本/摘要。不将 grant 更新开放为 HTTP 输入；执行中撤销的追赶仍需生命周期装配，不能把一次检查视为永久授权。
- 将现有强隔离 Web read_file 实现移动到平台 session 包，旧 Web 与新 Authorize 复用同一实现；不改 CLI 工具，不靠 name/meta 检查代替根约束、链接检查和 8 MiB 有界读取。
- DB/私有目录/来源证据故障返回 typed ErrAuthorizationUnconfirmed，Executor 停所有接入并跳过 Finalize，保留 DB 活跃归属供已验证启动恢复；当前 grant 撤销则不运行模型/打开 Store，保守 interrupted/恢复阻断，不伪造成功或把普通无权访问当全局故障。context 取消与期限仍按原控制证据处理。
- Trace 仅选择外层已准备的私有根下、绑定 run ID 的既有独立目录；路径不能与任何平台 corpus/workspace/state 根重叠，不创建、覆盖或复用未知产物。每 run 的目录创建、产物预算与保留策略仍由后续 lifecycle owner 实现，缺目录拒绝，503 不解除。

已落盘 `session/authorization.go/test`、`read_tool.go/test` 与 Catalog 并发 grant 更新，`storage/authorization.go/test/integration_test`，以及 `executor/authorization.go/test`；另将 cmd/web/workspace_read.go 改为共享实现的兼容入口，并在 Executor 识别授权权威故障。新增 15 项顶层测试覆盖 ready/创建锁、私有 journal/marker/目录变更、grant 撤销与固定来源、grant 并发/切片隔离、trace 根与既有产物拒绝、直接 Execute 隔离/读取上限/取消、DB 来源/owner/start 核验及 I/O 前拒绝、真实 harness + 合成 DB 来源的工具执行，以及拒绝/权威丢失时无模型/Store/虚假终态。显式 PG 的来源测试依旧只在专用测试连接下执行。

助手尝试这批 12 份代码的 gofmt、四包专项及全量 test/race/vet/diff/status，自动安全评估服务不可用，未开始执行。此前 Git/status/文件定位命令同样未执行，没有 Agent、真实 PG/模型/Web 运行、暂存提交推送。新增适配不沿用上一批 Worker 通过结论。

用户随后执行以下复现入口，助手已核验完整输出 `bdonq6ahh.txt`：12 文件 gofmt、四包专项、全量 test/race、vet、diff 检查及 status 的 `&&` 链均完成。专项 Web/session/executor/storage 为 3.011s/3.078s/1.795s/1.065s；全量为 0.965s/2.607s/2.741s/1.215s；race 为 2.341s/4.231s/3.808s/3.402s，部分其他包缓存。新增 15 项顶层测试中 14 PASS、1 PG SKIP；所有显式 PG 用例因连接未设置而跳过。真实 harness + 合成 DB 来源/Backend/Store 不等于实际 Web、真实模型或 SQL 验收。vet/diff 无输出且命令链到 status，确认通过；当时 main...origin/main，仅未暂存修改/未跟踪文件，不是实时远端证据。未暂存、提交或推送。

此批复现入口（明确跳过真实 PG）：

```bash
root=/Volumes/work/github/go-tiny-claw &&
gofmt -w "$root"/cmd/web/workspace_read.go "$root"/internal/platform/session/{catalog,authorization,authorization_test,read_tool,read_tool_test}.go "$root"/internal/platform/storage/{authorization,authorization_test,authorization_integration_test}.go "$root"/internal/platform/executor/{executor,authorization,authorization_test}.go &&
CLAW_POSTGRES_TEST_DSN_FILE= go -C "$root" test ./cmd/web ./internal/platform/session ./internal/platform/executor ./internal/platform/storage -count=1 -v -timeout=90s &&
CLAW_POSTGRES_TEST_DSN_FILE= go -C "$root" test ./... &&
CLAW_POSTGRES_TEST_DSN_FILE= go -C "$root" test -race ./... &&
go -C "$root" vet ./... &&
git -C "$root" diff --check &&
git -C "$root" status --short --branch
```

### Trace 产物分配器实施契约（独立 Go 回归已通过，生产装配未完成）

- 平台分配器仅在管理员既有私有、独立、空的 trace 根首次初始化；根和管理器身份固定。持久记录只保存资源所有权、预留额度及文件清单，不保存任务/消息历史，不是数据库降级。
- 每 run 在创建目录前持久预留完整 MaxRunBytes；全局及租户的保留目录数量/预留字节均有界。失败、封存和重启不退款；未知目录、缺少所有权、未完成意图或不明确持久操作拒绝继续，保留现场。
- 产物目录为 traceRoot/runID/files，容器内 `.owner` 与私有记录核对；工作区和所有平台根均与 traceRoot 隔离。直接写入仅接受可信固定平面产物名称，字节/文件额度在 I/O 前校验，持久预留后独占创建，确认 Write/Sync/Close，不覆盖、不截断、不重试。
- 封存先验证已完成写入；保留期内不回收额度。显式清理仍需可信生命周期回调确认 run 已终态且旧执行已停止，不因时间或本地封存替代 PostgreSQL 证据；只逐项删除本管理器已创建且清单/权限/链接核验通过的文件及空目录，不递归删除未知资源，不删除管理员提供的根。
- Close 停接入并 join 已开始的本地操作，不拥有 DB/许可。普通磁盘 Sync 不承诺硬期限；外层须保持许可直到真实 join。重启需要已取得单实例许可且旧实例确实停止，分配器不提供自己的跨进程锁或跨机器接管。
- **尚未生产装配**：harness 目前直接 ExportTraceToFile、Registry 直接 spill 到工作区。新分配器方法只约束经它自身写入的产物，不把预留或事后检查称为这些旧写入路径的硬字节配额。通用 Trace/spill 输出接入需先评审通用扩展边界；本批不改内核/CLI、HTTP/OpenAPI，不提前解除 503 或标步骤 5 完成。

已新增 `session/trace_allocator.go/test`，并在 Manager 加入单个分配器绑定保护。实现 `Prepare/Lookup/Write/Seal/Prune/Close`；所有权 capability 带独立 token，旧 capability 不能操作清理后重新创建的目录。分配记录是私有规范 JSON（最大 8 KiB），启动和每次操作拒绝未知清单；目录/文件扫描有界。每 run 默认 32 MiB/32 文件，全局预留 1 GiB、租户 256 MiB，保留 24h；这是可配置逻辑额度，不包含物理文件系统开销，不限制仍未接入的直接写入。

新增 12 项顶层测试，覆盖封存/重开不退款、全局/租户数量与字节闸、直接写入名称/大小/数量/能力绑定、取消/无效配置/单个绑定、根重叠和未知资源拒绝、证据/链接/清单变化不删除、未完成意图/清理/写入与降低额度时重开拒绝、保留期/权威终态门槛和仅删除自建资源、迟到/失败 ACK、写入失败保留预留且不重试、真实本地文件写入配合 barrier 的 Close join，以及并发额度/在途操作 join。终态查询与写入/关闭错误使用明确私有 fixture；文件重开不是实际 Web 进程重启，没有真实 PG/模型证据。

助手本批尝试三文件 gofmt、session/executor/Web 专项及全量 test/race/vet/diff/status，仍被自动安全评估服务不可用阻断，未开始执行；随后只做静态 context 边界补强及清理路径的 os.Root 锚定：逐项核对打开的目录 inode、私有 marker/记录和普通单链接文件，确认目录句柄 Close 后才释放预留；没有执行新的命令，不能称编译/测试通过。文档同步 Agent 同样未启动，文档由主线程直接编辑；Git/status/文件搜索未执行，无后台任务、暂存、提交或推送。以上 12 项新测试不沿用再授权那一批通过结果。

本批复现入口（在提示框加 `!`，明确关闭真实 PG 测试）：

```bash
root=/Volumes/work/github/go-tiny-claw &&
gofmt -w "$root"/internal/platform/session/{workspace,trace_allocator,trace_allocator_test}.go &&
CLAW_POSTGRES_TEST_DSN_FILE= go -C "$root" test ./internal/platform/session ./internal/platform/executor ./cmd/web -count=1 -v -timeout=90s &&
CLAW_POSTGRES_TEST_DSN_FILE= go -C "$root" test ./... &&
CLAW_POSTGRES_TEST_DSN_FILE= go -C "$root" test -race ./... &&
go -C "$root" vet ./... &&
git -C "$root" diff --check &&
git -C "$root" status --short --branch
```

用户随后实际执行上述三文件 gofmt、三包专项及全量 test/race/vet/diff/status；助手已核验完整输出 `bm02qw6vf.txt`，完整 `&&` 链到 status。新增 12 项 TraceAllocator 顶层测试全部 PASS；专项 session/executor/Web 为 4.433s/3.199s/2.899s，全量为 4.358s/1.953s/1.718s，race 为 5.999s/4.659s/2.322s（storage 全量/race 为 1.592s/3.275s），部分其他包缓存；vet/diff 无输出且后续 status 已执行，确认通过。命令显式清空 PG 测试连接，所有真实 PG 验收仍缺；终态/写入错误 fixture、文件重开及本地 barrier 不等于实际 Web、真实模型或进程恢复。status 为 main...origin/main，仅未暂存修改/未跟踪文件，不是实时远端证明；未提交推送。以上助手未执行的记录保留为历史时点，此结果独立覆盖 context/os.Root 补强与全部新增测试。

以上是分配器独立验证时点：当时尚未为 Authorize/Worker 准备目录，也未接替 harness/Registry 写入。此后通用输出 hooks 已独立通过 Go 回归，新 opt-in 平台适配已落盘但未验证，见下文；实际生产 lifecycle 尚未选择/装配新入口，没有后台清理器。503 闸和步骤 5 未完成状态保持，真实运行验收仍是后续项。

### 通用产物输出装配入口（设计依据先行，Go 回归已通过，非生产装配）

只读核验 `harness.go`、`registry.go`、`spill.go`、`observability/trace.go` 和架构规则后，在 [设计约束 §9.3](00-design-constraints.md#93-通用派生产物装配扩展2026-12-07实现前约束) 先记录通用演进理由。本批只修改既有 `harness/harness.go`、`tools/registry.go`、`tools/spill.go`，新增两个测试文件；不修改内核文件集合、事件/Store、CLI 默认行为、OpenAPI 或 001.sql，但确有通用内核实现差异，不能称“零内核修改”。

- `Options.TraceOutput` 完全替代默认 trace 导出，与 TraceDir 互斥且在 Session 打开前检查。读取/导出错误与运行错误合并；usage 正常时返回非空 Result，Session 仍由调用方真实关闭。默认路径继续保持 CLI best-effort 行为。传入的是整个会话事件派生的 Span，**不是本次 run 区间**；平台仍须独立处理 per-run 归因/保留与最大产物闸，不能把累计 trace 当本次指标。
- `Options.SpillOutput` / `tools.OutputSink` / `NewRegistryWithOutput` 仅替换大输出存储；短输出不调用 sink。统一 UTF-8 预览保持，回调返回最多 512 字节的非空/有效 UTF-8/无控制字符引用。失败明确记录 IsError 和既有 internal/canceled/timeout，拒绝默认工作区 fallback/重试，不把底层错误或未确认引用塞进模型文本。默认 CLI 相对路径/分页提示不变；启用子工具注册表时也传递同一 sink，但 Web 仍禁止 Subagent。
- Spill hook 接收执行 context；Trace hook 接收 context.WithoutCancel 的收尾 context，保留值而移除运行取消/期限。可信外部 Store/sink 必须自行限制每次 I/O，Run 实际 join 回调，不新起超时逃逸协程。单个工具结果错误本身不保证停止模型，平台仍须锁存产物 fault 并取消/停止服务。
- 新增 9 项顶层测试（tools 4、harness 5），覆盖实际 Registry/harness + 私有合成 sink、全文与已记录引用/错误、默认目录未触碰、失败/非法引用/控制字符/取消/迟到 ACK、并发同步返回、Trace 参数互斥、读取/导出错误合并及取消后回调 join。现有默认 spill/trace/I1–I8 测试仍须一起重跑。没有实际 Web/PG/模型、TraceAllocator 输出适配或授权分页读取证据。

助手尝试五文件 gofmt、tools/harness/archtest/executor 专项和全量 test/race/vet/diff/status，被自动安全评估服务不可用阻断，未开始执行；此后又静态补充控制字符拒绝、取消分类和测试回调失败返回，同样未验证。只读探索 Agent 未启动，工作由主线程完成，没有后台任务。用户上一批 TraceAllocator 的通过不覆盖本批通用扩展；未暂存、提交或推送，503 保持。

本批复现入口（提示框加 `!`；明确关闭真实 PG 测试）：

```bash
root=/Volumes/work/github/go-tiny-claw &&
gofmt -w "$root"/internal/harness/{harness,output_test}.go "$root"/internal/tools/{registry,spill,output_sink_test}.go &&
CLAW_POSTGRES_TEST_DSN_FILE= go -C "$root" test ./internal/tools ./internal/harness ./internal/archtest ./internal/platform/executor -count=1 -v -timeout=90s &&
CLAW_POSTGRES_TEST_DSN_FILE= go -C "$root" test ./... &&
CLAW_POSTGRES_TEST_DSN_FILE= go -C "$root" test -race ./... &&
go -C "$root" vet ./... &&
git -C "$root" diff --check &&
git -C "$root" status --short --branch
```

用户随后实际完成上述五文件 gofmt、四包专项及全量 test/race/vet/diff/status；助手核验 brwv1gd7f.txt，新增 tools 4/harness 5 共 9 项顶层测试全部 PASS，前段专项无 SKIP。专项 tools/harness/archtest/executor 为 0.864s/1.430s/0.562s/2.268s；全量为 3.443s/4.272s/1.883s/5.556s，race 为 3.738s/5.487s/3.021s/6.065s；部分其他包缓存。完整 && 链到 status，vet/diff 通过，stderr 空；main...origin/main、未显示暂存条目，不是实时远端证明。此结果独立覆盖取消分类、控制字符、8000 字节边界与回调 join 补强；明确关闭真实 PG，合成 sink/pathless Store/本地 barrier 不算实际 Web、模型或进程恢复验收。上面的助手未执行记录保留为历史时点。

### 平台产物输出适配实施契约（独立 Go 回归已通过，生产装配未完成）

- 先复用当前 DB 来源、ready journal、grant 和固定 model 再授权，再 Prepare 新 run capability；不 Lookup/复用旧产物来重执行。既有仅选择私有空 TraceDir 的入口保留兼容测试，新分配入口与它分离。
- 平台 Environment 增加私有 Artifacts 资源；Executor 在授权返回后立即接管，包括错误或迟到成功；绑定 owner/session/run 且仅一次使用。Artifacts 与 TraceDir 互斥，真实调用 harness 的 TraceOutput/SpillOutput，不再传默认目录。名称只用平台固定 trace.json/output_000001.txt（六位递增编号），不接受工具/请求路径；确认保存后只发布 artifact:<runID>/output_000001.txt 有限引用，不含 host path 或 token。
- 每次写入施加有限操作 context，同步实际 join。所有写入/读取/序列化/确认错误锁存并停止 Executor 新接入及后续主/摘要调用，不只生成一个可继续的 tool/result。容量与并发冲突不自动等待/重试/回退；已领取后分配额度耗尽且未发生 I/O 可保守任务中断，分配不明确则停服务。写入故障（含字节/文件闸）保留资源与 running 归属，交由明确恢复处理。
- 通用 hook 的全会话 Span 不用作本 run trace；适配器从同一 Session 已提交事件按执行前 before_seq 排他截取，复用 DeriveTrace，私有 trace 记录明确 scope/before/start/end。它不是另一份模型历史或账本，不修改内核消息/事件。序列化后仍过 allocator 字节闸，不宣称 JSON 编码临时内存、阻塞磁盘/RSS/物理容量硬上限。
- cleanup 先实际 Group/Session/Store 关闭，再关闭产物接入并 join；只有关闭与写入均确认才 Seal，最后才尝试 PostgreSQL Finalize；探针保持到产物收尾完成。Seal 不退款、不作为 DB 终态或旧进程死亡证据；失败不删除/补写、不释放 permit。此增量不提供后台 Prune、数据库清理查询或授权引用分页/下载 API，不扩大 Web 工具权限。
- 仍缺外层 HTTP/DB/permit/Worker 启动和停止装配、执行中 grant 撤销追赶及真实 PG/Web/模型/进程验收；503 保持，步骤 5 未完成，不进入 6/7，不提前提交推送。

#### 本批实际落盘与验证停点（2026-12-07）

| 文件 | 实际增量 |
|---|---|
| `internal/platform/executor/artifacts.go`（新增） | 一次性 run allocation；固定 spill 名称/有限引用；fault 锁存与立即 stop；本次事件区间 trace；关闭接入、实际 join 和有条件 Seal |
| `internal/platform/executor/artifacts_test.go`（新增） | 12 项顶层测试，使用真实私有 Manager/Catalog/TraceAllocator/隔离读工具及显式合成 DB/Repository/Backend；包含写入/Seal 错误、迟到 ACK 和关闭 barrier |
| `internal/platform/executor/authorization.go` | 保留旧 TraceDir 兼容入口，共用再授权 helper；新 WithArtifacts 在权威检查后 Prepare，错误/迟到回复保留资源责任，不复用 retained allocation |
| `internal/platform/executor/authorization_test.go` | 大文本在 Fingerprint/私有复制前准备；保留原 fixture 默认行为，不在 ready 后修改获准工作区 |
| `internal/platform/executor/executor.go` | 接管并绑定返回资源，传入两种 hooks；模型/Store 真实关闭后产物收尾，再停止探针并 Finalize；不拥有 allocator/DB/permit |
| `internal/platform/session/trace_allocator.go` | 仅更新 allocator-aware hooks 的接入注释，不改额度、Write/Seal/Prune/Close 协议 |

12 项顶层测试覆盖以下矩阵，用户本批独立验证已确认全部 **PASS**：

1. 当前 DB/ready/grant 检查先于 Prepare，保留能力不得复用执行。
2. 明确分配额度耗尽在模型/Store 前任务级 interrupted，不退款、不全局 stop。
3. 根 owner marker 改变或 allocator 已关闭，在模型/Store 前停服务，不 Finalize。
4. 无效配置在来源 I/O 前拒绝。
5. 实际隔离 read_file 的超长全文经 Registry/harness 保存；有限引用进入派生历史，trace 只包含本次两个新 turn。
6. 写入错误、字节/文件超额及迟到 ACK 停止后续模型调用，保留 ready/running，不 fallback/重试/Seal。
7. Store 已关闭后 Seal 错误或迟到 ACK 仍不得 Finalize。
8. Store Close 与 Seal 的实际 barrier join；Done 不是停止 ACK，Close 不提前返回。
9. Store Close 未确认保留 ready，不 Seal/Finalize。
10. 接管迟到/错误回复的匹配资源；foreign、reused、**绑定前已锁存故障**能力拒绝且不封存；TraceDir 冲突不执行。
11. 并发 Busy 锁存后首个 writer 即使写成功也不发布成功引用；finish join，不重试。
12. I/O 前取消不锁存存储 fault；重复 finish 不再 Seal，能力不得再次绑定。

最后一次静态补强在 `bind` 的同一 fault 锁内拒绝已有故障并发布 stop 回调，避免故障检查与回调安装之间的窗口；上述第 10 项增加绑定前故障拒绝子场景，在下述用户验证前没有新增顶层测试或执行证据，该静态补强随后被本批 12 项通过结果覆盖。Trace 检查 Session ID、before_seq 与连续 seq，写入/Seal 成功返回后再次核对操作 context 和锁存 fault。JSON 编码的临时内存不是 RSS 硬闸；本批也不宣称共享 ReadTool 的所有文件/root Close 错误已经纳入关闭证据。

助手此前尝试这六文件 gofmt、三包专项及全量 test/race/vet/diff/status，安全评估服务不可用，整条命令未启动。恢复后尝试工作树/规则定位检查仍被同一服务阻断；只完成 Read/Edit 静态核查与文档同步，没有格式化、编译、测试、race、vet、diff/status 或暂存区/实时远端的新证据。上一批 brwv1gd7f.txt 的 9 PASS 产生于本批代码之前，不能用于本批验收；没有后台任务、实际 PG/Web/模型/重启、分支、暂存、提交或推送。

用户随后实际完成下述六文件 gofmt、三包专项及全量 test/race/vet/diff/status，助手已核验完整输出 `bd2z2uesf.txt`：新增 12 项顶层测试全部 PASS，包括 `faulted_before_bind` 子场景；三包专项无 SKIP。专项 executor/session/archtest 为 7.606s/3.874s/1.360s；全量 executor/archtest 为 5.916s/0.683s，race 为 7.641s/1.602s，session/storage 等部分其他包使用缓存。完整 `&&` 链到 status，vet/diff 通过、stderr 空。命令显式清空真实 PG 测试连接，storage 缓存通过不算 SQL 验收；实际隔离 reader/分配器/Registry/harness 与合成授权来源/Store/Backend、关闭 barrier 不是实际 Web、真实模型或进程恢复证据。以上助手未执行记录保留为验证前的历史时点，不能继续把本批标为未验证。当时 main...origin/main、仅未暂存修改/未跟踪文件，不是实时远端证明；未分支、暂存、提交或推送。本次文档同步发生于该命令之后；助手尝试再次执行 diff --check/status，安全评估服务仍不可用，命令未启动，文档更新后的检查仍待执行。提交前仍须审查最新具体差异、暂存区和分支。

本批独立复现入口（提示框加 `!`；显式关闭真实 PG，不重复 mod tidy）：

```bash
root=/Volumes/work/github/go-tiny-claw &&
gofmt -w "$root"/internal/platform/executor/{executor,authorization,authorization_test,artifacts,artifacts_test}.go "$root"/internal/platform/session/trace_allocator.go &&
CLAW_POSTGRES_TEST_DSN_FILE= go -C "$root" test ./internal/platform/executor ./internal/platform/session ./internal/archtest -count=1 -v -timeout=90s &&
CLAW_POSTGRES_TEST_DSN_FILE= go -C "$root" test ./... &&
CLAW_POSTGRES_TEST_DSN_FILE= go -C "$root" test -race ./... &&
go -C "$root" vet ./... &&
git -C "$root" diff --check &&
git -C "$root" status --short --branch
```

新 opt-in 接入的源码不是实际服务已选择该入口的证据；旧 TraceDir 路径仍不受 allocator 字节保证保护。完整 permit/实例恢复/DB/Worker/HTTP 启停、执行中 grant 撤销追赶、权威 Prune 与授权取回仍待装配，真实 PG/Web 进程恢复另验。步骤 5 未完成，v1 503 保持，不进入步骤 6/7，不提前提交推送。

### 前一批组件验证记录与可复现入口

用户实际执行下列七文件 gofmt、三包专项、全量 test/race/vet/diff/status，完整 `&&` 链到达状态查询，stderr 为空。专项 executor/run/storage 为 1.834s/1.071s/0.671s；全量为 0.867s/0.669s/0.855s；race 为 2.266s/2.929s/3.399s（modelcall 2.881s，部分其他包缓存）。executor 26 项顶层测试，包括 typed 轮数证据、真实 harness max_turns/token_budget 轮边界与 11 项 Worker 测试全部通过；run 四种轮边界及拒绝矩阵通过。PG 用例明确因测试连接未设置而 SKIP，包含子用例全部跳过的父 PASS，不算数据库验收。最新 status 为 main...origin/main、无暂存条目；go.mod/go.sum 与多份既有存储文件仍有修改，具体差异/实时远端未核验，未提交推送。

上述各段“未执行验证”保留为助手被阻断的历史时点，由本段用户最新结果更新；本次无真实 PG/模型/Web 进程或浏览器运行。

在提示框以 `!` 前缀执行以下命令；本次没有新增依赖，不必重复 mod tidy。仅格式化轮边界与 Worker 的七份 executor/终态增量文件，不覆盖已通过的 modelcall 或其他已有改动。此链明确关闭真实 PG 专项，仅验证非数据库 Go 路径，数据库另行显式验收；提交前仍需检查并排除其他已有改动：

```bash
root=/Volumes/work/github/go-tiny-claw &&
gofmt -w "$root"/internal/platform/executor/executor.go "$root"/internal/platform/executor/executor_test.go "$root"/internal/platform/executor/postgres.go "$root"/internal/platform/executor/worker.go "$root"/internal/platform/executor/worker_test.go "$root"/internal/platform/run/completion.go "$root"/internal/platform/run/completion_test.go &&
CLAW_POSTGRES_TEST_DSN_FILE= go -C "$root" test ./internal/platform/executor ./internal/platform/run ./internal/platform/storage -count=1 -v -timeout=90s &&
CLAW_POSTGRES_TEST_DSN_FILE= go -C "$root" test ./... &&
CLAW_POSTGRES_TEST_DSN_FILE= go -C "$root" test -race ./... &&
go -C "$root" vet ./... &&
git -C "$root" diff --check &&
git -C "$root" status --short --branch
```

真实 PostgreSQL 另行显式开启，私有文件由管理员准备；下面只有路径占位，不读取或展示密码/DSN：

```bash
CLAW_POSTGRES_TEST_DSN_FILE=/absolute/private/test-connection-file \
  go -C /Volumes/work/github/go-tiny-claw test ./internal/platform/storage -run '^TestPostgres' -count=1 -v
```

只允许 claw_test/claw_test_app、本次新建随机 schema。若测试账号缺 CREATE schema 权限，明确失败，不自动提权、切超级用户或复用/清空既有 schema。标准 Go、真实 PostgreSQL、实际进程、模型与浏览器证据分别记载。

步骤 5 完成独立验收后按用户授权单独提交推送。最近一次用户 status 输出为 main 且未显示暂存条目；新增预算/槽位后的最新工作树、具体差异、暂存区与实时远端仍未核验，故不暂存、不提交。提交前先建功能分支，不混入 Docker、数据库安装或用户其他改动，不使用 `git add .`。
