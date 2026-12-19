# Ruliu 自定义机器人接入

本指南聚焦「企业内部开发 - 自定义机器人」模式：通过你配置的回调 URL 接收如流事件，通过机器人提供的 `Webhook` 发送消息，全部跑在企业可达的网络（公网域名或企业网关）上。

## 0. 准备工作

1. 登录 [https://qy.baidu.com](https://qy.baidu.com)，在企业群界面点击右上角「机器人」→「添加机器人」→「创建机器人」。
2. 记下机器人在群内生成的 `Webhook` 地址，它只在创建时展示一次；稍后用于 cc-connect 出站发送消息。
3. 在「接收消息服务器」页面配置回调地址、Token 和 EncodingAESKey，启用「用户在群聊中@机器人消息」权限，并保存。

## 1. 配置回调

- **URL**：你的 cc-connect 进程需要有一个稳定可达的外部回调地址，例如 `https://your.domain/ruliu/callback`；HTTPS 可以由反向代理或企业网关终止，再转发到本地 `http://127.0.0.1:8082/ruliu/callback`。
- **Token**：任意字符串，用于 `signature=md5(rn+timestamp+token)` 校验，cc-connect 会在 HTTP 请求里重新计算并比较。
- **EncodingAESKey**：22 位 Base64 字符串；解码后得到 AES-128 ECB key，用于解密请求 body 中的密文字符串。

### 回调安全

签名只覆盖 `rn + timestamp + token`，不覆盖请求体中的密文。AES-ECB 也不提供完整性保护。请使用 HTTPS，并避免在网关访问日志中记录带签名的查询串。单次回调的请求体上限为 1 MiB，超限返回 HTTP 413。

适配器不会根据签名参数 `timestamp` 判断请求是否过期。它通过消息时间和 ID 限制重放。

- 如果事件带有有效的 `time`（秒或毫秒），适配器会丢弃当前进程启动前的旧消息，允许 2 秒的时间偏差。
- 如果消息带有可用的 ID，适配器会在 60 秒内过滤重复 ID。去重记录保存在内存中，重启后会清空。

因此，缺少时间或 ID 时，对应的检查会跳过。超过去重窗口的消息仍可能被重放。

### 接收 URL 验证

如流会向 `URL` 发起 `POST`，并在 query 参数里带上 `signature`/`timestamp`/`rn`/`echostr`。你的服务器必须：

1. `md5(rn + timestamp + token)`，和请求里的 `signature` 比对。
2. 校验通过后在 3s 内返回 `echostr` 内容（明文）。

## 2. 处理消息事件

当前仅支持群聊，不支持一对一私聊。适配器先读取 `groupid`，再尝试 `message.header.toid`。如果两者都没有提供有效的群 ID，适配器会记录 `WARN` 日志并丢弃消息。

只需订阅 `MESSAGE_RECEIVE` 事件即可：

1. 回调请求的原始 body 是一段密文字符串，先做 Base64URL 解码（末尾用 `=` 补齐），再用 `AES-128-ECB-PKCS7` 解密，得到 JSON。
2. 结构参考：
   ```json
   {
     "eventtype":"MESSAGE_RECEIVE",
     "agentid":123,
     "groupid":1609028,
     "message":{
       "header":{"fromuserid":"zhoumengqi","msgtype":"MIXED","messageid":166001},
       "body":[{"type":"AT","robotid":123},{"type":"TEXT","content":"hi"}]
     }
   }
   ```
3. 适配器按顺序提取 `TEXT.content` 和 `LINK.label`，跳过 `AT` 和空白项，用换行符拼接后发送给 Agent。
4. 如果没有可用文本，适配器返回 HTTP 200，忽略该消息。

## 3. 发送消息

通过创建机器人后生成的 `Webhook` URL 发 `POST`，示例：

```bash
curl -X POST 'https://openapi.im.baidu.com/your-ruliu-robot-webhook' \
  -H 'Content-Type:application/json' \
  -d '{
    "message":{
      "header":{
        "toid":[123456]
      },
      "body":[
        {"type":"TEXT","content":"hi, robot!"}
      ]
    }
  }'
```

常见字段：

- `message.header.toid`：目标群 ID 数组；数字类型必须是纯数字。
- `message.body`：按序包含 `TEXT`/`LINK`/`IMAGE` 等子对象；机器人会渲染文本和链接，图片仅支持 base64 字节（<1MB）。

## 4. cc-connect 配置参考

```toml
[[projects.platforms]]
type = "ruliu"
[projects.platforms.options]
webhook = "https://openapi.im.baidu.com/your-ruliu-robot-webhook"
token = "your-callback-token"
encoding_aes_key = "your-22-char-encoding-aes-key"
# port = "8082"
# callback_path = "/ruliu/callback"
# allow_from = "user1,user2"
# skip_signature_check = false
```

> ⚠️ **不安全，仅限本地调试。** `skip_signature_check` 默认为 `false`。设为 `true` 会跳过签名校验，缺少签名或签名错误的请求也会被接受。切勿在公网或生产环境启用。调试时仍需配置 Token 和 EncodingAESKey，消息仍需解密。

默认监听地址为 `:8082`，请用防火墙限制对该端口的直接访问。可将 `https://your-domain/ruliu/callback` 通过同机网关转发到 `http://127.0.0.1:8082/ruliu/callback`。

配置多个机器人时，请为每个机器人分配独立的端口和凭据。已有网关可以按各自的 `callback_path` 路由。只有需要共用一个对外端口且没有现成网关时，才需要[多机器人配置示例](../README.zh-CN.md#如流多机器人配置)中的可选代理。

## 5. 启动与验证

1. 启动 `cc-connect`，查看日志确认：`platform started project=xxx platform=ruliu`。
2. 在如流后台点击「保存接收服务器」，观察 `/ruliu/callback` 是否收到验证请求；正确返回 `echostr` 表示回调生效。
3. 在群内 @ 机器人发送消息，或使用 `/命令`，判断 cc-connect 是否收到并将结果投回。

## 6. 常见问题

- **需要公网吗？** 如流必须能访问回调 URL。可使用企业网关或公网 HTTPS 地址。
- **Token 泄露怎么办？** 令牌用于签名校验，建议与 `cc-connect` 中配置一致，并避免在日志或错误输出中直接打印原值。
- **为什么收到的 body 带多个 TEXT？** 如流把每段文本、@ 和链接都拆成对象；cc-connect 会跳过 `AT` 和空白占位，保留 `TEXT.content`，并把 `LINK.label` 作为可读文本拼回去。
- **如何避免重复通知？** 使用 `message.header.messageid` 去重；cc-connect 平台层会对短时间内重复消息做过滤。
