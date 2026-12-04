# 工具契约文档

本文档定义四个工具的完整契约，包括输入输出规范、副作用声明、错误分类、幂等语义和超时规则。

---

## 契约总览

| 工具 | 副作用类型 | 幂等性 | 超时 | 输出上限 | 核心失败模式 |
|------|------------|--------|------|----------|--------------|
| read_file | read | 是 | 10s | 见溢写规则 | not_found, denied, internal |
| write_file | write | 否 | 15s | 简短成功消息 | denied, internal |
| edit_file | write | 否 | 20s | 简短成功消息 | invalid_args, not_found, internal |
| bash | exec | 否 | 30s | 见溢写规则 | invalid_args, timeout, exit_code, internal |

---

## read_file

### 输入 Schema

```json
{
  "type": "object",
  "properties": {
    "path": {
      "type": "string",
      "description": "要读取的文件路径（相对于工作区）",
      "required": true
    },
    "start_line": {
      "type": "integer",
      "description": "起始行号（从 1 开始，含）。省略表示从第一行开始",
      "minimum": 1
    },
    "end_line": {
      "type": "integer",
      "description": "结束行号（从 1 开始，含）。省略表示读到文件末尾",
      "minimum": 1
    }
  },
  "required": ["path"]
}
```

### 副作用声明

- **SideEffect**: `read`
- **Timeout**: 10s
- **Idempotent**: true（相同参数多次调用返回相同结果，除非文件在期间被修改）

### 输出规范

- **成功时**：文件内容，每行前缀行号（格式：`<行号>\t<内容>`）
- **超限处理**：
  - 输出超过内部限制时，写入 `.claw/outputs/<call_id>.txt`
  - 返回预览（前 N 字符）+ 完整路径提示
- **UTF-8 安全性**：按 rune 截断，不会切断多字节字符

### 错误分类

| ErrorKind | 触发条件 | 是否可重试 | 恢复建议 |
|-----------|----------|------------|----------|
| `invalid_args` | 路径包含 `../` 等逃逸模式 | 否 | 修正路径，使用相对于工作区的路径 |
| `not_found` | 文件不存在 | 否 | 先用 bash 检查路径或列出目录 |
| `denied` | 文件无读权限 | 否 | 检查权限或更换路径 |
| `internal` | 读取 IO 失败、UTF-8 解码失败 | 否 | 报告给开发者 |

### 参数校验时机

- **路径逃逸检查**：Execute 前，调用 `ResolveInWorkDir`
- **行号范围校验**：Execute 中，读取完成后按实际行数裁剪

### 测试覆盖场景

1. ✅ 读取完整文件
2. ✅ 读取指定行范围
3. ✅ 文件不存在
4. ✅ 路径逃逸（`../../etc/passwd`）
5. ✅ 超长输出溢写

---

## write_file

### 输入 Schema

```json
{
  "type": "object",
  "properties": {
    "path": {
      "type": "string",
      "description": "要写入的文件路径（相对于工作区）",
      "required": true
    },
    "content": {
      "type": "string",
      "description": "要写入的完整文件内容",
      "required": true
    }
  },
  "required": ["path", "content"]
}
```

### 副作用声明

- **SideEffect**: `write`
- **Timeout**: 15s
- **Idempotent**: false（会覆盖已有文件，第二次调用可能丢失中间修改）

### 输出规范

- **成功时**：`"成功将内容写入到文件: <path>"`
- **副作用**：
  - 文件不存在时创建
  - 父目录不存在时递归创建（权限 0755）
  - 文件已存在时静默覆盖（阶段 2 计划增强：加 `if_exists` 参数）

### 错误分类

| ErrorKind | 触发条件 | 是否可重试 | 恢复建议 |
|-----------|----------|------------|----------|
| `invalid_args` | 路径逃逸 | 否 | 修正路径 |
| `denied` | 写权限不足、磁盘只读 | 否 | 检查权限或磁盘状态 |
| `internal` | 创建父目录失败、写入 IO 失败 | 否 | 检查磁盘空间、报告给开发者 |

### 幂等语义说明

