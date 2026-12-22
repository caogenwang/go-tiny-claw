# 从 GitHub 部署 go-tiny-claw

适用：Go **1.25.0 或更新版本**；以下 shell 示例面向 macOS/Linux。Web 当前是**单机、单实例、回环开发部署**：只有显式虚构身份登录。不要绑定公网、通过代理／隧道暴露给其他用户，或用于真实订单、审批、报销付款。接线上模型只改变**出站**目的地，不给 Web 增加生产认证。

## 1. 选择启动方式

| 想做什么 | 最短路径 | 所需依赖 |
| --- | --- | --- |
| 看酒店推荐、报销预审，不要模型服务 | [离线差旅演示](#offline-demo) | Go；首次缺少依赖时需下载 Go 模块 |
| 在真实浏览器验收 Mock 业务，不要 LM Studio 或线上密钥 | [一次性 Web 联合验收](#isolated-web) | Go、Docker、PostgreSQL 17 镜像、Node、Chrome、Playwright Core、OpenSSL |
| 长期在本机打开 Web、保留数据 | [持久本机 Web](#persistent-web) | Go、独立 PostgreSQL 17、符合 Web 契约的聊天端点；业务可继续用无网络脚本模型 |
| 使用线上模型，不需要 Web 或数据库 | [CLI 接线上模型](#online-cli) | Go、兼容模型端点、服务商密钥 |

```bash
git clone https://github.com/caogenwang/go-tiny-claw.git
cd go-tiny-claw
go version
go mod download  # 首次准备依赖；缓存齐全时无需再下载
```

已下载源码压缩包时，在自己的工作目录解压并进入包含 `go.mod` 的目录即可。以下构建和脚本从仓库根目录运行。仓库已有 [Docker 沙盒](docker-sandbox.md)用于 CLI，并非当前 Web 服务镜像。

<a id="offline-demo"></a>
## 2. 30 秒体验：离线差旅演示

```bash
go run ./cmd/travel-demo -flow hotel -scenario recommend
go run ./cmd/travel-demo -flow expense -scenario draft
```

无需 PostgreSQL、API key、LM Studio；Go 依赖准备好后，两个演示本身不发模型网络请求。第一条输出合成酒店推荐，第二条输出带证据的预审草稿。更多输入及终态用 `go run ./cmd/travel-demo -h` 查看；这些结果不表示真实预订或费控提交。

<a id="isolated-web"></a>
## 3. 无模型密钥的 Web 联合验收

```bash
# 本地 Unix socket 类型的 Docker daemon；脚本不主动拉镜像。
# 如对应标签未缓存，确认来源后自行准备：
docker pull m.daocloud.io/docker.io/library/postgres:17-bookworm

# 让当前 Node 能 require('playwright-core')。可安装到仓库外的新目录：
PLAYWRIGHT_HOME=$(mktemp -d)
npm install --prefix "$PLAYWRIGHT_HOME" playwright-core@1.61.1
export NODE_PATH="$PLAYWRIGHT_HOME/node_modules${NODE_PATH:+:$NODE_PATH}"
export CLAW_WEB_BROWSER_BIN='/absolute/path/to/chrome'
# 例如 macOS 的 /Applications/Google Chrome.app/Contents/MacOS/Google Chrome。

bash scripts/web-business-e2e.sh              # v9 全套
# bash scripts/web-business-e2e.sh --booking # 仅酒店及 v7 → v8
# bash scripts/web-business-e2e.sh --expense # 仅报销及 v8 → v9
```

脚本创建随机端口的一次性 PostgreSQL、实际 Go Web 进程、合成模型与浏览器夹具，结束清理自己建立的运行资源；不连接现有应用库，不调用 LM Studio 或线上模型。你自己安装的 Playwright 依赖不在脚本清理范围内。此路径是验收，不会留下可长期访问的网页。当前仓库没有将集成测试的普通聊天合成端点包装为长驻服务；持久 Web 即使只用差旅脚本，也需要合法的聊天模型配置。

<a id="persistent-web"></a>
## 4. 持久本机 Web：构建、专用库、配置、启动

### 4.1 构建二进制并分离目录

以下只在你新建的开发部署上执行，不复用已有业务库或状态目录。示例使用新目录；保留打印的目录路径，用于下次启动和备份。

```bash
mkdir -p bin
go build -o bin/web ./cmd/web
go build -o bin/web-migrate ./cmd/web-migrate

umask 077
ROOT=$(mktemp -d "$HOME/.tiny-claw-web.XXXXXXXX")
ROOT=$(cd "$ROOT" && pwd -P)
mkdir -m 700 "$ROOT/corpora" "$ROOT/workspaces" "$ROOT/state" "$ROOT/traces" "$ROOT/private"
cp docs/web-platform-local.example.json "$ROOT/private/web-platform.json"
chmod 600 "$ROOT/private/web-platform.json"
printf 'Web deployment directory: %s\n' "$ROOT"
```

四个运行根是已存在、互不包含的绝对目录，不用符号链接。首次 `traces` 为空；`state` 由应用写入许可、目录归属、游标签名和登录文件，不要手改或清除。所有凭据只存于独立的 `private`，不要放 Git、语料、工作区、trace，也不要将仓库或 `$HOME` 整体作为语料。

### 4.2 准备 PostgreSQL 17

有本机 PostgreSQL 17 时，可跳过 Docker 命令，找管理员在**专用新库**执行下面的建库建角色配置。没有时可用独立容器，以下名称和端口可在创建前替换为未占用值；Docker context 必须指向本机。运行时凭据不要使用 PostgreSQL 超级用户。

```bash
# 仅在刚创建的 $ROOT 下生成私有引导密码文件，不打印。
openssl rand -hex 32 >"$ROOT/private/pg-admin"
docker run -d --name tiny-claw-pg \
  -p 127.0.0.1:55432:5432 \
  --mount type=volume,src=tiny-claw-pgdata,dst=/var/lib/postgresql/data \
  --mount "type=bind,src=$ROOT/private/pg-admin,dst=/run/pg-admin,readonly" \
  -e POSTGRES_PASSWORD_FILE=/run/pg-admin \
  postgres:17-bookworm
# 已缓存其他可信 registry 的同一镜像时，可替换最后一项。
# 首次等数据库就绪再进入 psql；熟悉 docker 权限的本机管理员操作。
docker exec tiny-claw-pg pg_isready -h 127.0.0.1 -U postgres
docker exec -it tiny-claw-pg psql -X -U postgres -v ON_ERROR_STOP=1
```

在管理员的 `psql` 中执行；`\password` 交互读取应用角色的独立强密码，避免在 SQL 或历史记录中写明文。`\password`、`\connect` 和 `\q` 都是 psql 元命令。

```sql
CREATE ROLE claw_web LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION;
\password claw_web
CREATE DATABASE claw_web;
REVOKE CONNECT ON DATABASE claw_web FROM PUBLIC;
GRANT CONNECT ON DATABASE claw_web TO claw_web;
\connect claw_web
CREATE SCHEMA claw AUTHORIZATION claw_web;
\q
```

创建并用本地编辑器填写 `$ROOT/private/postgres.dsn`（权限 `0600`）。同一专用角色负责示例中的 schema 迁移和应用运行，能在 `claw` 执行 DDL，但不是管理员。DSN 示例是一行，替换端口和密码；使用 URI 时要按 URI 规则转义密码，生成十六进制密码可以避免转义问题。

```text
postgres://claw_web:REPLACE_WITH_APP_PASSWORD@127.0.0.1:55432/claw_web?sslmode=disable
```

只对显式回环 IP 使用 `sslmode=disable`。非回环必须验证 TLS，使用 `sslmode=verify-full` 和可信 CA，勿用 `localhost`、明文代理或不验证证书的兜底来绕过连接约束。容器停止不删除 named volume；不要把 `docker rm -v`、删卷或清空状态当升级步骤。

### 4.3 填写配置并显式迁移

在 `$ROOT/private/web-platform.json` 中配置：

- `roots.corpora/workspaces/state` 和 `runtime.trace_root` 改成上一步 `$ROOT` 下的**实际绝对路径**；JSON 不展开 `$ROOT`。`corpora: []` 合法，仅提供空工作区；开发身份沿用样例或换成显式虚构用户。
- `runtime.dsn_file` 指向上一步私有文件，`runtime.schema` 为 `claw`。`deployment_id`、`machine_id` 在同一部署的重启和升级中要固定。不要用换 `state`、改标识或并启第二实例绕过许可。
- `runtime.model` 按[线上 Web 配置](#online-web)填固定端点和模型。样例的 `.invalid`、`ADMIN_VERIFIED_MODEL` 和 `bounds_verified:false` **不能直接启动**。模型配置可独立于下面的数据库迁移准备。
- 差旅可按需在 `runtime` 同级添加 `"business_mock": true`（只读入口）、`"hotel_booking": true` 和／或 `"expense_submission": true`（两个独立写开关）；不填 `business_local_model` 就使用差旅合成脚本。`business_archive` 默认关闭，开启前读[证据生命周期](web-business-evidence-lifecycle-review.md)及下文备份要求。不要重复写 JSON 字段或加注释。

Web 只检查 schema，不创建数据库、角色或 schema，也不自动迁移。先确认 DSN 指向新建专用库。把实际部署的三个可读根都传给迁移工具；不能用无关路径绕过凭据隔离。

```bash
migrate_web() {
  ./bin/web-migrate -dsn-file "$ROOT/private/postgres.dsn" -schema claw \
    -corpora-root "$ROOT/corpora" -workspaces-root "$ROOT/workspaces" \
    -trace-root "$ROOT/traces" "$@"
}

# 空 schema 的默认检查应失败，不写入；有库的升级先按 4.6 停服备份。
migrate_web
migrate_web -apply
migrate_web
```

成功输出 `Web schema version and checksum match this binary.`。命令复用仓库嵌入的迁移与版本校验，当前为 v9；没有自动降级，不改历史 SQL 或手写 `web_schema`。默认检查只读；`-apply` 才写 DDL，既不启动 Web，也没有获取 Web 执行 permit。迁移锁只串行化迁移，不替你停旧服务。错误只打印通用诊断；未确认提交时先重新检查并核对目标，不用更换 schema、重放脚本或手改版本强行通过。

### 4.4 启动并登录

```bash
./bin/web -local-dev-auth -addr 127.0.0.1:8787 \
  -platform-config "$ROOT/private/web-platform.json" \
  -max-turns 25 -max-tokens 131072 -max-duration 5m
```

打开 `http://127.0.0.1:8787/`。以私有本机编辑器读取 `$ROOT/state/local-login.json`，选择所需 `principal` 的 `login_token` 输入网页密码框。这是 Web 虚构登录令牌，不是模型 key。不复制进终端日志或 URL；换身份用其本人的令牌。首次启动生成该文件，后续同部署不覆盖。普通聊天可保留「空工作区」，点击「创建私有会话」后输入无敏感信息的测试任务。

启动 Worker 可能领取该 schema 中已入队的任务。不要把别的环境的库当例子运行。示例 `-max-tokens` 只适用于核验后相匹配的额度，详见 [输入额度](#online-web)；启动成功不是已验证模型能返回完整答复。

### 4.5 试酒店和报销

- 登录后点击「新建差旅 Mock 对话」。酒店输入例如「北京国贸酒店，明天到后天，两个人，每晚预算600元」。收到推荐卡片且启用了酒店写开关时，可点「准备 Mock 预订」→确认→提交。
- 报销选单只显示当前主体已授权的合成单据。仅对新建演示库，管理员可在迁移后、启动前为样例 `demo_tenant_a/demo_user_a` 准备一条授权（在容器示例中可 `docker exec -it tiny-claw-pg psql -X -U postgres -d claw_web`）：

```sql
INSERT INTO claw.web_business_grants
  (tenant_id, user_id, capability, resource_key, allowed,
   grant_version, resource_version, policy_version)
VALUES ('demo_tenant_a', 'demo_user_a', 'expense', 'EXP-1001', true,
        1, 'mock-materials-v1', 'mock-rules-v1');
```

用该身份登录，新建差旅对话，选择「差旅报销单 A」，发送「帮我预审选中的报销单」。草稿通过且开启了报销写开关时，可点「准备 Mock 报销」，核对金额、审批号及证据后再确认与提交。`EXP-1002` 缺审批号，`EXP-1003` 金额有歧义，不是可提交草稿。撤销与重授须递增 `grant_version`；没有自动授权，也不要删除授权行来重置。接收不确定先查询，`submission_unknown` 只对账，不能靠再次提交或重新预审补发。工作流的 HTTP 规则见[契约](web-api-contract.md)。

### 4.6 停止、升级、恢复与常见问题

1. **停止**：正常用 `Ctrl-C` / SIGTERM，等待 Web 实际退出，再停止此部署的数据库（如确实需要）。如果监听已关但进程仍持有许可，先按[生命周期说明](web-runtime-lifecycle.md#停止与故障驻留)调查；不要并启第二实例、删锁或清状态强行接管。
2. **升级**：先停旧 Web 并确认无在途写；保留旧二进制、配置和固定身份。按 DBA 流程备份专用库（包含全部 schema、授权、工作流、回执和防重指纹）及角色／授权定义，同时保全匹配的 `state`、`workspaces`、`traces`、语料快照和配置；密钥与备份分权存放。先在隔离副本演练升级和成套恢复，验证新二进制、原会话、归属、未知记录和防重；再对确认的目标执行 `web-migrate -apply`、默认检查、启动。**不能让旧二进制直接读迁移后的库。** 回退靠停机恢复同一备份点的数据库和文件，再用匹配旧版本，而不是改版本表。恢复旧备份可能丢掉之后的提交资格或回执，必须另行核对；不把恢复结果直接当作可补发依据。仓库尚未完成独立备份恢复联合验收。
3. **排查**：`schema check failed` 先核对目标库／schema、权限、版本和 checksum；`connection unavailable` 查回环端口、角色、证书和私有文件路径权限；无法监听查地址是否为回环及本机端口；服务拒绝启动时见日志的脱敏错误及目录归属，不改 marker。报销选单为空先核对开关、登录主体、授权和材料／规则版本；撤权的 404 不是“无单据可以重试”。

## 5. 接线上大模型，不用 LM Studio

<a id="online-cli"></a>
### 5.1 通用 CLI：OpenAI-compatible 端点

[CLI 端点配置](../internal/provider/endpoint.go)按显式 `-base-url/-model` → `CLAW_BASE_URL/CLAW_MODEL` → 默认值取地址与模型；密钥优先 `CLAW_API_KEY`，再兼容 `ZHIPU_API_KEY`。仓库默认是智谱兼容端点和 `glm-4.5-air`；这是代码默认值，不代表当前帐号开通该型号。实际 `base_url` 填供应商文档给出的 Chat Completions **路径前缀**，不要加完整 `/chat/completions`。要不要 `/v1` 取决于供应商，不要另拼一遍。

```bash
mkdir -p bin
go build -o bin/claw ./cmd/claw
CLI_DIR=$(mktemp -d)
# 先通过可信密钥管理器或本机交互式导出 CLAW_API_KEY，不在命令中写明文。
# 将下列占位地址与模型 ID 替换成供应商已开通的值：
CLAW_BASE_URL='https://api.example.invalid/v1' CLAW_MODEL='provider-model-id' \
  ./bin/claw -dir "$CLI_DIR" -session online-smoke -plan=false \
  -max-turns 3 -max-tokens 8192 -max-seconds 60 -prompt '请只用一句话确认收到测试消息，不要调用工具。'
```

用专门的测试 key、小额度和无业务数据的目录。CLI 工具面比 Web 广，**提示不是禁用工具的安全控制**，不要用携带高权限密钥和可读生产资料的 CLI 跑不可信任务；留意本机子进程的环境继承与网络访问。用完按密钥管理策略清理环境变量。CLI 连通性成功不等于 Web 的 SSE、用量和硬边界兼容成功。

<a id="online-web"></a>
### 5.2 普通 Web 聊天：受信运行时配置

替换 `$ROOT/private/web-platform.json` 中 `runtime.model` 的值；下列是**字段模板，不是可运行配置**：

```json
{
  "base_url": "https://api.example.invalid/v1",
  "name": "provider-fixed-model-id",
  "api_key_file": "/absolute/private/web-model-key",
  "bounds_verified": false,
  "input_token_ceiling": 32768,
  "output_limit": 4096,
  "timeout_seconds": 30,
  "max_request_bytes": 1048576,
  "max_response_bytes": 2097152
}
```

1. 使用实际 HTTPS 前缀、固定模型 ID 和存在的绝对 key 路径。将 key 写入权限 `0600` 的单链接普通文件，只存 key，不带 `Bearer `，不要放在任何可读根。Web 不读取 `CLAW_*` 指定模型；它拒绝旧 `-base-url/-model/-thinking/-dir/-session`。客户端不允许选模型或端点。现有普通聊天 workspace 的固定模型名若与新配置不一致，Web 会拒绝启动；换模型宜先开新隔离部署验证，不改数据库保存的旧名。
2. **先做供应商协议核验，再考虑声明 `bounds_verified:true`。** [`modelcall`](../internal/platform/modelcall/openai.go#L40) 要求确切端点＋模型硬拒超过 `input_token_ceiling` 的输入（含消息、工具定义和协议开销），并执行 `max_completion_tokens` 的真实上限（包含 reasoning）。仅有上下文窗口标签、服务器返回 200、自动截断或本地截响应都不够；缺少证据就保持 false，不上架。普通聊天不能配置 `qwen_raw_verified` 作为替代。
3. **用合成内容做兼容验收。** 管理员在授权测试帐号上验证普通答复、SSE 结束、一个受限 `read_file` 往返及失败情况。适配器期待 `/chat/completions`、流中 `stream_options.include_usage`、合法 finish reason 和工具调用格式、完整 `prompt_tokens` / `completion_tokens`。验证超输入、长输出、响应体大小、429、超时及中断不被当成功；不要测试真票据或上传本机凭据。服务商只接受 `max_tokens`、无法返回 usage、依赖跳转／代理或不硬拒超界输入时，不能仅换 `base_url`。Web HTTP 不跟随重定向、不继承代理配置，不自动重试；确认网络出口和可信证书，不关 TLS 校验。
4. **预算按最坏情况预留。** 单次调用至少要容纳整段输入上界加当次输出上限。示例 `32768 + 4096 = 36864`，默认 `-max-tokens 32768` 连第一请求都可能发不出去。把运行上限调到已核验且可承受的预算，给多轮、工具往返和会话 `session_token_ceiling` 留余量，并限制 `max_calls`、并发和供应商账号花费。HTTP 字节上限和 token 额度是两件事；不要伪造较小 ceiling 来过本地检查。
5. **确认数据边界。** 线上模型会收到允许的提示、对话与模型所需工具返回；只使用已审计语料与测试文件，核对服务商的数据留存、跨域传输、地区和最小权限。排查 401/403 先核对 key／模型权限，404 核对接口前缀，流／用量错误核对协议；不要把明文 key、完整请求、原始材料写进日志或工单。

### 5.3 差旅 Web：能无 LM Studio 运行，但暂不能用线上业务模型

保留 `runtime.business_mock:true`，**不填写 `runtime.business_local_model`**，酒店与报销走合成脚本和本地合成数据。这可与普通聊天的线上模型并存：差旅脚本不使用该 endpoint 或 key。当前真实业务模型入口只接受 `http://127.0.0.1:1234/v1` 与无 key 的本机受控配置，不能填上面的线上模型或借用聊天 key。未来若要线上业务推理，需要独立配置和密钥、分阶段结构化输出核验、授权数据可发送范围、协议和保留策略验收；不是去掉 URL 检查。当前的验收边界及路线见[垂类接入报告](web-vertical-business-development-report.md)和 [TODO](../TODO.md)。
