# 飞书 (Feishu/Lark) 接入指南

本文档介绍如何将 **cc-connect** 接入飞书，让你可以通过飞书机器人远程调用 Claude Code。

## 前置要求

- 飞书账号（个人或企业均可）
- 一台可运行 cc-connect 的设备（无需公网 IP）
- Claude Code 已安装并配置完成

> 💡 **优势**：使用长连接模式，无需公网 IP、无需域名、无需反向代理（ngrok/frp）

---

## 快速配置（推荐）

如果你已经装好 `cc-connect`，可以直接用内置命令完成“新建机器人/关联已有机器人”，并自动写回 `config.toml`：

```bash
# 推荐：统一入口
cc-connect feishu setup --project my-project
cc-connect feishu setup --project my-project --app cli_xxx:sec_xxx

# 强制模式（一般不需要）
cc-connect feishu new --project my-project
cc-connect feishu bind --project my-project --app cli_xxx:sec_xxx
```

三者区别：

| 命令 | 作用 | 何时用 |
|------|------|--------|
| `setup` | 统一入口：无凭证走 `new`，有凭证走 `bind` | **默认就用这个** |
| `new` | 强制二维码新建（不接受 `--app`） | 明确要重走扫码新建 |
| `bind` | 强制关联已有凭证（必须 `app_id/app_secret`） | 明确只做凭证关联 |

补充：

- `setup --app ...` 与 `bind --app ...` 功能等价。

- `setup/new` 会在终端打印二维码和 URL，使用飞书/Lark 手机 App 扫码完成创建。
- `--project` 不存在时会自动创建该项目；若项目存在但没有 `feishu/lark` 平台，也会自动补一个。
- 写回配置时仅定点更新目标字段（`app_id`、`app_secret`、`allow_from` 等），尽量保留原有注释与排版。
- 该流程会回填凭证；通过扫码新建时，飞书通常会同时预配权限与事件订阅。
- 仍建议在开放平台核验：应用已发布、权限状态正常、可用范围符合预期。

---

## 第一步：创建飞书企业自建应用

### 1.1 进入飞书开放平台