**非幂等原因**：
- 时刻 T1：文件内容为 A
- 调用 write_file 写入 B
- 时刻 T2：其他进程修改为 C
- 再次调用 write_file 写入 B：内容 C 丢失

**阶段 2 增强计划**：
- 增加 `if_exists: "fail" | "overwrite"` 参数
- `fail` 模式：文件已存在时返回 `conflict` 错误，强制模型先读取确认
- `overwrite` 模式：当前行为，显式声明覆盖意图

### 参数校验时机

- **路径逃逸检查**：Execute 前，调用 `ResolveInWorkDir`
- **内容校验**：无（允许空文件、二进制内容）

### 测试覆盖场景

1. ✅ 创建新文件
2. ✅ 覆盖已有文件
3. ✅ 自动创建父目录
4. ✅ 路径逃逸拦截
5. ⚠️ 磁盘满场景（需要 mock，暂未覆盖）

---

## edit_file

### 输入 Schema

```json
{
  "type": "object",
  "properties": {
    "path": {
      "type": "string",
      "description": "要修改的文件路径（相对于工作区）",
      "required": true
    },
    "old_text": {
      "type": "string",
      "description": "文件中原有的文本。必须包含足够的上下文以确保唯一性",
      "required": true
    },
    "new_text": {
      "type": "string",
      "description": "要替换成的新文本",
      "required": true
    }
  },
  "required": ["path", "old_text", "new_text"]
}
```

### 副作用声明

- **SideEffect**: `write`
- **Timeout**: 20s（含四级模糊匹配耗时）
- **Idempotent**: false（原因同 write_file，且存在并发冲突风险）

### 输出规范

- **成功时**：`"✅ 成功修改文件: <path>"`
- **副作用**：原地修改文件，不创建备份

### 模糊匹配规则（四级）

1. **L1 精确匹配**：`old_text` 完全相同
2. **L2 换行符归一化**：`\r\n` → `\n`
3. **L3 Trim Space**：去除 `old_text` 首尾空白后匹配
4. **L4 逐行去缩进**：每行 TrimSpace 后逐行比对

每级匹配都要求**唯一性**：匹配到 0 处或 >1 处都失败。

### 错误分类

| ErrorKind | 触发条件 | 是否可重试 | 恢复建议 |
|-----------|----------|------------|----------|
| `invalid_args` | old_text 匹配到 0 处或 >1 处 | 是 | 增加上下文行数以确保唯一性 |
| `not_found` | 文件不存在 | 否 | 先用 read_file 确认路径 |
| `denied` | 写权限不足 | 否 | 检查权限 |
| `internal` | 读取失败、写回失败 | 否 | 报告给开发者 |

### 并发冲突风险

**现状问题**：
- 读取文件 → 模糊匹配 → 写回，三步非原子
- 中间有其他进程修改时，覆盖其修改

**阶段 2 增强计划**：
- 增加 `expected_sha256` 参数（可选）
- 读取后计算 SHA-256，与期望值比对
- 不匹配时返回 `conflict` 错误，附当前 SHA-256
- 模型重新读取、重新计算替换

### 参数校验时机

- **路径逃逸检查**：Execute 前
- **唯一性校验**：Execute 中，四级匹配后
- **SHA-256 校验**（计划中）：读取后、写回前

### 测试覆盖场景

1. ✅ 精确匹配修改
2. ✅ 换行符归一化匹配
3. ✅ 逐行去缩进匹配
4. ✅ 多处匹配失败
5. ✅ 无匹配失败
6. ⚠️ 并发冲突检测（阶段 2 增强后补充）

---

## bash

### 输入 Schema

```json
{
  "type": "object",
  "properties": {
    "command": {
      "type": "string",
      "description": "要执行的 bash 命令",
      "required": true
    }
  },
  "required": ["command"]
}
```

### 副作用声明

- **SideEffect**: `exec`
- **Timeout**: 30s（硬编码，计划从 ToolMeta 读取）
- **Idempotent**: false（命令副作用不可预测）

### 输出规范

- **成功时**：stdout + stderr 合并输出（通过 `CombinedOutput`）
- **失败时**：
  - 返回已捕获的输出（即使退出码非零）
  - 附加错误消息说明退出码或超时原因
