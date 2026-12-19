# CodeBuddy 原生集成技术设计

状态：spike 已验证（2026-10-24），待实现  
日期：2026-10-22（spike 增补 2026-10-24）  
目标版本：cc-connect 主干  
范围：新增 `agent/codebuddy` 原生适配器，替代通过 ACP 间接接入 CodeBuddy（下称 CB）的方案。

## 结论

CB 与 Claude Code（下称 CC）的交互面高度相似，但不是可直接复制后改名的适配器。它具备原生集成所需的完整基础能力：

1. `--print --input-format stream-json --output-format stream-json` 提供双向、多轮、持久进程式会话。
2. 事件协议与 CC 相同：`system/init`、`assistant`、`user/tool_result`、`result`。
3. `system/init.session_id` 提供原生会话 ID；`--resume <session-id>` 可恢复；`--session-id` 可指定新会话 ID。
4. `control_request/control_response` 提供 tool 权限审批协议，但实测 2.172.1 的允许响应契约与宿主实现存在不一致风险，需要按下方“权限协议风险”处理。
5. `--model`、`--effort`、`--permission-mode`、`--allowedTools`、`--disallowedTools`、`--append-system-prompt`、`--plugin-dir` 可覆盖 cc-connect 现有配置模型。

不建议继续依赖 ACP 的原因：原生 stream-json 与 cc-connect 的 `AgentSession` 生命周期、权限卡、上下文用量、会话恢复、历史读取、进程树管理一一对应，可以避免 ACP 中间投影带来的事件、附件、会话标题与用量语义损失。

## Spike 实测结论（2026-10-24，CB 2.172.1）

进入实现前的三个硬门槛 spike 已全部完成，结论如下：

### 1. 权限响应形状（P0，已定案）

用 `echo cb-native-permission-ok` 探针会话实测四种形状：

| 形状 | 响应体 | 结果 |
|---|---|---|
| A（CC 标准） | `{"behavior":"allow","updatedInput":...}` | ❌ 判定 `Permission denied by SDK` |
| B | `{"allowed":true,"updatedInput":...}` | ✅ 工具真正执行，`permission_denials=[]` |
| C（双写） | `behavior` + `allowed` 同时发 | ✅ 通过 |
| AD（deny） | `{"behavior":"deny","message":...}` | ✅ 正确拒绝 |
| BD（deny） | `{"allowed":false,"reason":...}` | ✅ 正确拒绝，且 `reason` 回传给 agent |

适配器结论：**allow 用形状 B，deny 用 BD**——两把锁用同一套字段，不混用 `behavior`。deny 的 `reason` 会作为工具结果回传给 agent（对齐 CC 的 deny message 语义）。

实现要求：形状 B/BD 硬编码进适配器常量；保留 `CB_NATIVE_INTEGRATION=1` 权限 probe 作为版本回归闸门（CB 升级后形状失效时明确失败并提示，不允许表面成功）。设计前文的"兼容序列"（第 141-144 行）**作废**：deny 之后同 request_id 重发不会复活工具调用，运行期绝不重试。

### 2. resume 后 session_id 行为（已定案）

`--resume <id>` 后：记忆正确保留，**`system/init.session_id` 与原 ID 相同，无 ID 漂移**。防御性处理仍保留（以 stdout 上报的 ID 为准），但无需孤儿文件/会话链分叉策略。

### 3. 图片传输（已定案，2026-10-25 修订）

**修订结论**：最初 spike（2026-10-24）认为内联 base64 image block 可正常工作，但 `2026-10-25` 的 `TestIntegrationImagePathHintReadable` 探针实测推翻了该结论：

- 内联 base64 image block 虽被 CLI 接受，但 CB 2.172.1 会把 base64 内容当成"已存在的文件路径"去 `ls/find/python` 查找，反复找不到后直到 turn 超时——模型无法可靠地"看到"图片。
- 改为**保存真实图片到磁盘 + 在 prompt 中给出路径提示、让 CB 用 Read 工具读取**，64x64 红图 14 秒内正确识别为 "Red"。
- 附带约束：**8x8 及以下小图会被 CB 的图片读取器判为退化图而拒识**，探针 fixture 与附件保存统一用 ≥64x64。

