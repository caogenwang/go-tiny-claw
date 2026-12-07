# 步骤 4B：PostgreSQL 平台存储

日期：2026-12-07。状态：存储基础已落盘，用户确认整体步骤 4 已提交并要求继续步骤 5。mod tidy 与平台格式化已有执行证据；许可夹具修复后，用户完成 scheduler 专项、全量 test/race/vet 和 diff/status，存储/任务/许可基础 Go 回归通过（部分包使用缓存）。预算/调用槽位已通过用户后续专项及全量 Go 回归；含 OpenAI 后端/控制层增量的 modelcall 全部 21 项及全量 Go 回归已通过用户执行；用户随后已完成 executor 初版 14 项、run/storage 非数据库专项及全量 test/race/vet/diff/status，全部通过；所有 PostgreSQL 用例因测试凭证未配置而跳过。用户最新已完成轮边界/Worker 七文件格式化、executor 26 项/run/storage 非数据库专项及全量 test/race/vet/diff/status，增量通过，PG 仍明确跳过；此后新增 owner/source/start 的 SessionAuthorization 查询及平台再授权/共享读工具，新增 15 项测试（1 项显式 PG），用户已另行完成 12 文件格式化、四包专项及全量 test/race/vet/diff/status，完整链通过，新增测试 14 PASS、1 PG SKIP；SessionAuthorization 真实 SQL 尚未验收，最新记录见持久任务文档。显式真实 PostgreSQL、提交 ID/实时远端未验收/核验；最近用户 status 为 main，提交前须审查最新差异并建功能分支。具体输出与边界见 [持久任务、预算与单实例重启](web-durable-runs.md)，提交确认或 storage 包 ok 不代替数据库验收。

阅读说明：[步骤 4 实现逻辑与文件／数据库使用场景](web-session-storage-explained.md)，区分统一事件契约与后端能力、部署场景及实际交付状态。

## 实现前约束

- 复用 `session.Store`；PostgreSQL 位于 `internal/platform/storage`，不修改内核事件、Store 签名或三个业务注册点。CLI 仍默认 JSONL。
- 会话行保存已提交 head；事件 `(session_id,seq)` 为主键。追加按会话行、run 行顺序加锁，验证 expectedSeq，再以 `head+1` 插入；不使用数据库 sequence。事件、head 和 run 的 start/end/version 在同一事务提交，短事务不跨模型调用。
- 只读句柄不允许写入。执行句柄在构造时绑定 run 与执行器归属；每次追加再次检查归属、状态、恢复阻断和区间连续性。数据库行锁不代替步骤 5 的单实例许可与执行资源收尾。
- Head/ReadAfter 只读已提交前缀。分页固定一次事务快照内的 head，验证连续性、数量及 JSON 数据；缺号/数据库故障不能返回成功空历史。前缀不可变，运行账号不得修改或删除事件。
- 每次数据库操作有有限 context 期限；后台收尾写入同样有期限。追加错误（包括 commit 结果不明确）毒化该写句柄，必须关闭并重新读取权威前缀；不自动重试，不把重开读句柄当作中断 run 自动续跑授权。
- run 已记录用量只从该 run 的 `[start_seq,end_seq]` 扫描 assistant/message.usage，忽略 session/end 累计快照。无 usage 是 unknown/null，至少一个合法 usage 是 partial，明确零值仍是 partial；负数、整数溢出和超出公开安全整数范围均报错。
- schema 名是管理员配置、严格 ASCII 标识符，不接受请求输入。迁移显式执行，在已有专用 schema 内用事务和锁推进版本；不自动创建数据库、账号、安装基础设施或接管已有同名表。
- PostgreSQL Go 驱动留在连接装配边界；不向内核加入数据库依赖。凭证仅由工作区之外的私有文件读取，不打印 DSN、密码或解析错误的原文；非回环连接必须校验证书，不允许降级明文或关闭证书校验。

## 创建、幂等和跨介质恢复

创建成功需要工作区 journal/所有权标记、平台 ownership/来源、初始化 session/start 和幂等响应。文件系统与数据库不是一个事务：

1. 数据库持久保留身份 + createSession + key 的唯一创建占位及规范化请求指纹；并发同键不分配第二工作区。
2. 在事务外 Prepare 私有工作区；占位绑定完整 journal 证据，再短事务提交会话、seq=1 的 session/start 与成功响应。
3. 数据库确认后 Confirm journal，再允许返回首次持久响应；Confirm 失败保留数据和工作区，待恢复核对，不能删除已提交工作区。
4. 不明确提交、存储不可用或恢复证据不匹配时停止创建并保留资源。仅在没有活跃创建的启动恢复阶段对账；不能在实时请求中全量 Reconcile，避免删除其他请求尚未提交的工作区。
5. 重放先验证当前身份、资源 ownership 和当前语料授权，不借缓存泄露撤销后的资源。占位不因超时自动被第二执行者接管；步骤 5 的旧进程停止确认是恢复前提。

