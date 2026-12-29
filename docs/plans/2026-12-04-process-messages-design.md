# 方案：飞书「过程消息」折叠卡片

## 需求来源

`docs/plans/2026-12-04-process-messages-requirement.md`

一句话：每轮对话，飞书上只出现「默认折叠、内容全留、超容量拆多张的过程消息卡片」+「一条最终回复（太长仍按现状拆多条、仅末条带 footer）」。处理中安静不刷屏。

## 设计词汇（codebase-design）

用统一的语言描述本方案，避免歧义：

- **模块（module）**：有接口和实现的东西。这里新增一个深模块 `ProcessMessageCollector`。
- **接口（interface）**：调用者必须知道的全部——方法签名，以及顺序约束、错误模式、配置。
- **接缝（seam）**：可以改行为而不用改那个地方的位置。本方案有两个接缝：对 core 的 `intermediateBoundary` 闭包，对平台的 `ProcessMessageWriter` capability 接口。
- **适配器（adapter）**：坐在接缝上满足接口的具体实现。这里有两个：飞书的折叠卡片实现，和"保持原行为"的默认实现。
- **深度（depth）**：调用者每学一个接口能换来的行为量。目标是把字节预算、编号、渲染、降级全藏在一个接口后面。
- **局部性（locality）**：变化和 bug 集中在一处，而不是散到 N 个调用点。

## 执行规范：TDD（测试驱动，红-绿-重构）

所有实现严格按 TDD 顺序，禁止"先写实现再补测试"：

1. **Red**：先写测试，断言目标行为；运行确认它**失败**（失败原因必须是功能缺失，不是编译错误）。
2. **Green**：写最小实现让测试通过，不做超出测试范围的行为。
3. **Refactor**：在测试全绿的前提下重构，保持测试持续通过。

分层落地：

- **模块级**（collector、config、飞书适配器）：每个模块自己的单测先 Red 再 Green。模块接口签名先冻结（写进 prompt），测试针对接口写。
- **集成级**（engine）：先写"开关关闭零变化"探针测试和折叠行为测试（Red，此时折叠分支不存在→失败），再改 engine（Green）。
- **回归基线**：改动前先跑 `go test ./...` 存档；基线测试（最终答复拆分、静默无卡片）先提交，它们本就通过，作为"改动前后一致"的锚点。

TDD 与硬约束的关系：开关关闭时行为零变化靠"探针测试先 Red（断言折叠分支调用为 0）——但旧代码没有折叠分支，所以探针在旧代码上也应通过"。这类测试属于**回归锚点**，不遵循 Red-first，需在文档中标注例外；其余功能测试一律 Red-first。

## 硬约束（最高优先级，覆盖一切）

**开关关闭（`process_messages=false`，即默认状态）时，所有程序行为逻辑必须与改动前完全一致，所有原有测试用例必须全绿。**

这是安全网，优先级高于方案里其它一切设计：

- 折叠路径的每一处改动，都必须包在 `collector.Captures()`（或等价的开关判断）之后；开关关闭时这些分支**一行都不能执行**。
- 默认适配器就是"原行为"本身——它不是一个"简化版"，而是逐字保留的现有逻辑。
- 不允许"顺手重构"任何共享代码路径（`fullResponse` 解析、`sp` 预览、`segmentStart`/`silent*` 语义、`sendChunksWithStatusFooter`）——折叠逻辑只能做加法式分支，不能改既有分支的行为。
- 验收标准：`go test ./...` 全绿，且**改动前后用同一份测试集合对比，结果一致**；新增测试只验证开关打开时的行为。

## 核心机制：延迟写卡

**不在事件处理过程中写卡片。** 事件期只收集文本、完全不动 `textParts / segmentStart / silentHold / silentBoundary / pendingSilentSegment` 的语义；等这一轮彻底结束、确认不是静默回复后，再一次性把收集到的中间文本按字节预算拆成 N 张折叠卡片发出。

| 硬冲突 | 延迟写卡如何解开 |
|---|---|
| NO_REPLY 静默判定在末尾，实时写卡会留下可见卡片（删卡又显示"撤回了一条消息"） | 静默判定完成后才写；静默时卡片从未发出 |
| `toolCount>0 && segmentStart>0` 分支只发最后一段，推进 `segmentStart` 会丢整段最终答复 | 收集时不推进 `segmentStart`，该分支不命中，最终答复走完整路径原样拆分 |
| 卡片标题发出后不可改，流式期算不出总数 N | 内容已全知，先算 N 再发，标题天然正确 |