适配器结论：`Send` 不再内联 base64，统一走「保存磁盘 + 路径提示」路径（与文件附件同构）。事件映射/权限协议不受影响。

### 4. effort 枚举（勘误）

`--effort` 支持完整枚举 `minimal/low/medium/high/xhigh/max`。原对照表第 74 行"额外有 minimal/xhigh"表述不准，实际相对 CC 额外的是 `minimal` 与 `xhigh`，且 `max` 原生支持（第 207 行说法正确）。

### 5. CB 运行时行为怪癖（2026-10-25 增补，适配器必须适配）

1. **`system/init` 晚于首条用户消息**：`--print` 模式下 CB 在收到第一条用户消息之后才发出 `system/init`（裸跑与适配器均验证）。适配器与探针都必须"先 Send 再读事件"，不能在启动后阻塞等 init——否则死锁（探针曾因此 6/7 全挂，后移除 init-drain 修复）。
2. **普通文本轮也会随机发起 `control_request`**：CB 会对看似无害的文本轮发起权限请求（读 MEMORY.md、ls 等），**不响应会让 CLI 永久阻塞**。适配器 `handleControlRequest` 在 `bypassPermissions` 等模式下 auto-allow；探针 `collectUntilResult` 默认 auto-allow，仅在需要断言 deny 时传入自定义 responder。
3. **"Remember ..." 类措辞触发持久 MEMORY.md 写入**：包含 "remember for later / 记住"的措辞会让 CB 发起多个 Write 权限请求并写持久 `MEMORY.md`，污染跨会话状态。探针与测试一律用中性表述，避免把"传输测试"误测成"模型保密策略/持久化"。

## 实测依据

本设计基于本机 CB `2.172.1` 与 CC `2.1.296` 验证：

- `codebuddy --help` 展示了 stream-json、resume、session-id、permission、tools、system prompt、effort 等参数。
- 使用以下输入已稳定拿到事件流：
  ```json
  {"type":"user","message":{"role":"user","content":[{"type":"text","text":"仅回复 OK"}]}}
  ```
- `system/init` 返回：
  ```json
  {
    "type": "system",
    "subtype": "init",
    "session_id": "01a1624a-7986-71b2-b9d0-1e316c06d7d9",
    "cwd": "/home/feishu/workspace/github/cc-connect",
    "model": "space-bunny",
    "permissionMode": "default",
    "tools": ["Agent", "Read", "Write", "Edit", "Bash", "..."],
    "mcp_servers": [],
    "slash_commands": ["clear", "compact", "model", "permissions", "..."]
  }
  ```
- `assistant.message.content` 同时出现 `text`、`thinking`、`tool_use`。
- `user.message.content` 会出现 `tool_result`。
- `result` 是回合终态，包含 `result`、`is_error`、`usage`、`permission_denials` 与 `modelUsage`。
- CB 的本地会话文件路径与 CC 同构：
  `~/.codebuddy/projects/<slugified-work-dir>/<session-id>.jsonl`。

## 与 CC 集成能力的逐项对照

