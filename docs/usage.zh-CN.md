# 使用指南

[English](usage.md) | [中文](usage.zh-CN.md) | [Русский](usage.ru.md)

cc-connect 完整功能使用指南。

## 目录

- [会话管理](#会话管理)
  - [后台任务](#后台任务)
- [权限模式](#权限模式)
- [API Provider 管理](#api-provider-管理)
- [模型选择](#模型选择)
- [工作目录切换（`/dir`、`/cd`）](#工作目录切换dircd)
- [引用查看（`/show`）](#引用查看show)
- [飞书配置 CLI](#飞书配置-cli)
- [微信个人号配置 CLI](#微信个人号配置-cli)
- [Claude Code Router 集成](#claude-code-router-集成)
- [Claude Code PermissionRequest Hooks](#claude-code-permissionrequest-hooks)
- [语音消息（语音转文字）](#语音消息语音转文字)
- [语音回复（文字转语音）](#语音回复文字转语音)
- [图片与文件回传](#图片与文件回传)
- [生命周期钩子](#生命周期钩子)
- [定时任务 (Cron)](#定时任务-cron)
- [Shell 配置](#shell-配置)
- [多机器人中继](#多机器人中继)
- [守护进程模式](#守护进程模式)
- [多工作区模式](#多工作区模式)
- [Web 管理后台（Beta）](#web-管理后台beta)
- [Bridge — 外部适配器接入（Beta）](#bridge--外部适配器接入beta)
- [配置参考](#配置参考)

---

## 会话管理

每个用户拥有独立的会话和完整的对话上下文。通过斜杠命令管理：

| 命令 | 说明 |
|------|------|
| `/new [名称]` | 创建新会话 |
| `/list` | 列出当前对话下的会话 |
| `/switch <id>` | 切换到指定会话 |
| `/current` | 查看当前会话 |
| `/history [n]` | 查看最近 n 条消息；单条长度受 `[display].history_max_len` 控制，默认 1000 |
| `/usage` | 查看账号/模型限额使用情况 |
| `/compress` | 压缩当前会话的上下文（需 Agent 支持） |
| `/provider [...]` | 管理 API Provider |
| `/model` | 选择可用模型 |
| `/model list` | 以文本显示完整模型列表 |
| `/model switch <别名>` | 按模型名、别名或列表序号切换 |
| `/dir [路径]` | 查看或切换 Agent 工作目录 |
| `/show <引用>` | 按引用查看文件、目录或代码片段 |
| `/allow <工具名>` | 预授权工具 |
| `/reasoning [等级]` | 查看或切换推理强度（例如 Codex 或支持 `--effort` 的 Antigravity）|
| `/mode [名称]` | 查看或切换权限模式 |
| `/retry [新内容]` | 撤回最新一轮并重新发送，可替换为新内容（OpenCode）。别名：`/redo` |
| `/stop` | 停止当前执行 |
| `/ps <消息>` / `/btw <消息>` | 向正在执行的任务补充指令 |
| `/bg` | 将运行中的任务转入后台并开启新对话，空闲时查看已有任务 |
| `/bg list [页码]` | 查看前台编号、后台名额、待处理任务、运行中任务和近期结果 |
| `/bg history [页码]` | 浏览当前和已归档的后台会话，每页 10 条 |
| `/bg show <序号>` | 查看最近的问题和已保存的结果，保持当前对话不变 |
| `/bg stop <序号>` | 停止指定后台任务并保留会话 |
| `/bg allow <序号>` / `/bg deny <序号>` | 允许或拒绝指定任务的工具请求 |
| `/fg [序号]` | 切回指定任务，省略编号时显示概览 |
| `/help` | 显示可用命令 |

`/bg` 和 `/fg` 为按需开启功能，使用前请先设置 `[background] enabled = true`，详见[后台任务](#后台任务)。

前台请求工具权限时，回复**允许**、**拒绝**或**允许所有**。后台审批请用带编号的命令或原请求上的按钮。

使用 Antigravity 时，`/usage` 会完整显示 `agy usage` 返回的所有模型分组剩余额度及重置时间；`/compress` 会在当前会话中发送 Antigravity 原生 `/compact` 命令（print 模式下在 Antigravity CLI 1.2.15+ 会校验 checkpoint 完成状态；支持 ACP 的版本则会直接转发 `/compact` 到当前 ACP 会话）。

任务运行时，可用 `/ps`（或 `/btw`）补充指令；会话空闲时会拒绝该命令。送达确认表示桥接已发送请求，不表示 Agent 已完成处理。

使用 Pi 时，设置 `rpc = true` 可启用原生中途引导：补充内容会在当前助手回合的工具调用结束后、下一次模型调用前送入。如果 Pi 已经结束、桥接仍在发送最终回复，补充内容会进入普通队列，待最终回复送达后再处理。Pi 默认的 JSON 模式保留原有的一次性发送行为，无法向已经运行的进程注入消息。

Codex `/ps` 中途引导要求 app-server 支持 `turn/steer`（codex-cli 0.166.0 或更新版本）。旧版 CLI 会返回方法不支持错误；使用此功能前请升级 Codex CLI。

最新一条回复失败或不理想时，可用 `/retry`（别名 `/redo`）。在 OpenCode 会话中，它会通过 OpenCode 原生 revert API 撤回最新一条用户消息及其回复，然后原样重新发送；`/retry <新内容>` 则改用新内容发送。只能重试最新一轮；如果该轮已经调用过工具，会拒绝重试，避免重复产生外部副作用；如果 OpenCode 的最新消息和 cc-connect 记录的上一条对不上，则不撤回任何内容。如果最新一轮在用户消息之后已有 100 条及以上消息，找不到那条用户消息，`/retry` 会直接说明而不撤回。附件不会重新发送，只发文字。不支持撤回的 Agent 会提示该命令不受支持。

### 在终端恢复 Claude Code 会话

对于已启动的 Claude Code 会话，`/current` 会显示可复制的 `claude --resume <会话 ID>` 命令。请使用有权访问 Claude Code 会话记录的账号，在该会话的项目目录下运行。也可以在 VS Code 的集成终端中执行。

### 后台任务

后台任务默认关闭。使用 `/bg` 或 `/fg` 前，需设置 `[background] enabled = true`
并通过 `/config reload` 或重启生效。未配置或设置为 `false` 时，这四个命令名不会被占用，
也不会出现在帮助和命令菜单中。

长任务运行时发送 `/bg`，机器人会给任务分配编号，并在同一个聊天里开启新的前台对话。
原任务保留自己的 Agent 会话、消息队列和权限状态。**多个任务可能共用同一个工作目录，
请避免让它们同时修改相同文件。**

发送 `/fg` 即可查看概览。需要你处理的任务排在最前，其次是运行中的任务。
首页还会显示最近结束或空闲的 3 个会话。用 `/bg list 2` 翻页，用 `/bg history`
浏览全部保留的任务。发送 `/fg 1` 可切回任务 #1，机器人会提示如何返回刚才的会话。
如果原前台任务仍在运行，它会转入后台继续执行。

#### 完成通知和审批

后台任务省略中间文本、思考和工具调用过程。纯文本平台上的完成通知示例如下。

```text
✅ [后台 #1] 已完成 · 用时 2 分钟
原问题：检查失败的测试

登录模块的测试已全部通过。

/fg 1 继续对话 · /bg show 1 查看详情
```

支持的平台会显示卡片或操作按钮。较长的结果可能拆成多条消息。即使 Agent 没有返回
正文，也会显示完成通知。任务执行状态和消息投递状态分别记录。如果平台可能已经收到消息，
系统会避免重复发送。用 `/bg show 1` 即可查看已保存的结果，无需重新运行任务。

- 普通消息只发给前台。即使只有一个后台任务等待审批，回复“好的”也不会授权。
  任务发起人可以使用原请求上的按钮，或发送 `/bg allow 1`、`/bg deny 1` 处理任务 #1 的申请。
- 后台任务提问时，可以直接点原消息的选项，或先用 `/fg 1` 切回再输入答案。
  配置了 `max_turn_time_mins` 时，等待审批的时间也计入本轮时限。超时会结束本轮，原按钮失效。
- 如果平台通过 `SessionAccessPolicy` 将当前会话标记为共享，用户无法新增后台任务、
  查看概览、历史和详情或切换前台。发起人仍可停止自己的任务或处理待审批的请求。

#### 并发上限与恢复

```toml
[background]
enabled = true   # 必须显式开启；未设置时为 false
max_tasks = 3
```

开启后，每个聊天单独计算后台名额，`max_tasks` 默认上限为 3。运行中或因等待审批而暂停的后台任务占用名额，
本轮结束后释放。稍后回答异步问题时，如果需要在后台启动新一轮，系统会重新检查名额。
满额时仍可用 `/fg <序号>` 交换两个运行中的任务。如果前台正忙，切回已完成的会话会多占一个后台名额，
此时系统会保留当前前台并提示上限。

- `max_tasks = -1` 表示不限数量。`max_tasks = 0` 或 `enabled = false` 会禁止新增后台任务。
  修改后用 `/config reload` 生效。降低上限不会中止运行中的任务。已有任务仍可按当前聊天权限
  和额度查看、停止、审批或切回前台。
- 每个聊天的近期索引超过 50 条会话记录时，系统会优先归档最早的非活跃记录，保留运行中的任务。
  原会话仍保留。用 `/bg history` 查找编号，`/bg show <序号>` 查看详情，`/fg <序号>` 切回。
  `/list` 和 `/switch` 只管理当前对话下的会话。
- 默认仅回收有已保存会话 ID 的后台 Agent 进程，空闲 15 分钟后关闭，前台进程保持运行。
  在 `[[projects]]` 中将 `agent_session_idle_timeout_mins` 设为正数，前后台进程都按指定分钟数回收。
  显式设为 `0` 可关闭这项回收功能。仍有排队消息、待审批请求或未回答问题时不会回收。
- 回收进程会保留对话。服务重启后，原先运行中的任务会标为“已中断”，不会自动重跑。
  用 `/fg <序号>` 切回并发送下一条消息，支持续接的 Agent 会尝试恢复原会话。
- 如果自定义命令或 Agent 技能占用了 `/bg`、`/fg` 这两个精确别名，请用完整命令
  `/background`、`/foreground`。未开启或禁用后台任务后，没有后台任务记录的聊天会释放这四个命令名。

#### 适配器支持

平台应提供稳定的聊天标识，并支持在原请求结束后用 `Send` 主动发送结果。
`#bg-<数字>` 后缀保留给内部会话标识。如果回复上下文会过期，可实现
`ReplyContextReconstructor`，让系统在明确投递失败时按原聊天标识重建上下文并重试一次。
审批和问题回调应保留请求标识。没有话题功能的平台可通过 `[后台 #n]` 标签区分任务。

每个 Agent 会话需要独立的事件通道，每轮只发送一次终止事件 `EventResult{Done:true}`。
无法并发运行独立会话的适配器应实现 `core.ConcurrentSessionAgent` 并返回 `false`，
可参考 Reasonix 和共享窗口模式的 tmux。Pi 需要交互审批时请设置 `rpc = true`。
接入新适配器后，请验证长时间运行后的结果投递和会话恢复。QQBot 的延迟投递依赖原始消息 ID，
Copilot 可能把每条助手消息视为一轮结束，使用这两个适配器时请留意长任务和多步回复的表现。

### 空闲后自动切换新会话

也可以为项目开启“空闲后自动切换新会话”：

```toml
[[projects]]
name = "demo"
reset_on_idle_mins = 60
```

开启后，如果用户长时间未发消息，下一条普通消息会自动进入一个新的会话；旧会话仍会保留在 `/list` 中，不会被删除。

### 自动会话命名

由消息自动创建的会话默认没有名称（Web UI 会回退显示发送者或会话 ID）。开启 `auto_name_sessions` 后，新会话会按发起者身份命名：

```toml
[[projects]]
name = "demo"
auto_name_sessions = true   # 默认 false
```

群聊中创建的会话命名为 `群名 · 发送者`，私聊中创建的会话命名为发送者名称。仅为原始平台 ID 的值（例如机器人缺少通讯录权限时飞书返回的 `ou_…`）会被跳过；没有可读名称时会话保持未命名。显式的 `/new <名称>` 或 `/name <名称>` 始终覆盖自动生成的名称。

### 忙碌时默认使用 steer

在项目层设置 `busy_message_mode = "steer"` 后，任务执行期间收到的普通文本、文件和图片会加入同一个正在执行的任务，无需加 `/ps`。支持纯文件和纯图片消息。省略该配置或设为 `"queue"` 时，仍使用默认队列。配置值不区分大小写，忽略首尾空格。

```toml
[[projects]]
name = "my-pi-project"
busy_message_mode = "steer"

[projects.agent]
type = "pi"

[projects.agent.options]
work_dir = "/path/to/project"
rpc = true

[[projects.platforms]]
type = "telegram"

[projects.platforms.options]
token = "your-telegram-bot-token"
```

自动 steer 需要 Pi RPC，以及 Pi 0.99.0 或更高的稳定版本。仅设置 `rpc = true` 就会使用 `agent_settled` 完成边界和关联 prompt ACK，无需额外完成模式选项。Codex 的 app-server 模式同样支持原生 steer，走 Codex 自己的轮次内输入；Codex 的 exec 模式每轮新起一个进程，没有正在跑的任务可加入，仍使用普通队列。不具备原生能力的其他 Agent 和 Pi JSON 模式会安全回退普通队列。语音和位置消息保持原有处理方式。显式 `/ps` 和 `/btw` 仍拒绝空闲会话。对原生 Pi RPC，它们共用 ACK 预留机制：存在尚未确认的输入、排队消息，或处于最终回复发送和 reader 交接期间时，会进入普通后续队列并收到排队回执；这适用于 `queue` 和 `steer` 两种模式。成功加入运行中任务的显式补充保留原有 P.S. 成功回执。投递状态未知时，普通消息和显式补充均暂停，直至 /stop 或 /new。

会话启动期间，或上一条补充仍在等待确认时，新输入按进入引擎的顺序暂存，准备好后自动 steer，无需等原任务结束。文件和图片不会因为是附件就永久排到下一轮。图片使用 Pi 原生图片输入；其他文件保存后传递可读取的文件引用，不把整个文件内容塞进提示词，后续上传也不会覆盖先前文件。“等待发送”回执表示输入已暂存；只有随后收到确认，才能说明 Pi 已接受输入。如果输入随后转为普通后续任务，会补发排队通知，结束等待状态。最终回复发送或 reader 交接期间到达的输入直接收到排队回执，并保持为普通后续任务。接受不代表模型已经读取。

steer 在 Pi 支持的后续处理节点加入同一个任务，不会另开并行 Agent。如果原任务确实已经结束，则在同一会话继续下一轮。明确未被接受的补充会回退普通队列；送达状态未知时不会自动重放。

这适用于私有企业微信 3.x 等将文件和说明文字分别回调给机器人的场景。桥接按回调到达顺序处理，不合并消息批次、不等待所有附件凑齐，也不还原用户原始发送顺序。
现代模式的反馈会区分 Pi 接受请求与任务完成，也会报告明确拒收。ACK 超时或传输连接断开时，是否接受请求无法确定：桥接会显示“未确认”，不会自动重放消息。当前任务可以继续完成，但发送后续普通消息之前必须先 `/stop` 或新建会话。尚在队列中的消息会收到明确的无法送达通知；请在重置会话后重新发送。

RPC 启动前会对配置的可执行程序进行有时限的 `--version` 探测，不支持的版本会直接收到升级提示，不会回退 `agent_end`。普通 prompt 可能先执行压缩再确认接收，因此等待到 ACK、会话取消或进程退出，不另外设置固定 ACK 截止时间。自动 busy steer 仍保留有时限的确认等待及不确定投递保护。子进程模拟测试不能代替真实模型服务和私有消息平台联调。重载配置可应用 `busy_message_mode`；修改 Agent 选项后需要重启 cc-connect，让 Pi 会话使用新设置。

### 切换模型时保留历史

`/model` 切换模型时保留当前会话——agent 会在新模型下继续对话（不额外消耗 token）。注意模型切换作用于共享的 agent 实例——如果多个平台使用同一个 project，模型变更会影响所有平台。

如果希望每个会话各自保留模型，可在 project 上设置 `model_scope = "session"`（见[模型作用范围](#模型作用范围model_scope)）。

---

### 找回之前的任务

用 `/list` 浏览当前项目的会话，或用 `/search 数据库` 按名称、ID、当前聊天和工作区中 cc-connect 已保存的消息搜索。结果会显示匹配的历史片段。支持按钮的平台可直接选择，其他平台复制完整的 `/switch <id>` 命令，再用 `/history` 查看原来的对话。自动生成的目标带 `id:` 精确选择前缀，数字 ID 不会被当作列表序号。会话存储重新创建或工作目录变化后，旧引用会失效；刷新 `/list` 或 `/search` 即可重新选择。

`/new <名称>` 从空上下文开始，原对话会保留，方便之后主动切回。搜索最多展示 20 个结果，结果过多时请缩小关键词范围。历史搜索不扫描仅存在于 agent 后端的记录或其他聊天；正常列表中隐藏的会话也不会进入搜索结果。

## 权限模式

所有 Agent 支持运行时切换权限模式，通过 `/mode` 命令。

### Claude Code 模式

| 模式 | 配置值 | 行为 |
|------|--------|------|
| 默认 | `default` | 每次工具调用需确认 |
| 接受编辑 | `acceptEdits` / `edit` | 文件编辑自动通过 |
| 自动模式 | `auto` | 由 Claude 自动判断何时需要确认 |
| 计划模式 | `plan` | 只规划不执行 |
| YOLO | `bypassPermissions` / `yolo` | 全部自动通过 |

### Codex 模式

| 模式 | 配置值 | `exec`（默认后端） | `app_server` |
|------|--------|-------------------|--------------|
| 建议 | `suggest` | 只读，无交互审批 | 只读，按需请求审批 |
| 自动编辑 | `auto-edit` | 工作区可写，无审批 | 工作区可写，无审批 |
| 全自动 | `full-auto` | 工作区可写，无审批 | 工作区可写，无审批 |
| YOLO | `yolo` | 跳过审批与沙箱 | 跳过审批与沙箱 |

以上沙箱选项适用于未设置 `permission_profile` 的情况。设置命名权限配置后，所有模式均优先使用该配置的文件系统和网络规则。

### Codex 权限配置

使用 `backend = "app_server"` 时，可通过 `permission_profile` 选择该 Codex 进程配置中的命名权限配置：

```toml
[projects.agent.options]
backend = "app_server"
mode = "suggest"
permission_profile = "chat-workspace"
```

在对应 Codex 配置中定义该配置，例如 `codex_home` 下的 `config.toml`：

```toml
default_permissions = "chat-workspace"

[permissions.chat-workspace.filesystem]
":minimal" = "read"
":workspace_roots" = "read"

[permissions.chat-workspace.network]
enabled = false
```

新建和恢复会话时，该配置替代模式对应的旧式沙箱选项；审批策略仍由模式决定。未设置时保持原有行为。`exec` 后端不支持此选项；Codex 未确认实际使用所选配置时，适配器会拒绝继续使用会话。需要支持命名权限配置及 `activePermissionProfile` 的 Codex 版本，已验证 0.164.0。

`work_dir` 和只读沙箱本身不能将读取范围限制在项目内。选择性读取需要兼容的 Codex 沙箱；Windows 请参考 [MXC 沙箱配置](https://learn.chatgpt.com/docs/windows/windows-sandbox)。权限配置约束本地沙箱工具，不约束独立 MCP 或连接器；获批的权限提升也可能允许额外访问。详见 [官方权限文档](https://learn.chatgpt.com/docs/permissions)。

### 实验性 Codex Goal 自动继续

对于 `type = "codex"` 且使用默认 `exec` 后端的项目，可启用对已有原生 Codex Goal 的自动继续：

```toml
[projects.agent.options]
goal_auto_continue = true
# 可选：省略或设为 0 表示每个用户回合的自动继续次数不限。
goal_max_continuations = 3
# 可选的内部提示词（Codex exec 不接受空标准输入）。
goal_continuation_prompt = "Continue toward the active goal and stop when it is complete."
```

成功完成一个回合后，cc-connect 会从 Codex rollout 中读取最新的可识别 Goal 快照。只有 `active` 状态会触发下一回合。排队中的用户消息优先处理；内部继续提示词不会出现在 cc-connect 的用户历史中。`/stop`、回合失败、终止状态或无法读取的状态都会停止自动继续。

此实验性选项依赖随 Codex 版本变化的 rollout 记录，包括原生 Goal 事件和序列化的 Goal 工具结果快照。在其他客户端修改的 Goal 可能尚未反映在快照中；rollout 中没有记录的变化无法被检测。此功能不会创建 Goal，也不添加 `/goal` 聊天命令。它仅适用于 exec 后端；app-server 的继续行为由 Codex 管理。无限继续可能持续消耗 token，直到观测到的状态改变；需要限制时请设置正数上限。

### macOS 上的 Codex CLI 查找

Codex 适配器按以下顺序选择可执行文件：

1. 项目的 `cmd` 配置（兼容已弃用的 `cli_path` / `command`）。
2. 未配置命令时，读取启动 cc-connect 的进程环境中的 `CODEX_CLI_PATH`。
3. 从该进程的 `PATH` 查找可执行的 `codex`。
4. macOS 下依次查找 `/Applications/ChatGPT.app`、`/Applications/Codex.app`；每个应用优先检查新目录 `Contents/Resources/codex-cli/CodexCLI.app/Contents/MacOS/codex`，再检查旧目录 `Contents/Resources/codex`。

PATH 中没有命令或软链接失效时，会继续查找桌面应用。显式命令或 `CODEX_CLI_PATH` 必须有效，否则报错。每次启动 CLI 子进程都会重新查找，以兼容应用更新后的目录变化。Linux、Windows 继续使用配置的命令或 PATH。

`exec`、`app_server`、运行配置读取、技能查询及 `/doctor` 使用同一选择规则。路径包含空格或需要额外参数时，使用数组形式：

```toml
[projects.agent.options]
cmd = ["/path with spaces/codex", "--profile", "work"]
```

此功能通过现有 Codex 适配器运行应用内置 CLI。桌面专有工具和共享会话写锁有独立的适配要求，参见 [桌面后端讨论 #651](https://github.com/chenhg5/cc-connect/issues/651) 和 [会话写锁冲突 #1909](https://github.com/chenhg5/cc-connect/issues/1909)。

### Codex home 目录（`codex_home`）

默认情况下，Codex 适配器与终端和 Codex 桌面应用使用同一个 Codex home。解析顺序是：项目的 `codex_home` 选项，启动 cc-connect 的进程环境中的 `CODEX_HOME`，最后是 `~/.codex`。配置 `codex_home` 后，适配器会把它导出为子进程的 `CODEX_HOME`，`exec` 和 `app_server` 两种后端都如此；`/list` 也从同一个解析出的 home 读取会话。

共用同一个 home 有代价。当 Codex 桌面应用持有某个会话的 thread writer 锁时，之后的 `codex exec resume` 会以 `thread-store conflict: ... already has an active writer (code -32600)` 失败。项目不能与桌面应用共享线程时，可以为它配置独立的 home：

```toml
[projects.agent.options]
codex_home = "/Users/you/.codex-cc-connect"
```

- 选项放在 `[projects.agent.options]` 下。`[projects.platforms.options]` 下的选项只属于具体平台，不会传给 agent。
- 使用已存在的绝对路径。`codex_home` 不展开 `~`，`~/.codex-cc-connect` 会原样传给 CLI，CLI 也不会创建目录。cc-connect 只在写 provider 配置时创建目录，订阅登录不会走到这一步。
- 从默认 Codex home 复制 `auth.json` 和 `config.toml`，以复用登录和配置。cc-connect 只为 provider API key 写 `auth.json`，订阅登录不会生成 `config.toml`。
- 取舍：独立 home 中的会话不再出现在 Codex 桌面应用，桌面应用中的会话也无法被这个项目恢复；两个客户端不再共享线程。

在第一条消息之前创建目录并复制登录文件：

```sh
mkdir -p ~/.codex-cc-connect
cp ~/.codex/auth.json ~/.codex/config.toml ~/.codex-cc-connect/
```

然后在 `[projects.agent.options]` 中填写绝对路径，例如 `/Users/you/.codex-cc-connect`。如果多个项目要共用一个独立 home，也可以改用启动 cc-connect 的进程环境中的 `CODEX_HOME`；显式配置的 `codex_home` 优先于环境变量。

### Codex 托管工作区依赖（实验性）

调用 `load_workspace_dependencies` 的 Codex 文档和表格技能可以使用本机已安装的
托管运行时，包括其中的 `@oai/artifact-tool`。此选项默认关闭，仅支持 Codex
`app_server` 后端的本机 stdio 连接。

```toml
[projects.agent.options]
backend = "app_server"
app_server_url = "stdio://"
workspace_dependencies = true
# 可选，覆盖运行时路径
# workspace_dependencies_runtime = "/absolute/path/to/codex-primary-runtime"
```

cc-connect 依次使用配置中的运行时路径、启动 cc-connect 的进程环境变量
`CODEX_PRIMARY_RUNTIME` 和默认路径 `~/.cache/codex-runtimes/codex-primary-runtime`。
运行时需提前安装，并与宿主机的操作系统和架构匹配。cc-connect 会验证运行时清单及必需的
文件和目录，并直接使用已安装的文件。

启用后，如果已有会话尚未注册该工具，请用 `/new` 新建会话。该工具会把运行时的绝对路径
返回给 Codex 会话，请仅向可信项目和用户开放。

### Codex 原生 Goal

使用支持 `thread/goal/*` RPC 的 Codex CLI（已用 0.164.0 验证），配置：

```toml
[projects.agent.options]
backend = "app_server"
app_server_url = "stdio"
```

| 聊天命令 | 操作 |
|---|---|
| `/goal`、`/goal show` | 查询目标、原生状态、token 用量/预算和已用秒数 |
| `/goal set <目标> [--budget N]`、`/goal <目标>` | 设置目标并启动原生续跑 |
| `/goal edit <目标> [--budget N]` | 编辑目标，保留当前状态和未指定的新预算 |
| `/goal pause` | 暂停续跑并中断当前轮次 |
| `/goal resume` | 恢复原生续跑 |
| `/goal budget N`、`/goal budget none` | 设置正整数 token 预算、取消预算 |
| `/goal clear` | 清除目标并中断其当前轮次 |

目标最多 4,000 字。完成、阻塞、用量/预算限制及续跑由 Codex 原生机制负责；
不解析 rollout、不发“继续”提示词。更换目标会重置原生用量计数；仅更新状态或
预算会保留计数。状态变化独立发到聊天，仅 token 数字变化不刷消息。Goal 运行
期间的普通聊天（含附件）会送入当前轮次。

`/stop` 先暂停 Goal 再中断轮次；活跃 Goal 不会被空闲回收。cc-connect 重启后，
在消息平台就绪时恢复各聊天当前选中的活跃 Goal，加载原生状态以核对是否已完成、
暂停或受限；暂停/停止的目标需要 `/goal resume`。自动恢复要求平台支持重建
回复上下文。恢复失败会保留原线程并报错，不会偷偷新建线程。

`exec` 后端明确不支持这些命令。此功能启动自己的 app-server，完全独立于官方
App；若同时使用其他客户端，请用独立 `codex_home` 避免对方加载相同线程。
缺少相应 RPC 的 CLI 会直接报错，不把 `/goal` 当普通提示词。CLI 自身必须开启
Goals（必要时执行 `codex features enable goals`）；此路径不需要
`goal_auto_continue` 或 rollout 解析配置。

预算耗尽后，暂停的目标仍可能显示原生 `budgetLimited` 状态；提高或取消预算后
再执行 `/goal resume`。

### Cursor Agent 模式

| 模式 | 配置值 | 行为 |
|------|--------|------|
| 默认 | `default` | 工具调用前询问 |
| 强制执行 | `force` / `yolo` | 自动批准所有 |
| 规划模式 | `plan` | 只读分析 |
| 问答模式 | `ask` | 问答风格，只读 |

Cursor 项目可在 `[projects.agent.options]` 中设置可选的 `instructions_file`，
将 UTF-8 文件附到每轮请求之前，包括续接会话。每轮都会重新读取，修改后无需重启 Agent；
文件不可读时该轮明确失败。未设置时保持原有请求行为。

`/memory` 读写项目根目录的 `AGENTS.md`，Cursor CLI 每次会话都会加载这个文件。`/cron setup` 写入的也是它。如果设置了 `instructions_file`，应指向同一个 `AGENTS.md`；两者路径不同时，`/memory` 仍写入项目根目录的 `AGENTS.md`。Cursor 没有用户级记忆文件，因此不支持 `/memory global`。

### Gemini CLI 模式

| 模式 | 配置值 | 行为 |
|------|--------|------|
| 默认 | `default` | 每次需确认 |
| 自动编辑 | `auto_edit` / `edit` | 编辑自动通过 |
| 全自动 | `yolo` | 自动批准所有 |
| 规划模式 | `plan` | 只读规划 |

### Qoder CLI / OpenCode / iFlow CLI

| 模式 | 配置值 | 行为 |
|------|--------|------|
| 默认 | `default` | 标准权限 |
| YOLO | `yolo` | 跳过所有检查 |

> **OpenCode `question` 工具：** `opencode run --format json` 无法转发或回答
> OpenCode 原生的交互式 `question` 工具，模型一旦调用，这一轮就会永远卡住。因此
> cc-connect 会在 OpenCode 会话中禁用该工具（在 `OPENCODE_PERMISSION` 中设置
> `"question": "deny"`，你在其中配置的其他权限保持不变）。恢复已有会话时，还会通过
> 临时的本地回环 `opencode serve` 检查该会话持久化的权限规则，必要时追加一条针对
> `question` 的通配 deny。这项针对已有会话的检查是尽力而为：如果无法生效，cc-connect
> 会记录一条警告并照常发送消息，此时模型若调用 `question`，这一轮仍可能卡住。模型仍然
> 可以用普通聊天文字向用户提问和确认。

> **OpenCode 推理强度：** 在 `[projects.agent.options]` 里设 `variant`
> （例如 `variant = "high"`）会给 `opencode run` 传 `--variant`，也可以运行时用
> `/reasoning` 切换。可用的变体取决于 provider／模型（OpenAI 模型有 `minimal`
> 到 `xhigh`，Anthropic 模型有 `high` 和 `max`）；不设 `variant` 就不传这个参数，
> 由 OpenCode 用模型默认值。

### 配置示例

```toml
[projects.agent.options]
mode = "default"
# allowed_tools = ["Read", "Grep", "Glob"]
```

运行时切换：
```
/mode          # 查看当前和可用模式
/mode yolo     # 切换到 YOLO 模式
/mode default  # 切回默认
```

---

## API Provider 管理

运行时切换 API Provider，无需重启。

### 配置 Provider

```toml
[projects.agent.options]
work_dir = "/path/to/project"
provider = "anthropic"

[[projects.agent.providers]]
name = "anthropic"
api_key = "<provider-api-key>"

[[projects.agent.providers]]
name = "relay"
api_key = "<provider-api-key>"
base_url = "https://api.relay-service.com"
model = "claude-sonnet-4-20250514"

[[projects.agent.providers.models]]
model = "claude-sonnet-4-20250514"
alias = "sonnet"

[[projects.agent.providers.models]]
model = "claude-opus-4-20250514"
alias = "opus"

[[projects.agent.providers.models]]
model = "claude-haiku-3-5-20241022"
alias = "haiku"

# MiniMax — 兼容 OpenAI 接口的 Agent provider，1M 超长上下文
[[projects.agent.providers]]
name = "minimax"
api_key = "<provider-api-key>"
# 中国区账号可使用 https://api.minimaxi.com/v1
base_url = "https://api.minimax.io/v1"
model = "MiniMax-M3.1-Flash"

# Bedrock、Vertex 等
[[projects.agent.providers]]
name = "bedrock"
env = { CLAUDE_CODE_USE_BEDROCK = "1", AWS_PROFILE = "bedrock" }
```

### CLI 命令

```bash
cc-connect provider add --project my-backend --name relay --api-key "$CC_CONNECT_PROVIDER_API_KEY" --base-url https://api.relay.com
cc-connect provider list --project my-backend
cc-connect provider remove --project my-backend --name relay
cc-connect provider import --project my-backend  # 从 cc-switch 导入
```

### 聊天命令

```
/provider                   查看当前 Provider
/provider list              列出所有
/provider add <名称> <key> [url] [model]
/provider remove <名称>
/provider switch <名称>
/provider <名称>            切换快捷方式
```

### 环境变量映射

| Agent | api_key → | base_url → |
|-------|-----------|------------|
| Claude Code | `ANTHROPIC_API_KEY` | `ANTHROPIC_BASE_URL` |
| Codex | `OPENAI_API_KEY` | `OPENAI_BASE_URL` |
| Gemini CLI | `GEMINI_API_KEY` | 使用 `env` 字段 |
| OpenCode | `ANTHROPIC_API_KEY` | 使用 `env` 字段 |
| iFlow CLI | `IFLOW_API_KEY` | `IFLOW_BASE_URL` |

---

## 模型选择

通过 `[[providers.models]]` 为每个 Provider 预配置可选模型列表。每个条目包含 `model`（模型标识符）和可选的 `alias`（别名，显示在 `/model` 中）。

### 配置模型

```toml
[[projects.agent.providers]]
name = "openai"
api_key = "<provider-api-key>"

[[projects.agent.providers.models]]
model = "gpt-5.3-codex"
alias = "codex"

[[projects.agent.providers.models]]
model = "gpt-5.4"
alias = "gpt"

[[projects.agent.providers.models]]
model = "gpt-5.3-codex-spark"
alias = "spark"
```

### 聊天命令

```
/model              列出可用模型（格式：alias - model）
/model switch <alias>      按别名切换模型
/model switch <name>       按完整名称切换模型
/model all                 列出所有 provider 的模型（不只当前 provider）
/model all switch <n>      按 /model all 列表里的序号切换（只能切当前 provider 的模型，
                           其他 provider 的先 /provider switch）
/model <alias>             兼容旧写法，仍然可用
```

配置了 `models` 时，`/model` 直接显示该列表，不发起 API 请求。未配置时，自动从 Provider API 获取或使用内置备选列表。

### 模型作用范围（`model_scope`）

默认情况下 `/model switch` 是**全局**的：它修改 project 的 agent 模型，当前会话和之后的所有会话都使用新模型（并写回配置文件）。

设置 `model_scope = "session"` 后，`/model switch` **只作用于当前会话**：

```toml
[[projects]]
name = "my-project"
model_scope = "session"   # "global"（默认）或 "session"
```

`model_scope = "session"` 时：

- `/model switch <模型>` 把模型固定到当前 cc-connect 会话。agent 会话 ID 保持不变，下一轮用新模型续接同一个对话（不回放历史）。如果当前回复仍在进行，切换在其完成后生效（同步的模型卡片也一样；在用卡片异步切换的平台上，会话会立即重启，和 global 模式相同）。
- 其他已有会话保留各自的模型，agent 默认模型和配置文件都不变。
- 新会话（`/new`，或从未执行过 `/model switch` 的会话）使用配置的默认模型。
- 固定的模型随会话一起保存，cc-connect 重启后依然有效。
- `/model` 会同时显示当前会话的模型和新会话的默认模型。
- 支持 `claudecode`、`codex`、`opencode` 三种 agent。其他 agent 执行 `/model switch` 会提示不支持按会话切换，请对它们保持默认的 `global`。
- `/provider switch` 之后，如果新 provider 配了 `models` 列表而当前会话固定的模型不在里面，回复里会提醒；请重新给会话切一次模型，否则下一轮可能失败。没配 `models` 的 provider 不检查，其他会话固定的模型也不检查。`opencode` 会把固定的模型放到提供它的那个 provider 上跑，所以只有所有已配置的 provider 都不提供它时才提醒。
- 管理 API `POST /api/v1/projects/{name}/model` 默认改的是项目默认模型；带上 `session_key` 则只固定那个会话（见管理 API 文档）。
- 把 `model_scope` 改回 `global` 后，已保存的固定模型会保留（再切回 `session` 时重新生效）；正在运行的会话在重启前继续用固定的模型。
- 使用 `opencode` agent 时，`/reasoning <强度>` 也按这个范围生效：把推理强度固定到当前会话，保留 agent 会话 ID 和对话历史（回复进行中发的改动等这条回复结束后生效），其他会话和新会话的默认推理强度不变。`/reasoning` 显示当前会话的推理强度。其他 agent 的 `/reasoning` 仍是全局行为。

---

## 工作目录切换（`/dir`、`/cd`）

可直接在聊天中切换 Agent 下一次会话的工作目录。

### 聊天命令

```
/dir                    查看当前工作目录和最近历史
/dir <路径>             切换到指定路径（相对或绝对）
/dir <序号>             按历史序号切换目录
/dir -                  返回上一个目录
/dir help               查看命令用法
/cd <路径>              `/dir <路径>` 的兼容别名
```

### 行为说明

- `/dir` 属于特权命令，使用前需要在 `config.toml` 的 `[[projects]]` 下设置 `admin_from`。
- 不要把 `admin_from` 写到 `[projects.platforms.options]` 里，否则会被忽略。
- 可先发送 `/whoami` 或 `/status` 获取当前 `User ID`，再把这个 ID 填到 `admin_from`。
- 如果是个人单人使用，也可以设置 `admin_from = "*"`，但这会让所有已允许用户都拥有特权命令权限。
- 修改 `config.toml` 后，需要重启 `cc-connect`。
- 目录切换会作用于当前项目的下一次会话。
- 相对路径基于当前 Agent 工作目录解析。
- 目录历史按项目隔离，可通过序号快速切换。
- `/cd` 为兼容保留，建议优先使用 `/dir`。

配置示例：

```toml
[[projects]]
name = "my-project"
admin_from = "ou_xxx"
```

示例：

```text
/dir ../another-repo
/dir 2
/dir -
```

---

## 本地引用展示配置（`[projects.references]`）

可选启用对 Agent 输出中的本地文件 / 目录 / 代码位置引用进行标准化与重渲染，提升在 IM 平台中的可读性。

这是一个 **opt-in** 功能：

- 未配置 `[projects.references]` 时，现有行为保持不变
- 只有命中 `normalize_agents` 和 `render_platforms` 时，才会启用

### 推荐配置

```toml
[projects.references]
normalize_agents = ["all"]
render_platforms = ["all"]
display_path = "relative"
marker_style = "emoji"
enclosure_style = "code"
```

### 字段说明

- `normalize_agents`
  - 控制哪些 Agent 输出参与这套引用处理
  - 当前初始支持：`codex`、`claudecode`、`all`

- `render_platforms`
  - 控制在哪些平台发送前应用展示重写
  - 当前初始支持：`feishu`、`weixin`、`all`

- `display_path`
  - 控制路径主体的显示层级
  - 可选值：`absolute`、`relative`、`basename`、`dirname_basename`、`smart`

- `marker_style`
  - 控制前缀标记样式
  - 可选值：`none`、`ascii`、`emoji`

- `enclosure_style`
  - 控制路径主体的包裹样式
  - 可选值：`none`、`bracket`、`angle`、`fullwidth`、`code`

### 支持的引用输入

当前初始支持识别这些常见形式：

- 绝对路径
- 相对路径
- 文件 / 目录引用
- `path:line`
- `path:line:col`
- `path:start-end`
- `path#L42`
- Markdown 本地文件链接
- Claude 风格的反引号绝对路径引用

### 行为说明

- 只处理 Agent 输出：
  - thinking
  - final response
  - stream preview
  - progress / card 中的 Agent 文本

- 不处理：
  - 系统消息
  - `/workspace`、`/dir`、`/status` 等命令回复
  - raw tool result

- 网页链接会保持原样，不会被本地引用重写逻辑污染

### 推荐默认值说明

当前最推荐的组合是：

- `display_path = "relative"`
- `marker_style = "emoji"`
- `enclosure_style = "code"`

这样通常会得到类似：

- `📄 ui/recovery_contact_form.tsx:11`
- `📁 docs/spec.v1/`

如果不希望使用 emoji，更推荐：

- `display_path = "dirname_basename"`
- `marker_style = "ascii"`
- `enclosure_style = "code"`

---

## 引用查看（`/show`）

可直接基于一个文件 / 目录 / 代码位置引用查看内容，而不必手写 `/shell sed ...`。

### 聊天命令

```text
/show <路径>                  查看文件前 80 行
/show <路径:行号>             查看该行附近上下文
/show <路径:起止行>           查看指定 range
/show <目录路径/>             查看一级目录列表
```

支持的输入形式包括：

- 绝对路径
- 相对路径（相对当前 Agent 工作目录）
- `path:line`
- `path:line:col`
- `path:start-end`
- `path#L42`
- Markdown 本地文件链接，如：
  - `[file.ts](/abs/path/file.ts#L42)`

### 行为说明

- 文件，无位置：
  - 默认显示文件前 80 行
- `path:line` / `path#L42`：
  - 默认显示该位置附近上下文
- `path:start-end`：
  - 默认显示该 range
- 目录：
  - 默认显示一级目录内容

说明：

- `/show` 只解析“纯引用文本”，不解析前端展示层包装后的 `📄 ...` / `[FILE] ...` 这类样式
- `/show` 属于本地文件系统查看命令，与 `/shell`、`/dir` 类似，默认受 `admin_from` 权限控制
- 执行 Shell 命令支持 `!` 快捷前缀：`!ls -la` 等同于 `/shell ls -la`，`! --timeout 300 npm install` 可指定超时时间

示例：

```text
/show ui/recovery_contact_form.tsx
/show svc/recovery_session_reconciler.go:12
/show svc/recovery_session_reconciler_test.go:8-17
/show docs/spec.v1/
```

---

## 飞书配置 CLI

可以直接通过 CLI 完成飞书/Lark 机器人创建或关联，并自动写回 `config.toml`：

```bash
# 推荐：统一入口
cc-connect feishu setup --project my-project
cc-connect feishu setup --project my-project --app cli_xxx:sec_xxx

# 强制模式（一般不需要）
cc-connect feishu new --project my-project
cc-connect feishu bind --project my-project --app cli_xxx:sec_xxx
```

区别说明：
- `setup`：统一入口。没传凭证时等价 `new`，传了 `--app` 时等价 `bind`。
- `new`：强制二维码新建，不接受 `--app`。
- `bind`：强制关联已有机器人，必须提供凭证。

行为说明（通用）：
- `setup` 默认走二维码新建；传入 `--app` 时自动切换到关联已有机器人。
- `--project` 不存在会自动创建。
- 项目存在但没有 `feishu/lark` 平台时会自动补一个平台配置。
- 命令会回填凭证（`app_id` / `app_secret`）；扫码新建场景下飞书通常会预配权限和事件订阅。
- 建议在飞书开放平台再核验一次发布状态与可用范围。
- 运行时平台配置还支持可选 `domain` 覆盖 Feishu/Lark API 域名；这不会改变 `setup/new/bind` 的引导地址。

---

## 微信个人号配置 CLI

个人微信走 **ilink 机器人网关**（HTTP 长轮询，与 OpenClaw `openclaw-weixin` 同类）。可直接用 CLI 扫码登录或绑定已有 Token，并写回 `config.toml`。

**完整图文流程与配置项说明见：[docs/weixin.md](./weixin.md)。**

```bash
# 推荐：终端展示二维码 + URL，微信扫码确认后自动写配置
cc-connect weixin setup --project my-project

# 已有 Bearer Token（例如从 OpenClaw 导出）
cc-connect weixin bind --project my-project --token '<token>'
cc-connect weixin setup --project my-project --token '<token>'

# 强制只走扫码（不接受 --token）
cc-connect weixin new --project my-project
```

区别说明：

- `setup`：未传 `--token` 时走扫码；传了 `--token` 时等同绑定并可选校验。
- `new`：强制扫码。
- `bind`：强制绑定，必须 `--token`。

行为说明：

- `--project` 不存在时会自动创建项目；项目里没有 `weixin` 平台时会自动追加一块 `[[projects.platforms]]`。
- 扫码成功后会写入 `token`，以及网关返回的 `base_url`（若有）、`ilink_bot_id` → `account_id` 等。
- 默认 `--set-allow-from-empty=true`：若 `allow_from` 为空，会用扫码用户的 ilink ID 预填，便于收紧权限。
- 绑定时默认调用 `getUpdates` 校验 Token；可用 `--skip-verify` 跳过。
- 首次使用后请在微信里 **先发一条消息**，以便缓存 `context_token`，否则可能无法回复。

常用参数：`--api-url`、`--cdn-url`、`--timeout`、`--qr-image`、`--route-tag`、`--bot-type`、`--debug`（详见 `cc-connect weixin help` 或 [weixin.md](./weixin.md)）。

---

## Claude Code Router 集成

[Claude Code Router](https://github.com/musistudio/claude-code-router) 可将请求路由到不同模型提供商。

### 安装配置

1. 安装：`npm install -g @musistudio/claude-code-router`

2. 配置 `~/.claude-code-router/config.json`：
```json
{
  "APIKEY": "<router-api-key>",
  "Providers": [
    {
      "name": "deepseek",
      "api_base_url": "https://api.deepseek.com/chat/completions",
      "api_key": "<provider-api-key>",
      "models": ["deepseek-chat", "deepseek-reasoner"],
      "transformer": { "use": ["deepseek"] }
    }
  ],
  "Router": {
    "default": "deepseek,deepseek-chat",
    "think": "deepseek,deepseek-reasoner"
  }
}
```

3. 启动：`ccr start`

4. 配置 cc-connect：
```toml
[projects.agent.options]
router_url = "http://127.0.0.1:3456"
router_api_key = "<router-api-key>"
```

---

## Claude Code PermissionRequest Hooks

如果你在 Claude Code 的 `settings.json` 中配置了 [PermissionRequest hooks](https://docs.anthropic.com/en/docs/claude-code/hooks)，cc-connect 会读取并执行它们——匹配的 hook 可以在请求到达消息平台之前自动批准或拒绝。

### 为什么 hook 会被执行两次

cc-connect 使用 `--permission-prompt-tool stdio` 模式启动 Claude Code，这意味着 Claude Code 自身执行 hook 的输出会被丢弃（stdout 被协议占用）。为了让你的 hook 真正生效，cc-connect 会从 `settings.json` 中读取 hook 定义，然后**独立重新执行一次**。

也就是说，每次权限请求你的 hook 命令会被执行**两次**：

1. Claude Code 执行一次（结果丢弃）
2. cc-connect 执行一次（结果生效）

### LLM 类 hook 如何避免重复消耗

如果你的 hook 是规则类的（例如"拒绝 `rm -rf`"），执行两次无所谓。但如果你的 hook 调用了 LLM（如 [ccgate](https://github.com/tak848/ccgate)），第一次执行就是在白白浪费 token。在 hook 开头加上这个判断：

```bash
#!/bin/bash
if [ -n "$CC_CONNECT_PERMISSION_HOOK_SKIP" ]; then
  exit 0  # cc-connect 会在不含此变量的环境下重新执行我们
fi
# ... 你的 hook 逻辑 ...
```

cc-connect 启动 Claude Code 子进程时会在环境中设置 `CC_CONNECT_PERMISSION_HOOK_SKIP=1`。当你的 hook 检测到这个变量时，说明它运行在 Claude Code 内部（结果会被丢弃）——跳过昂贵的逻辑即可。cc-connect 在自己执行 hook 时会剥离这个变量，所以第二次执行会正常运行。

如果 Claude Code 上报 hook 明确要求确认，cc-connect 会显示审批提示，跳过 hook 的重复执行。绕过模式和「全部允许」也遵循此规则。在 `dontAsk` 模式下，请求会被拒绝。

---

## 语音消息（语音转文字）

发送语音消息，自动转文字。

**支持平台：** 飞书、企业微信、Telegram、LINE、Discord、Slack

**前置条件：** OpenAI/Groq API Key，`ffmpeg`

### 配置

```toml
[speech]
enabled = true
provider = "openai"    # 或 "groq"
language = ""          # "zh"、"en" 或留空自动检测

[speech.openai]
api_key = "<provider-api-key>"

# [speech.groq]
# api_key = "<provider-api-key>"
# model = "whisper-large-v3-turbo"
```

### 安装 ffmpeg

```bash
# Ubuntu/Debian
sudo apt install ffmpeg

# macOS
brew install ffmpeg
```

---

## 语音回复（文字转语音）

将 AI 回复合成语音发送。

**支持平台：** 实现音频发送的平台，例如飞书/Lark、钉钉、Telegram、Max、微信。

### 配置

```toml
[tts]
enabled = true
provider = "minimax"     # qwen | openai | minimax | mimo | espeak | pico | edge
voice_id = "Chinese (Mandarin)_Crisp_Girl"
speed = 0.98             # 有效范围取决于 provider；MiniMax 通常支持 0.5-2.0
tts_mode = "voice_only"  # "voice_only" | "always"
max_text_len = 0

[tts.minimax]
api_key = ""             # 可留空，自动回退读取 data_dir/config/minimax.json
base_url = ""            # 可留空，默认 https://api.minimaxi.com
model = "speech-2.8-hd"

[tts.agents.assistant]
voice_id = "Chinese (Mandarin)_Crisp_Girl"
speed = 0.98

[tts.agents.reviewer]
voice_id = "Chinese (Mandarin)_Gentle_Senior"
speed = 0.96
```

### TTS 模式

| 模式 | 行为 |
|------|------|
| `voice_only` | 仅当用户发语音时才语音回复 |
| `always` | 始终语音回复 |

切换：`/tts always` 或 `/tts voice_only`

---

## 图片、文件与语音回传

当 Agent 在本地生成了图片、PDF、日志包、报表等文件，需要把结果直接发回当前聊天时，可以使用 `cc-connect send` 的附件模式。用户明确要求“发语音”时，Agent 也可以用同一个 CLI 走 TTS 合成并发送语音。

**当前支持平台：**
- 飞书
- Telegram

### 什么时候需要先执行 setup

如果当前 Agent 不是“原生 system prompt 注入”类型，升级到包含该功能的版本后，建议先在聊天里执行一次：

```text
/bind setup
```

或者：

```text
/cron setup
```

这两个命令写入的是同一份 cc-connect 指令。执行任意一个即可。这样 Agent 才会知道：
- 普通文本回复直接正常输出
- 生成附件后用 `cc-connect send --image/--file` 回传
- 用户要求语音时用 `cc-connect send --tts` 回传

如果你以前已经执行过 setup，也建议升级后重新执行一次，以刷新到最新指令。

### 配置开关

如果你想禁用 agent 主动回传附件，可以在 `config.toml` 里加入：

```toml
attachment_send = "off"
```

默认值是 `on`。这个开关与 agent 的 `/mode` 独立，只影响 `cc-connect send --image/--file` 这条图片/文件回传路径。TTS 语音回传走 `[tts]` provider 配置，由 TTS 是否可用决定。

### CLI 用法

```bash
cc-connect send --image /absolute/path/to/chart.png
cc-connect send --file /absolute/path/to/report.pdf
cc-connect send --file /absolute/path/to/report.pdf --image /absolute/path/to/chart.png
cc-connect send --tts "你好"
```

说明：
- `--image` 用于图片附件。
- `--file` 用于任意文件附件。
- `--tts` 会合成文本并通过当前 TTS provider 发送语音。
- `--message` 可选，用于先发一段说明文字，再发附件。
- `--image` 和 `--file` 都可以重复多次。
- 建议使用绝对路径，避免 Agent 当前工作目录变化导致找不到文件。
- 如果设置了 `attachment_send = "off"`，图片/文件回传会被拒绝，但普通文本回复仍然正常。
- 每个附件默认上限 **50 MiB**。可在 config.toml 用 `max_attachment_size_mb`（单位 MiB）调整，或用环境变量 `CC_MAX_ATTACHMENT_SIZE_MB` 覆盖该值（同样单位 MiB，设置后优先级更高），例如 `CC_MAX_ATTACHMENT_SIZE_MB=100 cc-connect send --file big.bin`。

### 典型场景

1. Agent 生成了截图或图表，需要直接发给用户。
2. Agent 生成了 PDF、Markdown 导出、日志包或补丁文件，需要作为附件交付。
3. Agent 想告诉用户“结果已生成”，同时附上一个或多个文件。
4. 用户自然说“发句 xx 的语音”，不想手输 slash 命令。

### 注意事项

- 这个命令是给“附件和语音回传”用的，不要拿它代替普通文本回复。
- 只能发送本机上 Agent 可访问到的文件。
- 必须存在活跃会话；如果当前项目没有活动聊天上下文，命令会失败。
- 目标平台在投递时还会校验自己的文件大小/类型上限；实际生效的是它与 `max_attachment_size_mb` 中**更小**的那个（通过了 cc-connect 的文件仍可能在投递时被平台拒绝）。

---

## 生命周期钩子

`[[hooks]]` 规则可以在生命周期事件发生时执行 shell 命令或向 HTTP 端点 POST 数据。事件名包括 `message.received`、`message.sent`、`session.started`、`session.ended`、`turn.cancelled`、`cron.triggered`、`timer.triggered`、`permission.requested`、`error`，以及通配符 `*`。

### `/stop` 与 `turn.cancelled`

对于支持优雅取消的 Agent（Claude Code 与 ACP 系 Agent），`/stop` 只中断当前这一轮，Agent 进程与会话保持存活，因此之后 `/compress`、`/clear`、`/resume` 仍然可用。也就是说，一次 stop 不再必然意味着会话结束。

`stop_hook_event` 决定 `/stop` 触发哪个事件：

```toml
# 默认值：保持历史行为，已有规则照常触发。
stop_hook_event = "session.ended"

# 可选：仅当这一轮被优雅取消、会话被保留时，触发更精确的事件。
stop_hook_event = "turn.cancelled"
```

两种模式下，当会话真正被销毁时（Agent 不支持优雅取消，或取消失败、进程被杀死）都会触发 `session.ended`。一次 `/stop` 只触发两者之一，因此 `event = "*"` 的规则每次 stop 仍然只收到一个事件。

## 定时任务 (Cron)

创建自动执行的定时任务。

### 聊天命令

```
/cron                                          列出所有任务
/cron add <分> <时> <日> <月> <周> <任务描述>      创建任务
/cron del <id>                                 删除任务
/cron enable <id>                              启用
/cron disable <id>                             禁用
```

示例：
```
/cron add 0 6 * * * 帮我收集 GitHub trending 并总结
```

### CLI 命令

```bash
cc-connect cron add --cron "0 6 * * *" --prompt "总结 GitHub trending" --desc "每日趋势"
cc-connect cron list
cc-connect cron edit <job-id> <field> <value>   # 可改 cron_expr / prompt / enabled / mute / timeout_mins 等
cc-connect cron exec <job-id>
cc-connect cron del <job-id>
```

可选：`--session-mode new-per-run` 每次触发使用新的 agent 会话（默认 `reuse` 与旧行为一致）。`--timeout-mins N` 设置单次调度最长等待分钟数（`0` 表示不限制；省略为 30 分钟）。

### 自然语言（Claude Code）

> "每天早上6点帮我总结 GitHub trending"

Claude Code 会自动创建定时任务。对依赖记忆文件的其他 Agent，先执行一次 `/cron setup` 或 `/bind setup`，效果相同。

---

## Shell 配置

默认情况下，cc-connect 在 Unix 上使用 `sh`，Windows 上使用 `powershell.exe` 来执行所有 shell 命令（`/shell`、cron exec、hooks 和 webhook exec）。你可以配置使用其他 shell。

### 支持的 Shell

| Shell | 配置值 | 参数标志 |
|-------|--------|---------|
| sh（Unix 默认） | `sh` | `-c` |
| bash | `/bin/bash` | `-c` |
| zsh | `/bin/zsh` | `-c` |
| fish | `/bin/fish` | `-c` |
| cmd（Windows） | `cmd` | `/C` |
| PowerShell（Windows 默认） | `powershell.exe` | `-Command` |
| PowerShell Core | `pwsh` | `-Command` |

参数标志会根据 shell 名称自动检测，无需手动配置。

### 全局配置

在 `config.toml` 顶层设置 `shell`，更改所有项目的默认 shell：

```toml
shell = "/bin/zsh"
```

### 项目级覆盖

为特定项目覆盖 shell：

```toml
[[projects]]
name = "my-project"
shell = "/bin/fish"
```

### Shell Profile

使用 `shell_profile` 在每条 shell 命令前添加初始化脚本。适用于加载 shell profile，使自定义函数、别名和环境变量可用：

```toml
shell = "/bin/zsh"
shell_profile = "source ~/.zshrc"
```

shell profile 和用户命令会用换行符拼接后作为一个整体脚本传给 shell，避免引号转义问题。例如 `/shell echo $MY_VAR` 实际执行的是：

```zsh
source ~/.zshrc
echo $MY_VAR
```

`shell_profile` 同样支持项目级覆盖：

```toml
[[projects]]
name = "my-project"
shell = "/bin/fish"
shell_profile = "source ~/.config/fish/config.fish"
```

### 影响范围

Shell 配置适用于 cc-connect 中所有命令执行路径：

- **`/shell` 命令** — 聊天中的交互式 shell 命令
- **Cron exec 任务** — `[[cron]]` 中 `exec` 字段的定时任务
- **Hooks** — `[[hooks]]` 中 `type = "command"` 的钩子
- **Webhook exec** — webhook 请求中 `exec` 字段的命令

---

## 多机器人中继

跨平台机器人通信，群聊多机器人协作。

### 群聊绑定

```
/bind              查看绑定
/bind claudecode   添加 claudecode 项目
/bind gemini       添加 gemini 项目
/bind -claudecode  移除 claudecode
```

### 机器人间通信

```bash
cc-connect relay send --to gemini "你觉得这个架构怎么样？"
```

---

## 守护进程模式

后台服务运行。

```bash
cc-connect daemon install --config ~/.cc-connect/config.toml
cc-connect daemon start
cc-connect daemon stop
cc-connect daemon restart
cc-connect daemon status
cc-connect daemon logs [-f]
cc-connect daemon uninstall
```

托管日志（`daemon logs`，以及设置了 `CC_LOG_FILE` 或 stderr 不是终端的运行）按设计只保留结构信息：每行保留时间、级别、源码 `函数:行号`、固定取值的 `startup_cause` 分类、按进程哈希的 `request_id` 和数值计数，消息正文和其余字段一律写为 `[redacted]`。需要查看完整错误信息时，请在终端前台运行 `cc-connect`。

---

## 多工作区模式

一个 bot 服务多个工作区，每个频道一个独立工作目录。

### 配置

```toml
[[projects]]
name = "my-project"
mode = "multi-workspace"
base_dir = "~/workspaces"

[projects.agent]
type = "claudecode"
```

### 命令

```
/workspace                    查看当前绑定
/workspace bind <名称>        绑定本地文件夹
/workspace init <git-url>     克隆仓库并绑定
/workspace unbind             解除绑定
/workspace list               列出所有绑定
/workspace recent             当前聊天用过的项目 / 工作区
/workspace switch <id>        返回最近列表中的工作区
```

### 工作原理

- 频道名 `#project-a` → 自动绑定 `base_dir/project-a/`
- 每个频道有独立的会话和 Agent 状态

---

## Web 管理后台（Beta）

> **状态：Beta。** 此功能自 v1.2.2-beta.5 起可用，UI 和 API 在后续版本中可能调整。

内嵌在二进制中的全功能管理界面，支持项目管理、会话管理、定时任务编辑、全局设置、聊天界面、多语言等。

在管理后台从 CC-Switch 导入 Provider 时，如果选中的名称对应多个源 Provider，整个导入请求会在添加任何 Provider 前被拒绝。取消选择有歧义的名称后，可以继续导入其余名称唯一的 Provider。

### 快速启用（聊天命令）

最简单的方式，在聊天中发送：

```
/web setup
```

该命令会自动在 `config.toml` 中启用 **Management API** 和 **Bridge**，生成 token，并返回访问地址。首次启用后需要执行 `/restart` 使配置生效。

启用后，打开返回的地址（默认 `http://localhost:9820`），用显示的 token 登录即可。

### 查看状态

```
/web           # 或 /web status — 查看 Web 管理后台的地址和启用状态
```

### 手动配置

在 `config.toml` 中添加：

```toml
[management]
enabled = true
port = 9820                     # 管理后台监听端口
token = "${CC_CONNECT_MANAGEMENT_TOKEN}"     # 登录 token；/web setup 会自动生成
cors_origins = ["*"]            # 允许的 CORS 来源；留空则不设置 CORS 头
```

将配置引用的环境变量设为高强度随机 token 后，再重启 cc-connect。

### 构建选项

Web 前端资源默认编译进二进制。如果想排除（减小约 1MB）：

```bash
make build-noweb
# 或
go build -tags 'no_web' ./cmd/cc-connect
```

使用 `no_web` 构建时，`/web` 命令会提示 Web 管理后台不可用。

### Management API

API 与 Web UI 共用同一端口。基础 URL：`http://<host>:<port>/api/v1`

所有 API 请求需要 `Authorization: Bearer <token>` 请求头。

主要接口：

| 方法 | 路径 | 说明 |
|------|------|------|
| `GET` | `/api/v1/status` | 系统状态（版本、运行时间、已连接平台） |
| `POST` | `/api/v1/restart` | 重启 cc-connect |
| `POST` | `/api/v1/reload` | 重新加载配置 |
| `GET` | `/api/v1/projects` | 项目列表 |
| `GET` | `/api/v1/sessions?project=<name>` | 查询项目的会话列表 |
| `GET` | `/api/v1/cron` | 定时任务列表 |
| `GET` | `/api/v1/settings` | 获取全局设置 |
| `PATCH` | `/api/v1/settings` | 更新全局设置 |

完整 API 参考：[management-api.md](./management-api.md)（[中文版](./management-api.zh-CN.md)）

---

## Bridge — 外部适配器接入（Beta）

> **状态：Beta。** 此功能自 v1.2.2-beta.5 起可用，协议在后续版本中可能调整。

Bridge 提供 WebSocket + REST 服务，让外部适配器（自定义 UI、机器人、脚本等）可以接入 cc-connect —— 发送消息、接收 Agent 事件、管理会话。

### 通过聊天启用

`/web setup` 命令会同时启用 Bridge 和管理后台，无需额外操作。

### 手动配置

在 `config.toml` 中添加：

```toml
[bridge]
enabled = true
port = 9810                     # Bridge 监听端口（与管理后台分开）
token = "${CC_CONNECT_BRIDGE_TOKEN}"    # WebSocket 和 REST 的认证 token
path = "/bridge/ws"             # WebSocket 端点路径
cors_origins = ["*"]            # 允许的 CORS 来源；留空则不设置 CORS
```

以下最小配置只使用 Bridge 收发消息，可以省略 `[[projects.platforms]]`：

```toml
[bridge]
enabled = true
token = "${CC_CONNECT_BRIDGE_TOKEN}"

[[projects]]
name = "external"

[projects.agent]
type = "claudecode"

[projects.agent.options]
work_dir = "/path/to/project"
```

启用 Bridge 后，静态消息平台可选。外部适配器可以在 cc-connect 启动后连接。只要有项目未配置静态平台，Bridge 监听失败就会导致启动失败。

将配置引用的环境变量设为高强度随机 token 后，再重启 cc-connect。

### 认证方式

Bridge 需要 token 认证。仅在本地开发时，可以显式设置 `insecure = true` 并留空 token。提供 token 的方式有三种：

- 浏览器 WebSocket 子协议：`cc-connect` 和 `cc-connect-token.<base64url token>`（使用无填充的 base64url 编码 UTF-8 token）。
- 请求头：`Authorization: Bearer <bridge-token>`
- 请求头：`X-Bridge-Token: <bridge-token>`

REST 请求请使用上述请求头之一。URL 中的凭据会被拒绝，即使同时提供了有效的请求头也一样。

### WebSocket 接入

连接到以下地址，通过请求头或浏览器子协议传入凭据：

```
ws://<host>:<bridge-port>/bridge/ws
```

WebSocket 支持双向通信 —— 向 Agent 发送消息，并实时接收 Agent 的文本回复、工具调用、权限请求等事件。

### REST API

与 WebSocket 共用同一端口。

| 方法 | 路径 | 说明 |
|------|------|------|
| `GET` | `/bridge/sessions?session_key=...&project=...` | 查询会话列表 |
| `POST` | `/bridge/sessions` | 创建新会话 |
| `GET` | `/bridge/sessions/{id}?session_key=...&project=...` | 获取会话详情及历史 |
| `DELETE` | `/bridge/sessions/{id}?session_key=...&project=...` | 删除会话 |
| `POST` | `/bridge/sessions/switch` | 切换当前活跃会话 |

完整协议参考：[bridge-protocol.md](./bridge-protocol.md)（[中文版](./bridge-protocol.zh-CN.md)）

### 从 `?token=` URL 认证迁移

所有服务端点均已**移除 URL `?token=` 查询参数认证**（以及 URL userinfo 凭据）并返回 HTTP 401，即使同时提供了有效请求头也会被拒绝；各服务在首次拒绝此类请求时会记录一次 `WARN` 日志：

- **Webhook（`/hook`）**：移除 URL 中的 `?token=...`，改用 `Authorization: Bearer <token>` 或 `X-Webhook-Token: <token>` 请求头。
- **Management API（`/api/v1/*`）**：移除 URL 中的 `?token=...`，改用 `Authorization: Bearer <token>` 请求头。
- **Bridge REST（`/bridge/sessions*`）与非浏览器 WebSocket（`/bridge/ws`）**：移除 URL 中的 `?token=...`，改用 `Authorization: Bearer <token>` 或 `X-Bridge-Token: <token>` 请求头。
- **Bridge 浏览器 WebSocket（`/bridge/ws`）**：改用 WebSocket 子协议 `["cc-connect", "cc-connect-token.<base64url-utf8-token>"]`（无填充的 base64url 编码；服务端仅协商 `cc-connect`）。
- **`cc-connect web` / 管理后台登录**：`cc-connect web` 改为打开不含 `?token=...` 的 `<base-url>/login` 页面并在终端单独输出 token 供登录表单填写；旧版 `/login?token=...` 链接不再自动登录，且会从地址栏移除 `token` 参数。

### 端口汇总

| 服务 | 默认端口 | 配置块 |
|------|---------|--------|
| 管理后台（Web UI + API） | 9820 | `[management]` |
| Bridge（WebSocket + REST） | 9810 | `[bridge]` |

---

## 配置参考

完整配置示例见 [config.example.toml](../config.example.toml)。

### 项目结构

```toml
[[projects]]
name = "my-project"

[projects.agent]
type = "claudecode"  # 或 codex, cursor, gemini, qoder, opencode, iflow

[projects.agent.options]
work_dir = "/path/to/project"
mode = "default"
provider = "anthropic"

[[projects.platforms]]
type = "feishu"  # 或 wps-xiezuo, dingtalk, telegram, slack, discord, wecom, weixin, line, qq, qqbot

[projects.platforms.options]
# 平台特定配置
```

---

## 常见问题（FAQ）

下面这些是 issue 区里反复出现、维护者已经回答过的问题。每条都附上了
原始 issue / PR 链接，方便继续深入。

### cc-connect 是否支持 OpenClaw？(issue #501)

支持。OpenClaw 通过 [Agent Client Protocol (ACP)](https://agentclientprotocol.com/get-started/agents) 接入。
cc-connect 内置了 `acp` agent 类型，可以和任何 ACP 兼容的 CLI 通信，
包括 OpenClaw 的 `openclaw acp` 子命令。

最小配置示例（完整版见 `config.example.toml` 中 `# --- Example:
OpenClaw (Gateway-backed ACP bridge) ---` 段）：

```toml
[[projects]]
name = "openclaw-acp"

[projects.agent]
type = "acp"

[projects.agent.options]
work_dir = "/path/to/project"
command = "openclaw"
args = ["acp"]
display_name = "OpenClaw ACP"
```

**远端 Gateway 必须先完成配对授权。** 如果你把 cc-connect 指向
远程 OpenClaw Gateway（`args = ["acp", "--url", "wss://..."]`），
必须先配对，否则所有回复都会是空消息：

1. 启动 Gateway：`openclaw acp --url wss://your-gateway:18789`
2. 另开终端执行：`openclaw pair`
3. 在 OpenClaw UI 里同意配对请求
4. 完成后 cc-connect 才能与已授权的 Gateway 通信

OpenClaw 回复空消息几乎都是漏掉了配对步骤（issue #432）。在排查其他
原因之前，先重跑 `openclaw pair` 并在 UI 中重新授权一次。
参考：<https://zhuanlan.zhihu.com/p/2005687480976970296>

### 个人微信群聊不可行（issue #805 相关说明更正）

个人微信（`weixin` / ilink）机器人**不是普通微信好友**，无法通过群
「添加成员」搜索并拉入群聊，也没有「邀请机器人入群」API。因此
**群聊在本通道上不可行**；请勿再按 `chat_id=…@chatroom` 或「把二维码
发到群里当普通好友拉群」的方式期望跑通群聊。

**推荐：**

- 需要使用的人各自扫码 / 打开机器人链接，在**私聊**中使用。
- 若必须群内 @ 机器人协作，改用飞书、钉钉、企业微信等支持群机器人
  的平台（可与 `weixin` 同时挂在同一项目下）。

更多限制说明见 [docs/weixin.md](./weixin.md)。

### Telegram 代理 / 出站限制 (issue #245)

Telegram 平台在 `[projects.platforms.options]` 里直接支持 HTTP 和
SOCKS5 正向代理。不需要配系统级代理或 sidecar，per Telegram 实例
设置即可。

```toml
[[projects.platforms]]
type = "telegram"

[projects.platforms.options]
token = "${TELEGRAM_BOT_TOKEN}"
proxy = "http://127.0.0.1:7890"     # 或 socks5://127.0.0.1:1080
proxy_username = ""                  # 代理无鉴权时留空
proxy_password = ""
```

`proxy` 同时接受 `http://` 和 `socks5://` 两种 URL，鉴权可选。
代理只作用于该 Telegram 实例的 Bot API 请求，不会影响其他平台或
管理后台的出站。

完整说明见 [docs/telegram.md](./telegram.md#21-optional-use-a-proxy)（英文原文，
`docs/telegram.md` 目前只有英文版）。该配置由 PR #389 引入。

### 从 IM 返回之前的项目

多工作区模式下，`/workspace recent` 展示当前聊天的绑定和最多五个之前用过的工作区。选择一行或复制该行的 `/workspace switch <id>`，即可返回并列出其中的会话。列表顺序变化不会改变引用目标；选择时会重新校验当前聊天的最近记录，目录不存在则拒绝切换。列表不包含其他频道的绑定；原 `/workspace list` 仍用于查看绑定总览。

`/current` 和 `/status` 提供会话及历史入口。管理员在状态页还能选择 `/diff` 和 `/web`，仍受原来的权限和 Web 登录约束。`/diff` 复用 HTML 附件或文字回退，`/web` 返回已配置的 Web 地址；不会自动把本地服务开放给手机，也不会在链接中加入 token。
