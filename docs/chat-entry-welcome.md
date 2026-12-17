# Private chat onboarding

Feishu/Lark and WeCom smart-bot WebSocket mode introduce the bot when an authorized user opens its private chat. The introduction names the project, links to `/help` and `/new`, and explains session access and shared working directories. It does not start an agent or wait for a model response. Ordinary messages do not trigger this feature, and joining a group does not broadcast a welcome.

In `[projects.platforms.options]`:

```toml
welcome_enabled = true # default; false disables automatic introductions
welcome_message = ""   # empty uses the project's language; custom text replaces it
```

Feishu/Lark requires the `im.chat.access_event.bot_p2p_chat_entered_v1` subscription. `group_only` and `allow_from` still apply. As with ordinary private messages, `allow_chat` remains a group-only filter. WeCom WS handles `enter_chat` with the original request ID and the dedicated welcome response, within a four-second local budget. This feature does not add `enter_chat` support to WeCom application/XML mode.

cc-connect reserves one automatic introduction attempt per project, platform, chat and authenticated user in `welcome_seen` alongside session metadata. It creates no transcript and does not reset with `/new`. Reservations survive normal restarts when session persistence is enabled. A failed or uncertain send is not automatically retried, to avoid duplicate introductions; users can request the normal greeting with `/start`. With persistence disabled, reservations last only for that process. Disabling this feature does not delete existing reservations.

A busy adapter, WeCom socket writer or exhausted outbound quota can cause a welcome attempt to be skipped within its short protocol deadline. Normal message and permission handling are unaffected; welcome callbacks never wait for an ACK in the socket's ACK-reading loop. Real accounts must have the corresponding event permissions enabled; local protocol tests do not prove that a particular deployment receives the platform event.

When several projects share one Feishu application, each admitted project may introduce itself once. Disable automatic welcome on the entries that should remain silent.