| 能力 | CC 现状 | CB 能力 | 原生集成方案 |
|---|---|---|---|
| 注册方式 | `core.RegisterAgent("claudecode", New)` | 同一插件机制 | 新建 `cmd/cc-connect/plugin_agent_codebuddy.go`；`agent/codebuddy` 注册 `codebuddy` |
| 长驻双向会话 | `--input-format stream-json --output-format stream-json` | 同名参数已存在 | 复用长驻进程模式；`--print` 必须带 |
| 初始事件 | `system/init` 带 `session_id` | 相同 | 在 `handleSystem` 中存储并发出 `EventText{SessionID}`，让 engine 建立会话映射 |
| 恢复会话 | `--resume <id>` | `--resume <id>` | `StartSession(sessionID)` 非空且非 `core.ContinueSession` 时追加 |
| 指定会话 ID | `--session-id` | 支持，规则比 CC 宽松 | 新会话时可用 `--session-id`，但默认让 CB 生成，避免 cc-connect 自造 ID |
| 会话列表 | 读取 `~/.claude/projects/.../*.jsonl` | 读取 `~/.codebuddy/projects/.../*.jsonl` | 复用 CC 的 JSONL 扫描逻辑，改为 CB 目录与解析器 |
| 会话历史 | 读 transcript | 同构 JSONL | 实现 `HistoryProvider`；回放事件过滤为用户可读消息 |
| 删除会话 | 删除 transcript | JSONL 文件同构 | 实现 `SessionDeleter`，仅允许删除项目目录下存在的会话 |
| 用户文本 | `message.content` 为字符串或内容数组 | 相同 | 支持字符串与 `text` 块 |
| 图片附件 | 保存磁盘 + Read 工具路径提示 | 2026-10-25 修订：内联 base64 会让 CB 把数据当文件路径查找、直到超时 | `Send` 保存真实图片到 `.cc-connect/attachments/` 并注入路径提示，不内联 base64 |
| 文件附件 | 保存后文本引用路径 | CB 有 Read 工具 | 复用 `core.SaveFilesToDisk`，把路径写进 prompt |
| 工具调用事件 | `assistant` 里的 `tool_use` | 相同 | 映射 `EventToolUse`；过滤 `AskUserQuestion` 以免与权限/提问事件重复 |
| 工具结果事件 | `user` 里的 `tool_result` | 相同 | 映射 `EventToolResult` |
| thinking | `thinking` 块 | 相同 | 映射 `EventThinking` |
| 回合终态 | `result` | 相同 | 映射 `EventResult`；`subtype=compact/compaction` 继续等待后续事件 |
| 错误终态 | `result.is_error/errors` | 相同 | 映射 `EventError` 或 `EventResult`，不把错误吞成空回复 |
| 权限请求 | `control_request.request.subtype=can_use_tool` | 相同 | 映射 `EventPermissionRequest` |
| 权限响应 | `control_response.response.response={behavior,...}` | 字段有兼容性风险，见下文 | 实现 CC 相同形状，并增加集成探针 |
| 权限模式 | `--permission-mode` | 同名，枚举接近 | 支持 `default/acceptEdits/plan/auto/dontAsk/bypassPermissions` |
| 工具白/黑名单 | `--allowedTools/--disallowedTools` | 同名 | 透传 |
| 模型切换 | `--model` | 同名 | 实现 `ModelSwitcher`；默认从 `system/init.model` 记录当前模型 |
| 会话 ID 漂移 | — | spike 确认 resume 后 ID 不变 | 以 stdout `system/init.session_id` 为准（防御性）；无需分叉策略 |
| 上下文窗口 | `result.modelUsage.contextWindow` | 相同字段 | 优先用 CB 上报值，其次配置 `context_window_tokens` |
| 上下文用量 | assistant 事件 usage + transcript 恢复 | 同构 | 复用 CC 的“取最后一次 per-call usage，不用 result 聚合值”的策略 |
| 压缩 | `/compact` | slash command 列表有 `compact` | 实现 `ContextCompressor` |
| 系统提示 | `--append-system-prompt-file` | CB 只有 `--append-system-prompt`，另有 `--system-prompt-file` | 默认用 `--append-system-prompt` 内联；设计里提供降级/禁用选项，Windows 长参数风险单独处理 |
| 插件目录 | `--plugin-dir` | 支持 | 透传 |
| 自定义命令 | `.claude/commands` | CB 自有命令/技能体系；当前版本未能确认文档化目录契约 | V1 不实现 `CommandProvider`；CB 命令可在会话里以文本 `/xxx` 触发 |
| 技能 | `.claude/skills` | CB slash command 列表有 `skills`；当前版本未能确认兼容目录契约 | V1 不实现 `SkillProvider`；不做基于未确认路径的幽灵菜单 |
| 项目记忆 | `CLAUDE.md`、`~/.claude/CLAUDE.md` | CB 有项目级 `memory/MEMORY.md`；CLI 未公开项目记忆文件契约 | V1 不实现 `MemoryFileProvider`；避免 `/memory` 读写错误文件 |
| 运行时模式切换 | `SetLiveMode` | CLI 无等价控制请求 | V1 只支持下一次会话生效；运行中返回 false |
| 运行时模型切换 | 新进程后生效 | CB 有 stream-json `set_model` 控制协议但未公开稳定文档 | V1 走下一次会话生效；stable 后可扩展 |
| `/stop` | CC 未实现 `AgentSessionCanceller`，终止进程 | CB 有 steer/interrupt 控制信号但未公开稳定文档 | V1 与 CC 保持一致：关闭会话进程 |
| 使用量/配额 | Claude `/usage` 探针 | 未确认公开等价命令 | V1 不实现 `UsageReporter`；只提供 turn/context usage |
| 诊断 | `AgentDoctorInfo` | `codebuddy doctor` 只检查自动更新器 | `CLIBinaryName=codebuddy`、`CLIDisplayName=CodeBuddy`；doctor 检查二进制与版本 |
| OS 用户隔离 | `run_as_user` | 不由 agent 决定 | 复用 `core.SpawnOptions` 与 `core.BuildSpawnCommand` |
| 多工作区 | `WorkspaceAgentOptionSnapshotter` | 需要 | 保存 mode/model/effort/tools/env/cmd/plugin/context 等构造选项 |

