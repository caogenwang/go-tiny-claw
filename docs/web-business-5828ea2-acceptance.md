# 提交 5828ea2 验收报告：Web 端接入垂类业务

- 验收对象：`5828ea2 feat(web): 接入报销预审、证据生命周期及酒店和报销 Mock 工作流`
- 验收日期：2026-12-22
- 基线结论：**已合入 `main`；已执行的 25 项联合测试通过，但遗漏了一条归档后的首次准备路径。** 对仍运行 `5828ea2` 的部署，建议升级到修复版前不要同时启用 `business_archive` 和 `expense_submission`；关闭归档不会恢复已清除的绑定。

测试在提交 5828ea2 的干净 worktree 中运行，没有带入工作区未提交的改动。验收结束后 worktree 已删除。

## 1. 测试结果

| 项目 | 结果 |
| --- | --- |
| `go build ./...`、`go vet ./...` | 通过 |
| `go test ./... -count=1` | 全部通过 |
| `go test -race ./... -count=1` | 全部通过 |
| 工作台 Node 测试 `cmd/web/testdata/business-workspace.test.mjs` | 22/22 通过 |
| 合成 HTTP Chrome 测试 `cmd/web/testdata/business-browser.mjs` | 8/8 通过 |
| `docs` 契约测试 `go test ./docs` | 通过 |
| `bash scripts/web-business-e2e.sh`（独立 PostgreSQL 17 + Go Web + Chrome） | 25/25 通过，无跳过，退出码 0，临时容器已回收 |

与[开发计划](web-business-adapter-development-plan.md)中记录的 v9 数据一致：25/25，Node 22/22，Chrome 8/8。

未运行：标准 OpenAPI 校验。本机 Python 缺少 `openapi_spec_validator`，开发计划对此也有说明。

### 环境

- Go 1.27.4 darwin/arm64，Node 24.14.1，`playwright-core` 1.61.1（通过 `NODE_PATH` 指向本机 npx 缓存）
- Chrome：`/Applications/Chrome.app/Contents/MacOS/Google Chrome`
- PostgreSQL 镜像：本地已缓存的 `m.daocloud.io/docker.io/library/postgres:17-bookworm`

### 集成测试明细（25 项）

| 分组 | 测试 |
| --- | --- |
| 故障、容量、证据（`-race`） | `BusinessReservationCapacity`、`BusinessAllocationCapacity`、`BusinessWebCapacity`、`BusinessEvidenceGap`、`BusinessPublicationFaults` |
| 归档与 v6 升级（`-race`） | `BusinessArchive`、`BusinessArchiveCapacity`、`BusinessArchiveAdmission`、`BusinessUpgradeFromSix` |
| 真实 Web 归档 | `WebBusinessArchive` |
| 旧版迁移 | `IncrementalMigrationFromOne`、`UpgradeReplayFromTwo`、`StateUpgradeFromThree` |
| 队列与进程 | `WebBusinessProcess`、`BusinessSelectionRegrant`、`BusinessRestartRequiresReconciliation`、`BusinessQueueExpiry`、`ChatCannotReportBusinessQueueExpiry`、`WebOutputProcess`、`ClaimFairnessFIFOAndExecutionCancellation`、`RestartInterruptsKnownExecutorAndBlocksNewTasks` |
| 酒店预订（v8） | `WebHotelBooking`、`BusinessUpgradeFromSeven` |
| 报销提交（v9） | `WebExpenseSubmission`、`BusinessUpgradeFromEight` |

测试名均省略了 `TestPostgres` 前缀。

## 2. 缺陷：报销轮次归档后，准备报销的接口返回 500

**确认方式：** 先由代码审查发现，再在未修复实现上加入真实 PostgreSQL + Web + Chrome 回归。`TestPostgresWebExpenseSubmission/archived_first_prepare` 已实际复现归档后 GET 返回 `500`（期望 `200`）；原有四个报销场景仍通过。POST 的同分支错误由代码审查定位，修复后的回归同时验证两个端点。

### 原因

