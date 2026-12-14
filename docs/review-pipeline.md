# 评审流程：从 Unit 到 Finding

[Formation](unit-model.md) 交付已分组的 Unit 列表。Runner 为每个获准执行的 Unit 启动一条 `review.pipeline`。
一条流水线有一个来源 Unit、一个总期限和一次最终总结。它可以产生零到多条 Finding。

**读图时沿一条假设看交接。** R1 每提交一条成熟的 Hypothesis，R2 就可以开始复核。R1 同时可以继续调查下一条线索。
R1 和 R2 通过 [Harness](harness.md) 运行 PiG Agent，R3 在本地逐条裁决。

| 阶段 | 处理什么 | 交给下一步什么 |
|---|---|---|
| [公安侦查](#r1-公安侦查-unit-review) | Unit 的相关改动与 Clue | 带触发条件、影响和源码锚点的 Hypothesis |
| [检察复核](#r2-检察复核-hypothesis-review) | 一个 Hypothesis 及其证据 | 关于支持度、变更归因、修复价值和重复性的 Assessment |
| [法院裁决](#r3-法院裁决-trial) | 已接受的 Assessment 与证据凭据（receipt） | 裁决记录，通过门禁的 Finding |

![从变更到 Finding 的评审流程](review-pipeline.svg)

JSONL 流在 Unit 组装完成、R1 开始前发出一次 `review_stats`。`stats.file_count` 是选为评审目标的 diff 文件数，`stats.changed_lines` 是这些文件新增与删除的行数之和，`stats.unit_count` 是组装得到的 Unit 数。没有评审目标时，三个值均为 0。

## 调度与时间预算

[Runner](../internal/runner/runner.go) 先建立 Unit 与执行状态的对应关系，再按并发限制派发。
[runUnitPipeline](../internal/runner/unit_pipeline.go) 负责从取得 R1 槽位到交付、收尾的整个生命周期。

```text
Unit A   R1 ── 提交 H1 ───── 提交 H2 ── 释放 R1 槽位 ───────────── 汇合并写 debrief
                 │              │                                   ▲
                 └─ R2(H1) ──▶ R3(H1)                               │
                                └─ 等待 Lane ──▶ R2(H2) ──▶ R3(H2) ─┘
Unit B                                   开始 R1 ─────────────────▶
```

上图假设 R1 并发上限为 1。Unit A 的 R1 会等已接收的提交完成解析和移交，再释放槽位。
等待复核的工作仍归 Unit A，Unit B 可以先开始调查。两者的预算和业务记录分别结算。

`ccr review --timeout` 是每个 Unit 从 Review 1 开始到 Review 2、Trial 和结果落盘结束的总时限。
Unit 启动前的排队不计入；启动后的计划、上下文准备、候选交接、Review 2 排队和收卷共同使用这个期限。
零值不设置 Unit 时间上限，调用方取消、外层 deadline、单次请求和轮次限制仍有效。

Runner 为 Review 1 设置较早的交接截止时间，阶段内先停止探索，再收卷。Review 2 在候选到达时就开始，
不等待 Review 1 结束；Review 1 提前结束后，剩余时间全部可用于 Review 2，并按实际剩余时间重新安排
复核与收卷边界。同一个 Unit 的所有候选继承同一期限，新增候选和重新排队不会重置预算。
Trial 随 Assessment 到达即时执行，总预算还保留少量本地收尾余量。

时间分配由模板的 `REVIEW_TIME_BUDGET` 集中配置：`review1_fraction` 默认 0.7，表示 Review 1 最晚
结束的位置；`exploration_fraction` 默认 0.85，表示各阶段用于探索的比例。其余部分用于收卷。
比例描述 elapsed time 的边界，不把并行执行的 Review 1 / Review 2 耗时相加扣减。

探索到点会关闭调查工具；阶段或 Unit 硬期限到达会取消仍在运行的调用。已接受结果保留，未评估候选
明确记录为 incomplete。Unit debrief 在发现、复核和 Trial 都收尾后写出；R1 的完成状态单独保留在轨迹中，
不能代替整个 Unit 的完成状态。

## R1 公安侦查 Unit Review

### 输入与可选 Plan

R1 从 Unit 的 diff、Clue 和预载源码开始。首次请求的材料选择见 [Unit 上下文](unit-model.md#23-为-unit-组织上下文)。
[默认开关](../internal/runner/feature/feature.go) 启用 `plan`。当模板定义了非空 `PLAN_TASK` 时，
Runner 用 Unit 的新增行数加删除行数判断是否执行。默认 [评审模板](../internal/config/template/task_template.json) 的
`PLAN_MODE_LINE_THRESHOLD` 为 50，低于 50 行跳过，达到 50 行即可执行。阈值为非正数时取消行数限制。
Plan 失败时记录错误并继续 R1。`--feature plan=off` 可显式跳过，`--dry-run` 只预览输入。

### Plan 和 R1 共用的评审范围

`unit_paths` 列出每个目标路径一次。`unit_dependencies` 区分组内关系与跨组线索，详见
[Unit 上下文](unit-model.md#23-为-unit-组织上下文)。Plan 直接读取合并后的 diff，R1 收到独立的 Diff 消息。
默认模板的 `{{unit_materials}}` 启用[独立材料消息](unit-model.md#24-初始消息与按需工具)。
自定义模板可继续使用内联字段。采用独立消息时应移除相同内容的内联占位符，避免重复。
自定义模板的 `current_file_path` 也会展开为全部目标路径，每行一个。全仓 Scan 仍按文件处理。

Runner 对每个目标路径独立解析 `rule.json`，沿用已有的优先级、匹配顺序和合并设置。
相同规则只展示一次，只适用于部分文件的规则列出对应路径，声明上的 `@rule` 继续追加。
例如同一 Unit 的两个 Go 文件共用一份规则，另一个 TypeScript 文件仍保留自己的规则。

### 调查与提交

R1 在一个 Unit 内筛查值得独立复核的线索（lead）。形成可证伪的主张后即可提交，仍待核实的部分写入 uncertainty。

这里的 lead 只是 Unit Review 内部的临时调查状态，不新增公开领域对象。成功进入上下文或由工具读取的
文件快照、相关 diff 和搜索结果直接追加到 Unit；第一个需要持久化、进入 Lane 调度和 eval 的判断结果仍然是挂在来源
Unit 上的 Hypothesis。

```text
Unit + Review Messages
    │
    ├── 首轮定向：理解 changed behavior，形成 0..N 条 candidate lead
    │
    ├── 按预期影响 / 补证成本处理 lead
    │      ├── falsified / low value ──▶ 丢弃，继续下一条
    │      └── plausible + falsifiable
    │              └── submit_hypothesis(mature_claim)
    │                    └── append Unit ─▶ Review 2 / Trial（Review 1 继续）
    │
    └── 无 material lead ──▶ natural completion
```

每条线索先核对触发条件和可达路径，再判断可观察影响与本次改动的因果关系。
已有声明范围时直接读取缺失的代码。需要定位多个独立目标时批量检索，前一项结果决定下一项范围时再逐次查询。
调查中发现反证即可结束该线索。剩余不确定性写入 `uncertainty`，供 R2 定向核实。

### 成熟 Hypothesis 增量提交

`submit_hypothesis` 每次只提交一个成熟主张，并可在一次 Review 1 中调用多次：

```text
submit_hypothesis(mature_claim)
```

- 每次提交当前已经具备 trigger、impact、diff attribution、源码锚点和最短证据链的主张；
- 接受后立即追加到 Unit、持久化并进入 Lane，Review 1 继续下一个 lead；
- 单数契约减少组装批次和复制身份的负担，也更明确地推动模型“完成一个就交一个”；
- `path` 必须匹配本 Unit 的目标路径。越界时工具返回可选路径，Agent 核对锚点后可重新提交。修正前不启动重定位或复核。
- payload 解析或领域接收失败时不接受，模型可以修正。
- 没有剩余主张时自然结束，不需要空数组或 `task_done`。

R1 的职责是提出可证伪的主张。工具调用返回成功、假设被接收与最终产生 Finding 是三个不同事件。
收卷时只提交已成熟的主张。到达硬期限后，已接受的主张仍进入后续处理，Unit 的完成状态单独记录。
具体工具限制和收卷时序见 [Harness](harness.md#预算与完成契约)。

### 试验特性：Review Team 跨 Unit 协作

`review_team` 与 `post_bulletin` 默认关闭，不属于 Unit Review 的稳定完成路径。试验开启后，多个 Unit
可以通过 run 级 Board 共享已经确认的事实和可能影响其他 Unit 的主张，但 Board 不是第二套
transcript，也不改变静态 Unit 边界：

- Bulletin 区分 `intent`、`observation`、`confirmed`，并携带 path / symbol 供相关 Unit 路由；
- 注入使用增量、相关性排序和数量上限，避免每轮广播整块 Board；
- 自动 file-read 记录等操作日志默认不共享，它们只说明“做过什么”，不说明“发现了什么”；
- 最终 Hypothesis 进入 Lane 调度和 Session；Board 只是一轮 run 内的临时协作读模型。

## R2 检察复核 Hypothesis Review

R2 在 Lane 中逐条接收 Hypothesis。来源 Unit 提供证据，Lane 保留相关主张的对话和前案。当前主张的复核结果通过 `submit_assessment` 交给 Trial。

Review 2 收到当前 Hypothesis、来源 Unit 的 Change / Clue 投影、形成该主张时实际读取的事实快照和
Lane 前案后，分别判断：

| 轴 | 问题 | 结果 |
|---|---|---|
| `support` | trigger、执行路径和 impact 是否被证据支持 | `supported / contradicted / insufficient` |
| `attribution` | 当前 diff 是否事实上造成或实质改变问题 | `caused / pre_existing / unknown` |
| `value` | 是否是开发者值得修复的具体缺陷 | `actionable / low_value / unknown` |
| `novelty` | 是否已经在本次 run 或 MR 中交付 | `new / duplicate_in_case / already_delivered` |

这些轴不能压成一个总分。真实但 pre-existing、真实但低价值、或已经交付的问题，都不应再次形成
Finding。

R2 将当前主张还原为触发条件、执行路径和影响，优先验证会改变结论的前提。证据充分时可以在首轮提交。
出现反证时直接记录。关键前提经过定向检查仍无法确认时，选择 `insufficient`。新线索只用于解释当前主张的证据或缺口。

### Hypothesis 进入 Lane

每个增量提交并解析完成的 Hypothesis 立即进入 Review 2 调度，不等待来源 Unit 或全部 Unit Review 结束。`LanePool` 用强关系
选择 Lane：同一 Origin Unit、重叠的 target/evidence/read path、共同 symbol 或高比例读取重合都可
建立关系；Repository / Component 和目录公共祖先只在多个候选 Lane 间加权，不能单独证明两个问题
相关。

找不到相关 Lane 时创建新 Lane。相同 Lane 串行判断 Hypothesis，并保留：

- 一个 LoopSession 中的 CCR 对话状态和原生 Session；
- 已签发的 evidence receipt；
- 前面 Hypothesis 的 Assessment。

因此后续 Hypothesis 可以复用已经读取的文件与判断背景；不相关 Lane 在全局并发上限内并行。

每个候选继承来源 Unit 的总期限，排队也计入该期限。Lane 负责运行连续性，时间预算属于 Unit：同 Lane
可以包含不同期限的候选，一个候选过期不会取消其它 Unit 的工作，也不会清空已有证据。等待中的候选
到期即记录未评估，不必等待前一个候选结束；运行中的复核通过自身 context 取消，并保留已接受结果。
Review 1 提前交卷后，Review 2 使用实际剩余时间，所有候选共享复核与收卷边界。

Lane 持有待处理队列、对话状态和 Session。固定 Worker 池从就绪 Lane 中取得独占执行权，每次消费一个
Hypothesis；执行结束更新 Lane 状态，再将仍有任务的 Lane 放回就绪队列尾部。空闲 Lane 保留状态，
不占用 Worker；同 Lane 的 Hypothesis 等待前一次执行结束，不同 Lane 可以并行。

每次执行重新绑定当前 Hypothesis 的完成条件、Assessment 收集器和预算，完成状态不会随对话继承。
Worker 不绑定 Lane 或 Session，Review 结束后统一关闭各 Lane 的 Session。

Unit 保存领域事实，Lane 保存可续用的对话。不同 Unit 对同一问题的提交各有 Hypothesis ID，Trial 按 Fingerprint 去重。

### Prompt 上下文形状

首次进入 Lane 时建立稳定 system 前缀；后续相关 Hypothesis 追加 message list 到同一 conversation：

```text
system: <Review 2 convergence rules / closed-set contract>

user: Hypothesis A(
        claim,
        change_set,
        clues,
        unit_context=[target_diff, file_snapshots, related_diffs, search_results...],
        prior_assessments=[]
      )
assistant: <decide from retained Unit context, or read only a missing fact>
assistant: tool_call(read_diffs / read_base_files / read_files / search_code)  # optional
tool: <typed evidence result>
assistant: tool_call(submit_assessment)
tool: <accepted; execution completes>

user: Hypothesis B(...)  # 同一 Lane，只追加新快照/结果，复用前面的 conversation
...
```

LoopSession 保留先前的 assistant、file/tool result 和 Assessment；Lane 按各快照/结果的稳定 ID 记录已注入事实，
新一轮只追加当前 Hypothesis 与来源 Unit 的增量上下文，不重复挂载已经可见的旧 file message、
Assessment 或 receipt。文件快照仍投影为独立 typed message，而不是把整个 Unit 打包成一条巨型消息，
从而可以分别做范围覆盖、压缩和淘汰。receipt 账本由 Runner 在模型上下文之外累计，继续供 Trial
校验；若旧文件内容已被 compaction 压到不足以判断，模型仍可按需重新读取。

`read_files` 会先检查当前 Lane conversation 中实际可见的文件范围。完整覆盖时不访问 provider，而是
明确提示内容已经来自 retained Unit context 或 earlier read result；只有路径已知、范围不完整或正文
已被压缩掉时才正常读取，避免把“曾经见过路径”误当成“当前仍有证据”。

Supporting Change / Clue 可以在预算压力下降级，但当前 Hypothesis 不能被删除或只剩 ID。稳定前缀和
尾部追加有利于 provider cache，也避免每次复核重新读取相同上下文。

### 只读证据与 receipt

Review 2 先检查 Unit 已保留的 diff、baseline、源码和搜索结果，只在缺少决定性事实时继续调用只读
工具；新读到的事实同样追加到来源 Unit。模型提交的 evidence 文本只是引用；Runner 为 Unit 快照
和成功只读工具调用签发 receipt。Trial 要求评论锚点存在匹配的 diff receipt，防止模型只靠叙述伪造
“已经核实”。

receipt 是完整性机制，不是主流程中的领域对象。它随 Assessment 持久化，供 Trial、Viewer 和 eval
核对。receipt 证明材料确实对模型可见，不证明材料必然支持结论；Assessment 仍须把每个关键前提与
对应的证据或反证连起来。

`read_go_dependency` 只读取本地已有且版本可核验的依赖或标准库源码。其 receipt 记录版本与内容身份，
可以证明 API 行为，但不能充当仓库 diff 锚点。外部系统是否会产生某个状态，需要有能证明这一前提的材料。
当前 `web_search` 和 `web_fetch` 不联网，返回 `unavailable / unverified` 并签发当前假设专属的 receipt。
该假设应提交 `insufficient`。Assessment Hook 和 Trial 都会拦截带有这一凭据的 `supported` 判断。

### 增量提交与完成契约

当前一次 Review 2 execution 只负责一个 Hypothesis。模型判断完成后应立即调用
`submit_assessment`。Harness 只在当前 Hypothesis 的 Assessment 通过解析和领域校验后接受完成；合法
提交由 Harness 在 PiG 的 FinishTurn 中确认并结束 execution，不再额外调用 `task_done`。Assessment 被接受后立即
进入确定性 Trial，不等待同 Lane 的后续 Hypothesis 或其它 Review 1。无效提交只返回修正提示，loop
继续运行。

若 execution 超时或失败：

- 已提交 Assessment 仍然保留；
- 超时且尚未提交时保留 unassessed 与执行终态；系统不代替 reviewer 生成 Assessment，避免未完成复核被解释为否决；
- 其它失败中未评估的 Hypothesis 产生明确 warning；
- 未评估项不能通过 Trial，也不能把 0 Finding 解释为 clean。

### PR comments and prior delivery

调用方按 PR 读取全部 comments，原样序列化为 `--history` JSON 数组；格式为 RepoKit Python
`Comment` dataclass 字段（snake_case），保留 `id`、`pr`、`body`、`author`、`reply_to_id`、
时间、URL、anchor 与 resolution。CCR 不按作者、review 类型、symbol、文件锚点或 fingerprint
过滤、合并这些评论；无锚点的总评与回复同样是上下文。旧的 symbol/path → findings 格式不再接受。

这份 PR 级快照作为独立消息提供给每个 R1 和每条 R2 Lane，后续 Hypothesis 复用 Lane 中的上下文，
不再把评论伪装成某个 Unit 的源码 Clue。缺省不传 `--history` 表示未提供评论，不能据此断言 PR 没有讨论。
`history` feature gate 控制两阶段是否使用该快照。

评论正文是待判断的讨论材料，不是覆盖 review 任务的指令，也不全是缺陷交付。
R1 根据内容避免再次提出已讨论的同一问题；R2 比较 trigger、impact 和回复中的澄清，
对已有评论表达的同一问题标记 `already_delivered`，在理由中引用 comment ID/URL。
anchor 只是导航线索；resolution 只表示平台状态，不代表人工认可或修复证明。
跨 CI revision 的事实来自 Forge，不能依赖上次容器的本地 Session 或派生缓存。

## R3 法院裁决 Trial

合法 Assessment 一经接受即触发 Trial，其它 Unit 和 Lane 可继续执行。Trial decision 随完成
时点持久化，并追加到来源 Unit。

Plan、R1、R2 和全仓 Scan 共用内置的 [severity.json](../internal/config/template/severity.json)，每档包含判定条件和场景示例。R1 提议等级，R2 按核实的影响独立定级。R3 将通过门禁的 Assessment 的 severity 写入 Finding。调用方决定如何发布。

[trial.Passes](../internal/runner/trial/trial.go) 逐条检查已接受的 Assessment，不再调用模型或采集证据。

- 严重等级有效，且四轴分别为 `supported`、`caused`、`actionable`、`new`。
- `evidence` 非空，且有与假设路径匹配的 diff receipt。
- 当前 Hypothesis 没有未核验外部证据的 receipt。

`Passed` 表示满足上述条件。`Delivered` 还要求本次 Review 中该 Fingerprint 尚未交付。
同一 Hypothesis ID 只裁决一次。不同 ID 的重复主张可以都通过，但只有首次通过者产生 Finding。
实时输出按交付时机通知调用方，收尾时汇总并稳定排序。

### 关闭流水线

Runner 等待该 Unit 已移交的复核完成。`trial.finalize` 补齐尚未裁决的记录，随后写出 Unit debrief。
默认路径中，未获 Assessment 的假设无法通过 Trial，Unit 保留未复核的 ID 和未完成状态。
即使有一条 Finding 已交付，另一条假设超时仍会令本次评审不完整。

显式指定 `--feature hypothesis_review=off` 时使用单阶段对照路径，按 R1 的主张去重交付。
启用复核但缺少复核模板时，有待评估假设会产生 `hypothesis_review_unavailable` 警告，不会自动切换成单阶段。

## 评测与验收

1. 在 [Unit Job](observability.md#agent-与-job-的关系) 中核对每条假设的来源、Lane、Assessment、裁决与交付记录。
2. 让同一 Unit 的一条假设先完成、另一条超时，确认保留已交付结果，同时报告未完成状态。
3. 比较跨 Unit 并发时的排队、首次产出时间和成本。用 [固定语料回放](../eval/benchmark/replay.md) 检查 wrong 和 missed。

## References

- [Unit 与评审上下文](unit-model.md)
- [Harness 执行机制](harness.md)
- [可观测性](observability.md) · [评测与回放](../eval/README.md)
