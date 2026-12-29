# 过程消息卡片流式化 + 停止按钮 设计（对抗审查修正版）

## 需求来源

用户在端到端验证中发现两个体验痛点：
1. **长时间执行飞书无消息，用户担心卡死**——过程消息现在延迟写卡（轮次结束才发），处理中无反馈。
2. **跑偏时无法及时停止**——必须记得 `/stop` 命令，无可点击入口。

目标：用户能看到**流式输出**（内容持续流入、数字跳动），并**随时点击停止**。

## 根因（已实证）

- 过程消息开启时，`flushBoundary`（`core/engine.go:6235`）的 `collector.Captures()` 分支把中间文本收进 collector，跳过 `streamPreview`——这是"处理中无消息"的直接原因。
- 飞书能力现成：cardkit-v1 流式（`engine.go:6630` 的 `StreamRichCardText`）、按钮回调（`card.action.trigger` → `cmd:/stop`，`engine.go:12058`）。

## 设计决策（经 codebase-design + 对抗审查）

### 决策 1：切独立 seam，不复用 streamPreview

seam 两侧存在真实变异（过程卡片要流式化、思考卡片必须不变），locality 优先，接受单 adapter（飞书）。过程卡片走自己的链路，`streamPreview` / `flushBoundary` 关闭路径 / `BuildRichCard` 一行不碰。底层 `createCardEntity`/`StreamRichCardText` 是 platform 层只读工具，两条路径共用但不改。

### 决策 2：停止按钮只放过程卡片（用户确认）

### 决策 3：超长封卡（用户确认）

接近 28KB 时封旧卡、开新卡，编号由 adapter 内部维护。

### 决策 4：回合开始即建卡 + 固定首条 + 静默处理（2026-12-17 修订）

**修订背景**：原懒启动方案下，无过程消息的回合没有卡片，也就没有停止按钮，用户无法感知任务进行中或随时停止。

**现行方案**：
- 用户主动发起的回合在 `Bind` 时即 eager `Start` 流式卡（不持 `state.mu`，网络 IO 在锁外）。
- 折叠面板第一条固定行由 adapter 渲染并随状态切换：运行中显示本地化「进行中」，结束后显示 Completed/Stopped/Failed/Silent 对应文案；之后才是追加的过程消息条目。
- 定时任务 / 自动消息 / goal continuation（cron/timer/heartbeat/synthetic）**不建过程卡**，保持不刷屏。
- 用户回合若最终判定静默（NO_REPLY）：`FinishSilent` 删除过程卡消息以保持静默；删除失败时降级为灰色「已结束（无答复）」卡。
- 已知代价：删除消息在飞书可能留下「撤回了一条消息」提示；接受此代价以换取静默回合无可见卡片。

### 决策 5：defer 兜底终结（对抗审查 P0-1 修正）

engine 事件循环有 4 处提前 return（stopCh `engine.go:6100`、发送失败 `:6124`、idle 超时 `:6137`、turn 超时 `:6152`）只调 `sp.discard()`。流式卡片必须用 `defer streamer.Finish(ctx, reason)` 覆盖全部 return 路径，`reason` 由各路径设置：
- stopCh（含点停止）→ `Stopped`（橙）
- 发送失败/idle/超时 → `Failed`（红）
- 正常完成 → `Completed`（绿）
- 静默 → `Silent`（灰）

### 决策 6：停止按钮携带 turn 标识（对抗审查 P0-3 修正）

`sessionKeyFromCardAction`（`feishu.go:4820`）只有 session key，无 turn ID。修正：按钮 `value` 携带 `session_key` + `turn_id`（引擎生成的单调递增 ID）。回调按 turn_id 定位 streamer，命中后立即置灰防重复点击；若 turn 已结束，回 toast「该任务已结束」而非误停别的会话。

## 架构

```
engine 过程消息路径（独立，不碰 streamPreview）
  └─ ProcessCardStreamer 接口（新 seam，仅飞书 adapter）
       └─ feishu adapter（内部自持：字节预算 / 封卡 / 编号 / 多卡状态）
            ├─ Start        cardkit-v1 卡片实体 + 停止按钮(value 带 turn_id)
            ├─ Append       流式追加；内部封卡/开卡/编号，调用方不可见
            └─ Finish       按 reason 定格全部卡片(绿/橙/红/灰)或禁用按钮
```

### 接口 `ProcessCardStreamer`（core/interfaces.go）

```go
type FinishReason int
const (
    FinishCompleted FinishReason = iota // 绿
    FinishStopped                       // 橙
    FinishFailed                        // 红
    FinishSilent                        // 灰（静默定格，不删卡）
)

// ProcessCardStreamer drives one turn's live card(s). Deliberately separate
// from streamPreview so the thinking-card path is untouched. The adapter owns
// byte budgeting, card sealing and sequential numbering — callers see only
// start / append / finish.
type ProcessCardStreamer interface {
    // Start creates the first card with a working header and a stop button
    // whose value carries session_key + turn_id. Called lazily on the first
    // intermediate segment, not at turn start.
    Start(ctx context.Context, replyCtx any, turnID, title, panelTitle string) error
    // Append streams one segment. Sealing/renumbering is internal. Returns an
    // error only on real failure; callers never manage multiple cards.
    Append(ctx context.Context, segment string) error
    // Finish finalizes ALL cards with the given reason. Called exactly once
    // via defer, covering every early-return path.
    Finish(ctx context.Context, reason FinishReason) error
}
```

