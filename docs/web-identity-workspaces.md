# Web 步骤 3：身份、私有工作区与平台目录隔离

- 日期：2026-12-06。
- 状态：核心实现已完成格式化、编译和专项/全量 test/race/vet 回归，**用户随后确认步骤 3 已提交推送并要求进入步骤 4**。测试为用户在本会话执行；助手 Bash/Git 调用仍被自动权限评估服务不可用阻断，没有后台代理或绕过执行。
- 前置与历史：用户确认步骤 2 已提交并授权进入本步；先前 `main...origin/main` 输出仅为第三步提交前工作树，不是当前状态。提交 ID/最新分支/实时远端尚未独立核验，不阻塞用户已授权的步骤 4A 文件开发。
- 依据：[七步方案](web-concurrency-plan.md)、[既有 API 契约](web-api-contract.md)。不修改内核、不切换数据库、不安装新环境、不增加写/执行/MCP。

## 1. 交付边界与有意关闭的旧功能

`cmd/web/main.go` 不再装配全局共享 chat，也不再挂载 `/api/message`、`/api/session`、`/api/cancel`、`/api/stream`。这些路径统一安全 404。原 chat/旧 HTTP helper 保留供步骤 2 生命周期回归测试，**实际入口不可达**。首页暂时显示迁移提示，不继续运行会主动访问旧接口的页面。

九个 v1 operation 已接入统一身份、POST Origin/CSRF、方法/严格输入与资源归属边界。持久化所有权查询由 `resourceOwners` 接口注入，缺失依赖不是默认管理员，也不返回空历史。授权测试使用显式 fixture，不能作为真实数据库证据。

**本步不伪造持久成功**：v1 的成功处理仍返回带 Retry-After 的受控 503。包括语料/会话列表、创建、任务、历史和 SSE，均未宣称已实现其成功响应。拥有资源才能抵达依赖闸；越权与不存在统一 404。重开输入也先检查原 run 归属。只有步骤 4 的 PostgreSQL 事务同时持久化 ownership、来源、初始化 `session/start` 和幂等响应后，才能开放创建的 201；步骤 5/6 再开放任务 202 和安全事件/流。**不会增加 Web 内存数据库或文件会话数据库作为替代实现。**

这意味着本步完成后暂时不能用原聊天页面对话；前端迁移属于步骤 7。旧 `-dir` / `-session` 若显式传入，会拒绝启动；依赖这些参数或 `0.0.0.0` 的旧 Docker Web 启动方式不再兼容，未修改或验证 Docker 阶段产物。模型/预算参数保留，但当前入口不会调用模型。

## 2. 可信身份与本地登录

`internal/platform/auth`：

- Principal 由可信适配器提供；不信任 X-User-ID、X-Tenant-ID、Authorization 或请求体身份字段。
- 256-bit 随机不透明 Cookie 和绑定 CSRF token；服务端只保留 Cookie token 的 SHA-256。Cookie 为 HttpOnly、SameSite=Strict、Path=/，无 Domain；生产 Secure，HTTPS Manager 默认拒绝非 TLS 请求。
- 认证会话有有效期和固定容量，过期回收、注销撤销、并发安全。拒绝重复 Cookie、Origin 和 CSRF header。
- POST 精确匹配配置 Origin 与 Host，并常量时间比较绑定 CSRF；不信任转发来源头，不开放 CORS。
- `Verifier` 是部署适配接口。生产 SSO/身份系统尚未装配；**实际二进制缺生产适配器时拒绝启动**，不以本地身份冒充生产认证。代理终止 TLS 的部署需另外接入受控适配器，不能自行相信 X-Forwarded-*。

本地模式必须同时提供 `-local-dev-auth`、明确回环 IP 监听地址和管理员配置。拒绝 localhost、空主机、0.0.0.0、::、非回环地址；不能把“容器内监听任意地址、宿主机回环发布”作为此模式的例外。

本地虚构身份固定在服务器配置中。首次启动生成随机登录凭证到私有 `state/local-login.json`（0600），只记录 token 哈希到内存，不输出值、不覆盖既有文件。以后启动核对原身份与配置；变更时失败，交管理员处理，不自动重绑定。

本地认证辅助路径在 Agent OpenAPI 之外：