访问 [飞书开放平台](https://open.feishu.cn/) 并登录你的飞书账号。

### 1.2 创建应用

1. 点击右上角「控制台」进入开发者后台
2. 点击「创建企业自建应用」

> 💡 **个人用户也可以创建**：飞书开放平台支持个人开发者创建应用，无需企业认证。

### 1.3 填写应用信息

| 字段 | 填写建议 |
|------|---------|
| 应用名称 | `cc-connect` 或你喜欢的名称 |
| 应用描述 | `Claude Code 远程助手` |
| 应用图标 | 上传一个喜欢的图标 |

---

## 第二步：获取凭证

### 2.1 进入凭据页面

在应用详情页，左侧导航栏点击 **「凭据与基础信息」**。

### 2.2 获取 App ID 和 App Secret

你会看到以下信息：

```
App ID:     cli_axxxxxxxxxxxx
App Secret: QhkMpxxxxxxxxxxxxxxxxxxxx
```

> ⚠️ **重要**：请妥善保存这两个凭证，后续配置 cc-connect 时需要用到。App Secret 只会显示一次，如果忘记了需要重置。

### 2.3 配置到 cc-connect

将凭证配置到 cc-connect 的 `config.toml` 中：

```toml
[[projects]]
name = "my-project"

[projects.agent]
type = "claudecode"

[projects.agent.options]
work_dir = "/path/to/your/project"
mode = "default"

[[projects.platforms]]
type = "feishu"

[projects.platforms.options]
app_id = "cli_axxxxxxxxxxxx"
app_secret = "QhkMpxxxxxxxxxxxxxxxxxxxx"
# domain = "https://open.feishu.cn" # 可选：覆盖运行时 API/WebSocket 域名
# enable_feishu_card = true  # 可选：关闭后统一回退纯文本回复
# enable_image_gallery = false # 可选：多图回传时每 5 张合成一条图集卡片，需要开启卡片
# thread_isolation = true    # 可选：按飞书 thread/root 隔离群聊会话
# group_reply_all_chats = ["oc_group_a", "oc_group_b"] # 可选：仅指定群无需 @机器人
# [projects.platforms.options.group_allow_from] # 可选：按群覆盖 allow_from（未列出的群沿用全局 allow_from）
# oc_group_a = "ou_admin_open_id"
# oc_group_b = ["ou_user_1", "ou_user_2"]
# allow_bots = "none"        # 可选：全局机器人发送者白名单，"none" | "*" | "ou_bot1,ou_bot2"（未配置沿用 allow_from）
# bot_loop_max_turns = 3     # 可选：同一话题连续机器人轮次上限（默认 3，同群窗口上限为 2 倍）
# bot_loop_window_secs = 60  # 可选：同群机器人消息限流时间窗（秒，默认 60）
# [projects.platforms.options.group_allow_bots] # 可选：按群覆盖 allow_bots（群内机器人仍必须显式 @本机器人且受循环防护限制）
# oc_group_b = "*"
# group_chat_history_share = false  # 可选：共享未 @ 机器人的群消息作为下一次触发的上下文；消息本身不会触发回复
# solo_chat_reply_all = false  # 可选：群里只有一个人和这个机器人时无需 @；@ 了别人的消息仍不触发
# progress_style = "legacy"  # 可选：legacy | compact | card
# ack_emoji = "Get"           # 默认：消息被接受处理或入队时添加并保留确认表情；"none" 或空值禁用
# reaction_emoji = "OnIt"      # 可选：agent 处理期间的临时表情，结束后移除
# done_emoji = "Done"          # 默认：最终回复成功后添加表情；"none" 或空值禁用
# image_batch_window_ms = 500  # 可选：连续多图合批窗口（默认 500ms，详见下文）
# attachment_wait = "off"      # 可选：附件等待模式，"off" | "mention" | "next"（详见下文）
# attachment_wait_secs = 20    # 可选："next" 默认 20 秒；"mention" 默认 1800 秒（按模式设置）
```

> 如果应用没有交互卡片权限，或后台未配置卡片回调，可将 `enable_feishu_card = false`，让所有命令统一走纯文本回复，避免卡片发送失败后用户看不到内容。
> `group_reply_all_chats` 可使用逗号分隔字符串（如 `"oc_group_a,oc_group_b"`）或字符串数组。非空列表仅让指定群绕过 @ 过滤，并优先于全局 `group_reply_all` 和 `require_mention`；其他群保留原有提及、@all 和已参与话题的附件规则。未配置或为空时沿用原有默认行为。此设置不放宽 `allow_from`、`allow_chat` 或 `group_only`，私聊行为不变。
> `group_allow_from` 可按群聊 `chat_id` 单独覆盖全局 `allow_from`（值为逗号分隔字符串或字符串数组，支持 `"*"`），同时作用于群消息、交互卡片回调和单人群免 @；未列出的群与私聊仍沿用全局 `allow_from`。
> `allow_bots` / `group_allow_bots` 控制机器人发送者（`sender_type` 为 `bot`/`app`）是否允许触发：支持 `"none"`、`"*"` 或逗号分隔 ID 列表/数组（未配置时沿用 `allow_from` / `group_allow_from`）。自身发送的消息始终忽略；自身 `open_id` 未知时拒绝机器人消息；群内机器人必须显式 `@` 本机器人且未授权时静默丢弃；同话题连续机器人轮次超过 `bot_loop_max_turns`（默认 3）或同群 `bot_loop_window_secs`（默认 60s）内超过 2 倍上限时拦截，真人发言后重置连续计数。
> 如果开启 `thread_isolation = true`，群聊里每个根消息 / reply thread 会对应一个独立 agent session；私聊行为保持原样。
> `group_chat_history_share = true` 时，cc-connect 只在内存中保留当前进程观察到的、允许访问的群聊 text/post 消息，并在下一次明确 @ 机器人且真正进入 agent turn 时注入；未 @ 的消息不会触发回复。`/status` 等由 cc-connect 处理的命令不会消费这段待处理上下文，`/new` 会清空对应主频道或话题的上下文。
> `solo_chat_reply_all = true` 时，群成员恰好是一个人和这个机器人的群里，没有 @ 任何人的消息也会交给 agent；@ 了别人却没 @ 机器人的消息仍不触发。详见 [飞书单人群免 @](feishu-solo-chat.md)（[English](feishu-solo-chat.en.md) · [Русский](feishu-solo-chat.ru.md)）。
> 在 multi-workspace 模式下，`thread_isolation = true` 也会让每个话题独立绑定 workspace；在话题内执行 `/workspace bind <name>` 不会影响同群的其他话题。已有的群级 binding 会保留为默认值，由尚未显式绑定的话题继承，因此回退到旧版本时仍可使用。
> `progress_style = "compact"` 会把思考/工具进度合并到一条可更新消息里，减少刷屏；`legacy` 保持原有逐条发送；`card` 会使用结构化卡片（标题 + 进度块）持续更新同一条消息，观感比纯文本更清晰。
> `compact` / `card` 模式下，同一张进度卡片的更新最多每 1.5 秒一次；密集的工具事件只会刷新出一个较新的中间状态，短回合可能看不到全部步骤，最终回复不受该节流影响。
> 已创建的进度卡更新失败时，会保留原卡片并暂存最新进度；短暂退避后，在后续进度事件到来时重试更新同一张卡片，不会退化为逐条工具消息。结束时会忽略进度退避，尝试写入最终状态。飞书卡片 PATCH 返回 `2200` 内部错误时，会先进行最多 3 次退避重试；持续故障仍可能导致卡片暂时停留在旧状态，最终回复会独立发送。进度卡创建失败时，工具与思考进度不再退回逐条消息，聊天里只保留最终回复。
> `domain` 只影响运行时 API / WebSocket 请求地址；CLI `setup/new/bind` 的引导域名仍然使用内置默认值。
> `ack_emoji = "Get"` 会在消息通过校验、被引擎接受处理或成功入队后异步添加确认表情，无需等待模型启动或前一轮结束。它表示“请求已接收”，会在完成、失败或取消后保留，不表示模型已开始执行或任务已成功。现有 `reaction_emoji`（默认 `"OnIt"`）仍表示实际处理，`done_emoji` 表示完成；若 `ack_emoji` 与 `reaction_emoji` 相同，该表情由接收确认保留，不再作为临时状态移除。
> 确认表情现在默认开启；显式设为空值或 `"none"` 可关闭。权限或 @ 过滤、重复/过时消息、满队列拒绝、已处理的命令与无用户消息的定时任务不会产生确认。确认从引擎接受消息时开始；若后续消息仍在等待已有的会话启动锁，也会等待接受决定。表情 API 采用 5 秒超时的异步尽力请求，失败不影响模型处理；发送前的附件下载、消息解析以及多图合批仍需先完成，多图批次确认在最后一条（批次的主消息）上。
> **English:** The persistent `ack_emoji = "Get"` receipt is now enabled by default when the engine accepts a message for processing or queueing, before agent startup. Set it to empty or `"none"` to disable it. It confirms acceptance, not execution or success, and survives completion/failure/cancellation. Processing (`reaction_emoji`) and completion (`done_emoji`) remain independent; if receipt and processing use the same emoji, the receipt owns it and typing cleanup does not remove it. Rejected/duplicate/stale messages, handled commands and synthetic scheduled work are not acknowledged. Receipt API calls have a five-second timeout and never block processing. Parsing/media preparation and image batching precede acceptance; a merged image batch acknowledges its newest canonical message.

> `done_emoji` 现在默认 `"Done"`；最终回复经飞书 API 成功发送后，在原用户消息上添加 ✅。先清理临时处理表情（与接收确认相同的表情会保留），再添加完成表情。它表示平台接受了最终回复，不能证明用户设备已收到。quiet 模式下卡片原地更新不会触发推送，完成表情可提醒用户。显式设为 `"none"` 或空值可禁用；静默任务不会添加完成表情。
> `image_batch_window_ms` 控制连续多张图片合并成一条 agent 消息的等待窗口（默认 500ms）。飞书手机端一次连发多张图时，每张图是独立事件；cc-connect 会在窗口内将它们合并成一条多图消息再分发给 agent。如果你的网络/设备发送间隔超过 500ms 且仍被拆成多轮回复（每张图独立处理），可调高到 800–1200ms；如果以单图为主、希望响应更快，可适当调低。设为 `0` 时回退到默认 500ms。
> 默认 `attachment_wait = "off"` 保持现有立即处理行为。`"mention"` 只在 `thread_isolation = true` 的群聊话题里生效：已经 @ 过机器人的话题里，未 @ 的图片、文件、视频按「话题 + 发送人」暂存，等**同一发送人**在该话题**下一次 @机器人** 的文字或富文本消息一起分发。其他人的 @、同一人未 @ 的文字都不会放行；`@机器人 /new` 会清空暂存并截断回填窗口，其他内置命令不消费暂存。超过 `attachment_wait_secs`（默认 1800 秒，范围 1–86400）没有等到就直接丢弃，不会单独发出；同一时长也作为话题的活跃期限，超过这么久没有 @机器人 的话题，未 @ 的附件按普通未 @ 消息忽略。语音消息不暂存，保持立即分发。若应用具备读取群消息权限（`im:message.group_msg`），`"mention"` 模式还会在 @机器人 时回查该话题中同一发送人自上次非命令 @机器人（或 `/new`）以来上传的文件与图片，补齐机器人未参与话题前或进程重启前上传的附件（并与内存暂存及引用去重）；回查连同下载最多等待 15 秒（其中列出话题消息最多占 5 秒；列出较早的消息超时或出错时，仍转交已列出的较新消息中的附件，并提示更早的消息未回查），附件从最新的一个开始下载、最多 3 个同时进行，一个慢文件不会拖住其他附件；交给 agent 时仍按上传顺序排列。超时未取到的附件会在一条提示中逐个注明（下载超时或未开始），不会推迟本轮。

> `attachment_wait = "next"` 适用于私聊及已允许接收消息的群聊。没有文字的图片、文件、视频按「会话 + 发送人」暂存；同一发送人的下一条普通文字或富文本到达时，附件按原顺序并入这条消息，一起触发一轮，文字本身不等待。已活跃话题里的下一条普通文字无需再次 @机器人，但其他用户的文字不会拿到这些附件。命令不消费附件，`/new` 会清空；引用了其他消息的附件保持原有立即处理方式。超时后附件单独分发，默认 20 秒，`attachment_wait_secs` 范围 1–3600（超过上限按 3600 秒处理）。停机时也会尝试分发暂存附件。该模式默认关闭，语音不暂存，暂存仅在内存中。

### Agent 返回 Card 2.0 / VChart

启用交互卡片后，如果 agent 的整条回复是完整的飞书 Card 2.0 JSON，cc-connect 会将其作为原生卡片发送，不再包裹为 Markdown。卡片元素（包括 `chart` 的 `chart_spec`）由飞书负责解析和渲染。例如：

```json
{
  "schema": "2.0",
  "body": {
    "elements": [
      {
        "tag": "chart",
        "chart_spec": {
          "type": "bar",
          "data": [
            {
              "id": "sales",
              "values": [
                {"month": "一月", "value": 12},
                {"month": "二月", "value": 18}
              ]
            }
          ],
          "xField": "month",
          "yField": "value"
        }
      }
    ]
  }
}
```

回复必须是裸 JSON：第一个非空白字符为 `{`，最后一个非空白字符为 `}`，并包含 `schema: "2.0"` 和 `body.elements`。Markdown 代码围栏、JSON 前后的说明文字以及不完整的 JSON 都不会被当作原生卡片。cc-connect 不生成或转换 `chart_spec`，只负责透传完整卡片。

---

### 可选：多图回传图集 / Outgoing image galleries

在飞书或 Lark 的 `[projects.platforms.options]` 中设置 `enable_image_gallery = true`，并保持 `enable_feishu_card = true`，即可将同一次 `cc-connect send` / `/send` 请求中的多张图片按顺序分组发送，每条图集卡片最多 5 张，10 张图片会发送为两条卡片。CLI 可重复使用 `--image`：

```bash
cc-connect send --session "$CC_SESSION_KEY" --image /path/to/first.png --image /path/to/second.png
```

默认不开启；未设置、设为 `false` 或关闭卡片时，仍逐张发送。单张图片请求始终使用原生图片消息。原始图片字节逐一上传，不拼接、不缩放；卡片使用飞书原生 `img_combination` 的双列方形缩略图，缩略图显示由客户端处理。每批沿用本次请求的目标会话；开启 `thread_isolation` 的话题在 `reply_to_trigger = false` 时也会保留在原话题内。`image_batch_window_ms` 控制收到图片后的合批，与此回传开关独立。

每批全部上传成功后才发送卡片。同批在网络或令牌刷新重试中复用同一 UUID；不同批次以及重新执行的发送请求使用新 UUID。任一批失败即停止后续图片和文件，并报告已确认的图片数（例如 11 张中的第二批失败，报告已确认 5/11）。响应丢失时，失败批次也可能已经送达；重试前先检查聊天记录，避免重复已送达的图片。跨请求或进程重启不提供自动续传或持久去重。

**English:** Set `enable_image_gallery = true` with `enable_feishu_card = true` to group multiple outgoing images from one send request into cards of at most five, preserving input order and the target conversation. Ten images produce two cards. The default, cards-disabled mode, and single-image requests retain native individual image messages. Original bytes are uploaded unchanged; Feishu renders square thumbnails in the native two-column gallery. Thread-isolated targets remain in their topic even when quoted replies are disabled. This setting is independent of incoming-image batching.

Each group is uploaded completely before publication. Internal network/token-refresh retries reuse its UUID; other groups and new send requests receive new IDs. A failed group stops subsequent images and files. The error counts only confirmed images; inspect the failed group in the chat before retrying because a lost response can leave delivery uncertain. There is no persistent resume/deduplication across calls or restarts.

协议参考：[多图混排组件](https://open.feishu.cn/document/feishu-cards/card-json-v2-components/content-components/multi-image-laylout)、[发送消息](https://open.feishu.cn/document/server-docs/im-v1/message/create)、[回复消息](https://open.feishu.cn/document/server-docs/im-v1/message/reply)。飞书对同一 UUID 的去重窗口为一小时。

---

## 第三步：配置应用能力

### 3.1 启用机器人能力

1. 左侧导航栏点击 **「应用能力」** → **「机器人」**
2. 点击「启用机器人」

### 3.2 配置机器人信息

| 配置项 | 建议值 |
|-------|--------|
| 机器人名称 | `cc-connect` |
| 机器人描述 | `Claude Code 远程助手` |
| 机器人头像 | 与应用图标一致 |

---

## 第四步：配置权限

### 4.1 进入权限管理

左侧导航栏点击 **「权限管理」**。

### 4.2 申请必要权限

在「权限配置」中搜索并添加以下权限：

| 权限名称 | 权限标识 | 用途 |
|---------|---------|------|
| 获取与更新用户基本信息 | `contact:user.base:readonly` | 获取用户信息 |
| 获取群组中用户@机器人消息 | `im:message.group_at_msg:readonly` | 接收群消息 |
| 获取群组中所有消息（敏感权限） | `im:message.group_msg` | 读取群消息内容 |
| 读取单聊消息 | `im:message.p2p_msg:readonly` | 读取私聊内容 |
| 以应用身份发送群消息 | `im:message:send_as_bot` | 发送消息回复用户 |

### 4.3 发布权限申请

配置完权限后，点击「申请发布」使权限生效。

如果启用了 `group_reply_all`、`group_reply_all_chats`、`group_chat_history_share` 或 `solo_chat_reply_all`，必须为应用申请并发布 `im:message.group_msg`，否则飞书只会向机器人推送被 @ 的群消息，免 @ 回复及未提及消息的共享上下文无法生效。本地配置不会自动授予权限或补齐飞书未推送的事件。群上下文共享不会回溯 cc-connect 启动前的历史，也不会持久化待处理消息。`solo_chat_reply_all` 还需要 `im:chat:readonly` 来读取群成员数。

---

## 第五步：配置事件与回调订阅（长连接模式）

### 5.1 进入事件与回调页面

左侧导航栏点击 **「事件与回调」**。

### 5.2 选择事件配置

在标签页中点击： **「事件配置」**。

在「订阅方式」中选择：

```
✅ 使用长连接接收事件
```

点击**保存**。

点击**添加事件**。

在事件配置中添加以下事件：

| 事件名称 | 事件标识 | 用途 |
|---------|---------|------|
| 接收消息 | `im.message.receive_v1` | 接收用户发送的消息 |

### 5.3 选择回调配置

在标签页中点击： **「回调配置」**。

在「订阅方式」中选择：

```
✅ 使用长连接接收事件
```

点击**保存**。

点击**添加回调**。

在回调配置中添加以下回调：

| 回调名称 | 回调标识 | 用途 |
|---------|---------|------|
| 卡片回调 | `card.action.trigger` | 响应交互卡片按钮点击（权限确认、provider 切换等） |

> ⚠️ **重要**：如果不订阅 `card.action.trigger` 回调，用户点击卡片上的按钮（如权限确认、provider 选择等）时将无法正常响应，飞书客户端可能会显示加载超时或错误提示。如果暂时无法添加该回调，可以在配置中设置 `enable_feishu_card = false` 关闭交互卡片功能，所有交互将回退到纯文本模式。

### 5.4 创建版本

点击 **「创建版本」** 发布新版本以应用事件与回调配置。

---

## 第六步：启动 cc-connect

### 6.1 启动服务

```bash
cc-connect
# 或指定配置文件
cc-connect -config /path/to/config.toml
```

### 6.2 验证连接

启动后，cc-connect 会自动与飞书建立 WebSocket 长连接。你会在日志中看到：

```
level=INFO msg="platform started" project=my-project platform=feishu
level=INFO msg="cc-connect is running" projects=1
[Info] connected to wss://msg-frontier.feishu.cn/ws/v2?...
```

---

## 第七步：发布应用

### 7.1 提交审核

1. 左侧导航栏点击 **「版本管理与发布」**
2. 点击「创建版本」
3. 填写版本号和更新说明
4. 点击「保存并发布」

### 7.2 可用性设置

- **企业版**：发布后需要管理员审批才能使用
- **个人版**：发布后立即可用

---

## 第八步：添加机器人到会话

### 8.1 单聊使用

在飞书中搜索你的机器人名称，直接发送消息即可开始对话。

### 8.2 群聊使用

1. 进入目标群聊
2. 点击群设置 → 「群机器人」
3. 添加你创建的机器人

---

## 使用示例

配置完成后，你可以在飞书中这样使用：

```
用户: 帮我分析一下当前项目的结构

cc-connect: 🤔 思考中...
cc-connect: 🔧 执行: Bash(ls -la)
cc-connect: ✅ 这是一个 Node.js 项目，包含以下目录...
```

### 群聊中的交互卡片

飞书投递的交互卡片带有对当前机器人的 @ 提及时，cc-connect 会把可读的卡片文字交给 Agent。若事件只带客户端升级提示，cc-connect 会尝试通过飞书消息 API 读取原卡片。群聊和发送者的访问规则同样适用。

---

## 架构图

```
┌─────────────────────────────────────────────────────────────┐
│                         飞书云                               │
│                                                              │
│   用户消息 ──→ 飞书开放平台 ──→ WebSocket Gateway            │
│                                      │                       │
└──────────────────────────────────────┼───────────────────────┘
                                       │
                                       │ WebSocket 长连接
                                       │ (无需公网IP)
                                       ▼
┌─────────────────────────────────────────────────────────────┐
│                      你的本地环境                            │
│                                                              │
│   cc-connect ◄──► Claude Code CLI ◄──► 你的项目代码         │
│                                                              │
└─────────────────────────────────────────────────────────────┘
```

---

## Card 2.0 流式卡片的打字效果

使用 Card 2.0 富卡片时，可以在飞书或 Lark 的平台选项中分别配置打字间隔、每次显示的字符数和刷新策略。三个选项都可省略，也可只设置其中一个；未设置的选项不写入卡片 JSON，由飞书使用其默认值。以下 `50 ms` 仅作调参示例，不表示 CC-Connect 设置了默认间隔；希望保留飞书默认效果时，无需填写这三项。

```toml
# 全局启用 Card 2.0 富卡片；也可在对应项目的 [projects.display] 中设置
[display]
card_mode = "rich"

# 将以下配置加入已有的飞书或 Lark 平台选项
[projects.platforms.options]
print_frequency_ms = 50
print_step = 2
print_strategy = "fast"
```

| 配置项 | 取值 | 作用 |
|---|---|---|
| `print_frequency_ms` | 整数，`20–1000` ms | 客户端文字上屏间隔，值越小，打字动画越快。 |
| `print_step` | 整数，`1–1000` | 每次上屏的字符数，值越大，每次显示越多。 |
| `print_strategy` | `"fast"` 或 `"delay"` | `fast` 在新文字到达时快速显示积压文字；`delay` 将文字排队按打字节奏显示。 |

策略字符串会去除首尾空格且不区分大小写；数字选项必须是整数，不接受字符串或小数。非法配置会在平台初始化时报错，并指出对应字段。这些选项控制客户端的显示动画，不改变模型生成速度或 CC-Connect 向飞书发送更新的频率；长连接与 Webhook 模式均适用。它们只在流式富卡片中生成 `streaming_config`，卡片完成后省略该字段，超大卡片压缩时仍保留配置。

---

## Mention 功能

开启 `resolve_mentions = true` 后，机器人发出的消息中 `@显示名` 会自动替换为飞书原生 at 标签。

### 配置

```toml
[projects.platforms.options]
resolve_mentions = true
```

### 语法

直接使用 `@显示名`，无需特殊标记：

```
@张三 请查看巡检报告
```

### 使用示例

**Cron 定时任务：**

```bash
cc-connect cron add \
  --cron "0 9 * * *" \
  --prompt "执行每日巡检报告，完成后通知 @张三 和 @李四 查看" \
  --desc "每日巡检"
```

**AI 对话中：**

AI 输出中包含 `@某人` 时，发送到飞书前会自动匹配并替换。

### 工作原理

1. 开启 `resolve_mentions` 后，发送消息前拉取群成员列表（懒加载，首次才拉）
2. 成员列表缓存 1 小时，减少 API 调用
3. 按名字长度从长到短匹配（`@张三丰` 优先于 `@张三`），避免部分匹配
4. 未匹配到的 `@xxx` 保留原文不处理
5. 根据消息类型自动选择正确的飞书 at 语法（文本消息 vs 卡片消息）

### 权限要求

需要以下飞书应用权限之一：

- `im:chat`（获取与更新群组信息）
- `im:chat:readonly`（获取群组信息）
- `im:chat.members:read`（查看群成员）

### 注意事项

- 名字匹配为精确匹配（`@张三` 只匹配显示名恰好是「张三」的成员）
- 同名成员取第一个匹配到的
- 被 at 的人必须是当前群的成员
- 未开启 `resolve_mentions` 时不会触发任何成员查询

---

## 机器人间 @ 通知（`mention_map`）

`resolve_mentions` 通过匹配**群成员显示名**来解析 `@name`，但当目标是**另一个机器人 / Agent**（而非真人成员）时，机器人不一定出现在群成员列表中，名字匹配会失败。

`mention_map` 选项用于这种场景：手动把「显示名」映射到机器人的 `open_id`，让 cc-connect 直接生成原生飞书 `<at user_id="...">` 标签，触发真正的 @ 通知。

### 配置

```toml
[projects.platforms.options]
resolve_mentions = true                       # mention_map 依赖 resolve_mentions = true
mention_map = { BOT-B = "ou_bot_b_open_id", BOT-A = "ou_bot_a_open_id" }
```

> `mention_map` 与 `resolve_mentions` 是叠加关系，并非二选一：
> - `resolve_mentions` 负责按群成员显示名匹配（覆盖普通用户）
> - `mention_map` 负责显式 open_id 映射（覆盖不在群成员列表里的机器人）
> - 当同一个 `@name` 两者都能匹配时，**`mention_map` 优先级更高**，确保显式配置不会被群成员匹配覆盖。

### 使用示例

Agent 输出 `@BOT-B 请复核巡检报告` 时，cc-connect 在发送到飞书前会把它替换为：

```
<at user_id="ou_bot_b_open_id">BOT-B</at> 请复核巡检报告
```

BOT-B 机器人会收到飞书 @ 事件并被触发。

典型场景：

- **多 Agent 协作**：BOT-A 巡检发现问题 → 在回复里 @BOT-B 触发修复 Agent。
- **跨 Agent 通知**：长任务（Cron）由一个 Agent 完成后，@另一个 Agent 接力。
- **@ 机器人触发 Hook**：飞书机器人收到 @ 事件可触发 cc-connect 的会话路由。

### 如何获取机器人 open_id

机器人的 `open_id`（`ou_` 开头）**不是** App ID（`cli_` 开头），两者在飞书里是完全不同的标识符。「凭证与基础信息」页只显示 App ID / App Secret，**不显示** bot 的 `open_id`。

获取方式（按推荐顺序）：

1. **读 cc-connect 启动日志（最简单，适用于自己控制的应用）**
   cc-connect 启动时会自动调用 `/open-apis/bot/v3/info` 拉取自身 `open_id`，并打印：
   ```
   feishu: bot identified open_id=ou_xxxxxxxxxxxxxxxx
   ```
   直接复制日志里的值即可。

2. **调用「获取机器人信息」API（`/open-apis/bot/v3/info`）**
   用任意有效 `tenant_access_token` 发起请求：
   ```bash
   curl -H "Authorization: Bearer t-xxxx" https://open.feishu.cn/open-apis/bot/v3/info
   # 响应：{ "code": 0, "bot": { "open_id": "ou_xxx", ... } }
   ```

### 注意事项

- `mention_map` 必须配合 `resolve_mentions = true` 才会生效；单独配置 `mention_map` 不会触发解析。
- `@name` 必须与 `mention_map` 的 key 完全一致（区分大小写）。
- 飞书机器人的 `open_id` 是**应用级别**的，与群聊无关；同一个机器人在不同群的 `open_id` 一致。
- 被 @ 的机器人需要在**目标群里**，且该群已开启机器人能力，否则飞书不会派发 @ 事件。

---

## 常见问题

### Q: 长连接和 Webhook 有什么区别？

| 对比项 | 长连接模式 | Webhook 模式 |
|-------|-----------|-------------|
| 公网 IP | ❌ 不需要 | ✅ 需要 |
| 域名 | ❌ 不需要 | ✅ 需要 |
| HTTPS 证书 | ❌ 不需要 | ✅ 需要 |
| 反向代理 | ❌ 不需要 | ✅ 需要（ngrok/frp） |
| 配置复杂度 | 简单 | 较复杂 |
| 适用场景 | 本地开发、内网 | 生产环境 |

### Q: 长连接断开怎么办？

cc-connect 内置了自动重连机制，断开后会自动尝试重新连接。

如果临时网络故障耗尽了飞书 SDK 的重连次数，cc-connect 会重新创建连接客户端，按 1、2、4 秒逐步退避，最长间隔 30 秒，避免服务进程仍在运行但永久停止接收消息。主动停止服务会取消重试；SDK 判定为凭证或配置错误的故障仍需修正配置后重启。此恢复机制不会补发断线期间未投递的历史消息。

### Q: 消息发送后没有响应？

检查以下项目：
1. cc-connect 服务是否正常运行
2. 长连接是否建立成功（查看日志）
3. 事件订阅是否配置了 `im.message.receive_v1`

### Q: 点击卡片按钮没有反应或报错？

cc-connect 默认使用交互卡片显示权限确认、provider 选择等操作。如果点击按钮后无响应、显示加载超时或报错，请检查：

1. **事件订阅**：确认已在飞书开放平台订阅了 `card.action.trigger` 事件（详见第五步）
2. **应用发布**：修改事件订阅后需要重新发布应用版本
3. **权限配置**：确保应用有 `im:message:send_as_bot` 权限

**快速解决方案**：如果暂时无法配置卡片回调，可以在 `config.toml` 中关闭交互卡片：

```toml
[projects.platforms.options]
enable_feishu_card = false
```

关闭后，所有交互将回退为纯文本模式，权限确认等操作通过直接回复文字完成。

### Q: 提示权限不足？

确保已在「权限管理」中申请并获得了所有必要权限，并发布了新版本。

### Q: 扫码页显示 OpenClaw 文案，是不是配置错了？

通常是飞书注册模板侧的展示文案，不影响返回 `app_id/app_secret` 和接入 cc-connect。

### Q: 如何调试消息？

在飞书开放平台「开发调试」→「调试工具」中可以模拟发送消息进行测试。

---

## 参考链接

- [飞书开放平台](https://open.feishu.cn/)
- [飞书开放平台文档](https://open.feishu.cn/document/)
- [机器人开发指南](https://open.feishu.cn/document/ukTMukTMukTM/uYjNwUjL2YDM14iN2ATN)
- [事件订阅文档](https://open.feishu.cn/document/ukTMukTMukTM/uUTNz4SN1MjL1UzM)
- [权限列表](https://open.feishu.cn/document/server-docs/application-scope/scope-list)
- [OpenClaw 飞书接入教程](https://bytedance.larkoffice.com/docx/MFK7dDFLFoVlOGxWCv5cTXKmnMh)
- [飞书 WebSocket 长连接模式](https://m.blog.csdn.net/u014177256/article/details/158267848)

---

## 下一步

- [接入钉钉](./dingtalk.md)
- [接入微博](./weibo.md)
- [接入 Telegram](./telegram.md)
- [接入 Slack](./slack.md)
- [接入 Discord](./discord.md)
- [返回首页](../README.md)
