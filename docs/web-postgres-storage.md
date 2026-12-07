# 步骤 4B：PostgreSQL 平台存储

日期：2026-12-07。状态：开发中，尚未编译、真实数据库验收或提交。4A 用户已确认提交；修复后的全量/race/vet 输出及远端状态未独立核验，不将旧失败或旧通过当作当前结果。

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

## 2026-12-07 落盘与未执行记录

| 位置 | 当前内容（未编译/验收） |
|---|---|
| `internal/platform/storage/postgres.go`、`migrations/001.sql` | 借用连接池、严格 schema 名、显式事务迁移/版本摘要校验、真实 ownership 查询；初始化已有专用 schema，不自动创建数据库/账号 |
| `events.go` | 绑定 owner/run/归属，连续 seq、行锁及 expectedSeq、事件与 run 区间/version 同事务，失败句柄拒写、固定快照分页 |
| `creation.go` | 创建指纹/身份范围、唯一占位/处理中冲突、至少 24h 的首次响应重放、journal 绑定、元数据/start/响应原子提交、重开来源与对账查询 |
| `connect.go`、`go.mod` | 私有文件加载、读取根隔离、TLS 降级拒绝、5s 连接期限和有界池；固定候选 `pgx/v5 v5.7.6`，版本查询/模块解析被阻断，不声称已核验最新版或下载成功 |
| `internal/platform/run/usage.go`、`storage/usage.go` | 本次 run 区间分批读取/归属核对、unknown/partial 与安全 token 累加；不保存第二份计费计数 |
| `*_test.go` | 配置/句柄/安全 DTO/用量单测；显式 PostgreSQL 的并发唯一追加、事务中途回滚、创建原子回滚、连接重开/文件派生一致、两段用量、旧归属/恢复/终态/缺号/锁期限及对账失败 |

助手尝试执行格式化、`go mod tidy`、专项与全量 test/race/vet 及 diff 检查，整条命令在自动权限评估服务不可用处被阻断，**没有执行**。依赖版本 WebFetch 与 Git 状态查询也未执行。`go.sum` 未手写、未生成；需要通过真实模块解析补齐，不能称当前代码已经可编译。没有连接数据库、运行迁移、启动模型/应用、重装/重启容器或提交推送 4B。

目前缺少 HTTP 创建协调器、失败且未接受占位的明确释放、已确认旧进程停止后的启动对账/占位恢复、受控配置与池生命周期装配；因此现有 v1 成功闸保持。数据库测试中的 running/终态是明确的 SQL 行 fixture，不是持久队列、真实执行器关闭或进程重启证明。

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