- **空输出处理**：返回 `"命令执行成功，无终端输出。"`

### 错误分类

| ErrorKind | 触发条件 | 是否可重试 | 恢复建议 |
|-----------|----------|------------|----------|
| `invalid_args` | 命令为空字符串 | 否 | 提供有效命令 |
| `timeout` | 执行超过 30s | 有限重试 | 拆分成更小的任务或增加超时 |
| `exit_code` | 命令非零退出 | 是 | 根据 stderr 诊断，模型自行决定 |
| `internal` | 无法启动命令（如 bash 不存在） | 否 | 报告给开发者 |

### 超时处理细节

- **实现**：`context.WithTimeout` + `exec.CommandContext`
- **优先级**：超时判定优先于退出码（`context.DeadlineExceeded` 先检查）
- **进程清理**：超时时自动发送 SIGKILL

### 安全约束

**当前状态**（阶段 0 基线）：
- 工作目录限制：`cmd.Dir = workDir`
- 策略层拦截：由 Middleware 执行危险命令检测（如 `rm -rf /`）

**阶段 4 增强计划**：
- 命令白名单：只允许 `ls`, `grep`, `find`, `cat` 等只读命令
- 路径前缀校验：所有路径参数必须在工作区内
- 参数注入防护：检测 `;`, `|`, `&&` 等命令链接符

### 参数校验时机

- **空命令检查**：Execute 前
- **危险命令拦截**：Middleware 层（registry 执行前）

### 测试覆盖场景

1. ✅ 成功执行命令
2. ✅ 非零退出码
3. ✅ 超时终止
4. ✅ 空命令拒绝
5. ✅ 输出超长溢写
6. ⚠️ 危险命令拦截（Middleware 层测试，不在 bash.go 单元测试）

---

## 通用规则

### 输出溢写机制

**触发条件**：
- 输出字符数超过内部限制（当前未硬编码，由 registry 控制）

**处理流程**：
1. 完整输出写入 `.claw/outputs/<tool_name>_<timestamp>.txt`
2. 返回预览（前 500 字符）+ 分隔符 + 文件路径
3. 模型可用 read_file 读取完整输出

**UTF-8 安全性**：
- 按 rune 而非字节截断
- 保证预览不会切断多字节字符

### 错误消息规范

**结构**：`<上下文描述>: <原始错误>`

**示例**：
- ✅ `"读取文件失败: open workspace/foo.txt: no such file or directory"`
- ❌ `"no such file or directory"`（缺上下文）

**语言**：
- 面向模型的消息用中文（模型可读性更好）
- ErrorKind 用英文（代码层面的枚举）

### 路径安全规范

**校验函数**：`ResolveInWorkDir(workDir, userPath) (string, error)`

**拒绝模式**：
- 绝对路径：`/etc/passwd`
- 向上逃逸：`../../etc/passwd`
- 符号链接逃逸：（当前未检测，阶段 4 增强）

**返回值**：
- 成功：`<workDir>/<userPath>` 的规范化绝对路径
- 失败：`invalid_args` 错误

---

## 阶段 2 改进清单

### 修复项（本阶段完成）

1. ✅ bash 超时从 ToolMeta 读取（已实现 Meta() 方法）
2. ⬜ 按 rune 截断输出（当前按字节，需修复）
3. ⬜ write_file 加 `if_exists` 参数
4. ⬜ edit_file 加 `expected_sha256` 参数

### 测试覆盖强化

每工具至少 5 个场景：
- read_file: ✅ 5/5
- write_file: ⚠️ 4/5（缺磁盘满场景）
- edit_file: ✅ 5/5
- bash: ✅ 5/5

### Eval 用例（计划 5 条）

见 `internal/eval/` 目录：
1. ⬜ 文件读取 + 解析
2. ⬜ 配置错误修复
3. ⬜ 多步推理（读取 → 分析 → 修改）
4. ⬜ 错误恢复（invalid_args 重试）
5. ⬜ 命令执行 + 结果验证

---

## 参考文档

- `internal/errkind/errkind.go`：ErrorKind 完整定义
- `docs/task-decomposition.md`：工具职责划分
- `docs/00-design-constraints.md` §2.4：错误分类设计约束
