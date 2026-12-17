# Codex progress messages / Codex 进度消息

Codex commentary messages are opt-in and disabled by default (`commentary_messages = false`)
so existing behavior is unchanged after upgrading: pre-tool updates continue through
the normal thinking/progress-card behavior rather than sending separate messages.
To receive user-facing progress updates as standalone messages (even in quiet mode
or when thinking is hidden), enable them in the web admin's global display settings
or in the global or per-project TOML configuration:

```toml
[display]
commentary_messages = true
```

For a project override, use the same key under its `[projects.display]`.
Leaving `commentary_messages` unset or `false` does not suppress the final answer. Explicit
`partial_answer` and `final_answer` remain in the answer channel. When older
Codex versions omit phase data, text before a tool or approval can be reported
as progress. A turn can produce several updates; progress that precedes an
approval appears before the approval prompt.

In Feishu, tool and thinking logs remain in the progress card. If the card
cannot be created, those logs do not fall back to individual messages; the
final answer and any enabled standalone Codex commentary are separate.
Manual compression can show commentary when enabled; automatic compression is silent.
The final answer in history and relay responses does not include commentary.
Antigravity (`stream-json`) shares the same opt-in `commentary_messages` flag
(default `false`, preserving its legacy text behavior when disabled).

独立进度消息默认关闭（`commentary_messages = false`），升级后保持既有行为不变：工具调用前的进度仍沿用原有的思考/进度卡路径，不会额外发送独立消息。
如需开启独立进度消息（开启后 quiet 模式和隐藏思考下也会独立发送），可在管理界面的全局显示设置打开，
也可以在全局 `[display]` 或对应项目的 `[projects.display]` 设置
`commentary_messages = true`。关闭或保持默认不影响最终答案。旧版 Codex 没有阶段标记时，
工具调用或审批前的一段文本可能作为进度发送，每轮可能有多条更新。
飞书的思考与工具日志仍留在进度卡；建卡失败不会改为逐条发送这些日志。
开启后手动压缩可以发进度，自动压缩保持静默。最终历史正文和机器人间 relay 不包含进度。
Antigravity（`stream-json`）共用同一 opt-in 开关 `commentary_messages`（默认 `false`，未开启时保持原有文本行为）。
