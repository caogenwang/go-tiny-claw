# SKILL.md 文件契约 v1

每个来源下放置 `<name>/SKILL.md`。目录名与名称一致；名称为 1–64 个 ASCII 字母、数字、下划线或连字符，首字符为字母或数字。冒号只用于限定来源。UTF-8，支持 LF 和 CRLF；头部使用独占一行的 `---` 分隔，正文是非空 Markdown。

```yaml
---
schema_version: 1
name: draw-example
version: 1.0.0
description: 根据模块关系绘制架构示意图
category: visualization
triggers: [架构示意图, 手绘流程图]
activation:
  explicit: true
  automatic: true
  model: true
requires:
  tools: [generate_image]
  skills: [system:create-image]
resources:
  - id: reference-style
    path: assets/reference-style.png
    type: image/png
output:
  type: image
  formats: [png]
---
提炼模块和关系，依据参考风格调用已授权的绘图工具。没有产物时不得声称完成。
```

示例仅说明结构，不代表图像服务已接入。v1 必填 `schema_version`、`name`、非空 `description` 和 `version`（三段非负十进制数）；拒绝未知字段和不支持的版本。其他字段可选。默认允许三种激活方式，自动激活还要求匹配至少一个关键词。依赖使用完整限定名。资源 ID 唯一，路径相对技能目录，不能指向根外。`output` 只表达期望，不授予工具权限或决定文件落点。

## 历史兼容

- 未带 `schema_version` 的旧头部：`name`、`description`、`triggers: nginx, 5xx, error.log`；保留旧式单行解析，兼容示例里的描述续行。无触发词不自动匹配。
- 无头部的纯 Markdown 取目录名，全文作为正文。没有业务版本时以内容摘要区分版本。旧技能不需要重写或迁移。
- `workspace/.claw/skills/ops_troubleshoot/SKILL.md` 在 `-dir ./workspace` 下映射为 `workspace:ops_troubleshoot`。`/ops_troubleshoot` 仍可用于唯一匹配。

## 预算与验收

单项正文最多 32 KiB；任务最多 5 项、正文累计 64 KiB、依赖深度 3、索引 30 项。限制按 UTF-8 字节计，不代替模型 token 与平台总预算。普通工具 8000 字节预览继续生效。静态资源单项 5 MiB，后续安装包最多 100 文件、解压后 20 MiB。通过对照纯正文、旧头部、新头部、坏版本、未知字段、缺失资源、目录边界和重复定义验证兼容与拒绝行为。