| 路径 | 行为 |
|---|---|
| POST /auth/local/login | 同源 JSON `{"login_token":"由服务器生成的本地凭证"}`；签发浏览器 Cookie 并返回 csrf_token。不允许传租户/用户字段 |
| GET /auth/session | 已认证后取得当前绑定 csrf_token，no-store |
| POST /auth/logout | 已认证 + Origin/CSRF；空体或 `{}`；撤销 Cookie，204 |

本地登录本身尚无预登录会话，通过精确 Origin/Host、JSON 媒体类型、禁止 CORS 和高熵服务器凭证防止登录 CSRF；所有已认证 Agent POST 另外验证会话 CSRF。请仅在本地浏览器/私有客户端使用凭证，不将 Cookie、登录 token 或 CSRF 响应贴进聊天、Git、URL 或测试输出。

## 3. 私有复制与来源

`internal/platform/session` 的 Catalog/Manager 是平台组件，不是内核事件存储：

- corpora/workspaces/state 必须为管理员已准备的绝对、独立目录。解析目录别名，按 inode 祖先关系拒绝重叠，覆盖大小写不敏感文件系统；workspaces/state 必须私有 0700。
- 配置文件必须为工作区/语料之外的私有普通文件。样例见 [本地配置](web-platform-local.example.json)，仅含占位目录和虚构身份，不含密码/数据库 DSN。
- 管理员审核、发布只读快照，`Fingerprint` 生成确定性路径/类型/大小/内容 SHA-256 清单摘要。ID 固定绑定版本与摘要；创建重新校验，变更不会悄悄升级旧 ID。
- 只复制获授权版本，无语料则空工作区。每个随机 s_ ID 使用独立容器目录和 files 子目录；来源版本、内容摘要和主体保留在平台创建 journal，工具看不到该 journal 或 `.owner`。
- 实体新建普通文件，不使用硬链接/符号链接；拒绝所有源链接、非普通文件、平台 `.claw` / `.git`、已知环境与私钥路径。摘要不能代替管理员内容审核，文件名规则不是通用敏感信息扫描器。
- 限制目录深度、条目总数（含目录）、单文件及总字节；枚举和复制读取也有界，响应取消检查 context。
- 默认最多 1000 条目、单文件 8 MiB、工作区 32 MiB、32 个工作区、管理范围逻辑文件字节最多 1 GiB。按每个已登记工作区的最大字节额度保守预留，空工作区也预留，不以实际小文件释放新会话额度；语料授权先于额度检查，无权访问或不存在的语料不会因额度耗尽改变 not-found 行为。
- 这是**管理器内的逻辑文件字节/数量上限**，不是文件系统物理块/空闲空间或全机硬配额。目录、journal/凭证、将来运行生成的产物需额外平台磁盘预算；物理磁盘限额与运行时产物额度仍待部署/步骤 5 验证。多进程同目录的排他许可属于步骤 5，当前入口不接受持久创建。

建议先使用空 corpora 和两组虚构身份，不将当前仓库整目录当快照。模型与数据库凭证始终放在 Agent 工作区外。

## 4. 创建失败与崩溃窗口

工作区 journal 仅证明平台创建资源的来源/所有权，**不是另一份会话历史或 PostgreSQL 替代后端**。

顺序：保守预留 → 持久创建 intent → exclusive mkdir → 随机 `.owner` 标记 → 新建 files/实体复制 → sync 文件和目录 → 等待权威数据库提交 → Confirm journal。

- 同次复制失败，只清理本调用确实新建且 inode 未被替换的目录及 journal。不删除根目录、既有用户目录或碰撞目录。
- 重启通过权威数据库回调 Reconcile。DB 错误不是“不存在”，不清理；已确认 ready 却找不到 DB 记录，也保留并报错。
- intent 已写但目录尚不存在：仅删除本管理器 journal。
- 目录存在且标记匹配、DB 明确没有提交：仅清理有所有权证据的未提交目录。
- 目录存在但标记缺失/不符或目录被替换：保留并要求调查，不因有创建 intent 就假装安全删除。
- DB 已提交但 Confirm 尚未完成：保留资源，DB 才是 ownership/会话事实的权威。

本步用受控回调测试这些恢复分支；真正 PostgreSQL 提交/响应丢失/进程崩溃联调仍属步骤 4，未执行。不能把文件 fsync 或 mock 回调描述成跨介质原子事务。

## 5. 工具拒绝与隔离范围