## 验收边界

真实数据库测试只能显式开启，连接 claw_test 的专用账号，在测试本次新建的随机 schema 中运行；拒绝 claw_dev/其他数据库。只清理本次成功创建的 schema，不删除用户既有目录、数据库或 schema。未设置测试凭证时显式 skip，不能记成 PostgreSQL 验收通过。

需验证：同 expectedSeq 并发唯一成功；回滚无跳号及事件/run 同时回滚；旧执行归属拒写；终态/恢复会话拒写；读取与 JSONL 的 DeriveMessages 一致；关闭并重开连接仍看到确认事件；连续两个 run 用量互不累计；有界取消和数据库锁等待；journal 的已提交、未提交、数据库失败和证据不匹配分支。

NOTIFY、安全历史/SSE、任务接收/领取/终态、单实例代次与未知消费预算分别由步骤 5/6 接入；本步不能用存储测试证明它们已可用。当前 HTTP 成功入口继续受依赖闸保护，内部事件不能直接返回浏览器。

## 2026-12-07 落盘与验证记录

| 位置 | 当前内容（Go 回归通过，真实 PostgreSQL 待验收） |
|---|---|
| `internal/platform/storage/postgres.go`、`migrations/001.sql` | 借用连接池、严格 schema 名、显式事务迁移/版本摘要校验、真实 ownership 查询；初始化已有专用 schema，不自动创建数据库/账号 |
| `events.go` | 绑定 owner/run/归属，连续 seq、行锁及 expectedSeq、事件与 run 区间/version 同事务，失败句柄拒写、固定快照分页 |
| `creation.go` | 创建指纹/身份范围、唯一占位/处理中冲突、至少 24h 的首次响应重放、journal 绑定、元数据/start/响应原子提交、重开来源与对账查询 |
| `connect.go`、`go.mod` | 私有文件加载、读取根隔离、TLS 降级拒绝、5s 连接期限和有界池；固定 `pgx/v5 v5.7.6`，用户 mod tidy 已下载并解析依赖；不声称已核验最新版或真实数据库连通性 |
| `internal/platform/run/usage.go`、`storage/usage.go` | 本次 run 区间分批读取/归属核对、unknown/partial 与安全 token 累加；不保存第二份计费计数 |
| `*_test.go` | 配置/句柄/安全 DTO/用量单测；显式 PostgreSQL 的并发唯一追加、事务中途回滚、创建原子回滚、连接重开/文件派生一致、两段用量、旧归属/恢复/终态/缺号/锁期限及对账失败 |

历史：助手最初尝试格式化、`go mod tidy`、专项/全量 test/race/vet 与 diff，因自动安全评估服务不可用而未执行；版本查询与 Git 查询也未取得结果。当时原有 `go.sum` 存在，但新依赖未解析，不具备编译证据。用户随后确认步骤 4 已提交，又实际执行 mod tidy/平台格式化及 Go 验证：首次全量在 scheduler 许可夹具处失败，独立 0700 state 目录修复后，scheduler 专项、全量 test/race/vet/diff/status 全部通过。依赖与非数据库回归已有执行证据，不能继续标为未编译；预算/槽位四文件已通过用户后续专项与全量 Go 回归；含 OpenAI 后端/控制层增量的 modelcall 后来已通过用户全部 21 项专项及全量 Go 回归；用户又实际完成 executor 初版 14 项、run/storage 非数据库专项及全量 test/race/vet/diff/status；所有 PostgreSQL 用例因 CLAW_POSTGRES_TEST_DSN_FILE 未设置而跳过，不算数据库验收。之后的轮边界及 Worker/transition 闸增量已由用户另行执行专项及全量 Go 回归通过，详见持久任务文档。

助手没有连接数据库、运行迁移、启动模型/应用、重装/重启容器或提交推送；提交确认与 Go 通过均不补齐真实 PostgreSQL或远端证据。步骤 5 的 002 增量迁移保持 001 原文与原摘要，不意味着迁移已经执行。

新增平台 TraceAllocator 只持久保存资源所有权、预留额度/文件清单及保留证据，不保存任务/会话历史，不是 PostgreSQL 降级；删除仍需可信回调确认 PostgreSQL 终态和旧执行停止。组件已由用户完成三文件格式化、三包专项及全量 test/race/vet/diff/status，新增 12 项测试全部 PASS；助手已核验完整输出，但未接入实际 trace/spill 写入；它不补齐 SQL 或 Web 重启验收，详见步骤 5 中央记录。最新通用 TraceOutput/SpillOutput 及 9 项测试已按设计约束 §9.3 落盘；用户另行完成五文件格式化、四包专项及全量 test/race/vet/diff/status，助手核验 brwv1gd7f.txt，新增 9 项全部 PASS。命令显式关闭真实 PG；不改变 Store/SQL/迁移，也未装配生产分配器或数据库终态清理查询。

