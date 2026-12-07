# 步骤 4A：通用会话存储与增量派生

日期：2026-12-06；状态更新：2026-12-07。**用户已确认 4A 提交并授权继续 4B。首次内核专项通过、首次全量 Web 关闭兼容失败及后续修复记录保留；修复版全量/race/vet 输出、提交 ID 和远端状态未独立核验，不以提交确认替代测试证据。**

依据：[Web 开发方案步骤 4](web-concurrency-plan.md#步骤-4通用会话存储与增量投影)、[设计约束 §9.1](00-design-constraints.md#91-步骤-4a通用存储演进2026-12-06实现前约束)。本步是通用内核演进，单独提交；PostgreSQL 平台事务为 4B，不能把本步测试当作数据库、HTTP 创建或持久任务验收。

阅读说明：[步骤 4 实现逻辑与文件／数据库使用场景](web-session-storage-explained.md)，解释 4A/4B 的关系、事务与缓存逻辑，以及 CLI JSONL 和 Web PostgreSQL 的选择。

## 1. 接口与句柄所有权

```go
type Store interface {
    Head(context.Context) (int64, error)
    ReadAfter(context.Context, int64, int) ([]Event, error)
    Append(context.Context, int64, string, any) (int64, error)
    Close() error
}

func StartWithStore(ctx context.Context, store Store, id, workDir, model string) (*Session, error)
func OpenWithStore(ctx context.Context, store Store) (*Session, error)
func (s *Session) Events(ctx context.Context) ([]Event, error)
func (s *Session) InvalidateCache()
```

- Store 已绑定单个会话事件流；已提交前缀不可变。Head 是该前缀的高水位，不是平台 run 版本。
- ReadAfter 的 afterSeq 是排他的源事件游标；limit 必须为正，返回最多 limit 条连续事件。负数、超出当前 Head 的游标和非正 limit 报错，末尾返回空切片。Session 按最多 256 条一批扫描固定 Head 的快照，不依靠完整页长度判断结束。
- Append 的第二参数是 expectedSeq。原子校验后提交 expectedSeq+1，确认成功才返回序号；冲突不重试，不明确的提交结果也不重试。平台的 run/身份/代次/通知不能加入该签名。
- StartWithStore 要求空流并提交 session/start；OpenWithStore 校验连续前缀、首事件和 FormatVersion。它们接管句柄，构造失败也关闭，并保留关闭错误。
- Session.Close 幂等，重复调用保留原关闭错误，释放缓存。关闭后操作返回通用 ErrClosed，并继续满足 `errors.Is(err, os.ErrClosed)`，兼容既有 JSONL 调用方。非空 harness.Result.Session 仍由调用者关闭；工厂或用量读取失败时，harness 关闭取得的资源并合并错误。
- 追加失败、确认序号异常或追加后的权威前缀读取失败，当前 Session 禁止继续追加；InvalidateCache 不解除该保护。关闭/重开可以读取权威已提交前缀，但这不是平台对中断任务自动续跑的许可。

## 2. JSONL 兼容与增量读取

CLI 的 Start、Resume、OpenOrStart 和默认工作区 JSONL 不变；Standalone Read(path) 保留给文件兼容、评测和重放。非文件 Store 的 Session.Path 为空，不作为存储定位符。

FileStore 复用 Log：

- Write + Sync 成功才更新确认序号和末尾；写入/Sync 失败后拒绝继续使用该写句柄。
- Open 恢复时完整校验一次，截去没有换行的末尾残片；完整损坏行仍报错。恢复截断需同步文件。
- ReadAfter 使用 ReadAt/SectionReader 和一个 `(readSeq, readOffset)` 顺序游标，不为全历史保存无界偏移索引；后向查询明确回退扫描。
- 普通文件操作仍由操作系统完成，context 在操作前及记录间检查。不能为阻塞磁盘或 Sync 承诺硬期限，也没有遗留写协程来伪装已停止。远程数据库适配器必须自行限定操作时间，尤其是 background context 的收尾写入。
- 单句柄并发安全不等于跨进程写锁。不同 Log/进程不能并发写同一 JSONL；尺寸变化检查只是保护，不是多写者协调或文件篡改检测。

## 3. 增量派生、缓存与成本边界

Session 的缓存只有已提交事件及其元数据投影，不缓存模型消息：

- LastTurn、LastSystemPrompt、Usage 先检查 Head，只读取尚未派生的 seq；Head 未变则不重复读取/解码历史。
- Usage 只累计 assistant/message.usage，忽略 session/end 快照。负数、分项 int 溢出和总 token 溢出报错，不能变成零或无限额度。引擎在合并 thinking/action 用量时同样检查，不用相加后的溢出值做预算。
- 事件前缀缓存最多 **2048 条、4 MiB 逻辑内容**，逻辑字节按 Data、Type 和每条固定信封估算；这不是 Go 分配量或进程 RSS 的硬保证。
- 超限后丢弃完整事件缓存，仍保留可重建的增量元数据。Messages、Events 和压缩需要完整历史时回到权威存储重建，不通过截取最后 N 条事件改变 dropped/summary、工具配对或窗口语义。
- Messages/CompactIfNeeded 始终使用既有 DeriveMessages。追加后的缓存更新重新读取权威已提交事件，不用调用参数伪造 TS 或第二份历史。
- 缓存可显式失效；读取缺号、空页、过量页、Head 倒退或 I/O 失败时丢弃部分投影并返回错误，不把旧值返回为最新。返回 Events 时复制切片和 Data，调用方不能修改缓存。
- 压缩摘要可能在锁外调用模型。提交 context/compacted 时校验摘要依据的原前缀；期间历史变化则冲突终止，不把旧决策静默套用到新前缀。

这是 **历史读取成本优化**，不是零 I/O 或所有查询常量时间：Head 仍需要一次存储操作，JSONL 的 Stat/Sync 仍有成本；缓存范围内的消息复制/派生仍与历史大小相关。超限后重建完整消息前缀允许线性读取和临时内存。没有大规模容量、RSS/FD 或数据库吞吐测量结果。

## 4. harness 装配

新增两个通用资源参数：

- `Options.OpenSession func(context.Context) (*session.Session, bool, error)`：nil 时走原 JSONL 默认；注入时传入已绑定的会话资源。成功资源必须匹配 SessionID/WorkDir/Model，失败取得的非空资源也关闭。它不是新的业务语义注册点。
- `Options.TraceDir string`：空值维持工作区默认 trace；设置时在该根的 `.claw/traces` 导出。trace 读取改为 Session.Events，不再 Read(Session.Path)。平台应把该根放在工具工作区之外。

trace 导出保留既有可重建、非致命行为，不凭导出成功证明任务成功。运行错误、用量错误和关闭错误在用量读取失败路径合并，避免覆盖原始运行失败。Web 的私有工作区/路径拒绝策略不放宽，现有 v1 依赖闸不因本步打开。

## 5. 测试与验收证据

以下为覆盖清单；首次四包内核专项已经通过，但关闭兼容修复后的全部测试仍待重新执行，不将旧结果视为当前修复版通过：

| 测试位置 | 覆盖行为 |
|---|---|
| `internal/session/store_test.go` | JSONL/测试 fixture Store 契约、游标、尾片恢复、真实文件 Write 失败后的拒写、同 expectedSeq 并发只有一次成功 |
| 同上 | 高频查询不重复 ReadAfter 的计数断言、外部追加只读取 delta、缓存失效/重建、Data 所有权、条目/字节超限仍完整派生 |
| 同上 | 不明确追加、异常确认序号与重新打开；缺号/空页/过量页/读失败/Head 倒退不返回旧投影；构造失败关闭、checked usage |
| 同上 | JSONL/fixture 压缩重放、缓存重建和续跑；摘要期间前缀改变；取消读取不静默跳过无 context 收尾写入；并发读写/关闭 |
| `internal/harness/store_test.go` | 无 Path 的测试适配器与工作区外 trace、工厂错误/不匹配关闭、保留运行/用量/关闭三个错误 |
| `internal/engine/usage_test.go` | thinking/action 合并的负数/溢出；无效 thinking 用量在下一次 action 请求之前终止 |
| `cmd/web/chat_test.go` | 保留取消/关闭/资源释放断言；在 Store 边界注入真实关闭错误，覆盖运行与关闭错误合并及重复关闭保留原错误，不再以重复 Close 模拟失败 |
| 既有 session/engine/harness/archtest 回归 | I1–I8、默认 JSONL、消息配对、闭集和通用内核基线 |

测试 fixture 仅存在于 `_test.go`。harness 的无 Path 适配器内部使用测试目录 JSONL，验证的是调用方不依赖 Path，**不是 PostgreSQL 一致性证明**。

2026-12-06，助手的 Bash 调用被权限评估服务不可用阻断；用户随后在本会话实际执行验收链：

- gofmt 成功，专项 `session/harness/engine/archtest -count=1` 分别通过，耗时 0.946s/0.823s/2.061s/1.563s。
- `go test ./...` 失败于 `cmd/web`，内核及其他输出为 ok 的包通过。失败断言来自 TestRunClosesEveryNonNilResult、取消/退出关闭结果及真实 harness 取消/时长测试。
- 多个“会话仍打开/泄漏”断言检查 os.ErrClosed，而新 Session 返回独立 ErrClosed；这不证明描述符仍打开。另一个关闭失败用例依赖二次 Close 报错，与幂等 Close 契约冲突。不能据此忽略失败，必须补兼容和可靠的关闭错误注入。
- 命令通过 `&&` 串联，故 race、vet、diff check、暂存区/分支/log 查询没有执行；不能凭未输出错误称它们通过。

2026-12-07，修复已落盘：ErrClosed 包装 os.ErrClosed，保留两种 errors.Is 分类；Web 测试从 Store 注入实际关闭错误，并检查运行/关闭错误都被保留、重复 Close 不重复关闭适配器且保留原错误；Store 契约测试补齐关闭后 Head/ReadAfter/Append 的双分类检查。助手尝试格式化并重新执行专项/全量回归，仍被权限服务阻断，修复版未重新验证。

未绕过权限，助手未运行实际应用、数据库、浏览器、Docker 或真实模型，也未执行 4A 提交。用户随后明确表示“已经提交，请继续开发任务”，据此进入 4B；不再以本文件的历史未提交状态阻塞开发。用户未提供修复版回归或最新远端输出，这些证据仍待补充。

4B 进度与验收边界见 [PostgreSQL 平台存储](web-postgres-storage.md)；4A 提交确认不意味着整个步骤 4 或 PostgreSQL 已验收。

## 6. 4B 待办（本文件不宣称实现）

- PostgreSQL schema/驱动与绑定会话/run 的适配器，事务锁定会话、检查 expectedSeq，连续 seq 不使用数据库 sequence。
- 事件与 run 已提交区间原子维护；两个 run 的用量按各自区间统计，不拿 Session/Result 累计值代替。
- 会话归属/创建/幂等、跨介质工作区补偿、真实事务失败/重开一致性。
- NOTIFY 仅平台唤醒，身份/run/通知/租约不进入内核事件或 Store。
- 保留已安装数据库与仓库外凭证，不重装、不自动重启、不泄露 DSN/密码；实际数据库验收与测试 fixture 证据分开。
