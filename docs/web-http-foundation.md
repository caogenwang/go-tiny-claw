# Web 步骤 2：资源回收与 HTTP 基础

- 日期：2026-12-06。
- 依据：[七步方案](web-concurrency-plan.md)、[目标 API 契约](web-api-contract.md)。
- 状态：用户已完成格式化、Web 专项/全量 test/race/vet 与当时已跟踪差异格式检查，均通过；随后确认步骤 2 已提交并授权进入步骤 3。提交 ID/分支/远端推送未独立核验。实际 Web 进程、浏览器、容器与模型验收未执行；助手 Bash/Git 调用仍被权限评估服务不可用阻断。
- 用户已确认步骤 1 提交推送；本会话尚未独立查询 Git 历史。本步不修改内核，不引入数据库、认证或新 v1 路由。

## 1. 步骤 2 交付时的兼容边界（历史）

以下说明步骤 2 的旧本地入口；步骤 3 实际入口已关闭共享路由并接入身份/依赖边界，见 [身份与私有工作区](web-identity-workspaces.md)。本记录的旧行为不代表最新入口仍可使用。

仍是旧单会话 Web，只有本地回归用途，不是多用户服务。暂时保留运行中 Inbox 插话、thinking 正文、原始历史和旧 SSE 消息格式；步骤 3/6/7 再替换归属、白名单与前端。**不能将此共享入口对外部署，也不能把 HTTP 加固当作隔离已完成。**

默认监听从 `0.0.0.0:8787` 收紧为 `127.0.0.1:8787`。容器内如果需要显式监听 `0.0.0.0`，宿主机仍只允许回环发布；本步未验证容器启动兼容性。

| 路径 | 方法 | 兼容响应与新增约束 |
|---|---|---|
| `/` | GET | 原页面；其他方法 405 + Allow |
| `/api/message` | POST | `{"text":"正文"}`；成功仍 200/空体，不承诺持久接收 |
| `/api/cancel` | POST | 空体或 `{}`；成功仍 200，不代表执行立即停止 |
| `/api/session` | GET | 暂时为原始事件数组；不存在返回 `[]`，读取失败返回安全 500 |
| `/api/stream` | GET | 原 SSE `data:` JSON 消息；新增连接注释和心跳，无持久重放承诺 |

消息/取消请求体最大 65536 字节，包括未知长度/chunked 输入。非空体只接受 UTF-8 `application/json`；编码只接受缺省或 identity。拒绝非法 UTF-8、重复/转义同名 JSON 字段、未知及大小写别名字段、尾随 JSON、非对象和过深嵌套；拒绝重复查询参数。text 最多 16384 个 Unicode 字符，必须含非空白正文，保留原正文。

错误结构复用目标契约 `{error:{code,message,request_id}}`，关联 `X-Request-ID`；正文不包含内部路径、原始 Provider/文件错误。旧 `done.error` 为受控字符串，不再直接 `err.Error()`。旧接口新增 409 `cancel_pending` 只表示该旧会话取消未完成，不扩展内核 ErrorKind，也不宣称已实现 v1 run 状态。

## 2. 生命周期

`cmd/web/chat.go` 只调用已有 harness 边界：

1. 运行前计算有限预算和累计基线。
2. 无论 Run 成功、失败或取消，非空 Result.Session 均同步 Close。
3. 保留 Run error，Close error 用 `errors.Join` 合并；Close 失败不能吞掉，也不自动续跑。
4. 关闭完成后才释放会话执行状态并广播 done。末轮到达的 Inbox 只在正常结束时顺序续跑，旧 worker 不与新 worker 交叉写会话。
5. 取消期间拒绝新输入；清空尚未进入内核的 Inbox，等待当前 Run 返回/关闭，不将 pending 自动重启。
6. 每次运行最多额外接收 32 条 Inbox 消息。即使引擎已经 Drain，也不补回本次接受额度，防止持续补充无限内存队列。

SIGINT/SIGTERM 触发退出：停止接受运行、取消执行、关闭所有订阅以唤醒空闲 SSE，等待 Run 收尾，然后关闭 HTTP。收尾共用 10 秒期限；超时强制关闭剩余 HTTP socket，并返回错误/进程非零退出，不冒充优雅退出成功。不能证明忽略 context 的上游已停止；单实例持久恢复与重启确认仍属于步骤 5。

## 3. 运行预算

服务器参数（不是请求字段）：

