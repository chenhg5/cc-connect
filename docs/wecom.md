# 企业微信 (WeChat Work) 接入指南

本文档介绍如何将 **cc-connect** 接入企业微信，让你可以通过企业微信（甚至个人微信）远程调用 Claude Code。

> 💡 **特色功能**：配置完成后，**个人微信用户也可以直接对话** —— 只需在企业微信管理后台关联微信插件即可。

企业微信支持两种接入模式：

| 模式 | 优势 | 要求 |
|------|------|------|
| **WebSocket 长连接**（推荐） | 无需公网 URL、无需消息加解密、无需 IP 白名单，支持图片接收与图片回传 | 创建「智能机器人」 |
| **Webhook 回调** | 兼容企业微信自建应用回调模式 | 公网 URL + 可信 IP |

---

## 模式一：WebSocket 长连接（推荐）

企业微信「智能机器人」支持 WebSocket 长连接模式，cc-connect 主动连接企业微信服务器，无需公网 URL、无需消息加解密、无需 IP 白名单，配置最简单。

### 前置要求

- 企业微信管理员权限
- 一台可运行 cc-connect 的服务器（**无需公网 IP**）
- Claude Code 已安装并配置完成

### 第一步：创建智能机器人

1. 登录 [企业微信管理后台](https://work.weixin.qq.com/wework_admin/frame)
2. 进入 **应用管理** → **智能机器人** → **创建智能机器人**
3. 填写机器人信息（名称、头像等）
4. 创建完成后，记录以下凭证：

```
BotID:  xxxxxxxxxxxxxxxx
Secret: xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx
```

> ⚠️ Secret 只会显示一次，请立即保存！

### 第二步：配置 cc-connect

将凭证配置到 `config.toml` 中：

```toml
[[projects]]
name = "my-project"

[projects.agent]
type = "claudecode"

[projects.agent.options]
work_dir = "/path/to/your/project"
mode = "default"

[[projects.platforms]]
type = "wecom"

[projects.platforms.options]
mode = "websocket"
bot_id = "your-bot-id"
bot_secret = "your-bot-secret"
ws_url = "wss://openws.work.weixin.qq.com"   # optional; 私有化部署时填写私有 WebSocket 地址
allow_from = "*"
```

#### 配置项说明

| 配置项 | 必填 | 说明 |
|--------|------|------|
| `mode` | ✅ | 必须为 `"websocket"` |
| `bot_id` | ✅ | 智能机器人 BotID |
| `require_quoted_answers` | ❌ | 默认关闭。开启后群聊追问改用带编号的文字消息。请引用当前追问并 @机器人作答，其他消息按普通请求处理。私聊不受影响。 |
| `bot_secret` | ✅ | 智能机器人 Secret |
| `ws_url` | ❌ | WebSocket 端点地址（默认 `wss://openws.work.weixin.qq.com`；**私有化部署**时改为你的私有地址，如 `wss://your-wecom-host:port/im_openws?bizid=<id>`） |
| `allow_from` | ❌ | 允许的用户 ID（默认 `"*"` 允许所有） |
| `group_native_reply` | ❌ | 设为 `true` 时，群聊后续文字回复会引用原消息，默认关闭。仅适用于长连接模式。 |

开启后，超过 20 KB 的流式回复会分段发送。如果等待企微回执超时，机器人会返回发送错误，避免重复发送。同一问题的后续消息改用主动发送，不再带引用。私聊和定时推送保持原有行为。

### 第三步：启动并验证

```bash
cc-connect
```

你应该看到类似日志：

```
level=INFO msg="wecom-ws: connecting" endpoint=wss://openws.work.weixin.qq.com
level=INFO msg="wecom-ws: subscribed successfully" bot_id=your-bot-id
```

在企业微信中找到你的机器人，发送一条消息测试即可。

引用文件时，下载成功的附件会在传给 AI 的引用上下文中标注文件名，例如 `[file: 合同.pdf]`。如果企微回调未提供文件对象或下载地址（例如群聊中引用机器人发送的文件），或下载失败，上下文会明确标注 `[file unavailable: quoted attachment could not be retrieved]`，表示本次没有取得该引用文件。此时可重新上传文件后再提问。文件名是附件的名称提示；实际落盘时可能因同名冲突而添加后缀。

如果下载的文件名没有扩展名，机器人会通过 Office 文档内部的内容类型清单识别 Word、Excel 和 PowerPoint 文件，并为附件和引用标记补上 `.docx`、`.xlsx` 或 `.pptx`。已有扩展名和文件内容保持不变。

### 技术细节

- **连接地址**：默认 `wss://openws.work.weixin.qq.com`（公有云）；可通过 `ws_url` 覆盖为私有化部署地址（格式同 `wss://your-wecom-host:port/im_openws?bizid=<id>`）
- **认证方式**：连接后发送 `aibot_subscribe`（bot_id + secret）
- **心跳**：每 30 秒发送 `ping`
- **自动重连**：连接断开后指数退避重连（1s → 2s → 4s → ... → 30s max）
- **图片回传**：通过 `aibot_upload_media_*` 上传临时素材，再用 `aibot_send_msg` 发送图片
- **长表格**：定时任务等主动消息按完整行分页，续页重复表头和分隔行。单行与表头合计超过 2000 字节时，该行改用字段列表发送。
- **限制**：同一机器人仅支持 1 个长连接；30 条/分钟、1000 条/小时

---

## 私有化部署（自定义 WebSocket 地址）

如果你的企业微信是**私有化部署**（on-premise / 自建服务器），智能机器人的 WebSocket 端点不再是公有云的 `wss://openws.work.weixin.qq.com`，而是你公司内网或专有云中的地址。cc-connect 支持通过 `ws_url` 配置项覆盖默认端点。

### 何时使用

- 企业微信为**私有化部署**版本
- 智能机器人 WebSocket 服务地址与公有云不同
- 需要连接到内网/专有云的 `wss://your-host:port/im_openws?bizid=<id>` 端点

> ⚠️ 如果你使用的是企业微信**公有云**（SaaS）服务，**不需要**配置 `ws_url`，保持默认即可。错误地填写私有化地址会导致无法连接公有云服务。

### 配置方法

在 `config.toml` 的 wecom 平台配置中增加 `ws_url` 项：

```toml
[[projects.platforms]]
type = "wecom"

[projects.platforms.options]
mode = "websocket"
bot_id = "your-bot-id"
bot_secret = "your-bot-secret"
# 私有化部署：填写你的私有 WebSocket 地址
ws_url = "wss://your-wecom-host:port/im_openws?bizid=10001"
allow_from = "*"
```

#### 配置项说明

| 配置项 | 必填 | 说明 |
|--------|------|------|
| `ws_url` | ❌ | WebSocket 端点地址。**公有云**无需填写（默认 `wss://openws.work.weixin.qq.com`）；**私有化部署**填写你的私有地址，如 `wss://your-wecom-host:port/im_openws?bizid=<id>` |

### 获取私有化 WebSocket 地址

私有化部署的 WebSocket 地址通常由你的企业微信运维团队提供，一般格式为：

```
wss://<私有化域名或IP>:<端口>/im_openws?bizid=<企业/业务ID>
```

如果不确定地址，请联系企业管理员或参考企业微信私有化部署文档。

### 部署步骤

1. **确认私有化地址**：向企业微信运维团队索取智能机器人 WebSocket 端点地址（含 `bizid` 等参数）。

2. **配置 `config.toml`**：按上方示例填写 `mode = "websocket"`、`bot_id`、`bot_secret` 及 `ws_url`。

3. **网络连通性检查**：确保 cc-connect 所在服务器可访问 `ws_url` 指定的地址（内网或专有云环境需放通防火墙 / 安全组策略）。

   ```bash
   # 测试 TLS 握手连通性（替换为你的地址）
   openssl s_client -connect your-wecom-host:port -servername your-wecom-host </dev/null
   ```

4. **启动 cc-connect**：

   ```bash
   cc-connect -config /path/to/config.toml
   ```

5. **验证连接**：日志中应出现你配置的私有化地址，并订阅成功：

   ```
   level=INFO msg="wecom-ws: connecting" endpoint=wss://your-wecom-host:port/im_openws?bizid=10001
   level=INFO msg="wecom-ws: subscribed successfully" bot_id=your-bot-id
   ```

6. **功能测试**：在企业微信中找到机器人发送一条消息，确认能正常收发。

### 注意事项

- **协议**：`ws_url` 必须使用 `wss://`（TLS 加密）协议；明文 `ws://` 仅在受信任的内网测试环境使用，生产环境不建议。
- **证书**：若私有化端点使用自签名证书，需确保 cc-connect 运行环境的 CA 信任链包含该证书，否则握手会失败。可通过系统证书库或 `SSL_CERT_FILE` / `SSL_CERT_DIR` 环境变量指定。
- **端口**：确认端口已在防火墙 / 安全组放通，且未被其他服务占用。
- **bizid 参数**：地址中的 `bizid` 等查询参数由私有化部署方提供，缺失或错误会导致订阅失败。
- **回退行为**：`ws_url` 留空或仅含空白字符时，自动回退到默认公有云地址 `wss://openws.work.weixin.qq.com`，不会因配置缺省而报错。
- **同一机器人单连接**：私有化部署同样遵循「同一机器人仅支持 1 个长连接」的限制，请勿多实例同时连接同一 `bot_id`。

### 故障排查

| 现象 | 可能原因 / 处理 |
|------|----------------|
| `dial: ... connection refused` | 地址或端口不对，或防火墙未放通 |
| `dial: ... certificate signed by unknown authority` | 自签名证书未被信任，配置 CA 证书 |
| `dial: ... tls: handshake failure` | 端点不支持 TLS，或协议版本不匹配；确认应使用 `wss://` |
| 日志 `endpoint=wss://openws.work.weixin.qq.com`（非你的私有地址） | `ws_url` 未生效，检查缩进 / 拼写 / 是否在 `[projects.platforms.options]` 下 |
| 订阅后无响应 | `bizid` 等参数错误，或 `bot_id` / `bot_secret` 与私有化部署方提供的不一致 |

---

## 模式二：Webhook 回调

> 💡 推荐优先使用上方的 WebSocket 长连接模式。只有在你已有企业微信自建应用回调部署、或需要兼容旧配置时，再使用 Webhook 回调模式。

### 前置要求

- 企业微信管理员权限
- 一台可运行 cc-connect 的服务器
- **公网可访问的 URL**（用于接收企业微信回调）
- Claude Code 已安装并配置完成

---

## 第一步：创建企业微信自建应用

### 1.1 进入管理后台

登录 [企业微信管理后台](https://work.weixin.qq.com/wework_admin/frame)。

### 1.2 创建应用

1. 进入 **应用管理** → **自建** → **创建应用**
2. 填写应用信息：

| 字段 | 填写建议 |
|------|---------|
| 应用名称 | `cc-connect` |
| 应用Logo | 上传一个喜欢的图标 |
| 可见范围 | 选择需要使用的部门/成员 |

### 1.3 记录凭证

创建完成后，记录以下信息：

```
AgentId:  1000002
Secret:   xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx
```

> ⚠️ Secret 只会显示一次，请立即保存！

---

## 第二步：获取企业 ID

1. 在管理后台首页，点击 **我的企业**
2. 在页面底部找到 **企业ID (CorpId)**
3. 复制保存

```
CorpId: wwxxxxxxxxxxxxxx
```

---

## 第三步：配置接收消息

### 3.1 进入消息配置

进入你创建的应用 → **接收消息** → **设置API接收**

### 3.2 填写配置

| 字段 | 填写内容 |
|------|---------|
| **URL** | `https://你的公网域名/wecom/callback`（见第四步） |
| **Token** | 自定义一个随机字符串 |
| **EncodingAESKey** | 点击「随机获取」生成（43 个字符） |

> ⚠️ **暂时不要点保存！** 需要先启动 cc-connect 再回来保存（因为保存时企业微信会立即验证回调 URL）。

### 3.3 记录配置

把 Token 和 EncodingAESKey 记下来，后面配置 config.toml 要用。

---

## 第四步：配置公网访问

企业微信需要能够访问你的回调 URL。推荐方案：

### 方案 A：cloudflared tunnel（推荐，免费）

```bash
# 安装
# macOS: brew install cloudflared
# Linux: 参考 https://developers.cloudflare.com/cloudflare-one/connections/connect-apps/install-and-setup/

# 快速启动（会生成一个临时公网 URL）
cloudflared tunnel --url http://localhost:8081
```

启动后会输出类似 `https://xxx-xxx.trycloudflare.com`，将其作为回调 URL 的域名。

### 方案 B：ngrok（开发测试用）

```bash
ngrok http 8081
```

### 方案 C：有公网 IP 的服务器 + Nginx

```nginx
server {
    listen 443 ssl;
    server_name your-domain.com;

    ssl_certificate /path/to/cert.pem;
    ssl_certificate_key /path/to/key.pem;

    location /wecom/callback {
        proxy_pass http://127.0.0.1:8081;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
    }
}
```

---

## 第五步：配置企业可信 IP

企业微信要求调用 API 的服务器 IP 在白名单中。

### 5.1 查询服务器出口 IP

```bash
curl -s https://ifconfig.me
```

> 如果你的出口 IP 是动态的（如家用宽带），可以使用 VPS 正向代理方案，见后文「动态 IP 场景」。

### 5.2 添加到白名单

1. 进入 **应用管理** → 选择你的应用
2. 滚动到底部，找到 **企业可信IP**
3. 点击 **配置**，添加你的出口 IP

---

## 第六步：配置 cc-connect

将凭证配置到 `config.toml` 中：

```toml
[[projects]]
name = "my-project"

[projects.agent]
type = "claudecode"

[projects.agent.options]
work_dir = "/path/to/your/project"
mode = "default"

[[projects.platforms]]
type = "wecom"

[projects.platforms.options]
corp_id = "wwxxxxxxxxxxxxxx"
corp_secret = "xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"
agent_id = "1000002"
callback_token = "你在第三步设置的Token"
callback_aes_key = "你在第三步获取的EncodingAESKey"
port = "8081"
callback_path = "/wecom/callback"
api_base_url = "https://qyapi.weixin.qq.com"
enable_markdown = false
```

### 配置项说明

| 配置项 | 必填 | 说明 |
|--------|------|------|
| `corp_id` | ✅ | 企业 ID |
| `corp_secret` | ✅ | 应用 Secret |
| `agent_id` | ✅ | 应用 AgentId |
| `callback_token` | ✅ | 回调 Token |
| `callback_aes_key` | ✅ | 回调 EncodingAESKey（43字符） |
| `port` | ❌ | Webhook 监听端口（默认 `8081`） |
| `callback_path` | ❌ | Webhook 路径（默认 `/wecom/callback`） |
| `api_base_url` | ❌ | 企业微信 API 基础地址（默认 `https://qyapi.weixin.qq.com`） |
| `enable_markdown` | ❌ | 是否发送 Markdown 消息（默认 `false`） |
| `proxy` | ❌ | HTTP 正向代理地址（动态 IP 场景使用） |

### 关于 enable_markdown

- `false`（默认）：发送纯文本消息，**企业微信应用和个人微信都能正常显示**
- `true`：发送 Markdown 格式消息，**仅企业微信应用内可渲染**，个人微信会显示「暂不支持的消息类型」

> 💡 如果你的用户主要通过个人微信使用，建议保持 `false`。

---

## 第七步：启动并验证

### 7.1 启动 cc-connect

```bash
cc-connect
# 或指定配置文件
cc-connect -config /path/to/config.toml
```

你应该看到类似日志：

```
level=INFO msg="platform started" project=my-project platform=wecom
level=INFO msg="cc-connect is running" projects=1
level=INFO msg="wecom: webhook server listening" port=8081 path=/wecom/callback
```

### 7.2 确保公网隧道在运行

```bash
# 确认 cloudflared / ngrok 正在运行并转发到 8081 端口
cloudflared tunnel --url http://localhost:8081
```

### 7.3 回到企业微信保存回调配置

1. 回到企业微信管理后台 → 你的应用 → 接收消息
2. 确认 URL 填写正确（cloudflared 生成的公网 URL + `/wecom/callback`）
3. 点击 **保存**
4. 如果验证通过，配置完成！

---

## 第八步：关联个人微信（可选）

如果希望**个人微信**也能直接与 AI 对话：

1. 登录企业微信管理后台
2. 进入 **我的企业** → **微信插件**
3. 用个人微信扫描页面上的二维码
4. 关联后，个人微信中会出现企业微信的应用入口

> 💡 关联后，个人微信用户可以直接发送消息给应用，无需安装企业微信。

---

## 动态 IP 场景

如果你的服务器没有固定公网 IP（如家用宽带），企业微信可信 IP 白名单无法使用动态 IP。解决方案：

### 使用 VPS 正向代理

1. 在一台有固定公网 IP 的 VPS 上安装 tinyproxy：

```bash
# Ubuntu/Debian
apt install tinyproxy

# 编辑配置：允许你的机器访问
vim /etc/tinyproxy/tinyproxy.conf
# 添加: Allow your-home-ip

systemctl restart tinyproxy
```

2. 在 cc-connect 配置中添加 proxy：

```toml
[projects.platforms.options]
# ... 其他配置 ...
proxy = "http://vps-ip:8888"
```

3. 将 VPS 的公网 IP 添加到企业可信 IP 白名单

这样 cc-connect 调用企业微信 API 时会通过 VPS 代理，出口 IP 固定为 VPS 的 IP。

---

## 架构图

```
┌─────────────────────────────────────────────────────────────┐
│                 企业微信 / 个人微信                            │
│                       服务器                                  │
│                        │                                     │
│                  加密 XML 回调                                │
└────────────────────────┼─────────────────────────────────────┘
                         │
                         │ HTTPS (需要公网 URL)
                         ▼
┌─────────────────────────────────────────────────────────────┐
│                    你的服务器                                  │
│                                                              │
│   cloudflared ──→ cc-connect ──→ Claude Code CLI             │
│   / ngrok            │                                       │
│                      │ (可选) proxy                          │
│                      ▼                                       │
│                企业微信 API ──→ VPS 正向代理                   │
│                                                              │
└─────────────────────────────────────────────────────────────┘
```

---

## 出站消息与上传限流

默认关闭。需要限制消息和媒体上传频率时，在对应的 `[projects.platforms.options]` 所有选项之后添加：

```toml
[projects.platforms.options.outbound_quota]
enabled = true
messages_per_minute = 20
messages_per_hour = 900
uploads_per_minute = 20
uploads_per_hour = 900
```

只写 `enabled = true` 时，其余四项采用上述默认值。额度必须为正整数，可按部署环境调整；设为 `enabled = false` 关闭。`uploads_*` 仅用于 WebSocket 模式。

`bot_id`、`corp_id` 等平台选项须放在这个子表之前，避免被 TOML 解析为配额选项。

`burst_limit` / `burst_window_secs` 属于微信（`weixin`）平台配置，并非企业微信（`wecom`）选项。企业微信配置中出现这些键会报错，请移除并按上例配置 `outbound_quota`；字符串、负数、非整数和未知的配额选项均会报错。这些配置错误会导致整个 cc-connect 守护进程启动失败，影响全部项目和平台。

**修改后须重启生效**：聊天命令 `/config reload` 不会重新创建平台实例，因此不会更新 `outbound_quota`。修改后请重启 cc-connect 进程；如果通过项目管理重新创建平台实例，须覆盖所有共用该账号的项目，并确保它们的有效配置一致。

| 操作 | 配额范围 | 计数方式 |
|---|---|---|
| HTTP 文本、Markdown、图片消息 | 同一应用的接收成员 | 每个消息请求一次；长文本每个分片一次 |
| WebSocket 回复、主动文本、图片、文件消息 | 同一机器人的会话 | 回复和主动消息共用；同群所有成员共用群额度 |
| WebSocket 媒体上传 | 同一机器人 | 每次上传初始化一次；上传分片和完成请求不重复计数 |

`20/900` 是留有余量的本地默认值。服务端限制见[应用消息规则](https://developer.work.weixin.qq.com/document/path/90236)和[长连接规则](https://developer.work.weixin.qq.com/document/path/101463)。

- **等待发送**：分钟和小时两个滚动窗口同时生效。超额后按入队顺序等待，直到有额度、请求取消或平台停止；小时额度耗尽时可能长时间排队。排队时间计入调用方的超时，超时或取消后不会继续排队发送。
- **消息与上传分别计数**：媒体上传后，发送媒体消息另计消息额度；HTTP 素材上传不占成员消息额度。失败的网络尝试也计入额度，不自动重试。
- **跨项目共享**：同进程、同一端点的相同账号共享额度，启用状态和有效额度须一致；只给其中一个项目启用、另一个项目未配置配额也会冲突。冲突会列出字段及双方数值，并使整个 cc-connect 守护进程启动失败，影响全部项目和平台。HTTP 模式的 `uploads_*` 不参与额度冲突检查。重连保留计数，进程重启后重置；其他进程的发送量不在统计范围内。
- **与通用限流叠加**：可配合 `[outgoing_rate_limit.platforms.wecom]` 使用；本功能按实际发送请求计数，包含长文本分片和媒体消息。应用日配额和 IP 级 API 限制需另行管理。
- **未授权消息提示**：WebSocket 模式下，每个平台实例最多保留一个拒绝提示任务，繁忙时直接丢弃额外提示，不建立待发队列；即使配额关闭也有此保护。提示仍遵守消息配额，等待超过 5 秒或平台停止时取消。超时不保证中断已经开始的底层 socket 写入，在途任务结束前不会接纳新提示。无论提示是否发出，未授权消息都不会交给 agent。

---

## 常见问题

### Q: 回调验证失败？

1. 确认 cc-connect 已启动且 webhook server 在监听
2. 确认公网隧道（cloudflared/ngrok）正在运行
3. 检查 URL 是否能公网访问：`curl https://你的域名/wecom/callback`
4. 检查 Token 和 EncodingAESKey 是否与管理后台一致

### Q: 消息发不出去？

1. 检查日志是否有 `get access_token failed` 错误
2. 确认出口 IP 在企业可信 IP 白名单中
3. 如果使用代理，确认代理服务正常运行

### Q: 报错 `60020` (not allow to access from your ip)？

日志中会提示实际的出口 IP，将该 IP 添加到企业可信 IP 白名单。

### Q: 个人微信显示「暂不支持的消息类型」？

将 `enable_markdown` 设为 `false`（默认值），改为发送纯文本消息。

### Q: 动态 IP 导致发送失败？

参考上文「动态 IP 场景」，使用 VPS 正向代理。

---

## 后台任务（/bg、/fg）

后台任务默认关闭，需先在配置中设置 `[background] enabled = true` 并重载或重启。
企业微信 HTTP 和 WS 模式都支持后台任务。长任务运行时发送 `/bg`，
原任务会继续执行，新消息会进入同一聊天里的新会话。开启后每个聊天最多运行
3 个后台任务。多个任务可能共用工作目录，请避免同时修改相同文件。

- `/bg list` 先显示需要处理的任务，再显示运行中的任务和最近 3 条记录。
- `/bg history [页码]` 每页显示 10 条历史记录，包含已归档的对话。
- `/bg show 1` 查看任务 #1 的最近结果。`/fg 1` 切回任务，`/bg stop 1` 停止执行并保留对话。
- 后台审批请用 `/bg allow 1` 或 `/bg deny 1`。普通回复只发给前台。

企业微信通过 `[后台 #n]` 标签区分任务。后台省略中间过程，长结果可能拆成多条消息。
WS 模式用 `aibot_send_msg` 按 `chatid` 发送完成通知，无需原始回调的 `req_id`。
如果概览显示投递结果不确定，请用 `/bg show <序号>` 查看保存的结果。
更多设置见[后台任务](usage.zh-CN.md#后台任务)。

---

## 参考链接

- [企业微信管理后台](https://work.weixin.qq.com/wework_admin/frame)
- [企业微信开发文档](https://developer.work.weixin.qq.com/document/)
- [消息加解密说明](https://developer.work.weixin.qq.com/document/path/90307)
- [Cloudflare Tunnel 文档](https://developers.cloudflare.com/cloudflare-one/connections/connect-apps/)

---

## 下一步

- [接入飞书](./feishu.md)
- [接入钉钉](./dingtalk.md)
- [接入微博](./weibo.md)
- [接入 Telegram](./telegram.md)
- [接入 Slack](./slack.md)
- [接入 Discord](./discord.md)
- [返回首页](../README.md)