Web Tools 注册点现在仅注册独立受限 read_file；write/edit/bash/subagent/MCP 不只是策略拒绝，而是不注册。没有自动读取宿主项目上下文的业务 Dynamic Prompt。harness 的技能解析仍是内核行为；源快照拒绝 `.claw`，本步不向工作区发布技能或凭证。

read 放行前验证规范化相对路径，拒绝绝对路径、越界、Windows 路径别名，以及任意分量下 `.claw/sessions` / `.claw/traces` 和子路径。工具真正打开时再逐级检查无符号链接、普通文件、单硬链接和打开前后 inode；使用 Go 1.25 os.Root 对实际打开进行根目录约束。单次读取最多 8 MiB，超限拒绝，不在工具里默默截断。

允许 `.claw/sessions-backup` 这类分量边界不同的正常路径，不能用裸字符串前缀把不相干文件误拒绝。`.claw/artifacts` 等当前工作区产物仍可在限额内读取，未来下载与浏览器展示不自动开放。

只读隔离针对客户端/模型工具调用，不是针对同一 OS 用户或管理员的强沙盒。拥有宿主机写入能力的进程不在此保证中；未宣称消除所有 check/open 竞态。Linux/macOS 提供硬链接数量检查，其他目标平台目前 fail closed，不宣称具备等价 Web 文件读取能力。CLI 工具/策略与内核基线未修改。

## 6. 测试与实际验收证据

新增测试：

- auth：伪造身份头、Cookie flags、重复 Cookie/header、Origin/Host、跨会话 CSRF、注销、到期、并发容量、回环配置。
- workspace：同用户两会话/跨租户实体隔离、来源哈希固定、空工作区、未授权语料、链接/平台/凭证文件、条目/字节/会话额度、取消、根目录别名与恢复窗口。
- Web：九路径身份边界、历史/流/任务/取消/重开归属、统一 404、受控依赖错误、严格输入与游标、旧路由关闭、本地凭证与注销、真实回环 socket 的依赖闸与退出。
- 工具：平台日志/trace 与规范化/链接别名、硬链接、跨工作区、分量边界、只读注册白名单。

### 2026-12-06 实际回归记录

用户在本会话执行完整命令链，运行到最后的 Git 状态查询，无 stderr 或失败：

| 检查 | 实际结果 |
|---|---|
| 本步 Go 文件 gofmt | 通过 |
| `go test ./cmd/web ./internal/platform/... -count=1` | Web 1.313s、auth 1.047s、workspace 1.802s，全部通过 |
| `go test ./...` | 全量通过；Web 1.317s、auth 0.735s、workspace 1.009s |
| `go test -race ./...` | 全量通过；Web 2.537s、auth 2.330s、workspace 2.465s |
| `go vet ./...` | 通过 |
| `git diff --check` | 当时已跟踪差异通过；本验收记录更新后还须再次检查 |

专项明确使用 `-count=1`，部分未改包的全量回归使用缓存。通过的测试包含真实回环 HTTP socket、身份/归属依赖闸与退出；**不等于启动实际 Web 二进制或浏览器操作**。数据库 ownership/事务/幂等/真实崩溃恢复仍是未接入的依赖；恢复分支和 ownership 使用受控回调/fixture，不作为 PostgreSQL 证据。实际进程、生产认证部署、浏览器、Docker、真实模型和容量验收未执行。

用户状态输出为 `main...origin/main`，六项已跟踪修改（TODO、main/http、三份既有 Web 文档）及本步新增平台实现、测试和说明，未显示 Docker/数据库安装改动。尚未创建第三步功能分支或提交推送；具体差异、暂存区和提交历史仍待审查。助手本次 Git 查询仍被权限评估服务不可用阻断，不把用户状态输出当作助手已独立检查，也不把本地 `origin/main` 比较当作实时远端核验。

复现（仓库根目录）：

```bash
gofmt -w cmd/web/main.go cmd/web/http.go cmd/web/platform_*.go cmd/web/workspace_read*.go internal/platform/auth/*.go internal/platform/session/*.go
go test ./cmd/web ./internal/platform/... -count=1
go test ./...
go test -race ./...
go vet ./...
git diff --check
git status --short --branch
```

通过后审查当前分支、暂存区与本步差异，默认分支先建功能分支，按本步选择提交并推送。共享 TODO/方案文档不得带入无关改动。第三步验收/独立交付完成前不进入第四步。