## 权限协议风险

实测 stream-json 权限流程：

```json
{
  "type": "control_request",
  "request_id": "perm_..._1",
  "request": {
    "subtype": "can_use_tool",
    "tool_name": "Bash",
    "input": {"command": "echo cb-probe-ok"},
    "tool_use_id": "call_..."
  }
}
```

对 CB 2.172.1 返回以下形状后，CB 将工具结果记为 `Permission denied by SDK`：

```json
{
  "type": "control_response",
  "response": {
    "subtype": "success",
    "request_id": "perm_..._1",
    "response": {
      "behavior": "allow",
      "updatedInput": {"command": "echo cb-probe-ok"}
    }
  }
}
```

反编译产物显示 CB 的 stream-json permission client 读取的是：

```ts
{
  allowed: response?.allowed ?? false,
  reason: response?.reason,
  interrupt: response?.interrupt,
  updatedInput: response?.updatedInput
}
```

但外层审批流程又期望 `behavior: "allow"` 的语义。两处代码路径并不一致，因此不能只按 CC 响应形状上线。

~~设计要求（原文，已被 2026-10-24 spike 推翻）~~：

~~1. `RespondPermission` 先使用 CC 兼容形状。~~
~~3. 若该形状仍被 CB 判定为 deny，自动尝试兼容序列~~

**spike 后定案（见「Spike 实测结论」）**：`RespondPermission` 直接硬编码形状 B/BD（allow=`{"allowed":true,...}`，deny=`{"allowed":false,"reason":...}`），不做运行时形状协商。`CB_NATIVE_INTEGRATION=1` 权限 probe 保留为版本回归闸门：probe 失败时明确报 CB 版本与建议（升级 CB 或配置 `mode = "bypassPermissions"`），不允许"表面成功"。

该风险仍是 P0 验收项：CB 升级若破坏形状 B，IM 权限卡会"看起来允许，实际拒绝"。

## 包结构

```text
agent/codebuddy/
  codebuddy.go        // Agent 构造、注册、配置、模型/模式/工具/工作区
  session.go          // 会话进程、stdin/stdout、事件映射、权限响应、生命周期
  transcript.go       // ~/.codebuddy/projects JSONL 扫描、历史、删除
  usage.go            // context window / token usage 计算
  normalize.go        // permission mode / effort / model 参数规范化
  probe_test.go       // 真实 CLI 的可选集成探针
  codebuddy_test.go
  session_test.go
  transcript_test.go

cmd/cc-connect/
  plugin_agent_codebuddy.go
```

模块拆分原则：`session.go` 控制在两个核心职责内——进程生命周期与 wire protocol 映射；其余纯解析逻辑抽到独立文件，保证每个文件可独立 mock。

依赖方向保持：