## 深模块设计

### 模块 1：`intermediateBoundary`（core 内部接缝，函数闭包）

event loop 开头定义一次，5 个 flush 点统一调用它，**决策只在这里做一次**：

```go
// 构造期一次性决定用哪个适配器，不在每个 flush 点判断平台。
flushBoundary := func(previewActive bool) {
    segment := strings.Join(textParts[collectedStart:], "")
    if collector.Captures() {
        collector.Collect(segment) // 飞书：缓冲；不动 segmentStart
        collectedStart = len(textParts)
        return
    }
    // 默认适配器：原逻辑不变
    if previewActive { sp.freeze(); sp.detachPreview() }
    else if segment != "" { /* sendWorkspace 分块 */ }
    segmentStart = len(textParts)
    silentHold = false
}
```

- **接口**：`flushBoundary(previewActive bool)` —— 1 个参数、void 返回。调用者不需知道是否启用了本功能、平台是谁、怎么拆分。
- **实现隐藏**：是否捕获、要不要 freeze/detach、segmentStart 是否推进。
- **删除测试**：删掉 `collector.Captures()` 分支即恢复原逻辑，复杂性不会散回 5 个调用点——本模块 earns its keep。

### 模块 2：`ProcessMessageCollector`（core 内的深模块）

接口（对 engine 的全部契约）：

```go
Captures() bool                                   // 本轮是否由本模块接管（供 boundary 判断）
Collect(segment string)                           // 收集中间文本（可多次）
Finish(ctx, replyCtx, title string) error         // 轮末、非静默时调用一次，实现负责拆分/编号/降级
Abort()                                           // 静默/取消/queued/hookRejected 时丢弃
```

- **深度**：`Collect` 只是累积；`Finish` 一个调用背后藏着字节预算拆分、i/N 编号、折叠卡片构建、失败降级——全在适配器实现里，不在 core。
- **局部性**：所有"过程消息"行为集中在这个模块和它的适配器里，不散在 engine 各处。
- **依赖注入**：构造时接收 platform、renderer、send 函数，不自己创建（符合 DEEPENING.md「accept dependencies, don't create them」）。

### 模块 3：`ProcessMessageWriter`（core/interfaces.go 的 capability 接口，外部接缝）

```go
type ProcessMessageWriter interface {
    WriteProcessMessages(ctx context.Context, replyCtx any, entries []string, title string) error
}
```

- 符合仓库规范：`core/interfaces.go` 定义可选能力接口，平台选择实现；core 用类型断言探测，**不写 `if p.Name()=="feishu"`**（AGENTS.md 规则 1、2）。
- 只有飞书实现它。Discord 不实现 → 走默认适配器（原行为），天然满足"限定飞书、不给 Discord 启用"。
- **两个适配器 = 真接缝**：飞书（折叠卡片）+ 默认（原行为），不是假接缝。

## 与仓库架构规范的对齐

- **依赖方向**：接口定义在 `core/`，实现在 `platform/feishu/`，core 不 import platform（AGENTS.md 架构图）。
- **i18n**：标题「过程消息」通过 `core/i18n.go` 新增 `MsgKey` 提供（EN/ZH/ZH-TW/JA/ES 五种语言），由 engine 传给 `Finish` 的 `title` 参数；飞书实现只负责拼 `i/N`，不硬编码中文（AGENTS.md 规则 7）。
- **错误处理**：所有错误用 `fmt.Errorf(...: %w, err)` 包装；`slog.Warn/Error` 记录；不静默吞错（规则 5）。
- **并发安全**：collector 的 buffer 由 event loop 单 goroutine 访问，与现有 `textParts` 同模型；若跨 goroutine 则用 `sync.Mutex`（规则 6）。
- **配置**：`[display] process_messages`（默认 false，可选指针），走 `config/config.go` 的 `EffectiveXxx` 模式 + `cmd/cc-connect/main.go` 两处接线（规则 3）。层级：全局 `[display]` 与项目级 `[[projects].display]` 均可设，优先级 **project > global > false**（`EffectiveProcessMessages`，`config/config.go:1029`）——按项目（bot）可单独开关。
- **测试**：接口即测试面——在 `Collect/Finish/Abort` 上测，不测内部 buffer；CUJ 在 `core/cuj_test.go` 断言用户侧看到的消息（AGENTS.md Testing）。

### Web 配置入口与"不覆盖"机制（实现后补充）

Web 设置页可读写该开关，改动覆盖 6 处链路（漏一处就会出现"界面显示已保存但文件没变"）：

