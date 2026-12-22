# 差旅本机模型验收

## CLI

本机 LM Studio `http://127.0.0.1:1234/v1`，`qwen2.5-coder-7b-instruct-mlx`。仅用合成输入。历史原生工具调用方案为 0/7，曾出现 Markdown 围栏、少调工具和超时。改用结构化动作后，首轮 4/7，修正人数证据和材料行号后 7/7（43.33 秒）。**2026-12-22 复测 7/7（39.49 秒）**，覆盖共享 Mock 数据源、报销 Schema、完成原因和人数边界调整后的版本。结果不代表原生 `tool_calls` 已稳定，也不是 Web 模型验收。

首轮用 `response_format.type=json_schema` 请求结构化动作，CLI 检查原始人数证据、工具名和可用定义，再交给 Harness 执行。报销同轮请求两个只读工具。最终候选另用 Schema；材料行号仅加在提供给模型的副本上，校验仍以原始回执为准。未放宽业务校验，未增加单轮请求次数。

| 合成用例 | 验收结果 | 耗时 |
| --- | --- | ---: |
| 酒店完整条件 | 一次查询，推荐通过核验 | 6.29 s |
| 酒店口语改写 | 一次查询，推荐通过核验 | 5.54 s |
| 酒店缺人数 | 补问，零工具 | 3.17 s |
| 报销完整 | 金额、审批号证据通过 | 5.88 s |
| 报销要求标出处 | 引用和行号匹配 | 6.11 s |
| 报销缺件 | 需补材料 | 5.65 s |
| 报销 OCR 歧义 | `needs_review / amount_unverifiable` | 6.84 s |

口语和出处场景为合成改写，并非历史输入逐字重放。歧义用例的金额未通过核验，转人工复核才算通过。

复现前须由操作者确认本机已加载对应模型。测试默认跳过，不启动或重启 LM Studio：

```sh
NO_PROXY=127.0.0.1,localhost CLAW_TRAVEL_LOCAL_MODEL=qwen2.5-coder-7b-instruct-mlx \
  go test ./cmd/travel-demo -run '^TestLocalTravelModel$' -count=1 -v
```

## Web

**状态（2026-12-22）：Qwen 原始补全受控实测 14/14 通过。** 独立的 SDK 兼容性诊断通过 6/6。原 Chat Completions 受控实测仍为 `SKIP`，不能声明 `bounds_verified:true`。本次只测试业务配置、调用组、Harness、只读工具和事件核验，使用合成授权与材料，未切换运行中的 Web 服务，未执行独立 PostgreSQL 或真实浏览器验收。

### Qwen 原始补全受控验收

`/v1/completions` 接受宿主渲染的完整提示。`NewQwenRawBackend` 只允许固定的本机地址和 `qwen2.5-coder-7b-instruct-mlx`。预检和发送使用同一套构造逻辑，计入系统提示、历史、工具动作和回执、消息分隔符及生成前缀。`response_format` 在此接口作为结构化输出约束，计入请求字节上限，不注入提示。每轮仅发送一次非流式请求，使用 `max_tokens`。

**启用前提。** 操作者须确认实际模型使用 NFC 和字节级 BPE，不添加前导空格、BOS、聊天模板、Schema 或其他额外输入，加载上下文至少 4096，且服务执行输出上限。更换模型、分词器、服务版本或相关配置后须重新核验。配置声明不会自动探测或锁定运行中的实例。

- 本地只接受 NFC 稳定的字符子集，包括常用汉字、可打印 ASCII、指定标点和换行等。拒绝组合标记、非法 UTF-8、保留模板标记等输入，不截断或改写证据。字节级 BPE 分割保留字节，合并只会减少 token 数，所以用完整提示的 UTF-8 字节数作保守上界，不是精确分词。即使实际分词更短，超过该上界的文本也会被拒绝。
- 实测单字节提示 `x` 配合两种 Schema，输入均为 1 token；输出上限 2、512 时分别生成 2、512 token，均以 `length` 结束。另用 3584 个数字、输出上限 512 验证，服务报告 3584 输入、7 输出，结构化结果正确。
- 离线测试确认 3584 字节可发送，3585 字节在预算预留前拒绝，未发请求。模拟业务流程中最长提示为 3219 字节。用量超过预留时不发布候选，保留预留额度并阻断共享预算。