```text
agent/codebuddy -> core
core            -> stdlib，禁止 import agent/*
cmd             -> agent/codebuddy
```

## 构造参数

`Agent` 从 `opts` 读取：

```toml
[projects.agent]
type = "codebuddy"

[projects.agent.options]
cmd = "codebuddy"
work_dir = "/path/to/project"
model = "space-bunny"
reasoning_effort = "medium"
mode = "default"
allowed_tools = ["Read", "Grep", "Glob"]
disallowed_tools = ["WebSearch"]
system_prompt = ""
append_system_prompt = ""
plugin_dir = []
max_context_tokens = 0
context_window_tokens = 0

[projects.agent.options.env]
CODEBUDDY_CONFIG_DIR = "/home/user/.codebuddy"
```

说明：

1. `mode` 别名对齐 cc-connect：`yolo -> bypassPermissions`、`edit -> acceptEdits`、`dont-ask -> dontAsk`。
2. `reasoning_effort` 支持 `minimal/low/medium/high/xhigh/max`。CC 的 `max` 可直接映射；不需要假装支持不存在的值。
3. `env` 全量进入进程环境， secrets 不写入配置示例，不由适配器打印。
4. `cmd` 继续走 `core.ParseCmdOpts`，支持 wrapper 形式。

## 会话生命周期

### 启动参数

固定：

```text
codebuddy --print
  --input-format stream-json
  --output-format stream-json
  --verbose
```

按需：

```text
--permission-mode <mode>
--resume <session-id>
--session-id <new-id>          // 默认不传
--model <model>
--effort <effort>
--allowedTools <csv>
--disallowedTools <csv>
--append-system-prompt <prompt>
--system-prompt <prompt>
--plugin-dir <dir>
```

不默认开启：

- `--dangerously-skip-permissions`：只有用户显式配置 `bypassPermissions` 时使用，且保留 root 下不自动放行的安全检查。
- `--replay-user-messages`：CC issue #1736 已证明它可能破坏会话内 slash command；除非 CB 有明确需要，不开启。
- `--include-partial-messages`：当前 engine 事件模型没有细粒度 delta，开启只会放大日志量。

### 进程管理

复用 CC 适配器的可靠做法：

1. `context.WithCancel` 与 engine 生命周期绑定。
2. 子进程进入独立进程组，`Close()` 终止整棵进程树。
3. `cmd.WaitDelay` 设置为 3s，避免孙进程继承 stderr 管道导致 `Wait()` 不返回。
4. stdout scanner 缓冲上限至少 10MiB；CB 的 init 事件携带完整工具与 slash command 列表，不能设太小。
5. `close(events)` 与 `close(done)` 只能发生一次。

### 会话 ID

1. 启动后收到的第一条 `system/init.session_id` 覆盖当前会话 ID。
2. `result.session_id` 继续刷新。
3. `EventText{SessionID: id}` 必须发出，engine 依赖它完成“进程未产出文本前的会话命名/映射”。
4. resume 时若原 ID 不等于 CB 上报的 ID（spike 显示 2.172.1 不会发生），必须以 stdout 为准。

## 事件映射

| CB | cc-connect |
|---|---|
| `system/init` | 存 `session_id/model/permissionMode`；发 `EventText{SessionID}` |
| `system/status` | debug 日志，不向用户发 |
| `system/keepalive` | 不向用户发；后续可用于 health check |
| 推理强度 | `--effort` | 枚举为 `minimal/low/medium/high/xhigh/max`（2026-10-24 `--help` 实测） | 实现 `ReasoningEffortSwitcher`，枚举按 CB 对齐 |
| 图片附件 | 保存磁盘 + Read 工具路径提示 | 2026-10-25 修订：内联 base64 会让 CB 把数据当文件路径查找、直到超时 | `Send` 保存真实图片到 `.cc-connect/attachments/` 并注入路径提示，不内联 base64 |
| `assistant.thinking` | `EventThinking` |
| `assistant.tool_use` | `EventToolUse` |
| `user.tool_result` | `EventToolResult` |
| `result.success` | `EventResult{Done:true}` |
| `result.compact/compaction` | 中间事件，`Done:false` |
| `result.error_during_execution` | `EventResult` 或 `EventError`，保留 `errors` |
| `control_request.can_use_tool` | `EventPermissionRequest` |
| `control_cancel_request` | debug 日志；engine 若已有 pending 权限卡，按超时策略处理 |

