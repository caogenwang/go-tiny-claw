# Docker 沙盒：整个 claw 在容器中运行

## 方案与实施计划（2026-12-06）

采用整进程容器化，不仅包装 bash 工具。claw、文件工具、bash 及 claw 启动的 MCP 子进程均在同一容器中执行；不修改内核工具接口。

```text
宿主机
├── 模型服务（例如 LM Studio :1234）
└── Docker 容器
    ├── /usr/local/bin/claw
    ├── bash / 文件工具 / MCP 子进程
    ├── /workspace    ← 唯一的宿主机 bind mount
    ├── /tmp          ← 临时可写 tmpfs
    └── /home/claw    ← 临时 HOME / npm cache
```

### 实施步骤

1. 多阶段 `Dockerfile`：Go 编译、非 root 运行环境，包含 bash、证书、Git 和 Node.js，预装固定版本 filesystem MCP server。
2. `.dockerignore`：采用构建上下文白名单，不发送 `.git`、会话、工作区、环境文件或凭证。
3. `scripts/docker-sandbox.sh`：统一 build / run 入口，固定安全参数，支持 dry-run、资源配置及断网运行。
4. 自动测试：无需 Docker 的参数、挂载、环境透传和错误路径测试；另提供需要 Docker 的容器隔离冒烟测试。
5. README 与 CI 接线，记录实际验证结果，不把未运行的 Docker 测试标成通过。

## 安全边界

- 默认非 root（使用宿主机 UID/GID；不接受 UID/GID 0）。
- 容器根文件系统只读；仅 `/workspace`、`/tmp` 和 `/home/claw` 可写。
- 丢弃全部 capabilities，禁止新增特权，启用 Docker 默认 seccomp。
- 限制内存、CPU、PID、临时目录大小；退出后 `--rm` 清理容器。
- 不挂载 Docker socket、宿主机 HOME、SSH、云凭证或额外目录；不用 privileged、host PID 或 host 网络。
- 只传 `CLAW_BASE_URL`、`CLAW_MODEL`、`CLAW_API_KEY`、`ZHIPU_API_KEY` 这四个明确允许的环境变量。凭证不打印到启动命令中。

**不是文件回滚：** `/workspace` 默认读写挂载。容器内删除或修改文件会影响宿主机。对不可信任务，请使用无敏感信息的工作区副本，并用 Git 或备份管理改动。不要把仓库内的 `.env`、私钥、个人资料留在挂载目录内。

**不是网络白名单：** 默认 bridge 网络允许容器访问网络和宿主机可达服务。`--offline` 关闭运行时网络，但也不能调用外部或宿主机模型；镜像构建下载依赖仍需网络。严格域名/IP 白名单需要单独的出口代理或防火墙，本阶段不实现。

**凭证对 Agent 可见：** 注入容器的 API key 可被 bash/MCP 子进程读取。使用最小权限、短期凭证；不能把“未挂载宿主机 HOME”等同于“容器内凭证不可读取”。

Docker 共享 Linux 内核（Docker Desktop 使用 Linux VM），不是针对内核漏洞的绝对隔离。默认挂载也允许破坏工作区本身，不替代现有工具审批策略。

## 使用

从仓库根目录运行脚本，无需设置可执行位：

```bash
bash scripts/docker-sandbox.sh build

# 先查看将执行的命令，不启动 Docker、不接触模型。
bash scripts/docker-sandbox.sh run --workspace ./workspace --dry-run -- \
  -base-url http://host.docker.internal:1234/v1 \
  -model qwen2.5-coder-7b-instruct \
  -plan=false -session docker-demo \
  -prompt "检查工作区中的文件，使用工具执行，不要只给建议"

# 正式执行：仅工作区挂载进入容器。
bash scripts/docker-sandbox.sh run --workspace ./workspace -- \
  -base-url http://host.docker.internal:1234/v1 \
  -model qwen2.5-coder-7b-instruct \
  -plan=false -session docker-demo \
  -prompt "列出 /workspace 下的文件，实际调用工具"
```

容器内部必须使用 `/workspace` 路径，不能使用宿主机绝对路径。脚本固定 `-dir /workspace`，拒绝覆盖此参数。

### 连接 filesystem MCP server

```bash
bash scripts/docker-sandbox.sh run --workspace ./workspace -- \
  -base-url http://host.docker.internal:1234/v1 \
  -model qwen2.5-coder-7b-instruct \
  -plan=false -session docker-mcp \
  -mcp-server "mcp-server-filesystem /workspace" \
  -prompt "使用 mcp__list_directory 列出 /workspace 下的文件"
```

镜像预装 MCP server，无需启动时 `npx -y` 下载。MCP 只看到容器路径；`/tmp` 是容器临时目录，不是宿主机 `/tmp`。模型是否实际调用工具仍取决于模型和服务端工具调用配置。

### LM Studio 网络

在 Docker Desktop 中用 `host.docker.internal`，不要用 `localhost`。Linux Docker Engine 由脚本添加 `host-gateway` 映射（需要较新 Docker）。LM Studio 必须监听容器可达地址；如果只监听 `127.0.0.1`，请检查监听配置和防火墙。不要为方便连接而把模型服务无认证地暴露到公网。

### 远程模型凭证

先在自己的终端设置凭证，然后执行脚本；不要把真实 key 放进代码、命令示例、Dockerfile 或构建参数：

```bash
# 使用终端安全输入或已有的环境配置提供 CLAW_API_KEY。
bash scripts/docker-sandbox.sh run --workspace ./workspace -- \
  -model glm-4.5-air -plan=false -prompt "检查工作区"
```