已核实上述前提时的 `runtime` **业务字段示例**（普通聊天 `model` 仍须单独配置；该示例不修改服务）：

```json
{
  "business_mock": true,
  "business_local_model": {
    "base_url": "http://127.0.0.1:1234/v1",
    "name": "qwen2.5-coder-7b-instruct-mlx",
    "bounds_verified": false,
    "qwen_raw_verified": true,
    "input_token_ceiling": 3584,
    "output_limit": 512,
    "timeout_seconds": 25,
    "max_request_bytes": 65536,
    "max_response_bytes": 65536
  }
}
```

`qwen_raw_verified` 仅限业务模型，与 `bounds_verified` 互斥。输出上限为 1–512，输入与输出上限之和不得超过 4096。获得本机推理授权并核验上述前提后运行：

```sh
CLAW_WEB_TRAVEL_QWEN_RAW_VERIFIED=1 \
  go test ./cmd/web -run '^TestWebTravelQwen(Raw|Variants)$' -count=1 -v
```

首次主流程 6/6（37.25 秒）。增加逐阶段预算核对后复测如下，每阶段调用次数和结算 token 均与已提交事件一致，阶段结束后无占用槽位。两组合计 30 次调用、12 份工具回执、20190 token。

| 测试组 | 场景 | 通过 | 模型调用 | 工具回执 | 总 token | 耗时 |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| 主流程 | 酒店推荐、缺人数、未选单、报销完整、缺件、OCR 歧义 | 6/6 | 14 | 7 | 9726 | 31.24 s |
| 扩展 | 酒店口语、低预算无房、条件换序、报销及选单改写、混合意图、预订支付、提交报销 | 8/8 | 16 | 5 | 10464 | 29.40 s |

低预算场景经查询回执核验后返回无房。混合意图、预订支付、提交报销均只执行一次零工具路由，未派生子任务。测试验证最终行为，不要求每个拒绝场景都由模型自行识别。

### Chat Completions 限额实测

- 输出：首次普通请求在 15 秒超时。改用合成结构化请求，`max_completion_tokens` 分别设为 2、512，实际生成 2、512 token，均以 `finish_reason=length` 结束。
- 输入：实例报告 `context_length=4096`，但三次请求均返回 HTTP 200，`usage.prompt_tokens` 分别为 4129、5020、4220。第三次附加 `context_overflow_policy:"stopAtLimit"` 仍未拒绝。加载上下文长度不能作为服务端输入硬上限。
- 复验条件：先确认固定端点和模型对超限输入明确拒绝、对输出执行限制，再运行下方受控测试。不得根据事后用量检查或调高配置值来声明上限已验证。

### 业务兼容性诊断

`TestWebTravelModelCompatibility` 通过 SDK 调用本机模型，使用 Web 的结构化协议、业务注册表、Harness、只读工具及原始回执核验。它只在返回后检查用量，不走正式受控调用组，不能验证请求硬上限、重试或预算结算。已获本机推理授权时可单独运行：

```sh
NO_PROXY=127.0.0.1,localhost CLAW_WEB_TRAVEL_PROBE_MODEL=qwen2.5-coder-7b-instruct-mlx \
  go test ./cmd/web -run '^TestWebTravelModelCompatibility$' -count=1 -v
```

首轮 4/6（28.28 秒）。酒店两项均未通过路由核验，差异集中在 `area` 和 `nightly_budget`。提示明确商圈不含“酒店”“附近”等后缀，预算为以元为单位的数字字符串，原文核验规则不变。复测 6/6（25.49 秒），合计 14 次模型调用、7 份工具回执、10710 token。表中用量合并父子任务。

