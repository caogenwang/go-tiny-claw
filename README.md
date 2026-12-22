# go-tiny-claw: 极简智能体驾驭引擎

这是一个基于“驾驭工程 (Harness Engineering)”理念，由 Go 语言从零实现的微型 AI Agent 操作系统。

## 核心设计哲学
- **Harness over Framework**: 真正的壁垒不在于调用大模型 API，而在于如何调度工具、管理上下文和安全拦截。
- **极简即是正义**: 我们拒绝臃肿的插件，仅向大模型提供 Read、Write、Edit 和 Bash 四大图灵完备的原语。
- **状态外部化**: 抛弃内存状态机，将记忆与计划持久化在 PLAN.md 与 TODO.md 中。

## 当前系统组件
1. **心脏 (Main Loop)**: 纯手写的 ReAct 循环。
2. **大脑 (Provider)**: 适配了官方 Claude SDK 与智谱 GLM API。
3. **手脚 (Tool Registry)**: 支持并发执行的动态工具集。
4. **神经元 (Reporter)**: 已成功接入飞书群聊事件流。

## Docker 沙盒运行

将整个 claw（包括 bash、文件工具及 MCP 子进程）放入 Docker，只挂载指定工作区：

```bash
# 构建一次；需要 Docker daemon，构建过程需要下载依赖。
bash scripts/docker-sandbox.sh build

# 使用本机 LM Studio；容器中不能用 localhost 指向宿主机。
bash scripts/docker-sandbox.sh run --workspace ./workspace -- \
  -base-url http://host.docker.internal:1234/v1 \
  -model qwen2.5-coder-7b-instruct \
  -plan=false -session docker-demo \
  -prompt "使用工具检查 /workspace 中的文件"
```

默认非 root、根目录只读、移除 capabilities，并限制内存/CPU/PID。支持 `--dry-run` 查看命令、`--offline` 禁用运行时网络。**工作区是读写挂载，修改仍会影响宿主机；不可信任务请使用无凭证的工作区副本。** 默认网络不是出口白名单。

CLI 镜像预装 filesystem MCP server，可追加 `-mcp-server "mcp-server-filesystem /workspace"`。

当前 Web 工作台不再使用旧 Docker 共享聊天入口。按[部署手册](docs/deployment.md)选择离线差旅演示、一次性浏览器验收或持久回环服务，并配置普通聊天的线上模型。私有会话操作见[第七步工作台](docs/web-workspace-ui.md)。CLI 镜像的配置、权限和测试见 [Docker 沙盒方案](docs/docker-sandbox.md)。

## 文档

| 文件 | 内容 |
|---|---|
| [部署手册](docs/deployment.md) | 从 GitHub 构建、离线演示、Web 安装、数据库升级与线上模型接入 |
| [Web 垂类业务开发报告](docs/web-vertical-business-development-report.md) | 差旅接入演进、与通用聊天的耦合边界、新业务迁入及验收 |
| [ARCHITECTURE.md](ARCHITECTURE.md) | 现有实现的结构与已知问题清单 |
| [docs/00-design-constraints.md](docs/00-design-constraints.md) | 目标架构的验收标准：八条不变量、事件模型、三个注册点、迁移判据 |
| [docs/01-delivery-plan.md](docs/01-delivery-plan.md) | 「可用」的五条验收、四个阶段的任务与进度 |
| [docs/testing.md](docs/testing.md) | 四层测试（单元 / 本地模型 / 真实 API / 跑分）各自能证明什么 |
| [docs/web-concurrency-plan.md](docs/web-concurrency-plan.md) | Web 七步单实例方案；当前进度见 [阶段清单](TODO.md)，多实例和任务沙盒另行评估 |
| [docs/web-api-contract.md](docs/web-api-contract.md) | Web API、安全投影、幂等、run 用量、取消与中断重开语义（待验收） |
| [docs/web-openapi.json](docs/web-openapi.json) | OpenAPI 3.1 权威字段、响应与 SSE 帧定义；各接口的开放状态见契约说明 |
| [docs/web-concurrency-environment.md](docs/web-concurrency-environment.md) | 里程碑 A 环境准备：PostgreSQL、隔离目录、脱敏语料、测试身份、模型与网络（待准备/验收） |
| [BASELINE.md](BASELINE.md) | 每个已知问题在哪个阶段修，以及已完成的验收记录 |

## 开发注意：module path 必须等于仓库地址

`go.mod` 的 module 是 `github.com/caogenwang/go-tiny-claw`，与 `origin` 一致。**写错了本地也不会报错**——`go build` / `go test` 不解析这个字符串，只有别人 `go get` / `go install` 时才会去真实地址拉取并得到 404。所以它属于「本地全绿、发布全废」的那类错误。

仓库改名或迁移后，一次改完，不要逐个手改 import：

```sh
rg -l 'github.com/旧路径' -0 | xargs -0 perl -pi -e 's{github\.com/旧路径}{github.com/新路径}g'
gofmt -w ./cmd ./internal     # 替换会把 import 分组顺序打乱
go build ./... && go test ./...
```

私有仓库还要对方具备仓库权限，并设置 `go env -w GOPRIVATE=github.com/caogenwang/*`——module path 只负责「去哪找」，鉴权是另一回事。

---
> "在大模型时代，每一位工程师都应该拥有属于自己的 Agent 驱动引擎。"

*本仓库由极客时间专栏《从零构建 Agent Harness》实战产出。*
*作者：Tony Bai*