1. `config/config.go` 的 `GetGlobalSettings()` 返回 `process_messages`（nil → false）；
2. `GlobalSettingsUpdate` 结构加 `ProcessMessages *bool`；
3. `SaveGlobalSettings()` 里 `if u.ProcessMessages != nil { cfg.Display.ProcessMessages = ... }`；
4. `config/document_settings.go` 的 `globalSettingsEdits()` 里 `add("display","process_messages",...)`；
5. `cmd/cc-connect/main.go` 的 `SetSaveGlobalSettings` 闭包解析 `updates["process_messages"]`；
6. 前端 `web/src/api/settings.ts` 接口 + `GlobalSettings.tsx` 的 state/load/save/Toggle + 七种语言 i18n。

**为什么保存别的设置不会覆盖本开关**：保存走字段级 edits 机制（`globalSettingsEdits` 生成 `documentEdit`，`saveSettingsDocument` 以原始 TOML 字节为基底只应用这些 edit）。`process_messages` 只有用户显式在 Web 上改时才进入 edits；保存其它字段时它不进 edits，原文件里该行（含注释）原样保留。`config/document_settings_test.go` 有两个专门测试：`TestSaveGlobalSettingsPreservesProcessMessagesAndOtherSettings`（只保存 thinking_messages，断言 `process_messages = true # pm note` 整行含注释不变）与 `TestSaveGlobalSettingsUpdatesProcessMessagesAndPreservesSettings`（正向保存 false 且其它行不变）。

前端提示文案须与实际门槛一致：启用条件是 `card_mode != "rich"`（默认 legacy 即满足，`engine.go:6026`），**与 `progress_style` 无关**——七种语言 hint 均据此撰写。

## 用户已拍板 / 已定决策

1. **处理中提示**：用现成的 `instant_reply` + `done_emoji`，不发新预览消息（`feishu.go:453-465`）。
2. **`card_mode=rich` 不启用**：rich 已把整轮聚合到一张卡（`engine.go:6192-6193`），避免重复。
3. **标题 `i/N` 放卡片 header（`plain_text`）**：延迟写卡时 N 已知；header 是飞书原生结构、消息流里最醒目；不属于 body elements，避开 `element_id` 约束（≤20 字符、字母开头、仅字母数字下划线）。
4. **开关默认关闭**：遵循项目惯例，用户显式开启。

## 飞书规范约束（藏在飞书适配器实现里）

- **单卡 30KB 上限**，项目按 `maxRichCardJSONBytes=28000` 设防（`feishu.go:8094`）。中文 UTF-8 3 字节/字，JSON 转义膨胀。**发送前按字节预算预拆**，不等 230099/11310 报错补救。
- **折叠面板**：`expanded:false`，`collapsible_panel`（`progress_card_entity.go:151-173`）。每张卡一个面板。
- **富文本**：markdown 支持标题/列表/代码块/加粗/链接/引用/表格，纯文本与富文本可混排；`<`/`>`/`&`/`*`/`~` 按 `sanitizeCardMarkdownForCard` 转义；软换行用硬换行 `\n`。
- **组件上限**：5 表格、5 层嵌套。
- **原文保真**：收集阶段存原文，不只存 `inlineCodeText`（`feishu.go:5624-5626`）清洗后的展示文本。

## grill 修正（第二轮，已同意）

三个致命/验证问题，修正如下：

1. **`fullResponse` 重复问题（致命）**：`engine.go:6842-6844` 在 `tool_messages=false` 且 `segmentStart==0` 时把 `fullResponse` 强制设为全部 `textParts`。折叠轮次正是"不动 segmentStart"，会撞上这条，导致中间文本被重复塞回最终答复。
   - **修法**：在 `fullResponse` 解析链里，当 `collector.Captures()` 为真时跳过 `6842-6844` 的兜底赋值，让 `fullResponse` 保持 `event.Content`（agent 最终段）。非折叠轮次不受影响。
   - **测试**：中间文本 + 最终答复同轮，断言最终答复不含中间文本。
2. **stream preview 仍在刷屏（体验落空）**：`engine.go:6632-6634` 的 `sp.appendText` 在 `stream_preview.enabled=true` 时实时发预览消息，正是要消除的刷屏源。方案原文字只说"不发新预览"，漏了关掉现有预览。
   - **修法**：折叠模式启用时，本轮禁用 stream preview（令 `sp.canPreview()` 返回 false），不改全局配置；rich 模式本就不启用本功能（`engine.go:6193`），二者不冲突。
   - **测试**：折叠模式下 `SendPreviewStart` 调用次数为 0。
