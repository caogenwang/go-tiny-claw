# go-tiny-claw 的 Skill 接入原理

本文以提交 `ce0457a` 为基线，沿着“整理架构文字提纲”和“绘制手绘架构图”两条路径，说明技能如何进入模型上下文、模型如何调用工具，以及 Go 程序在哪里检查依赖和权限。

**Skill 提供完成任务的方法，Tool 提供实际执行能力。** 模型读到操作步骤后，可以直接回答，也可以通过 Function Calling 请求执行工具。整个过程无需训练模型或修改模型参数。

在这个版本中，CLI 可以加载架构文字提纲技能。手绘技能和参考图已经随程序发布，但 CLI 和 Web 都没有注册 `generate_image`。在 CLI 中请求手绘架构图会在依赖检查时停止。下文将说明为什么这两条路径的结果不同。

## 1. Skill 在 Agent 中的位置

| 组件 | 在一次任务中负责什么 | 项目入口 |
|---|---|---|
| Harness | 装配模型、工具、技能和策略，为本次任务创建运行状态 | [harness.Run](../internal/harness/harness.go#L139) |
| Registry | 按来源注册技能，提供限定名查询和可见视图 | [技能注册表](../internal/skills/registry.go) |
| Skill Run | 解析用户指令、检查依赖、累计预算、读取已激活资源 | [skills.Run](../internal/skills/run.go#L45) |
| Model | 理解需求，根据上下文回答或提出工具调用 | [模型调用](../internal/engine/loop.go#L369) |
| Agent Loop | 组织多轮推理、执行、记录和反馈 | [执行循环](../internal/engine/loop.go) |
| Policy 与工具注册表 | 判定调用权限，找到具体工具并执行 | [工具执行](../internal/tools/registry.go#L140) |
| Session | 记录实际发生的事件，为下一轮推理派生消息 | [消息派生](../internal/session/derive.go) |

一次任务中，Harness 先准备可用工具和技能。模型拿到任务描述与必要的技能说明后决定下一步。每次工具调用的结果都会进入会话，成为后续推理的依据。Agent Loop 无需为手绘、架构分析等每种业务单独增加执行分支。

## 2. 一个技能包里有什么

[手绘架构图技能](../skills/handdrawn-architecture-visualizer/SKILL.md)包含 YAML 元数据和 Markdown 正文，另有一份[风格参考图](../skills/handdrawn-architecture-visualizer/assets/reference-style.png)。

```yaml
---
schema_version: 1
name: handdrawn-architecture-visualizer
version: 1.0.0
description: 从用户允许使用的组件与交互关系绘制横向手绘风格架构图。
category: visualization
triggers: [手绘架构图, 手绘系统架构图, 手绘风格架构图, 手绘风格的架构图]
requires:
  skills: [system:create-image]
resources:
  - id: reference-style
    path: assets/reference-style.png
    type: image/png
output:
  type: image
  formats: [png]
---
```

- **Go 程序读取 YAML**，用 `triggers` 匹配任务，用 `requires` 检查依赖，用 `resources` 建立资源 ID 与文件的对应关系。
- **模型阅读 Markdown**，按正文要求确认系统边界、提取有向关系、区分事实与假设、安排横向布局并构造绘图提示词。
- **获准的工具读取资源**，通过 `reference-style` 获取参考图。模型无需提供本地文件路径或把整张图编码成文本。

仓库中的手绘技能和 [create-image](../skills/create-image/SKILL.md) 使用项目自写正文和自制参考图。原始第三方压缩包中的脚本、正文和图片未随项目分发。字段与兼容规则见 [Manifest v1](skills-manifest.md)。

## 3. 技能发现、来源和版本快照

[CLI 入口](../cmd/claw/main.go#L121)把两个来源交给同一个注册表。

```go
catalog, issues, err := skills.Build(
    skills.Embedded(builtin.Files()),
    skills.Workspace(workDir),
)
```

| 来源 | 存放位置 | 典型限定名 |
|---|---|---|
| 系统技能 | 项目根目录 `skills/`，由 [Go Embed](../skills/embed.go#L6) 编译进应用 | `system:architecture-outline` |
| 工作区技能 | 用户通过 `-dir` 选定的目录下的 `.claw/skills/` | `workspace:ops_troubleshoot` |

仓库内的 `workspace/` 是示例工作区。用户切换 `-dir` 会改变可见的工作区技能，系统技能仍随可执行文件提供。

[解析器](../internal/skills/manifest.go)校验名称、版本、正文和资源声明，并兼容旧版头部及纯 Markdown。注册表读取正文和资源，计算内容摘要，构造本次装配使用的快照。磁盘文件随后发生变化，已构造的快照仍保留原内容。

作用域由装配层赋予。短名在当前可见集合中唯一时才能解析。系统和工作区都存在 `architecture-outline` 时，短名返回 `ErrAmbiguous`，用户可以用 `/system:architecture-outline` 明确选择来源。平台的租户与个人技能管理仍在规划中。

## 4. 渐进式加载如何节省上下文

假设有 100 个技能，每个正文平均 3000 Token，每轮全部注入会带来约 30 万 Token 的正文开销。这个数字用于说明量级，实际消耗取决于技能内容和模型的分词器。

| 层级 | 交给谁 | 内容与时机 |
|---|---|---|
| 索引 | 文本模型 | [Run.Index](../internal/skills/run.go#L182) 在启用 `load_skill` 时列出名称、描述和触发词，最多 30 项 |
| 正文 | 文本模型 | [Run.Activate](../internal/skills/run.go#L148) 在激活成功后返回本次新增技能及其依赖的正文 |
| 资源 | 调用资源的工具 | [Run.Resource](../internal/skills/run.go#L216) 按逻辑 ID 返回已激活技能的资源字节 |

这里的“按需”主要发生在模型上下文和工具使用阶段。`Build` 已经读取声明的资源并建立内存快照，因此节省模型输入并不意味着降低了全部启动内存开销。

索引会检查模型加载开关、依赖、必需工具和单个依赖集合的正文总量。它不会预留剩余任务额度。最终能否加载，由 `Activate` 根据当时的已激活集合决定。

## 5. 三种激活方式

| 入口 | 示例 | 谁决定加载 | 正文怎样进入上下文 |
|---|---|---|---|
| 显式命令 | `/system:architecture-outline 整理模块关系` | 用户 | 首次推理前加入 Playbook |
| 关键词匹配 | `帮我整理一份架构文字提纲` | Go 匹配器 | 首次推理前加入 Playbook |
| 模型主动加载 | `把模块关系整理成明天分享用的材料` | 模型根据索引选择 | `load_skill` 的工具结果进入后续推理 |

[Run.Resolve](../internal/skills/run.go#L79) 优先处理开头的 `/`，按首个空白字符分离技能名与任务描述。显式激活失败时直接返回错误。普通输入交给 [Registry.Match](../internal/skills/run.go#L58)，匹配器忽略大小写，每命中一个不同的触发词记一分。最高分相同时保留排序靠前的限定名。全部零分时保留原任务，模型仍可根据索引自行决定是否加载。

模型主动加载时可以提出如下工具调用。

```json
{
  "name": "load_skill",
  "arguments": {
    "name": "system:architecture-outline"
  }
}
```

[LoadSkillTool](../internal/tools/load_skill.go) 调用 `run.Activate(name, skills.Model)`。三个入口共用同一个 `Run`，所以已经显式激活的技能即使再次被模型请求，也只会返回已加载提示。

关键词匹配使用子串计分，没有引入向量检索。语义判断发生在模型阅读索引并自主选择的路径上。

## 6. 技能正文如何影响模型的下一次推理

在已配置文本模型的环境中，可以从仓库根目录使用这个 CLI 示例。

```bash
go run ./cmd/claw -dir ./workspace \
  -prompt '/system:architecture-outline 帮我分析当前项目架构'
```

[Harness](../internal/harness/harness.go#L151) 解析命令后，将[文字技能](../skills/architecture-outline/SKILL.md)的正文追加到原有 Playbook，保留原来的业务规则，并把剩余任务“帮我分析当前项目架构”作为用户消息。模型因此得到具体的分析要求，包括标明连接方向、说明资料来源、区分已验证事实和待确认假设。

[Prompt 的四层结构](../internal/context/prompt.go)分别承担以下职责。

| 层级 | 内容 |
|---|---|
| L0 Kernel | Agent 的基本运行规则 |
| L1 Role | 当前业务角色与职责 |
| L2 Playbook | 业务流程、显式或自动激活的技能正文、可用技能索引 |
| L3 Dynamic | 项目指南等运行期信息 |

模型主动加载的正文保留工具调用 ID，以工具观察的形式参与下一轮推理。普通工具输出有 8000 字节的行内预览上限，较长内容可能被写入外部文件。[工具注册表](../internal/tools/registry.go#L140)对真实的 `*LoadSkillTool` 单独处理成功结果，使用技能预算控制完整正文，其他工具沿用原有输出限制。

[长正文回放测试](../internal/harness/skills_test.go#L96)使用 8658 字节正文检查模型实际收到的消息，覆盖了普通工具预览上限可能截掉关键步骤的情况。

## 7. 依赖解析、去重与并发预算

手绘技能的 `requires.skills` 指向 `system:create-image`，后者的 `requires.tools` 指向 `generate_image`。前一个声明引入另一份操作说明，后一个声明要求运行环境已经提供相应工具。依赖解析本身不会发起图片请求。

[Run.closure](../internal/skills/run.go#L100) 使用深度优先遍历检查整组依赖。

1. 从根技能的第 1 层开始，检查可见性、当前激活方式和所需工具。
2. 用当前递归路径识别环。若 `A` 依赖 `B` 且 `B` 又依赖 `A`，立即拒绝。
3. 对共享依赖记录已检查的最大深度。更深路径仍需检查，避免短路径的检查结果掩盖超深依赖。
4. 先排列依赖，再排列根技能。若 `A` 依次依赖 `B` 和 `C`，两者都依赖 `D`，首次加载顺序为 `D、B、C、A`。
5. 全部检查通过后，`Activate` 加锁计算新增技能数和字节数。超出任一限额则整批拒绝，避免部分激活或并发超额。

| 保护项 | 当前限制 |
|---|---:|
| 单技能正文 | 32 KiB |
| 单任务累计正文 | 64 KiB |
| 单任务不同技能数，含依赖 | 5 |
| 依赖最大深度，根为第 1 层 | 3 |
| 模型索引最大条目数 | 30 |
| 单个静态资源 | 5 MiB |
| 单技能包快照 | 20 MiB |

正文按字节记账，模型调用仍受独立的 Token、轮数和任务时长预算约束。对应测试见[技能运行测试](../internal/skills/run_test.go)。

## 8. 从 Skill 到 Function Calling

假设运行环境已经注册图片工具，模型读完两份绘图技能后，可以提出如下请求。这里展示的是目标调用格式。

```json
{
  "name": "generate_image",
  "arguments": {
    "prompt": "横向手绘架构图。入口在左，任务执行器居中，会话存储在下方。标明请求和结果的方向。",
    "reference_resource": "reference-style",
    "aspect_ratio": "16:9",
    "resolution": "2K",
    "format": "png"
  }
}
```

Agent 执行循环先根据 Policy 判定请求是否允许。工具注册表负责分派调用，[图片工具](../internal/tools/generate_image.go#L60)校验提示词、比例、分辨率和格式，再通过装配时提供的资源读取函数解析 `reference-style`。要让这条路径生效，工具需要使用当前任务的 `run.Resource`，并在 `Resolve` 检查依赖前完成注册。

资源读取只接受合法的短 ID。若资源属于未激活技能，读取失败。若两个已激活技能都声明了同一 ID，读取返回 `ErrAmbiguous`。相关场景见[绘图技能测试](../internal/skills/drawing_test.go)。

## 9. 为什么图片生成有独立的 Provider

文本模型负责理解材料、提取组件、设计布局和编写绘图提示词。图片生成模型需要接收提示词、参考图片和输出规格。两类请求的数据与返回值各不相同，因此项目为图片服务定义了[独立接口](../internal/provider/image/interface.go)。

```go
type Provider interface {
    Generate(context.Context, Request) (Artifact, error)
}
```

这允许文本模型与图片服务分别配置。即使文本模型本身只支持文本，只要运行环境提供了获准的绘图工具和服务，模型就可以通过工具请求生成图片。

目前 [MockProvider](../internal/provider/image/mock.go) 默认构造一张 2048 × 1152 的透明空白 PNG，解码后根据内容摘要生成 ID。[StaticProvider](../internal/provider/image/provider.go) 可以直接返回预设的产物元数据。图片工具检查返回状态、格式、正尺寸和声明的字节数，随后返回短 JSON。典型结构如下。

```json
{
  "artifact_id": "image_001",
  "type": "image",
  "format": "png",
  "width": 2048,
  "height": 1152,
  "status": "completed"
}
```

这个示例说明了模型能看到哪些字段。当前接口只返回元数据，通用工具层无法独立核验实际 PNG 字节，Mock 也没有保存可供下载的文件。验证架构内容还需要检查节点、箭头方向、中文可读性与输入事实是否一致。

## 10. 窗口裁剪、摘要压缩和历史重放

[Agent Loop](../internal/engine/loop.go#L36) 默认使用 20 条历史消息的窗口。一个任务可能在第 2 轮调用 `load_skill`，读取大量文件后才执行关键操作。此时早期工具结果可能已经离开窗口。

为了保留当时使用的技能版本，[Binding](../internal/skills/run.go#L32) 记录限定名、版本、内容摘要和激活方式。正文与绑定分别通过现有事件保存。

| 事件 | 记录内容 |
|---|---|
| `system/prompt` | 包含初始技能正文的系统提示，内容相同时可复用已有记录 |
| 首个 `turn/start` | `run_start` 标记任务边界，`skills` 保存初始绑定 |
| `tool/result` | 模型主动加载得到的正文、调用 ID 和新增绑定 |

[DeriveMessages](../internal/session/derive.go#L63) 从最近的任务边界判断技能正文是否属于当前 Run。原工具观察仍在窗口内时直接保留。被裁剪或压缩时，从历史事件恢复正文，并以带有“本次任务已加载的技能”标记的普通用户上下文加入，避免产生缺少配对调用的工具结果。

[摘要派生](../internal/session/compact.go)会隐藏成功的 `load_skill` 正文。新任务保留历史调用关系，但将旧任务的成功加载结果替换为有效期提示。旧格式日志缺少 `run_start` 时仍支持原有重放方式。相关行为见[压缩与跨任务测试](../internal/session/skills_test.go)。

这样，即使磁盘上的技能已经升级，重放仍能使用当时记录的内容。Web 任务排队期间的版本固定还需要持久化绑定，属于另一个阶段的工作。

## 11. 技能和工具的权限边界

`requires.tools` 表示必要条件。`Run.closure` 能判断工具是否已注册，实际调用仍由 Policy 和具体工具检查。技能文件不能自行赋予执行权限。

- **来源与发现**。可信装配层确定作用域，`Registry.View` 可在名称解析、索引和匹配前过滤可见集合。
- **资源访问**。工具仅能通过当前 Run 读取已激活、归属明确的资源。技能正文中写入一个路径不会使它自动成为已授权资源。
- **本地信任**。[CLI 默认策略](../cmd/claw/business.go#L34)为 `policy.AllowAll`，本地使用者需要信任所选工作区和其中的技能指令。
- **平台隔离**。[Web 执行授权](../internal/platform/executor/authorization.go)目前只装配受限工作区读取工具。后续需按可信主体过滤技能、复核撤权，并对图片下载再次检查归属。
- **外部服务**。发送项目资料、参考图片和产生费用都需要事先授权。技能正文无法代替这类授权。

完整边界见[信任与授权契约](skills-security.md)。

## 12. 手绘架构图请求会走到哪里

用户输入“帮我分析项目，生成一张手绘风格的架构图”。在基线版本的 CLI 中，实际执行过程如下。

1. `Match` 命中“手绘风格的架构图”，选中 `system:handdrawn-architecture-visualizer`。
2. `Activate` 找到依赖 `system:create-image`，并检查它要求的 `generate_image`。
3. 当前工具注册表缺少 `generate_image`，依赖检查返回 `ErrTool`。Harness 在调用模型前返回激活错误，两份正文都不会进入 Playbook。
4. 普通任务构建 `Index()` 时同样会跳过这两个技能。改用显式命令也会经过相同检查。

完整交付还需要接通以下环节。

| 环节 | `ce0457a` 的实际状态 | 目标行为 |
|---|---|---|
| 技能发现与依赖 | 已有系统技能、依赖声明、参考图和三种激活入口 | Web 按授权构造可见视图，在排队期间保留任务版本 |
| 工具执行 | 有图片工具实现和模拟测试，CLI、Web 均未注册 | 先注册获准的工具，再激活技能，共用本次 Run 的资源读取能力 |
| 模型与图片服务 | 已有 Mock 和静态 Provider | 文本模型读取获准材料并组织提示词，独立图片服务执行绘制 |
| 调用治理 | 有可选并发限制，120 秒仅在工具元数据中声明 | 每任务最多 3 次，单次 120 秒，全局、租户、用户并发上限分别为 2、1、1 |
| 产物交付 | 校验返回元数据，尚无持久化产物 | 校验真实 PNG、尺寸和 10 MiB 上限，保存文件，绑定归属并返回引用 |
| Web 展示 | 尚未接入技能选择与图片展示 | 对话内预览、授权下载、到期提示，刷新和 SSE 重连从历史恢复 |

[图片工具测试](../internal/tools/generate_image_test.go)覆盖模拟调用等基础行为。[绘图技能测试](../internal/skills/drawing_test.go#L13)通过模拟工具可用性验证依赖和资源读取。这两组测试分别验证不同环节，真实图片生成、持久化和浏览器交付仍待验收。后续步骤见[阶段 16 交付计划](skills-delivery-plan.md)。

## 13. 项目复盘与面试讲稿

面试时可以用一个具体问题解释各组件的分工。用户已经安装了手绘技能，为什么仍然无法出图？

技能定义了分析步骤和工具依赖。Function Calling 让模型表达执行意图，Go 工具负责校验和执行，Provider 负责与具体服务交互，Session 保留执行事实。MCP 可以接入外部工具，RAG 可以补充检索到的资料。当前关键词路由不依赖向量检索。判断一个技能是否可用，需要分别核对它能否被发现、能否激活、工具能否执行，以及最终产物能否交付。

### 可直接讲述的版本

> 我在 Go Agent 中实现了一套基于 Markdown 和 YAML Manifest 的技能框架。拿架构分析举例，用户可以用斜杠命令指定技能，程序可以按关键词匹配，模型也可以阅读索引后主动调用 `load_skill`。三个入口共用一次任务的技能快照，只有激活成功的正文才进入上下文。
>
> 这里有两个容易忽略的工程问题。第一个是依赖和并发。手绘技能依赖图片交付技能，后者又依赖图片工具。我用深度优先遍历检查整组依赖，再加锁去重和记账。缺少工具时整批拒绝，避免模型拿到无法执行的流程。第二个是长任务中的信息丢失。普通工具只保留 8000 字节预览，技能正文可能更长。我给技能设置独立预算，并用 8658 字节的测试正文验证完整传递。窗口裁剪后，系统从原始事件恢复当前任务的技能，新任务则不会沿用旧任务的指令。
>
> 这套设计把专业操作方法与执行引擎分开。已有工具能满足需求时，新增技能主要是编写操作说明。涉及图片生成等新能力时，还要单独完成工具授权、服务接入和产物交付。

进一步阅读可参考[技能运行契约](skills-architecture.md)和[整项目面试复盘](agent-project-interview.md)。
