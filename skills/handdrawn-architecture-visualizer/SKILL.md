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
## 手绘架构图

1. 用一句话写明视角，例如“一次请求从进入系统到结果可见”。从已获准使用的材料列出组件、职责和有向关系。区分真实连接和待确认假设，缺少关键关系先询问，不虚构组件。
2. 先排主线，再排支线。横向画布左侧放入口，中央是处理步骤，右侧是结果；把共享依赖放在下方，用边界框区分系统内外。节点过多时按职责分组，保持主线一眼可追踪。
3. 构造绘图提示：保留用户术语，短中文标题与节点名，箭头旁写动作。实线表示调用，虚线表示异步通知；图例只解释实际出现的符号。使用米白纸底、深色略有起伏的墨线和少量半透明色块。预留边距，不让连线穿过标签。
4. 按图片交付规则只调用一次 `generate_image`，将 `reference_resource` 设为 `reference-style`。参考素材只示范笔触与色彩，不包含业务事实。交付时列出需要人工复核的中文可读性、主线箭头方向和组件遗漏。