平台产物适配增量（2026-12-07）：Artifacts/WithArtifacts/Executor opt-in 源码和 12 项测试已落盘；当前再授权后 Prepare，写入 fault 停服务，实际模型/Store 关闭及写入 join 后才 Seal，最后才尝试 Finalize。用户随后独立完成本批六文件 gofmt、三包专项和全量 test/race/vet/diff/status；助手核验 bd2z2uesf.txt，新增 12 项全部 PASS，含绑定前故障子场景，部分其他包缓存。助手此前被阻断记录是历史，本批结果独立，不沿用通用 hooks 的 9 PASS；真实 PG 显式关闭，storage 缓存通过不算 SQL/实际 Web 验收。Seal 不是 PostgreSQL 终态或旧执行已死亡的证明；未新增 SQL/迁移/Store 行为、数据库终态清理查询或 fallback。完整生产 lifecycle、权威 Prune 回调与真实数据库验收仍待接入，详见步骤 5 中央记录。

最新实际生命周期源码已接固定配置/许可/pool/CheckVersion/StartInstance。新增 `StartupWorkspaces` 在已登记本次 permit 下以只读 RepeatableRead 短事务获取有限完整会话来源，核对 owner/journal/固定 model/seq=1；任何 `web_session_creations.response IS NULL` 直接拒绝，不删除、按年龄释放或接管占位，错误不返回部分清单。Manager 在 HTTP/Worker 前双向核验 DB 与文件清单，不调用递归删除 Reconcile。正常启动不迁移，不改已有 SQL 迁移或内核 Store。收尾实际 join 请求/Worker/产物/Manager 后才 pool→permit；不明确保留 authority 并驻留。

本批新增 16 项顶层测试，包含 1 项显式新 schema 的 PG 清单/占位拒绝测试。用户已独立完成本批 14 文件格式化、五包专项及全量 test/race/vet/diff/status，助手核验 b9rflv23m.txt；15 项非 PG 全部 PASS。命令显式关闭真实 PG，新增清单测试 complete/pending/corrupt_source/unregistered 四个子场景全部 SKIP，父测试 PASS 不证明新 SQL 已验收。HTTP 创建协调器、失败且未接受占位的安全恢复/明确释放及实际应用重启仍缺失，因此现有 v1 成功闸保持。数据库测试中的 running/终态是明确的 SQL 行 fixture，不是完整 Web、真实模型、执行器关闭或进程重启证明。详见[生命周期说明](web-runtime-lifecycle.md)与中央记录。

后续连接装配隔离补强：OpenPool 先规范化凭证父目录，再按 inode 祖先拒绝读取根深层别名，打开已核验路径并保留最终文件 Lstat/SameFile 检查；不放宽 TLS/证书验证。新增 connection_path_test.go 的 1 项非 PG 测试，以合成非法连接内容断言拒绝先于解析并保留工作区外合法别名；不连接 PG、不读取真实凭证。历史：助手的两文件验证尝试被安全评估服务不可用阻断，未启动。用户随后独立完成两文件 gofmt、凭证专项及全量 test/race/vet/diff/status，完整链通过、stderr 空，新加测试 PASS；结果不沿用首批 b9rflv23m.txt。专项 storage 0.661s，全量 Web/storage/archtest 1.245s/0.763s/1.207s，race 2.521s/2.199s/2.760s，部分其他包缓存。累计生命周期测试 17 项中 16 非 PG 已通过，真实 PG 显式关闭，不能称全部 PASS 或 SQL 验收。后续重验链见[中央记录](web-durable-runs.md)。

### 可复现入口

先在会话提示框用 `!` 执行（下载依赖不关闭 TLS）：

```bash
root=/Volumes/work/github/go-tiny-claw &&
gofmt -w "$root"/internal/platform/storage/*.go "$root"/internal/platform/run/*.go &&
go -C "$root" mod tidy &&
go -C "$root" test ./internal/platform/storage ./internal/platform/run ./internal/session ./internal/harness ./internal/archtest ./cmd/web -count=1 &&
go -C "$root" test ./... &&
go -C "$root" test -race ./... &&
go -C "$root" vet ./... &&
git -C "$root" diff --check
```

真实 PostgreSQL 专项另外显式运行，凭证文件须由管理员在仓库和 Agent 可读根之外准备。文件可包含使用既有私有 passfile 的连接配置，不需要把密码粘贴到聊天；不得传开发库。示例仅为路径占位：

```bash
CLAW_POSTGRES_TEST_DSN_FILE=/absolute/private/test-connection-file \
  go -C /Volumes/work/github/go-tiny-claw test ./internal/platform/storage -run '^TestPostgres' -count=1 -v
```

测试账号需要在 **claw_test 内**创建本次随机 schema 的权限；若现有权限仅限 `claw` schema，测试会明确失败，不自动加权限、切换超级用户或复用/清空既有 schema。未设置文件时日志明确 skip，这不是数据库验收。连接重开证明确认记录可重读，不等于容器重启或实际进程 kill/recovery 测试。