| 合成用例 | 核验结果 | 模型调用 | 工具回执 | 总 token | 耗时 |
| --- | --- | ---: | ---: | ---: | ---: |
| 酒店完整条件 | 推荐 | 3 | 1 | 2230 | 6.46 s |
| 酒店缺人数 | 补问人数 | 1 | 0 | 668 | 2.04 s |
| 报销未选单 | 提示选单 | 1 | 0 | 617 | 0.39 s |
| 报销完整 | 预审核验通过 | 3 | 2 | 2423 | 5.88 s |
| 报销缺件 | 需补材料 | 3 | 2 | 2350 | 4.72 s |
| 报销 OCR 歧义 | 需人工复核 | 3 | 2 | 2422 | 6.00 s |

### 通用配置和 Chat Completions 验收

**配置。** `runtime.business_mock` 默认关闭；设为 `true` 开启合成酒店和报销数据源，省略 `runtime.business_local_model` 时使用脚本。业务模型与普通聊天 `runtime.model` 独立，不复用密钥。`base_url` 仅允许 `http://127.0.0.1:1234/v1`，不允许 `api_key_file`。必须指定模型 `name`、`input_token_ceiling`、`output_limit`、`timeout_seconds`（1–60）、`max_request_bytes` 和 `max_response_bytes`。Chat Completions 的输出上限为 1–4096，输入和输出上限之和不能超过 120000。只有管理员实际核实服务端拒绝超长输入并执行 `max_completion_tokens` 后才可声明 `bounds_verified:true`。未知或仅能截断输入的服务不能启用该路径。只使用合成输入和受信的本机服务。

脚本、Chat Completions、Qwen 原始补全的会话标识分别是 `travel-script-v1`、`local-json-v1:<name>`、`local-qwen-raw-v1:<name>`。升级或切换前先让已有业务队列排空；存在不匹配的排队任务时启动检查会拒绝。未用旧会话首次提交会返回 `business_context_stale`，须新建会话；已受理请求仍按原幂等键重放。回退脚本模式时移除本机配置。不要修改数据库里的绑定。

路由零工具，酒店仅支持现有可完整解析的原文语法，模型候选必须与原文归一化结果一致。派生首轮请求一次空参数酒店查询，或同轮请求材料、规则两个空参数工具；第二轮从回执提取候选。受控后端使用 `json_schema`、非流式、每轮一次 HTTP 请求，不在失败后切回脚本。公共卡片始终使用核验后的 Mock 投影。

提示修正后，`go test ./... -count=1`、`go vet ./...`、Web、执行器、模型调用、存储、报销五包 `-race` 和工作台 Node 测试 14/14 均通过。受控后端的模拟 HTTP 测试覆盖上述六项及虚构条件、混合意图两个反例，另验证 Schema 预检、缺失用量与失败结算。离线专项（不启用实机开关）：

```sh
go test ./cmd/web ./internal/platform/modelcall -run '^Test(WebBusinessModelConfig|WebQwenRawConfig|WebBoundReadAction|WebTravelStructuredHTTP|WebTravelMissingUsage|OpenAIJSONSchema.*|QwenRaw.*)$' -count=1 -v
```

正式受控实机测试默认跳过。仅在获得本机推理授权且核实该模型的输入上限 4096、输出上限 512 后，才可同时设置 `CLAW_WEB_TRAVEL_LOCAL_MODEL` 为模型名、`CLAW_WEB_TRAVEL_BOUNDS_VERIFIED=1`，执行 `go test ./cmd/web -run '^TestWebTravelLocalModel$' -count=1 -v`。测试不启动服务。分别记录酒店推荐、缺人数、未选单、报销完整、缺件、歧义六项的路由、工具次数、用量和业务核验。此测试走业务配置、调用组、Harness、真实只读工具与区间校验，使用合成授权，不覆盖数据库终态事务或浏览器。