脚本使用 `docker run --env CLAW_API_KEY` 按变量名透传，不将值放入打印出的命令。Docker 管理员仍可以查看容器配置。

### 参数

```text
build [--image NAME] [--version VERSION]
run --workspace DIR [--image NAME] [--memory 1g] [--cpus 2]
    [--pids-limit 128] [--offline] [--dry-run] -- [claw 参数...]
```

默认镜像 `go-tiny-claw:sandbox`；默认内存 1g、CPU 2、PID 128。运行前必须显式 build，不自动拉取同名远程镜像，也不静默回退到宿主机执行。

镜像检查优先按传入名称执行 `docker image inspect`。仅在 Docker 返回 `No such image` 时，脚本从当前 daemon 的本地列表精确匹配完整标签，取完整镜像 ID，再执行一次 ID 检查；验证成功后，启动命令也改用这个 ID。这兼容“列表能看到标签，但按名称检查失败”的情况，不等于已确认 Docker 底层原因。标签不存在、匹配多个不同 ID、ID 检查失败或权限错误时仍终止；不模糊匹配、不自动切换 context。也可通过 `--image sha256:...` 显式使用已验证的完整 ID。

构建阶段的 Go 和 Node 基础镜像通过 DaoCloud 公共镜像服务获取，地址为 `m.daocloud.io/docker.io/library/golang:1.25-bookworm` 和 `m.daocloud.io/docker.io/library/node:22-bookworm-slim`，用户已在本机验证这两条 `docker pull` 成功。完整镜像构建仍待验证；公共服务的可用性和缓存范围可能变化。这个镜像服务不代理 `go mod download`、apt 或 npm 下载。若网络环境允许直接访问 Docker Hub，可将 Dockerfile 的两处 `FROM` 恢复为 `golang:1.25-bookworm` 和 `node:22-bookworm-slim`。

Go 构建阶段默认使用 `GOPROXY=https://goproxy.cn,direct`，不更改宿主机配置，也不关闭 Go checksum 校验。代理返回 404/410 时才回退到直接下载；超时不会自动回退。若需要其他可信模块代理，可直接指定 Docker 构建参数，例如：

```bash
docker build --build-arg GOPROXY=https://goproxy.io,direct \
  --tag go-tiny-claw:sandbox .
```

这只配置 Go 模块下载，不改变 apt/npm 的源。公共模块代理的可用性仍需在当前网络环境验证。

`run` 仅支持当前用户的非 root UID/GID；Linux 工作区必须允许这个 UID/GID 写入。不会自动 chown 宿主机文件。容器不会映射宿主机补充组权限。脚本拒绝挂载宿主机根目录或整个 HOME，其他目录仍需要自行确认无敏感文件。

运行脚本假设使用本机 Docker daemon；远程 Docker context 的 bind mount 指向远端机器，不适用本机工作区示例。镜像标签固定 Go/Node 大版本和 MCP 包版本，但未固定基础镜像 digest，因此不承诺完全可复现构建。首次构建必须确认固定版本的 MCP 包可下载。

基础运行镜像包含 bash、Git 和 Node.js，不包含 Go/Python 工具链。如任务需要 `go test` 等命令，请在 Dockerfile 中增加相应工具；只读、非 root 的运行容器不应通过 apt 临时安装系统依赖。

断网验证版本：

```bash
bash scripts/docker-sandbox.sh run --workspace ./workspace --offline -- -version
```

## Web 页面测试

同一个镜像包含 `/usr/local/bin/claw-web`。`web` 子命令后台运行容器，只向宿主机回环地址发布端口，固定容器内部监听 `0.0.0.0:8787`：

```bash
# 修改 Dockerfile 后需要重新构建。
bash scripts/docker-sandbox.sh build
bash scripts/docker-sandbox.sh web --workspace ./workspace --port 8787 -- \
  -base-url http://host.docker.internal:1234/v1 \
  -model qwen2.5-coder-7b-instruct \
  -session docker_web_test

# 页面与会话接口检查，不触发模型调用。
curl --fail http://127.0.0.1:8787/
curl --fail http://127.0.0.1:8787/api/session
```

在浏览器访问 **http://127.0.0.1:8787**。LM Studio 需要运行且容器可达；页面能加载不代表模型调用已成功。

```bash
# 查看日志。
docker logs --tail 100 go-tiny-claw-web
# 测试结束后停止本脚本启动的容器；--rm 会随之清理它。
docker stop go-tiny-claw-web
```

可用 `--name` 指定其他容器名；同名容器或端口已占用时启动会失败，不自动删除已有容器。`web` 不接受 `--offline`，因为网络关闭后无法发布 Web 端口。

**保留原有 Web 安全策略：** 网页 Agent 允许读取工作区，拒绝 bash、write/edit；当前 Web 入口未接入 MCP。进入 Docker 不自动放开这些权限。工作区仍需可写，以保存会话日志，但这不等于允许模型写文件。

## 验证

```bash
# 参数与安全策略测试：不需要 Docker、不调用模型。
go test ./scripts/ -v

# 真实容器隔离测试：需要 Docker daemon 和已构建镜像；不调用模型。
bash scripts/docker-sandbox-smoke.sh
```

冒烟测试只创建并操作自己的临时工作区，验证非 root、根文件系统只读、工作区可写、capabilities 清空、no-new-privileges、宿主机未挂载、网络关闭、MCP server 可离线启动，并检查退出后容器清理。

## 验收记录

实施和验证结果在 `TODO.md` 阶段 14 中逐项记录。构建成功、容器测试通过、真实模型完成任务是三种不同证据，不能相互替代。