3. **默认适配器接缝未验证**：方案声称两个适配器构成真接缝，但默认适配器（原行为）没测过独立性。
   - **修法**：用"不实现 `ProcessMessageWriter` 的 stub 平台"跑多 thinking 任务，断言行为与改动前完全一致（回归）。

## 该做 / 不该做

**该做**
- boundary 闭包统一 5 个 flush 点；collector 用独立 `collectedStart` 游标，不动 `segmentStart`。
- `isSilent` 判定完成（`engine.go:6974-6984`）且 `!isSilent` 后才 `Finish`。
- 静默/取消/queued/hookRejected 时 `Abort()`；`channelClosed`（`engine.go:7498-7559`）补 `Finish`/`Abort`。
- queued 分支（约 `7301-7430`）重置块补 `silentBoundary/pendingSilentSegment/silentHold`。
- 飞书 `WriteProcessMessages`：按字节预算拆 N 段、header「过程消息 i/N」、失败降级转普通消息（保证不丢）。
- 最终答复完全保留 `sendChunksWithStatusFooter`（`engine.go:9295-9322`），仅末条带 footer。

**不该做**
- 不实时 append 进 `compactProgressWriter`（单 handle、`maxEntries=10` 只留尾、`trimCompactProgressText` 只留尾 3800 字——三处都丢内容）。
- 不为收文本而推进 `segmentStart`（会丢最终答复）。
- 不把字节预算 / 飞书卡片知识放进 core（保持 nucleus 纯净）。
- 不用 230099 失败触发拆分（事后补救成本高、面板复位）。
- 不给 Discord 启用；不删 `sp.finish` 路径。

## 可测试性与验证设计

从可验证角度，先明确"用什么测"，再定义"测什么"。有三条用户可见的保证用现有 CUJ 手段（`p.getSent()`）**抓不到**，必须先建接缝。

### 测试接缝（先建，否则无法验证）

1. **`ProcessMessageWriter` 的测试替身**（core 测试，实现该 capability 接口）：把 `WriteProcessMessages(ctx, replyCtx, entries, title)` 的入参原样记录。飞书卡片走 `SendPreviewStart`/`BuildRichCard`，不经过 `p.Send`，所以 `getSent()` 抓不到卡片内容——必须用这个替身断言 i/N、entries 完整性、调用次数。
2. **飞书适配器内部接缝 `splitByByteBudget(entries) [][]string`**（私有方法，只为自身测试）：拆分后拼接必须等于原始 entries。这是"一条不丢"的可执行判定，不暴露到外部接口。
3. **现有行为的回归基线**：`sendChunksWithStatusFooter`（长答复拆多条、仅末条带 footer）是必须保持的现状。改动前先确认已有测试锁定该行为；没有就补一个"锁定现状"的测试**在改动前提交**（AGENTS.md 规则：回归测试要能区分前后）。

### 测什么（接口即测试面，断言可观察结果）

| 保证 | 在哪测 | 断言 |
|---|---|---|
| 收集不推进 `segmentStart` | engine 单测 | 收集前后 `segmentStart` 不变（通过后续发送行为间接断言，不读内部结构） |
| 折叠轮次最终答复不含中间文本 | engine 单测 | 折叠模式下 `fullResponse` == `event.Content`，断言发出的最终答复不含中间文本（Q1） |
| 折叠模式无实时预览 | engine 单测 | 折叠模式下 `SendPreviewStart` 调用次数为 0（Q2） |
| 默认适配器行为不变 | engine 回归测试 | 不实现 `ProcessMessageWriter` 的 stub 平台，行为与改动前一致（Q3） |
| **开关关闭零变化**（硬约束） | 全量回归 | `go test ./...` 改动前后全绿且结果一致；折叠分支在开关关闭时执行次数为 0（用探针 stub 断言） |
| 非静默才落地 | 测试替身 | `isSilent` 轮次 `WriteProcessMessages` 调用次数 = 0 |
| 一条不丢 | `splitByByteBudget` 单测 + 替身 | split 后拼接 == 原始 entries；替身收到的 entries 完整 |
| i/N 编号正确 | 测试替身 | title 序列为「过程消息 1/N」…「过程消息 N/N」，N = 实际卡片数 |
| 默认折叠、富文本 | 飞书结构断言 | 断言 card 元素结构：`collapsible_panel.expanded == false`、`header.title` 为 i/N、`markdown` 元素内容（按 AGENTS.md 用结构化 card 断言，现有 `card_test.go:15,272` 走 json.Unmarshal 后断言字段） |
| 失败不丢 | 飞书适配器单测 | 注入"卡片发送确定性失败"的 stub，断言内容转普通消息发出（`getSent()` 出现原文） |
| 字节预算 | `splitByByteBudget` 单测 | 每段 JSON 序列化后 `len(bytes) <= 28000`（`feishu.go:8094`），含中文/转义的最坏用例 |
| 配置优先级 | config 单测 | project > global > 默认 false（仿 `TestEffectiveHistoryMaxLen`） |
| i18n | core 单测 | 新增 `MsgProcessMessage` 五种语言齐全；注意 `TestI18n_AllKeysHaveEnglish`（`core/i18n_test.go:63`）只强制英文，其余四种需本方案自己补断言或接受现状 |
| 收集状态清理 | engine 单测 | queued / hookRejected / channelClosed 后 `Abort()` 被调用、缓冲清空（通过下一轮无残留内容间接断言） |