CB 可能出现子代理、团队、worktree 等扩展事件。V1 遇到未知 `type` 必须记录 debug 日志，不能中断读循环。

## 发送消息与附件

普通文本：

```json
{
  "type": "user",
  "message": {"role": "user", "content": "hello"}
}
```

带图片（**不内联 base64**，见 §3 修订结论）：适配器把图片保存到 `.cc-connect/attachments/` 后，仅发送文本 prompt + 路径提示，由 CB 用 Read 工具读取：

```json
{
  "type": "user",
  "message": {
    "role": "user",
    "content": "请分析图片\n\nImages saved locally — use the Read tool on them: /abs/path/.cc-connect/attachments/img_xxx.png"
  }
}
```

带文件：

1. 使用 `core.SaveFilesToDisk(workDir, messageID, files)`。
2. prompt 追加 `Files saved locally, please read them: ...`。
3. 不伪造 CB 专用 file block；用其 Read 工具最稳。

## 权限交互

`can_use_tool` 映射：

```go
core.Event{
    Type:         core.EventPermissionRequest,
    RequestID:    requestID,
    ToolName:     toolName,
    ToolInput:    summarizeInput(toolName, input),
    ToolInputRaw: input,
}
```

`AskUserQuestion` 不发 `EventToolUse`，其 input 仍应解析为 `Event.Questions`，保持 CC 的 IM 提问体验。

模式行为：

| mode | 适配器行为 |
|---|---|
| `default` | 发给 IM 审批 |
| `acceptEdits` | 编辑类工具本地 allow；其他发 IM |
| `plan` | 交给 CB；工具请求继续发 IM |
| `auto` | 交给 CB；工具请求继续发 IM |
| `dontAsk` | 本地 deny，保留 `AskUserQuestion` |
| `bypassPermissions` | 本地 allow；仍保留 `AskUserQuestion`，避免 IM 提问丢失 |

CB 2.172.1 的 `bypassPermissions` 帮助文本仍说明 HIGH/CRITICAL 会询问。适配器不应假装本地 auto-approve 能覆盖平台侧安全策略；收到请求时仍按上表处理。

## 用量与上下文

CB result 事件示例：

```json
{
  "usage": {
    "input_tokens": 29554,
    "output_tokens": 2,
    "cache_creation_input_tokens": 29357,
    "cache_read_input_tokens": 197
  },
  "modelUsage": {
    "space-bunny": {
      "contextWindow": 1000000,
      "maxOutputTokens": 128000
    }
  },
  "_meta": {
    "codebuddy.ai/contextUsed": 29554
  }
}
```

实现规则：

1. `GetContextUsage()` 返回最后一次 assistant 事件：`input + cache_creation + cache_read`。
2. result 的聚合 `usage` 只用于计费字段，不用于当前上下文占用。
3. `modelUsage.contextWindow` 优先；其次 `context_window_tokens`；最后按模型名启发。
4. resume 后先尝试从 transcript 尾部恢复最后一次 per-call usage。
5. `UsageSourceReporter` 返回 `event/transcript/transcript-recovered`。

## 会话列表与历史

目录：

```text
~/.codebuddy/projects/<slugified-cwd>/<session-id>.jsonl
```

`ListSessions`：

1. 扫描当前 workDir 对应的 slug 目录。
2. 从首条/末条记录推断 mtime。
3. 从第一条用户消息生成 title；后续接入 CB 会话标题事件时可替换。
4. 不读取消息正文到内存，只解析元数据。
5. 支持项目级 `filter_external_sessions`；若无法可靠判断创建来源，先不过滤。

`GetSessionHistory`：

1. 只读取请求的 JSONL。
2. 过滤 `user/tool_result`、纯状态、keepalive、内部 task notification。
3. 将 user/assistant 文本映射为 `HistoryEntry`。
4. `limit` 从尾部取。