**接口即测试面**：stub 记录 `Start/Append/Finish` 调用序列即可断言行为，不测卡片 JSON 内部。深度：调用方学 3 个方法 + 1 个 reason 枚举，即可驱动全部卡片行为（含封卡/编号/多卡），符合 codebase-design 的"深度是接口属性"。

### 生命周期

| 阶段 | 动作 | 用户所见 |
|---|---|---|
| 轮次开始 | 不建卡；`StartTyping` 表情反馈（已有） | 消息上挂 OnIt 表情 |
| 第一个中间文本 | `Start`（懒触发） | 蓝色「进行中」卡 + 停止按钮 |
| 后续中间文本 | `Append`（打字机，内部封卡/编号） | 内容流入，计数跳动 |
| 点停止 | 回调定位 turn → 置灰按钮 → 异步 `cmd:/stop` → stopCh → `Finish(Stopped)` | 橙色「已停止」 |
| 完成 | `defer Finish(Completed)` | 绿色「已完成」，按钮置灰 |
| 静默（无中间段） | 不 Start | 完全静默，和现在一致 |
| 静默（有中间段） | `Finish(Silent)` | 灰色「已结束（无答复）」 |
| 异常/idle/超时 | `Finish(Failed)` | 红色「已失败」 |

### 停止回调与竞态（对抗审查 P1-4 修正）

- `cmd:` 分支异步 dispatch（`feishu.go:1536`），先回 toast「正在停止」，不阻塞 3 秒回调。
- 命中 streamer 后立即置灰按钮（防止重复点击），杀进程异步进行。
- 竞态：用 `sync.Mutex` 保护"停止标志"，`Append` 检查标志后不再写入；`Finish(Stopped)` 用 `updateCardEntity`（`feishu.go:6247`）整卡替换 header 色 + disabled 按钮。
- 引擎侧：stopCh 路径设 `reason=Stopped`，`defer` 据此定格橙色。

### 降级（对抗审查 P1-6 修正）

流式 `Append/Finish` 报错时**不**回退到 `WriteProcessMessages` 整批发货（会重复且残留半卡），改为就地 `updateCardEntity` 补全内容并定格。接口层面明确：`ProcessCardStreamer` 与 `ProcessMessageWriter` **二选一**——平台实现了 Streamer 且开关开时走流式，否则走原 writer。

### 能力探测（对抗审查 P2-8 修正）

engine 用 type assertion 检查平台是否实现 `ProcessCardStarter`（Streamer 的建卡入口）；非飞书平台即使开关开了也不进流式分支，走原 writer。

## 隔离保证（硬约束）

1. 思考卡片 `streamPreview`/`BuildRichCard`/`flushBoundary` 关闭路径——零改动。
2. 开关关闭——行为零变化，原测试全绿。
3. `ProcessCardStreamer` 是新增接口，不改 `ProcessMessageWriter` 语义。

## 测试矩阵（TDD，先 Red 后 Green）

| 类别 | 测试 | 断言 |
|---|---|---|
| 正向 | Start→Append→Finish(Completed) | 调用序列正确，绿 |
| 反向 | 开关关闭 / 无 Streamer 能力 | 不 Start，走原 writer |
| 懒启动 | 无中间段的 NO_REPLY | 不 Start，完全静默 |
| 静默 | 有中间段 + NO_REPLY | Finish(Silent)，不删卡 |
| 停止 | 按钮回调 cmd:/stop | 按 turn_id 命中、置灰、Finish(Stopped) |
| 停止竞态 | 停止后 Append 并发 | 停止标志生效，不再写入 |
| 生命周期 | 4 处提前 return | 每处 defer Finish 的 reason 正确 |
| 边界 | 超 28KB 封卡 | adapter 内部开新卡、编号正确（调用方无感） |
| 降级 | Append/Finish 报错 | 就地补全，不调 WriteProcessMessages |
| 隔离 | 思考卡片 CUJ 回归 | `TestCUJ` 全绿，sp 路径不受影响 |

**CUJ**：发消息 → 看到流式卡追加 → 点停止 → 橙卡定格 → 无最终答复刷屏。

## 改动清单

- `core/interfaces.go`：新增 `ProcessCardStreamer` + `FinishReason`
- `core/process_message.go`：collector 持有 streamer，懒启动 + defer 终结
- `core/engine.go`：仅过程消息路径接线（4 处 return 设 reason），不动 sp
- `platform/feishu/process_message.go`：adapter + 停止按钮（value 带 turn_id）
- `platform/feishu/feishu.go`：复用 cardkit-v1 工具 + `cmd:/stop` 定位 turn
- 测试：`core/process_message_test.go`、`core/engine_process_message_test.go`、`platform/feishu/process_message_test.go`、`core/cuj_test.go`

## 风险与边界

- **静默可见灰卡**：这是"不删卡"的代价，已论证可接受（见决策 4）。
- **停止按钮 3 秒响应**：先回 toast，杀进程异步。
- **单 adapter seam**：有意识的 locality 取舍（见决策 1）。
- **竞态**：停止标志 + 互斥锁保护，需 race detector 验证（`go test -race ./core/`）。
- **机制性改动**：必须完整 TDD + 全量 + CUJ + race 才允许部署。

## 不做的

- 不改思考卡片任何行为。
- 不改全局 stream preview 配置。
- 不删任何已发出的卡片（避免"撤回"提示）。
- 未通过全部测试与用户确认前，不动已部署的 `5c30ef34`。
