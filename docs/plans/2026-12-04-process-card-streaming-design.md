# 过程消息卡片流式化 + 停止按钮 设计

## 需求来源

用户在端到端验证中发现两个体验痛点：
1. **长时间执行时飞书无任何消息，用户担心卡死**——过程消息现在是延迟写卡（轮次结束才一次性发），处理中用户看不到任何反馈。
2. **跑偏时无法及时停止**——用户必须记得 `/stop` 命令，没有可点击的入口。

目标：用户能看到**流式输出**（内容持续流入、数字跳动），并**随时点击停止**。

## 根因分析（已实证）

- 过程消息功能开启时，`flushBoundary`（`core/engine.go:6235`）的 `collector.Captures()` 分支把中间文本全部收进 collector，跳过 `streamPreview`——这正是"长时间无消息"的直接原因。之前 grill 修正为避免刷屏关掉了流式预览，却没有补新的流式反馈。
- 但飞书官方能力都现成：
  - **流式输出**：cardkit-v1 卡片实体 + `StreamRichCardText`（打字机）。思考卡片已用（`engine.go:6630`）。
  - **停止按钮**：`card.action.trigger` 按钮回调 → 现有 `cmd:/stop` → `executeCardAction "/stop"`（`engine.go:12058`）。

## 设计决策（经 codebase-design 审查）

### 决策 1：切独立 seam，不复用 streamPreview

`codebase-design` 原则四指出 "one adapter means a hypothetical seam"。但此处 seam 两侧存在**真实变异**：过程卡片要流式化，思考卡片必须保持不变。这是 locality 优先的有意识选择——接受单 adapter（飞书），换取"思考卡片零改动"的隔离性。

- 过程卡片走**自己的完整链路**，engine 的 `streamPreview`、`flushBoundary` 关闭路径、`BuildRichCard` 一行不碰。
- 底层 `createCardEntity` / `StreamRichCardText` 是 platform 层只读工具函数，两条路径都可调用，但不改其实现。
- 唯一新增接口：`ProcessCardStreamer`（`core/interfaces.go`），仅飞书实现。

### 决策 2：停止按钮只放过程卡片

用户明确要求不影响思考卡片。停止按钮仅渲染在过程卡片上。

### 决策 3：超长封卡策略

接近 28KB 预算时封住旧卡（停止更新、按钮置灰）、新建第 2 张卡（header 序号递增）。沿用现有 `splitByByteBudget` 的字节预算语义，从"预拆"改为"运行时封卡"。

## 架构

```
engine 过程消息路径（独立，不碰 streamPreview）
  └─ ProcessCardStreamer 接口（新 seam，仅飞书 adapter）
       └─ feishu adapter
            ├─ createCardEntity        cardkit-v1 卡片实体
            ├─ Append                  StreamRichCardText（打字机）
            ├─ StopButton              card.action.trigger → cmd:/stop（复用现有命令）
            └─ Finish/Abort            定格绿/橙 或 DeleteMessage（静默）
```

### 接口 `ProcessCardStreamer`（core/interfaces.go）

```go
// ProcessCardStreamer drives a live streaming card for one turn's
// intermediate messages. It is deliberately separate from streamPreview
// so the thinking-card path is untouched. Implementations own the card's
// lifecycle from creation to finalization.
type ProcessCardStreamer interface {
    // Start creates the card entity with a "working" header and a stop
    // button (action=cmd:/stop). Must be called once per turn.
    Start(ctx context.Context, replyCtx any, title, panelTitle string) error
    // Append streams one new segment into the card (typewriter). Returns
    // false when the card hit its byte budget and was sealed; the caller
    // must Start a new card and continue appending there.
    Append(ctx context.Context, segment string) (sealed bool, err error)
    // Finish finalizes the card as "completed" (green) and disables the
    // stop button.
    Finish(ctx context.Context) error
    // Abort removes the card with no trace (NO_REPLY silent turn).
    Abort(ctx context.Context) error
}
```

**接口即测试面**：调用方与测试跨同一个 seam。stub 实现记录调用序列即可断言行为，不需要测试卡片 JSON 内部。