`DeleteSession`：

1. 校验 session ID 不含路径分隔符与 `..`。
2. 目标文件必须位于当前 workDir 的 projects 目录下。
3. 运行中的会话先拒绝删除，由 engine 关闭后再删。

## Provider / env

CB 的认证主要来自其自身登录态与 endpoint，`apiKeySource` 只在 init 中暴露。它不像 CC 有这么完整的 Anthropic 环境矩阵。

V1：

1. 支持 `[projects.agent.options.env]` 与全局 `SetSessionEnv`。
2. 不实现 `ProviderSwitcher`。
3. 不尝试重写 CB endpoint 或 Authorization。
4. 配置里的 API key/token 只能作为 env 注入，适配器日志必须经 `core.RedactEnv/RedactArgs`。

若后续确认 CB 支持 header/base URL 配置，可再按 `ProviderSwitcher` 扩展，不要在 core 中加 CB 名称。

## 系统提示

CC 用 `--append-system-prompt-file` 规避 Windows 8192 字符命令行限制。CB 2.172.1 只暴露：

- `--system-prompt <prompt>`
- `--system-prompt-file <path>`
- `--append-system-prompt <prompt>`

因此：

1. 默认 `core.AgentSystemPromptForLang(lang) + platformPrompt + append_system_prompt` 用 `--append-system-prompt` 内联。
2. Unix/macOS 可接受。
3. Windows 长系统提示有风险。配置 `disable_agent_prompt = true` 时完全跳过 cc-connect prompt，只依赖 CB 默认能力。
4. 不使用 `--system-prompt-file` 来承载 append prompt，因为它会替换 CB 默认系统提示。
5. 后续可向 CB 请求 `--append-system-prompt-file`，再补齐与 CC 相同的共享文件优化。

## 配置与注册

### 注册

```go
package codebuddy

import "github.com/chenhg5/cc-connect/core"

func init() {
    core.RegisterAgent("codebuddy", New)
}
```

### plugin 文件

```go
//go:build !no_codebuddy

package main

import _ "github.com/chenhg5/cc-connect/agent/codebuddy"
```

### Makefile

1. `ALL_AGENTS` 增加 `codebuddy`。
2. 支持排除 tag `no_codebuddy`。
3. 不改 core。

### doctor

实现：

```go
func (a *Agent) CLIBinaryName() string  { return a.cmd }
func (a *Agent) CLIDisplayName() string { return "CodeBuddy" }
```

doctor 输出二进制是否在 PATH、版本、workDir 是否存在、CB config dir 是否可读写。不调用会消耗模型额度的探针。

## 与 cc-connect 功能面的取舍

### 第一阶段必做

1. 长驻会话、恢复、新会话。
2. 文本/工具/thinking/result 映射。
3. 权限卡与权限协议 probe。
4. 图片/文件发送。
5. session list/history/delete。
6. model/effort/mode/tools/workdir 配置。
7. context usage 与 footer。
8. doctor。
9. 全量单测 + 可选真实 CLI 集成探针。

V1 不做“简版命令注册”占位。CB 目录契约未确认前，注册错误命令只会让用户菜单更差。

### 第二阶段

1. CB 原生命令与技能目录。
2. stream-json `set_model`/`interrupt` 控制协议稳定化。
3. 会话标题事件接入。
4. 后台任务事件展示。
5. Provider/endpoint 配置化。
6. `MemoryFileProvider`：等 CB 项目记忆路径与读写规则文档化后实现，避免 `/memory` 操作错误文件。

### 不做

1. 不在 core 判断 `agent.Name() == "codebuddy"`。
2. 不把 CB 私有事件直接塞进通用 `Event`，先映射为现有事件；无法表达的能力保持日志或新增可选能力接口。
3. 不实现一个只覆盖部分场景的假 `UsageReporter`。
4. 不在 core 增加 CB 专用分支。
5. 不在目录契约未确认时实现占位 `CommandProvider`/`SkillProvider`，避免用户菜单出现无法执行的命令。

## 测试计划

