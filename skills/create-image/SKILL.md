---
schema_version: 1
name: create-image
version: 1.0.0
description: 按给定画面要求调用获准的图片工具，核对产物再交付。
category: visualization
triggers: [生成一张图片, 生成一幅插画]
requires:
  tools: [generate_image]
output:
  type: image
  formats: [png]
---
## 图片交付

只处理用户明确要求生成的画面。使用用户允许发送的最少信息，去掉本地路径、凭证和无关原文。资料范围或主体不明确时先澄清。只用 `generate_image`，不执行脚本、不自行联网、不编造产物。

把主体、相对位置、文字及排版约束整理为 `prompt`。当前输出使用 `aspect_ratio: 16:9`、`resolution: 2K`、`format: png`。有风格要求时只传已激活技能声明的 `reference_resource` 逻辑 ID，不能传路径、网址或二进制。

等到工具确认 `completed` 并给出 `artifact_id` 才能交付该引用和实际尺寸。模拟产物须明确标为测试图片。工具不可用、被拒绝、取消或结果不确定时说明未确认生成，不另找服务、不自动重试。没有查看图像时不能声称画面已经过内容核验。
