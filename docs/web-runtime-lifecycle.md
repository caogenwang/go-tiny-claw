# 实际 Web 生命周期接线

当前状态（2026-12-08）：实际 Web 二进制 + 真实 PostgreSQL + 回环模拟模型已验证任务启停、重启、产物取回与过期清理。对测试输出注入权限异常后，观察到 HTTP 500、停止监听、原进程驻留且仍排斥另一许可持有者。不是实际供应商或浏览器验收。实施契约与逐批证据见[中央记录](web-durable-runs.md)。

## 启动

`cmd/web/main.go` 现在选择 PostgreSQL/permit/allocator-aware 执行入口，不恢复共享 chat，也不装配 Inbox/Approver/Subagent/MCP。

1. 仅接受显式 `-local-dev-auth` 与回环 IP；生产认证适配仍缺失，生产模式拒绝启动。
2. 读取私有平台配置，必须有 `runtime`。signal/service context 与 HTTP 请求 context 分离。
3. 取得同一持久本机 permit；配置中的 deployment/machine/state 必须长期固定。不能通过换目录或机器标识绕过旧执行归属。
4. 应用从私有连接文件打开有界 PostgreSQL pool；只 CheckVersion，不自动迁移、创建 schema/角色或重启数据库。当前二进制要求 schema **v9**。升级时先停止旧实例并备份，再按[部署手册](deployment.md#persistent-web)显式运行 `web-migrate -apply`。v6–v9 的差旅升级见[垂类开发报告](web-vertical-business-development-report.md)；v5 增加空会话的持久化删除意图，v3/v4 的事务通知与索引见[任务状态订阅与升级](web-event-replay.md#独立任务状态订阅内部组件)。
5. StartInstance 核对旧机器/锁身份，原子中断已知旧代次；未知归属拒绝。
6. 构造 Manager 并先处理持久化的空会话删除意图。核实归属和工作区证据，完成文件清理及数据库收尾，遇到不一致即停止启动。随后在已登记代次的 permit 下读取有限、完整、同一 DB 快照的会话来源清单，核对 owner/固定 model/seq=1。未接受创建占位直接拒绝，不按年龄接管。
7. VerifyStartup 对照全部 journal/marker/files 与 DB 清单；拒绝未知目录、缺少 DB 的 journal、未知临时 journal 和来源/路径不匹配。全部证据匹配后才 Confirm 已提交但未确认的工作区。**不调用递归删除 Reconcile，不自动清理占位。**
8. 打开 TraceAllocator（首次为管理员已准备的空、私有、独立根）。在启动 Worker 前，对已封存且到达保留期限的记录逐个核对数据库终态、owner/session/run 和旧执行绑定；当前 permit 必须与 DB 部署登记一致。只通过 `Prune` 删除已登记的文件和空目录，证据不符则停止启动。随后才构造固定有界 Backend/CallSlots、WithArtifacts Authorizer、PostgresRepository、Executor、Worker。
9. 最后才初始化本地登录并创建监听；owners 查询使用真实 DB。2026-12-08 起 submitRun/getRun/cancelRun 接到 `durableRuns`，createSession 接到 `durableSessions`（见[中央记录](web-durable-runs.md)）。步骤 6 接通历史、会话任务列表和会话 SSE。步骤 7 首页已可列出授权语料、创建和找回本人会话；会话列表复用已有 owner 分页索引，无新迁移。停接入时关闭共享追赶器以唤醒所有取数请求；等 HTTP handler、共享读者与数据库监听者实际退出后才关闭池。

源码首次启动会写本机许可/manager/trace 所有权标记、私有列表签名密钥 `state/list-cursor.key` 和本地虚构登录文件；仅写组件独占新建的资源，不覆盖管理员既有文件。

## 配置

复用 [私有配置样例](web-platform-local.example.json)，不要将它直接当可运行配置：目录和凭证文件均为占位，模型及硬边界尚未核验，所以样例 `bounds_verified=false` 有意拒绝启动。仅在管理员核验该固定 endpoint/model 的输入 ceiling 与 `max_completion_tokens`（含 reasoning）后才能声明 true；本地合成响应不能代替供应商边界证明。

- `runtime` 固定 deployment/machine、dsn_file/schema、trace_root、执行与模型调用额度、接收额度 `queue_limits`、model。JSON 只存凭证文件引用，不存真实 DSN/key。
- corpora/workspaces/state/trace 是管理员预先准备的绝对独立目录；workspaces/state/trace 私有。凭证和配置在 Agent 可读根之外，连接文件还必须在 trace 根之外。
- `model.api_key_file` 是私有单链接普通文件，最多 4096 字节；应用读入后确认 file/root Close，不输出值。只有本地 mock endpoint 可省略。
- `-max-turns/-max-tokens/-max-duration` 现在实际传入 Executor，均有限且为正。max-tokens 是本 run 保守额度 Q；内核传 B+Q，会话 ceiling 另限。固定输入 ceiling + 输出 limit 大于 Q 时任务在模型调用前拒绝，不能靠字符估算调小 ceiling。
- `-base-url/-model/-thinking` 显式传入会拒绝，避免静默忽略或覆盖固定配置；thinking 改由 runtime 配置。旧 `-dir/-session` 继续拒绝。
- 主/摘要 spec 使用同一个固定有界 Backend；Executor 为每个 run 创建共享预算、槽位及停止上下文的 Group。`Compact` 保持零值，harness 默认关闭压缩；这不是专用廉价摘要模型或实际压缩验收。
- 默认产物保留期为封存后 24 小时。清理只在启动核验时发生，不是在线定时 GC；长期不停机的实例到期后仍占额度。未封存的 `ready` 记录即使其任务已中断也不会被自动封存或回收。到期即不能再下载，不依赖文件是否已经删除。
- 附件读取不占执行器写锁；Prune/Close 等待在途本地读取和句柄关闭。先完成数据库事务与磁盘读取，再写附件。下载名额从授权前持有至网络 flush：全实例 2 个、每租户 1 个、无等待队列，正文缓冲总量最多 64 MiB（不含运行时和网络开销）。网络写入期限 30 秒。客户端断线不锁存资源故障；已登记文件缺失、所有权证据异常或文件关闭失败则停止服务，allocator.Close 将故障传给实际生命周期，保留池与许可。

管理员准备既有依赖与私有配置后，实际应用入口为：

```bash
# 在包含 go.mod 的仓库根目录执行。
go run ./cmd/web \
  -local-dev-auth -addr 127.0.0.1:8787 \
  -platform-config /absolute/private/web-platform.json \
  -max-turns 25 -max-tokens 131072 -max-duration 5m
```

这是配置示例，不是可直接使用的测试配置。应用会启动 Worker，可能领取该 schema 中既有 queued；不要用开发/生产任务库做合成验收，也不要未经许可运行真实模型。可重复的进程验证入口见中央记录的 `TestPostgresWebOutputProcess`。

## 停止与故障驻留

- Worker.Done、signal 或监听失败关闭 HTTP 接入闸与模型新槽位接入，取消服务执行；浏览器断线不会直接取消持久 run。
- Shutdown 给 HTTP 有限期限，必要时 Close socket，但实际等待 Serve 和已进入的 handler。socket Close/Done/context.Canceled 都不是 join ACK。
- 同步 Worker.Close 等领取、执行、模型、Store、产物/Seal/终态；CallSlots active/waiting 均须为零。
- 然后 TraceAllocator.Close，最后 Manager.Join。Manager.Close 仍只取消，Join 才等真实复制/确认/核验；提前 Close Manager 会破坏在途产物 Seal 的身份核验。
- 完全确认后按 pool → permit 释放。数据库/执行/产物/请求/关闭不明确则锁存错误，不重试、不释放 authority；启动中途错误同样保守保留已取得的 permit/pool。
- 主进程停止监听后故障驻留，不自动 os.Exit 放锁。日志只说明安全状态，不透传 DSN/底层错误或凭证。管理员必须调查并明确终止旧进程；驻留不是健康服务，不能依赖第二次 SIGTERM 自动接管。若 permit.Close 自身失败，只能说释放未确认，不能保证锁仍持有。
- 普通磁盘/不守约后端不能承诺硬关闭期限；join 卡住时进程和许可保持，不以后台 goroutine 超时逃逸。

ReadTool 同时确认实际 file/root Close；allocator-aware Authorizer 将 typed 关闭故障接到产物 fault，阻断后续模型与 Seal/Finalize。不返回底层路径/错误，工具能力保持只读隔离。

## 后续凭证路径隔离补强（独立非 PG Go 回归已通过）

实际入口的 OpenPool 现规范化凭证父目录后，再按 inode 祖先拒绝 corpus/workspace/trace 及其深层别名；打开核验后的路径，保留最终文件符号链接拒绝和 SameFile 检查。新增 connection_path_test.go 的 1 项非 PG 测试，覆盖三种可读根的直接/深层别名/根别名及工作区外合法父目录别名；只用无法解析的合成连接内容，不连接数据库。

历史：助手两文件验证链被安全评估服务不可用阻断，整条未启动。用户随后独立完成两文件 gofmt、凭证专项及全量 test/race/vet/diff/status，完整 && 链通过、stderr 空，新加测试 PASS；专项 storage 0.661s，全量 Web/storage/archtest 1.245s/0.763s/1.207s，race 2.521s/2.199s/2.760s，部分其他包缓存。下文 b9rflv23m.txt 是首批版本证据，这次独立用户结果覆盖 connect.go 与新测试，不沿用首批通过记录。累计 17 项生命周期测试中 16 非 PG 已通过，PG 显式关闭，不算 SQL 或完整应用验收。重验入口及详细证据见[中央记录](web-durable-runs.md)。未启动真实应用/模型，未暂存提交推送；文档随后同步，未重跑文档同步后的检查。

## 首批生命周期测试与证据边界

新增 16 项顶层测试（15 项非 PG、1 项显式 PG）：用户独立验证中 15 项非 PG 全部 PASS，新增 PG 父测试虽显示 PASS，但 complete/pending/corrupt_source/unregistered 四个子场景全部 SKIP；不是 16 PASS，也不是 SQL 验收：

- Web 9 项：HTTP/Worker 关闭屏障、完整资源顺序、迟到启动 ACK、故障保留真实 flock 与不重试、Worker.Done 关闭实际回环 socket 后仍等待 join、停接入闸/旧路由、非法与已取消启动 I/O 前拒绝、私有合成 key/别名/链接/权限拒绝，以及主/摘要固定配置映射且不启用压缩。
- workspace 5 项：Manager 构造时限制全部 state 条目且不删除、完整已提交清单后 Confirm、未知/缺失证据不删除与不部分确认、Manager.Join 实际屏障、读工具 file/root 关闭错误与真实 Close 屏障。
- storage 2 项：非法输入在 pool I/O 前拒绝；显式新测试 schema 的完整来源/未登记代次/来源损坏/未接受占位拒绝与保留。

Web 生命周期的 pool/Worker/trace/manager 关闭错误使用明确私有 fixture；测试 flock 与回环 socket 为真实本机资源，但不是完整 PostgreSQL Web 启动或模型验收。读工具错误注入先真实 Close 再返回合成错误，不将其描述成实际磁盘关闭失败。

历史：助手的 14 文件验证链、Git 查询及文档 Agent 因安全评估服务不可用未启动，没有后台验证任务，也未绕过阻断。用户随后独立完成 14 文件 gofmt、五包专项（-count=1）、全量 test/race、vet、diff 检查及 status 的完整 && 链；助手核验输出 b9rflv23m.txt。专项 Web/session/storage/executor/archtest 为 2.777s/5.289s/2.688s/8.994s/2.274s；全量对应 1.780s/5.405s/0.549s/7.912s/1.530s，race 对应 3.082s/7.241s/2.435s/8.341s/3.664s，部分其他包使用缓存。vet/diff 无输出且链到达 status，确认通过；当时 main...origin/main，无暂存条目，不是实时远端证明。新增 15 项非 PG PASS 独立覆盖本批，不沿用旧 Artifacts 12 PASS。

命令显式清空 CLAW_POSTGRES_TEST_DSN_FILE，全部真实 PG 用例跳过；新增 PG 用例四个子场景 SKIP，不能用父 PASS 证明 SQL。配置样例尚无独立 JSON 解析执行证据，实际应用/模型未运行。HTTP 成功处理、创建占位安全恢复/释放、权威产物清理、授权下载、生产认证及完整应用取消/重启验收仍待完成；未暂存、提交或推送。
