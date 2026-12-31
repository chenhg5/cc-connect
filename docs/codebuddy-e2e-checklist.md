# CodeBuddy 适配器 · 飞书端到端手测清单

> 用途：替代 `TestCUJ_CodeBuddy_*` 的 Go 单元测试，由人工在飞书侧跑通关键用户旅程。
> 适配器代码已合入 `feature/codebuddy`。每次手测前先确认 cc-connect 已用含本适配器的二进制重启。

> 日志查看：`journalctl -u cc-connect -f`（服务以 systemd 运行，不要看 log 文件）。
> 每条用例都对照以下四段 Info 日志定位卡点：
> `codebuddy: sending user message` → `codebuddy: session established <sid>` → `codebuddy: permission response`（如有）→ `codebuddy: turn complete`
> 缺哪一段就定位到「没发 / 没建会话 / 权限没响应 / 回合没结束」。

## 环境前置

- [ ] cc-connect 已编译含 `codebuddy` agent（默认构建含全部 agent；确认未带 `no_codebuddy` 构建标签）
- [ ] `config.toml` 已配置 `codebuddy` 为可用 agent 且飞书 platform 正常连接
- [ ] 飞书账号已与 cc-connect 绑定，能收发消息

## 用例

### ① 新会话 + 纯文本

- [x] 飞书发「回复 OK」，收到正常回包
- [x] 日志出现 `sending user message` → `session established <sid>` → `turn complete`
- [x] 关联：用 `<sid>` 可在 transcript 目录 `~/.codebuddy/projects/.../<sid>.jsonl` 找到本次会话

### ② 工具审批 — allow

- [x] 飞书发「用 Bash 执行 `echo e2e-ok`」，弹出审批卡片
- [x] 同意审批后，最终回复含 `e2e-ok`
- [x] 日志：`permission response allowed=true`，且工具结果回流
- [x] 附加：「本次会话允许所有」场景通过（perm:allow_all 回调正常）

### ③ 工具审批 — deny

- [x] 同样发 Bash 指令，选择拒绝
- [x] 日志：`permission response allowed=false`
- [x] 回复把拒绝原因回传给 agent，工具未执行

### ④ 断开恢复（resume）

- [x] 发「记住：我的幸运数字是 42」
- [x] `/stop` 或断网重连后，开新轮问「我的幸运数字是多少」
- [x] 两次 `session established` 的 `<sid>` 一致（验证 resume 不漂移）
- [x] 回复带回 42（记忆跨 resume 保留）
- [x] 注：实际经 /list 卡片切换会话验证——两会话多次建立 sid 均不漂移，上下文保留（未走 42 流程）

### ⑤ 图片 / 文件

- [x] 飞书发一张图片（≥64x64），CB 通过 Read 路径识别，不超时
- [x] 日志：`sending user message` 的 `images=1`，随后 `turn complete` 正常
- [x] 飞书发一个文件，CB 通过 Read 路径读取内容
- [x] 日志：`sending user message` 的 `files=1`

### ⑥ 命令

- [x] `/model` 可切换/显示模型
- [x] `/mode` 可切换权限模式
- [x] `/compact` 可压缩上下文（日志出现 mid-turn compaction 事件，回合继续）
- [x] `/stop` 可停止当前会话

### ⑦ 多 Agent 协作（隔离与共存）

- [x] 前提：`config.toml` 已启用 ≥2 个 agent（如 `codebuddy` 与 `codex`/`claudecode`）
- [x] 在同一话题用 `/new` 开第二个会话，或在另一话题绑定另一个 agent
- [x] 两个会话分别向各自 agent 发消息，确认各自独立执行、互不串台（CodeBuddy 会话只驱动 CB 进程，其它 agent 会话只驱动对应进程）
- [x] `/list` 能看到两个会话及其 agent 归属
- [x] `/switch` 切换回原会话后上下文保留（对照 §④ resume 记忆 + CUJ-B3 history 保留）
- [x] 日志：每个 CodeBuddy 会话有独立的 `codebuddy: session established <sid>`，与其它 agent 的会话建立日志互不干扰
- [x] 注：经双 bot 并行验证——codex(bot1, s6, e81ec147) 与 codebuddy(bot2, s9, 01a17748) 同期各自执行、会话日志互不干扰；/list 归属与 /switch 上下文保留见 §④
- [x] 附加：CB 内部多 agent 协作（黑盒透传）——3 回合闭环（s9 x2 + s6 2m40s），会话级预授权即时放行 x3，图片经 206→GET 降级回传成功，无 error/control_request 卡死；WARN：slow agent send 2m40s+（长工具执行，慢而不卡）、drained stale events x2（残留事件清理生效）

## 失败排查速查

| 现象 | 看哪段日志 | 可能原因 |
|---|---|---|
| 飞书无回复 | 无 `sending user message` | 消息未路由到 agent / 会话未建立 |
| 卡在「思考中」 | 有 `sending` 无 `turn complete` | CB 未回 result（含随机 control_request 未响应 → 永久阻塞） |
| 工具不执行 | `allowed=true` 但无结果 | 路径/命令本身问题，看 CB transcript |
| resume 失忆 | 两次 `sid` 不同 | 不同 cwd 启动 / session 未落盘 |
| 图片超时 | `images=1` 但无 `turn complete` | 仍走了内联 base64（应已修）；或图片过小被拒识 |