### 单元测试

1. 构造参数解析：默认值、别名、非法值。
2. CLI 参数组装：fresh/resume/session-id/model/effort/mode/tools。
3. 事件映射：init、text、thinking、tool_use、tool_result、result、compaction、error。
4. 权限响应：allow/deny、`AskUserQuestion`、acceptEdits、dontAsk、bypassPermissions。
5. session file path：CB slug 目录、安全路径校验。
6. transcript 解析：多模态、tool_result、limit。
7. usage：assistant per-call、result 聚合、transcript recovery。
8. 并发：Send 与 permission response 写 stdin 加锁；进程退出只关闭 events 一次。

### 集成探针

默认跳过，环境变量开启后运行真实 CB：

```bash
CB_NATIVE_INTEGRATION=1 go test ./agent/codebuddy -run TestIntegration -v
```

覆盖：

1. 纯文本回复。
2. resume 后记忆保留。
3. 权限 allow 真正生效。
4. 权限 deny 后 agent 收到拒绝。
5. 图片消息能进入模型。
6. 文件路径消息能被 Read。
7. `system/init.session_id` 正确上报。

### 回归

新增 CUJ：

```go
TestCUJ_CodeBuddy_ChatPermissionAndSwitch
```

流程：

1. 用 mock platform 发消息。
2. mock CB session 返回 init/tool_use/permission/text/result。
3. 用户拒绝权限。
4. 再发新消息。
5. 断言 IM 用户看到拒绝反馈、工具状态、最终回复与 footer，且历史不串会话。

CLAUJ 规则仍按 `core/cuj_test.go` 的约定：真实 engine + SessionManager，只 mock 外部边界。

## 验收标准

1. `go build ./...` 通过。
2. `go test ./...` 通过。
3. `go test ./core/ -run TestCUJ` 通过。
4. `CB_NATIVE_INTEGRATION=1` 下权限 allow probe 通过；若 CB 版本存在协议缺陷，测试明确失败并列出响应形状，不允许“表面成功”。
5. 在 Feishu/Telegram 任一平台手测：
   - 新会话；
   - 工具审批；
   - 断开恢复；
   - 图片与文件；
   - `/model`、`/mode`、`/compact`、`/stop`。
6. core 无 `codebuddy` 字符串。
7. 日志中无明文 token。

## 风险与缓解

| 风险 | 影响 | 缓解 |
|---|---|---|
| stream-json permission response 不兼容 | 权限卡实际拒绝 | P0 probe + 版本检测 + 用户提示 + bypass 降级方案 |
| CB 增删私有事件 | 未知事件导致适配器异常 | 未知事件只 debug 日志；解析器宽松 |
| CB 未发布官方 SDK 协议版本 | 上游小版本升级后协议变化 | doctor 记录 CB version；权限 probe 失败时明确报版本与建议 |
| CB system prompt 参数限制 | Windows 下启动失败 | 可配置禁用 agent prompt；后续推动 file flag |
| 会话 JSONL 变更 | list/history 失败 | 解析器按字段缺失降级；不因标题缺失失败 |
| CB 登录态失效 | 回复认证错误 | 把 `Authentication required` 映射为明确 IM 提示，引导 `codebuddy login` |
| CB 高危权限策略 | bypass 模式仍询问 | 权限卡必须继续存在；文档明确不承诺全自动 |
| 长输出工具结果 | stdout 内存增长 | scanner 上限、截断 `EventToolResult`、复用 engine 限流 |

## 需要用户决策的点

1. 默认 `cmd` 使用 `codebuddy`，是否还要为 `cbc` 提供别名？建议不提供，配置可用 `cmd = "cbc"`。
2. CB 的全局 memory 文件 V1 是否接入 `/memory`？建议 V1 只接项目 `AGENTS.md`，等 CB 全局 memory 规则稳定后再接。
3. 是否允许 `bypassPermissions`？建议允许但文档标高风险；安全敏感部署仍用 `dontAsk`。
4. CB 配额是否需要 `/usage`？确认 CB 官方有稳定命令或 API 后再实现，不做猜测。