| 参数 | 默认值 | 语义 |
|---|---|---|
| `-max-turns` | 25 | 本次有限轮数 |
| `-max-tokens` | 32768 | 本次已记录 token 额度 |
| `-max-duration` | 2m | 本次时间上限，context 同时覆盖装配和调用 |

参数必须为正，不允许借 0/负数关闭 Web 预算。内核 token 闸是会话累计值，因此从已有 assistant/message usage checked-add 基线 B，再传 B+Q；忽略 session/end 累计快照。负数、整数溢出、坏 usage 或历史读取失败阻止运行。

这里仍只有已记录用量的调用前闸：缺 usage 不虚构记录为零，但本步也未实现未知上游消费预留、摘要/流式 Provider 槽位或输出上限，不能作为硬性账单保证。完整保守限制由步骤 5 平台包装器交付。历史读取仍是全量文件读取，增量存储属于步骤 4。

## 4. SSE 与 HTTP 收尾

- 最多 128 条旧 SSE 连接，每条缓冲 32 条消息。
- 缓冲满时关闭订阅，不阻塞执行，不静默丢消息后继续宣称正常；旧接口无 seq 重放，断开后必须重新读取旧历史，不承诺无损恢复。
- 每个 write/flush 设置独立 5 秒写期限；成功后清空期限，避免空闲连接使用过期 deadline。write、flush 或 deadline 设置失败即退出并退订。
- 不支持 deadline 的 ResponseWriter 在订阅前返回安全 500；生产中间件应保留 ResponseController 的 Unwrap/能力。
- 15 秒注释心跳；启动时立即发连接注释，让连接建立可观察。
- 不设置短全局 WriteTimeout；ReadHeaderTimeout=5s、ReadTimeout=15s、IdleTimeout=60s、MaxHeaderBytes=16384。

以上不是步骤 6 的安全内容投影、归属或双游标重放实现。

## 5. 测试与实际证据

保留已有 `cmd/web/main_test.go` 本地聊天/思考回归，新增：

- `chat_test.go`：非空/空结果、成功/失败/取消/关闭失败；累计预算与溢出；取消期间不放行执行、不自动重启 Inbox；退出关闭会话；实际 harness 的取消与时长；20 次实际 harness/worker 运行的 FD/goroutine 检查。FD 不可检查的平台明确输出限制。
- `http_test.go`：方法与 Allow、大小/字符边界、chunked、UTF-8、媒体类型、重复/未知字段、取消空体、读失败安全 DTO、写入/flush 错误、连接上限与退订；在回环真实 socket 上检查历史、SSE 和 HTTP 退出。

### 2026-12-06 实际回归记录

用户在本会话执行下述完整命令链，运行到最后的 Git 状态查询，无 stderr 或测试失败：

- 五个本步 Go 文件 `gofmt` 成功。
- `go test ./cmd/web -count=1` 通过，1.360s。
- `go test ./...` 通过，其中 Web 1.003s。
- `go test -race ./...` 通过，其中 Web 2.423s。
- `go vet ./...` 及当时已跟踪差异的 `git diff --check` 通过。

部分未改包使用 Go 测试缓存；Web 专项明确使用 `-count=1`。真实本地 socket、关闭/取消和资源回归测试包含在通过的 Web 测试中；输出没有记录具体 FD/goroutine 数值，不视为容量或生产长期稳定性测量。真实 socket 测试不是启动实际 Web 二进制或浏览器操作，更不是模型/数据库验收。

Git 输出为 main...origin/main，八项本步待提交文件，没有显示内核或 Docker/数据库安装改动。暂存区和具体差异仍需审查；本次验收记录更新后还需最终差异格式检查。助手 Git 查询仍被自动权限评估服务不可用阻断，尚未创建第二步分支、暂存、提交或推送。

复现命令（不自动暂存/提交，先检查工作树）：

```bash
gofmt -w cmd/web/main.go cmd/web/chat.go cmd/web/http.go cmd/web/chat_test.go cmd/web/http_test.go
go test ./cmd/web -count=1
go test ./...
go test -race ./...
go vet ./...
git diff --check
```

回归结果已记入本记录和 TODO；用户随后确认步骤 2 已提交并授权进入步骤 3。上面的工作树和助手未提交记录是确认之前的历史证据，不作为当前状态。后续提交仍须先审查分支/工作树/暂存区，仅选择本步差异，默认分支先建功能分支，独立提交推送；禁止 `git add .` 混入无关改动。