### 生命周期

| 阶段 | 动作 | 用户所见 |
|---|---|---|
| 轮次开始（开关开） | `Start` | 蓝色「进行中」卡片 + 停止按钮 |
| 收到中间文本 | `Append`（打字机） | 内容持续流入，计数 `(1)→(2)` 跳动 |
| 超 28KB | `Append` 返回 `sealed` | 旧卡定格、开新卡（序号 2） |
| 点停止 | `cmd:/stop` → 杀进程 → `Finish`(stopped) | 橙色「已停止」，按钮置灰 |
| 轮次完成 | `Finish` | 绿色「已完成」，按钮置灰 |
| NO_REPLY | `Abort`（DeleteMessage） | 卡片无痕消失 |

### 停止按钮回调

复用现有 `onCardAction`（`feishu.go:1052`）的 `cmd:/stop` 前缀路由。按钮 `action` 值为 `cmd:/stop`，点击后走 `executeCardAction "/stop"` 杀 agent 进程（保留 AgentSessionID 以便 `--resume`）。回调须在 3 秒内响应：先回 toast「正在停止」，杀进程异步进行。

### 隔离保证（硬约束）

1. 思考卡片的 `streamPreview` / `BuildRichCard` / `flushBoundary` 关闭路径——**零改动**。
2. 过程消息开关关闭时——行为零变化，所有原测试全绿。
3. 不改 `core/interfaces.go` 以外的既有接口；`ProcessCardStreamer` 是新增 interface，不是改 `ProcessMessageWriter`。

## 测试矩阵（TDD）

先 Red 后 Green，每个测试对应一个行为：

| 类别 | 测试 | 断言 |
|---|---|---|
| 正向 | Start→Append→Finish | 调用序列正确，卡片定格绿 |
| 反向 | 开关关闭 | 不创建 streamer，走原延迟写卡 |
| 静默 | NO_REPLY → Abort | 调 Abort 而非 Finish，卡片删除 |
| 停止 | 按钮回调 cmd:/stop | 触发 stop，卡片定格橙 |
| 边界 | Append 超预算返回 sealed | 调用方 Start 新卡继续 |
| 隔离 | 思考卡片回归 | `TestCUJ` 全绿，sp 路径不受影响 |
| 异常 | Append/Finish 报错 | 降级到原延迟写卡，不丢内容 |

**CUJ**（用户视角，≥3 动作）：发消息 → 看到流式卡片追加 → 点停止 → 卡片定格橙色 → 最终无答复刷屏。

## 改动清单

- `core/interfaces.go`：新增 `ProcessCardStreamer`
- `core/process_message.go`：collector 持有 streamer，生命周期驱动（Start/Append/Finish/Abort）
- `core/engine.go`：仅过程消息路径接线（不动 sp 代码）
- `platform/feishu/process_message.go`：adapter 实现 + 停止按钮渲染
- `platform/feishu/feishu.go`：只读复用 cardkit-v1 工具，可能加 `StartProcessCard`
- 测试：`core/process_message_test.go`、`core/engine_process_message_test.go`、`platform/feishu/process_message_test.go`、`core/cuj_test.go`

## 风险与边界

- **停止按钮 3 秒响应**：先回 toast，杀进程异步，避免超时。
- **`cmd:/stop` 授权校验**：已有 `allow_from` 过滤（`feishu.go:1085`），按钮点击同样受限——符合预期。
- **单 adapter seam**：这是有意识的设计取舍（locality 优先）。第二个平台若要流式过程卡片，需另行实现 adapter。
- **卡片字节预算**：封卡后旧卡不可再追加，新卡独立计数；静默删除要删所有卡片。
- **机制性改动风险**：这是对稳定方案的改动，必须完整 TDD + 全量 `go test ./...` + `go test ./core/ -run TestCUJ`。

## 不做的

- 不改思考卡片任何行为（流式、样式、按钮都不加）。
- 不改全局 stream preview 配置。
- 不动已部署的 `5c30ef34` 功能，直到本方案实现并通过全部测试、用户确认部署。