1. 归档在轮次结束约 24 小时后冻结整轮。[`freezeBusiness`](../internal/platform/storage/business_archive.go#L197) 把 stage-2 子任务的 `business_binding` 改为空 bytea（`''::bytea`）。
2. 之后在尚未准备报销的情况下调用 GET 或 prepare，会进入 [`mockSource`](../internal/platform/storage/mock_workflow.go#L239)。报销要求选单（`RequiresSelection=true`），因此会调用 `MatchesBinding`。
3. [`MatchesBinding`](../internal/platform/storage/business_grants.go#L35) 要求 `len(data) > 0`。空值不满足，函数返回 `session.ErrCorrupt`。
4. `cmd/web/business_booking.go:116` 把 `ErrCorrupt` 交给 `writeRunError`，后者在 `cmd/web/runs.go:181` 映射成 `500 internal_error`。

### 触发步骤

1. 用户完成一次报销预审，得到合格草稿。
2. 用户 24 小时内没有点「准备 Mock 报销」，且开启了 `runtime.business_archive`。
3. 归档冻结了这一轮。
4. 归档后、整轮退役前，`GET /api/v1/travel/expense-submissions/{rid}` 和 `POST /prepare` 都会触发 500。已授权的预审结果本身仍可读，但工作台不能正常加载对应的提交状态。归档前已经准备的实例走独立工作流，不受此缺陷影响。

### 与文档的出入

- [OpenAPI](web-openapi.json) 为这些接口声明了 500；缺陷不在于存在这个错误码，而在于合法的归档状态被误判为内部损坏。已有可信准备快照且原授权有效时，GET 应返回 `200 not_prepared`，首次 prepare 应返回 `200 awaiting_confirmation`。
- [证据生命周期](web-business-evidence-lifecycle-review.md#六私有准备依据)规定 `preparation_v1` 随结果退役，不随事件归档删除。
- 酒店不依赖选单绑定，不会出现同样的 500；不过 Mock 酒店报价仅一小时有效，过期后可查状态，不能准备（`409 booking_conflict`）。

### 测试为何没发现

[`booking_process_test.go`](../internal/platform/storage/booking_process_test.go) 和 [`submission_process_test.go`](../internal/platform/storage/submission_process_test.go) 都是先准备、后归档，没有覆盖「已归档、未准备」的情况。

### 修复与回归范围（后续提交）

- 不保留或重建执行绑定，不新增数据库迁移。查询在同一 SQL 快照内读取归档 head、会话 head 和绑定；已归档时要求合法的零长度标记，使用父子任务一致的冻结授权列。未归档仍执行原绑定校验；原授权代次失效仍为 404，写事务保留授权行锁。
- 报销新增归档后首次 GET、并发首次 prepare、冻结字段和引用、跨主体与撤权／重授、未归档缺绑定的回归。并发成功只允许产生一条待确认记录，不生成发送意图、回执或去重键。酒店对照覆盖归档后可查询、过期报价无法准备。
- 修复后在一次性 PostgreSQL 17、实际 Go Web 和 Chrome 上重跑完整脚本：**25/25 顶层用例通过，无跳过**；报销新增子用例及并发断言、酒店归档对照均通过。未连接已有数据库或真实供应商；标准 OpenAPI 校验未运行。

## 3. 审查中确认成立的设计约束

以下几点是读代码确认的，不是测试推出的。

- **不会重复发送：** `Begin` 先提交 `submission_unknown`，之后才产生发送凭据。`Begin` 事务的任何错误都会跳过写账本。对已处于 Unknown 或终态的行再次 `Begin` 不会产生变化。对账只接受意图、工作流和载荷都匹配的回执。
- **重复点击：** 所有写操作先对 `web_queue_guard` 单行加 `FOR UPDATE` 锁，并发的 prepare 和 submit 因此串行执行。前端的 `busy` 标记同步设置。
- **幂等：** 重复的 prepare、confirm、submit 返回当前状态，`ref` 不同则返回 409。同一份材料第二次预审后提交，会撞上 `web_mock_submission_keys`，返回 409 并回滚。
- **撤权复核：** `checkMockGrant` 在读取时、每次写操作时（`FOR SHARE`）、写账本之前都会执行。
- **租户隔离：** 所有按 `run_id` 查工作流的语句都带部署、租户和用户条件。UPDATE 只按随机 ID 定位，但前面有同一事务内带这些条件的 `FOR UPDATE` 读取。
- **迁移：** 009 删除的 `web_mock_workflows_check` 正是 PostgreSQL 给 008 表级 CHECK 的默认命名。v8 中 binding 为 NULL 的 `mock_booked` 行满足新约束。007 引用的外键目标在 001 中已存在。
- **开关默认关闭：** `hotel_booking`、`expense_submission`、`business_archive` 默认关闭，未开启 `business_mock` 时配置校验直接拒绝。关闭时写接口在访问存储之前就返回 503，有测试覆盖。
- **凭据隔离：** `business_local_model` 只能指向 `127.0.0.1:1234`，且不得配置 `api_key_file`。未配置时业务模型使用脚本后端。聊天模型拒绝 `QwenRawVerified`。`qwenContent` 拦截 `<|`、`<tool_`、`</tool_` 注入。
- **工具隔离：** 业务工具只在业务任务的 `prepareBusiness` 中构造，不会暴露给普通聊天。
- **前端：** 新增渲染只通过 `appendText` 设置 `textContent`，`workspace.js` 中没有 innerHTML 一类的写法。

## 4. 不是缺陷，但需要知道

- **`submission_unknown` 记录永不回收：** 这些记录一直占用每用户 1920、每部署 2560 的名额，多次崩溃后可能永久挡住该用户的新准备操作。这是文档写明的行为，已列入 [TODO.md](../TODO.md) P0 第 4 项（生命周期治理）。
- **归档 goroutine 遇错即停：** `cmd/web/runtime.go` 中的归档循环遇到第一个错误就停止，临时的数据库超时也算，要重启进程才恢复。这也是文档写明的行为（「归档遇错暂停」）。
- **归档与并发的组合覆盖：** 基线未断言同一 run 上并发首次 prepare；后续报销回归要求两个成功响应共享一份冻结引用，且数据库只创建一条工作流。

## 5. 复验命令

在仓库根目录执行：

```bash
# 换成实际包含 playwright-core 的 node_modules 绝对路径。
export NODE_PATH="/absolute/path/to/node_modules"
export CLAW_CHROME="/Applications/Chrome.app/Contents/MacOS/Google Chrome"
export CLAW_WEB_BROWSER_BIN="$CLAW_CHROME"

go build ./... && go vet ./...
go test ./... -count=1
go test -race ./... -count=1
node --test cmd/web/testdata/business-workspace.test.mjs
node --test cmd/web/testdata/business-browser.mjs
go test ./docs -count=1 -v
bash scripts/web-business-e2e.sh
```

标准 OpenAPI 校验（不包含在基线结果中）：在独立 Python 环境按仓库 `requirements-web-contract.txt` 准备依赖，再运行 `bash scripts/web-contract-check.sh --python /absolute/path/to/venv/bin/python --contract-only`。
