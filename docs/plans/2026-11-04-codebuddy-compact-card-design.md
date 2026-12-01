# CodeBuddy /compact 摘要折叠卡片 设计稿

日期：2026-11-04
状态：已评审（2026-11-04，云鹏拍板三项开放问题）
关联：issue #145（会话损坏无恢复手段，本设计不解决但共享「摘要可查」的土壤）

## 1. 背景与问题

- 引擎对 /compact 的处理对所有 agent 一致：发送字面量 "/compact" → 排空事件流 → 正文文本非空则原样回复，为空则回 MsgCompressDone 短句（core/engine.go cmdCompress / processCompressEvents）。
- Claude Code 的 /compact 只发 subtype:"compact" 的 result 通知、无正文 → 用户看到「上下文已压缩」。
- CodeBuddy 的 /compact 额外把完整压缩摘要（<conversation_history_summary>）作为正文文本流式输出 → 群聊场景整段摘要糊屏。
- 根源是 CLI 产品行为差异，不是桥接 bug；但刷屏在群聊场景体验差，且两 agent 体验不一致。

## 2. 目标 / 非目标

**目标**
1. 支持折叠卡片的平台上，CodeBuddy /compact 的摘要收进折叠面板，折叠态一行不刷屏，展开看全文。
2. 两个 agent 的 /compact 首屏体验一致（都是一行确认 + 按需展开）。
3. 不破坏 auto-compact 静默语义与其他 agent 行为。

**非目标**
- 不改 CLI 本体行为（CB 上游问题不在此修）。
- 不做「展开态转 /history 查询」等新入口（后续可选）。
- 不处理无卡片平台的摘要展示变更（维持现状原样文本）。

## 3. 方案

### 3.1 识别：不碰 agent 名，走事件语义

core 不得硬编码 agent 名（项目规则）。压缩摘要本质是一种**事件语义**而非 agent 属性，方案：

- core.Event 增加可选标记：Event.Kind = EventKindCompressSummary（新增常量）。
- codebuddy 适配器：在压缩命令触发的回合内，把正文文本事件标记为该 Kind（codebuddy/session.go 已有 isCompactionResult 识别点，标记逻辑放同一路径）。
- claudecode 适配器：零改动（它本来就无正文）。
- 其他适配器：零改动（无标记 → 引擎走原逻辑）。

备选方案（已否决）：ContextCompressor 接口加 bool 方法让 agent 声明「我的摘要是正文」——把渲染策略塞进 agent 声明，粒度粗且 core 仍需按布尔分叉渲染；事件 Kind 是数据流内自描述，core 渲染只看 Kind。

### 3.2 渲染：卡片平台折叠卡，其他平台维持现状

- 引擎 processCompressEvents 收到 EventKindCompressSummary 文本时不再拼进 textParts，改存 summaryText。
- 回复时：
  - 平台实现 CardSender 且支持折叠面板（复用现有能力检测，与进度卡同款判断）→ 渲染折叠卡片发送。
  - 否则 → 维持现状：summaryText 原样发送（无卡片平台用户无感）。
- 纯文本无卡片路径下 CC 行为完全不变（无 summaryText → MsgCompressDone）。

### 3.3 卡片结构

复用进度卡的 collapsible_panel DSL（飞书已验证的渲染链路）：

- 折叠态标题：i18n 文案 + token 数「上下文已压缩 · 128k → 45k」（5 语言全量补齐）。token 数据：压缩前取会话最近一次 usage（interactive state 已记录），压缩后取本回合 result 事件 usage。两值任一缺失则退化为不带数字的短标题。
- 展开态：完整摘要文本。
- 长度护栏：摘要超过飞书卡片单元素上限（约 30KB JSON 总量）时截断，尾部追加「…摘要过长已截断，完整内容见 /history」。

### 3.4 auto-compact：同样发折叠卡

- 已评审决议：auto-compact 也发折叠卡，保持「压缩发生过」的可见性（静默会让用户疑惑上下文为何变小）。
- 实现路径：mid-turn compaction 识别点（isCompactionResult）之后到达的摘要正文文本同样标记 Kind 并路由到卡片；与显式 /compact 共用渲染函数。
- 待验证假设：CB 在 auto 路径下摘要文本与 compaction result 事件的先后关联方式，实现前用探针确认；若 auto 路径摘要文本不可区分，降级方案是 auto 只发短标题卡（无正文）。

## 4. 涉及文件

- core/engine.go：processCompressEvents 的 summaryText 路由 + 卡片渲染分支
- core/event.go（或 Event 定义所在）：新增 EventKindCompressSummary
- agent/codebuddy/session.go：压缩回合内标记正文文本事件
- platform/feishu/（卡片 DSL 所在）：折叠卡片构造（大概率复用现有函数，仅传参）
- core/i18n.go：新增文案，EN/ZH/ZH-TW/JA/ES 全量
- 测试：core 单测（summaryText 路由、无卡片回退）、feishu 卡片结构断言、CUJ：发消息×3 → /compact → 断言用户看到折叠卡而非全文（core/cuj_test.go）

## 5. 已决议（2026-11-04 评审）

1. 折叠态标题**带 token 数**（128k → 45k 形式）。
2. auto-compact **也发折叠卡**（3.4 节已更新）。
3. 无卡片平台**维持原样文本**，不改短句。

## 6. 风险

- CB 未来 CLI 版本可能改变摘要输出形态（正文文本 → 纯 result 通知），标记逻辑需跟随；已有 CB_NATIVE_INTEGRATION 探针先例，可加断言。
- auto 路径摘要关联方式未实证（见 3.4 待验证假设），实现排期第一项就是探针验证。
- 飞书 collapsible_panel 在旧客户端的兼容性：进度卡已在线上验证过，风险低。


## 7. 实施与生产复盘（2026-11-04 晚）

- 首版部署后生产即触发飞书 230099（卡片内容被拒，ErrMsg invalid padding）：18k rune 截断未计入 JSON 转义膨胀。已回滚后按 review 意见 TDD 重做。
- 修复（commit 见 git log）：① token 口径统一为 input+cc+cr 求和（promptSize）；② sawCompaction 回合开始即重置，杜绝异常退出泄漏导致的假卡片；③ 卡片发送失败降级为纯文本摘要，不再静默丢内容；④ 引擎内自动压缩也发折叠卡且带摘要正文；⑤ before 快照移到 Send 之前，消除竞态；⑥ 摘要正文按 marshal 后字节数二分收缩（预算 20000B，含截断后缀），不再依赖 rune 计数。
- 教训：飞书卡片载荷按字节计且转义可翻倍，任何 rune 截断都必须以 marshal 后字节复检；卡片发送必须有文本降级，否则失败即丢回复。

## 8. 追加决策（2026-11-04）：截断改分片

用户判断：生产摘要大部分超单卡预算，截断仍丢信息。改为**分多个卡片顺序输出**：
- splitCompactionBody 按 marshal 后字节预算（20000B）最大适配切分，零丢失（各段拼接 = 原文）。
- 多卡时标题统一编号 (i/n)，首卡带 token 数；卡片按序发送（经 outgoing 限速保持顺序）。
- 某卡发送失败时，仅将**未发送的剩余段**降级为纯文本，已发出的卡不重复。
- MsgCompactionTruncated 随截断逻辑一并移除（不再有截断）。