### CUJ（用户视角，≥3 个动作）

`core/cuj_test.go` 加一条 `TestCUJ_<id>_ProcessMessagesFolded`：

1. 发一条触发多 thinking + tool 的任务 → 断言 `ProcessMessageWriter` 替身收到 N 组 entries、标题 i/N 连续、默认折叠结构。
2. 检查最终答复 → 断言 `getSent()` 末条带 footer；超长时按现状拆多条、仅末条带 footer（复用回归基线）。
3. 发一条 `NO_REPLY` 轮次 → 断言 `WriteProcessMessages` 调用次数为 0、`getSent()` 无内容。

通过 `e.ReceiveMessage(...)` 驱动（CUJ 规则 3），全部断言用户侧可见结果（`getSent()` / writer 替身记录），不读内部字段。

### 验证命令

`go build ./...`、`go test ./...`、`go test ./core/ -run TestCUJ`、`go test ./platform/feishu/ -run 'Split|ProcessMessage|Card'`。

**顺序要求**：先提交"回归基线"测试（最终答复拆分、静默无卡片）→ 再实现功能 → 跑全量。这样基线测试能证明"改动没破坏现状"。

**开关关闭验收（硬约束，不可跳过）**：
1. 改动前跑一次 `go test ./...` 存档基线结果（当前 core 约 1515 个测试、feishu 约 371 个，全部应通过）。
2. 实现后、开关默认关闭状态下再跑 `go test ./...`，必须全绿。
3. 新增一个"开关关闭探针"测试：stub 平台记录 `WriteProcessMessages` / 折叠相关分支的调用，断言多 thinking 任务下这些调用为 0——证明关闭时代码路径完全没走进新逻辑。
4. 任何全绿失败都视为阻断，不允许"这个测试本来就红"式的豁免。

## 对抗性审查后的修正（code-review-expert）

对抗性审查发现并已修复：

1. **P0-1 `fullResponse` 第二个兜底仍重复中间文本**：Q1 只堵了第一个 `if`；codex/opencode 等 `EventResult.Content=""` 会走 `else if fullResponse==""` 拿全量 `textParts`。修复：捕获模式下兜底改用 `textParts[collectedStart:]`（未收集末段）。回归测试 `TestProcessMessage_EmptyResultContentDoesNotDuplicateIntermediates` 先 Red（`"step onestep twostep three"`）后 Green。
2. **P0-2 channelClosed 异常退出同样重复**：`fullResponse` 与 `unsent` 两处都拿全量 `textParts`。修复：捕获模式下两处都改用 `collectedStart` 作边界。回归测试强化 `TestProcessMessage_ChannelClosedFinishesOrAbortsCollector`（先 Red 复现 `"partial-apartial-b"` 后 Green）。
3. **P3 web 提示文案错误**：实际门槛是 `card_mode != "rich"`（默认 legacy 即满足），文案却写 `progress_style=card`。已修正 7 种语言 + 前端默认提示。

### 残余风险（已知边界，未修）

- **单条 entry 超过单卡字节预算（约 9000+ 汉字一次性输出）**：`splitByByteBudget` 按整条 entry 装批，单条超限无法再拆。此时卡片发送失败 → 降级 `sendProcessPlain`（`p.Send`）；若该条也超飞书单条消息上限则会丢，但降级返回 `%w` 包装的错误、不静默。属极端边界，不在本次范围；彻底解决需对单条做字符级切分。
