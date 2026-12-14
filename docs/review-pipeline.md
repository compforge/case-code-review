# 评审流程：从 Unit 到 Finding

RepoKit 从 diff 提供 Change 和 Fragment。CCR 的 [Formation](unit-model.md) 用 CodeGraph 的 Symbol 关系连接改动，
用 Document 和 Directory 依赖为同等优先级的候选排序，按容量组装 Unit 列表。
Runner 为每个获准执行的 Unit 启动一条 `review.pipeline`，共享该 Unit 的时间预算。
R1 和 R2 通过 PiG 运行 Agent。R1 可以提交多条假设，R2 按假设复核，R3 通过确定性规则交付零到多条 Finding。
共享 R2 Lane 时，每个结果仍然归属原 Unit。

CCR 用公检法的分工串起一次评审。公安沿改动追查具体问题，检察逐项复核证据，法院按确定性规则裁决能否交付。
一条 Hypothesis 提交后就能进入复核，此时 R1 仍可继续调查。Unit 保存这条主张、实际读取的证据、Assessment 和裁决结果。

| 阶段 | 处理什么 | 交给下一步什么 |
|---|---|---|
| [公安侦查](#r1-公安侦查-unit-review) | Unit 的相关改动与 Clue | 带触发条件、影响和源码锚点的 Hypothesis |
| [检察复核](#r2-检察复核-hypothesis-review) | 一个 Hypothesis 及其证据 | 关于支持度、变更归因、修复价值和重复性的 Assessment |
| [法院裁决](#r3-法院裁决-trial) | 已接受的 Assessment 与证据凭据（receipt） | 裁决记录，通过门禁的 Finding |

![从变更到 Finding 的评审流程](review-pipeline.svg)

JSONL 流在 Unit 组装完成、R1 开始前发出一次 `review_stats`。`stats.file_count` 是选为评审目标的 diff 文件数，`stats.changed_lines` 是这些文件新增与删除的行数之和，`stats.unit_count` 是组装得到的 Unit 数。没有评审目标时，三个值均为 0。

## R1 公安侦查 Unit Review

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

lead 应按价值排序，而不是要求机械覆盖多条路径。一次补证链通常是以下之一：

- 一个精确 search 加一个相关范围 read；
- 一次 changed-symbol usage 检查；
- 一次 base/head 对比；
- 一次 spec/case/rule/requirement 核对。

当 lead 已经具备真实 trigger、可观察 impact、diff attribution 和源码锚点时就可以形成
Hypothesis；仍缺的证据写进 uncertainty，交给 Review 2 定向补证。

高影响但补证较贵的主张应在取得最短证据链后带明确的 uncertainty 提交。只有模糊可能性、始终没有
现实 trigger 的调查才留在可舍弃的尾部。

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

Review 2 不平均地“多查一些材料”，而是先把主张还原为
`trigger / reachability -> execution path -> impact`，将 Hypothesis 的 `uncertainty` 视为待核实清单，
优先寻找能直接支持或推翻关键前提的最短证据链。若触发条件已被反驳，就不再调查后续影响；合理的
定向检查后仍有关键前提未知，则判 `insufficient`，不能用一个条件成立时自洽的故事替代可达性证明。

Review 2 可以用 `read_go_dependency` 读取本地已有、版本可核验的 Go 依赖与标准库源码，核实 SDK
或语言 API 的具体行为。材料的定位与校验归 Language，解析与符号关系归 CodeGraph；工具结果作为
独立的 dependency snapshot 保留，receipt 记录其版本与内容身份，不能用作仓库 diff 锚点。
这类源码事实不证明外部服务状态或部署配置。若决定性前提没有被已有 Repository 上下文、版本化
依赖材料、真实 fixture/test 或实际构造该状态的 adapter 直接证明，Review 2 应停止外查并将
`support` 判为 `insufficient`；本地代码只展示“收到某状态后会怎样”，不能单独证明外部系统会产生该状态。
`web_search` 与 `web_fetch` 把这个边界显式化：前者表达按 query 寻找来源，后者表达读取已知 URL。
当前两者都不联网，而是成功返回 `unavailable / unverified` 并签发当前 Hypothesis 专属 receipt。该结果
不是可重试的工具错误；Review 2 只能据此提交 `insufficient`，Assessment Hook 与 Trial 都会拒绝同一
Hypothesis 后续的 `supported` 结论。未来接入获准的 Web evidence provider 时，可以保持模型可见的工具
契约不变，只替换访问实现。
Review 2 的第一轮直接提交已有证据足够的 Assessment，或读取已经明确的 Repository 内部缺口；不额外增加
一次 Plan Task。

### 只读证据与 receipt

Review 2 先检查 Unit 已保留的 diff、baseline、源码和搜索结果，只在缺少决定性事实时继续调用只读
工具；新读到的事实同样追加到来源 Unit。模型提交的 evidence 文本只是引用；Runner 为 Unit 快照
和成功只读工具调用签发 receipt。Trial 要求评论锚点存在匹配的 diff receipt，防止模型只靠叙述伪造
“已经核实”。

receipt 是完整性机制，不是主流程中的领域对象。它随 Assessment 持久化，供 Trial、Viewer 和 eval
核对。receipt 证明材料确实对模型可见，不证明材料必然支持结论；Assessment 仍须把每个关键前提与
对应的证据或反证连起来。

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

## R3 法院裁决 Trial

合法 Assessment 一经接受即触发 Trial，其它 Unit 和 Lane 可继续执行。Trial decision 随完成
时点持久化，并追加到来源 Unit。

Plan、R1、R2 和全仓 Scan 共用内置的 [severity.json](../internal/config/template/severity.json)，每档包含判定条件和场景示例。R1 提议等级，R2 按核实的影响独立定级。R3 将通过门禁的 Assessment 的 severity 写入 Finding。调用方决定如何发布。

Trial 不发起模型推理。只有 Assessment 同时满足以下条件才产出 Finding：

```text
support     == supported
attribution == caused
value       == actionable
novelty     == new
evidence    != empty
matching diff receipt exists
```

Finding 是通过交付门禁后的结果，不是“模型又重复了一遍 Hypothesis”。
Trial 的当前规则虽然只读取 Hypothesis、Assessment 和 receipt，但入口接收完整 Unit；以后增加更复杂
的确定性门禁时，仍能核对同一份文件/diff/搜索快照，不需要再设计 Review 2 到 Trial 的材料协议。

## R1 的调查工具与预算

### 用完成契约限制发散，而不是靠模型自觉

Review 1 的 prompt 应明确：

- 先基于 diff 和初始上下文形成少量 candidate lead；
- 没有 lead 时立即结束，不为“更彻底”遍历仓库；
- 一条 lead 被反证后不换同义搜索继续证明；
- 不报告没有现实可达 trigger 的防御性可能；
- documentation / style 默认不进入 Hypothesis；maintainability 必须有具体故障路径或显著维护风险；
- 不要求 Review 1 把 uncertainty 清零。

“多想几个方向”可以保留为内部推理自由，不能成为必须把每个方向变成工具调用的完成条件。

### 成熟 Hypothesis 增量提交

`submit_hypothesis` 每次只提交一个成熟主张，并可在一次 Review 1 中调用多次：

```text
submit_hypothesis(mature_claim)
```

- 每次提交当前已经具备 trigger、impact、diff attribution、源码锚点和最短证据链的主张；
- 接受后立即追加到 Unit、持久化并进入 Lane，Review 1 继续下一个 lead；
- 单数契约减少组装批次和复制身份的负担，也更明确地推动模型“完成一个就交一个”；
- payload 解析或领域接收失败时不接受，模型可以修正；
- 没有剩余主张时自然结束，不需要空数组或 `task_done`。

Harness 只提供领域无关的 natural completion、wrap-up、ToolGate 和停止策略；具体工具名、参数校验和
Hypothesis schema 仍由 Runner Review 扩展拥有。Hypothesis 是不可变提交边界；临时 lead 仍留在
Execution 内，不能为了提前流水而降低准入标准。

停止机制是一条显式状态机，而不是相信 assistant 文本：

```text
running
  ├─ submit_hypothesis 校验失败 ─▶ running（返回错误，允许修正）
  ├─ submit_hypothesis 校验成功 ─▶ accepted ─▶ Review 2；Review 1 继续
  ├─ assistant 自然结束 ────────▶ completed
  ├─ wrap-up + 有成熟结果 ──────▶ final submit 后 Harness 收卷
  ├─ wrap-up + 无成熟结果 ──────▶ natural completion
  └─ deadline / provider failure ─▶ incomplete（已接受结果保留）
```

PiG `PrepareRequest` 和模型 `ModelMiddleware` 提供 turn 与模型调用边界，Harness `Execution` 负责
wrap-up、调用约束、StopGuard 和停止状态；Runner 的 `HypothesisHook` 只负责单个结果的校验与接收。
三层都不互相偷走职责。Unit Review 允许无成熟 Hypothesis 时自然结束，因此不会强制工具调用；需要
terminal tool 的执行在 wrap-up 阶段由 Harness 检查是否成功完成。

### 探索预算结束后硬关闭调查工具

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

执行层将“探索预算”和“终态预留”分开。轮次、时间和累计 token 任一条件达到收卷边界后，
Harness 追加模式提示，保持工具 schema 与 tool choice 不变，由 Tool middleware 关闭调查调用。
首次收卷只允许提交已经成熟的结果；没有成熟结果时自然结束。若模型继续调查，则拦截执行并给出
一次最终纠正，要求自然结束；需要 terminal tool 的流程只允许完成动作。再次忽略就标记
truncated，保留已接受的结果，不把强制停止当作 completed。

不能在现有协议上直接把 30 改成 10：当前所有 Hypothesis 都在第 22 轮后提交，单独降上限会把
召回和成本一起清零，看起来快，实际是少报。

### 默认去掉独立 LLM Plan

Review 1 本身就是发散阶段，第一轮可以完成 change summary 和 lead 选择。独立 Plan 既增加一次
模型调用，也会把 speculative lead 作为 Main Loop 的锚点。

真实样本中，启用 Plan 的 7 个 Unit 有 5 个 truncated；未启用 Plan 的 14 个 Unit 只有 1 个
truncated。改动规模是混杂因素，因此先以 `plan=off` 做固定 corpus 消融，不把该比例直接当成
因果结论。

若大 Unit 后续确实需要 Plan，应限制为：变更行为摘要、最多三条 candidate lead、每条唯一的
最便宜补证动作；不再生成一份全面风险清单。

### 给 Unit 相关 Change，而不是全量 Change 列表

`other_changed_files` 改为有关系说明的有界列表：

```text
directly_related_changed_files:
  - path: internal/runner/unitreview/model.go
    relation: changed symbol used here

other_changed_files_count: 17
```

初期可用已有 call、usage、import/reference 和同一配置绑定结果排序；其余 diff 仍可通过只读工具
按需获取。repo map 同样应优先提供 Unit 相关切片，而不是让每个 Unit 看到相同的 run 级长列表。

### 按调查价值治理上下文

Unit 与 Clue 在 Execution 之前被直接投影成 Review 1 消息，其中源码是带语义标签的 File 消息；Harness 不认识
Unit。每轮模型返回后，`read_files` 结果也会恢复成 File 消息再进入 ContextManager。在轮次已被控制后，
再处理上下文增长。

#### 当前 Prompt 组装形状（伪代码）

Runner 先构造稳定的开场消息，文件不是嵌进一大段 user 文本，而是独立的 typed message：

```text
system: <Review 1 system prompt / rules>
user:   <review task；Unit diff、Clue 摘要、源码 slot pointer>

user: InitialFileContext
  - [outline] B.go — Language FileOutline
  - [reference] C.go — statically related path

<file_messages>
  user: File(path=A, range=..., context="code under review")
  user: File(path=D, range=..., context="related caller/callee context")
  ...
</file_messages>
```

进入 agent loop 后，assistant tool call 与对应 tool result 继续追加到同一条 conversation。工具结果先
由 `FromLLM` 恢复成 typed message；需要压缩时消息按目标 ratio 更新自己的当前投影，下一次请求由
无参数 `ToLLM()` 渲染该投影：

```text
assistant: <assistant text, if any> + tool_calls(search_code, read_files(reads=[...]), ...)
tool:      SearchResult(query=..., hits=...)
tool:      FileBatch(files=[C, D, ...], snapshot=current)

assistant: <assistant text, if any> + tool_calls(read_base_files, read_diffs, ...)
tool:      FileBatch(files=[C, D, ...], snapshot=baseline)
tool:      Diff(paths=[...])

... repeated agent turns ...
```

#### Review 1 工具的批量契约

Agent loop 虽然允许模型在一次响应里并行发出多个 tool call，但对 Review 1 来说，检索工具自身显式
支持批量仍更合适。模型看到一个改动后，常常能一次确定多个**彼此独立**的补证目标，例如多个相关
文件范围、多个 imported symbol 或多条调用线索；把它们分别包装成多个 tool call，仍会制造多份调用、
结果消息和轨迹节点，也无法由 provider 统一约束顺序与总输出预算。更重要的是，`reads[]` / `searches[]`
直接出现在参数 schema 里，是比“允许一次返回多个 tool call”更明确的 affordance，会持续提醒模型先收集
可并行目标、再批量补证。

因此 `read_files` 使用 `reads[]`，`search_code` 使用 `searches[]`，单个目标也走同一数组形状：

- 已经确定且互不依赖的目标放进同一调用，由 provider 并行执行并按请求顺序返回；
- 单个成员失败不影响同批其它成员；批量整体受共享输出预算约束；
- Harness 保留一个 tool call / result 配对，同时把成员恢复为 typed message，供 compaction、覆盖判断和
  trajectory eval 分别统计；
- 只有前一个结果决定后一个读取或 query 时才串行调用。批量能力不是“看到 import 就全搜”，仍由
  当前 lead 决定哪些目标值得补证。

`search_code.searches[]` 的 `syntax` 默认为 `literal`；只有正则查询显式声明 `regexp`。相比布尔开关，
它既保持普通标识符搜索简洁，也让轨迹能直接解释模型何时主动选择了正则检索。若先前 outline 已给出
声明的 `Lstart-Lend`，则直接按该精确范围调用 `read_files`，不再重复搜索声明。

源码如何随命中返回由 Provider 决定，不要求模型猜测行数或选择展开方式。每个 query 平分批次 400 行
预算；不超过 8 个命中时自动合并并返回每个命中附近 4 行。默认关闭的实验 gate
`search_symbol_context` 开启后，Provider 再用 Language 的 symbol/span 事实尝试结构化投影：只有全部
命中落入同一个且不超过 100 行的 symbol 才用完整 body 替代附近窗口；多候选、部分解析或超限返回
至多 8 个 symbol anchor，并保留附近窗口 fallback。两种 source 共用同一预算，避免一次多 query
调用隐式放大上下文。已展开源码在仍完整可见时参与
`read_files` 覆盖判断，压缩成 search 摘要后则不再冒充可见源码。
实验运行通过 `--features search_symbol_context=on` 开启；开关两臂共享完全相同的 tool schema 和
prompt，只由 Provider 是否注入 symbol source 不同。resolved feature map 与每次自动投影的 outcome
共同进入 Session，供同版本 corpus 做 gate-only 对照。

工具契约不能假设模型总能生成完全正确的参数。字段命名、schema 和示例应先提供清晰的
affordance；Harness 边界再对单字符串变数组、单成员变批次等**无歧义、无损**漂移做归一化。
空参数、损坏 JSON 或需要猜测业务意图的输入仍显式失败并进入轨迹统计。高频错误应优先反推工具
命名、schema 和示例，而不是让修复器无限扩张成另一套模糊协议。

参数校验失败时，错误反馈除指出缺失字段外，还应优先根据**本次失败参数**生成相关的最小合法
payload：保留其中已经合法且能标识业务目标的值，只补无歧义的结构、删除可省略的非法字段。例如
`read_files {"reads":[{"file_path":"a.py","start_line":20,"end_line":"bad"}]}` 可提示
`{"reads":[{"file_path":"a.py","start_line":20}]}`。若原参数是 `{}`，没有任何路径或 query 可复用，
则只能返回带占位符的 schema 示例，不能从 reasoning 猜业务参数。提示只帮助模型下一轮修正，不会
自动执行；原始失败仍保留在轨迹里。

Trajectory eval 还应持续按 tool **积累**常见非法参数的原始 payload 和代表性 case，不能只统计次数，
更不能把它们笼统归因于模型能力。多数不离谱的输入已经表达了业务目标，只是数组层级、字段名或类型
不符合契约；目标和值都明确时，应优先改进 schema affordance、返回与本次输入相关的修正示例，或在
Harness 做无损归一化。若同类输入反复表达一种现有参数无法覆盖的诉求，则说明是工具契约缺口，应
扩展或重塑参数，而不是要求模型继续猜。只有 payload 没有目标信息、语义冲突或必须猜业务意图时，
才保留为不可自动修正的非法调用。

空搜索不是单一失败：有效文件范围内无命中可以成为反证，而 `file_patterns` 没匹配到任何文件只说明
检索范围错误。Provider 因此在零命中时显式返回 scope 状态；模型只有确认搜索确实覆盖了文件后，才能
把“未找到”用于判断。Trajectory eval 分开统计有效空结果、空 scope、执行失败与重复空搜，避免为了
提高非空率而鼓励无意义的宽泛查询。

每次调用模型前，Execution 通过 PiG `PrepareRequest` 在持久 conversation 上追加本轮控制消息，随后
ContextManager 做统一投影：

```text
[durable conversation above]
user: <incremental BoardDigest>                 # 仅 Review Team 试验开启且有新事实时
user: <wrap-up: stop investigation and flush mature claims> # 调查轮次、deadline 或累计 token 边界
user: <available file path/range inventory>     # request-only 尾消息，不写回 transcript
```

随后依次执行 covered-range 去重、typed compaction、必要时的通用 context strategy，最后统一降成 provider
消息。Runner 交给 Harness 的消息始终保留全本；窗口未超压时首次请求仍使用 full。只有 ContextManager
判断需要压缩时才把目标比例交给消息，文件由 `msg.File` 自行在 full/outline/path 中选择，搜索和 diff
仍可从 full 降为 condensed/reference，
但 tool call/result 配对和消息顺序不变。Review Plan 是有限 lead 清单，Review 1 不因全局 turn 上限尚有
余量而继续扩散；简单 Unit 可以很快自然结束，不必等待 wrap-up。任一预算条件触发后进入 wrap-up；
工具定义保持稳定，模式提示与运行时拦截共同约束收卷行为。

预载 File 自有的 outline 形态由 Language 生成 `FileOutline`：代码保留声明与数据成员，JSON 保留
key/容器结构并压短长 value，Markdown 保留标题层级。它位于“完整源码 → 文件引用”之间，只帮助模型
导航；一旦源码降成 Outline，该范围不再算作完整覆盖，模型需要行为细节时仍可重新读取。

具体保留策略：

- 永久保留 Unit diff、当前 lead ledger、已确认事实和证据引用；
- 原始 search 列表在完成下一步定位后可淘汰；
- 预载源码优先降为 FileOutline，再降为 path/line 引用；动态 `read_files` 结果仍按可重建内容处理；
- Priority 按当前执行中的证据价值赋给消息实例：diff 所在源码高于静态 caller/callee 源码，loop 临时读取
  的文件保持默认低优先级；
- `search_code` / `file_find` 结果保留 query 和命中索引；工具无命中作为该 query 的反证保留一次，
  不在后续多轮携带完整相似词建议；
- 试验性的 Board 只共享事实或 Hypothesis，不共享“某 Unit 读过某文件”这种操作日志。

ContextManager 在预算趋紧时只给出目标 ratio，每个 domain message 自己决定满足预算时的内容取舍，
不存在跨消息共享的压缩等级。默认从尾部向前压并在够用
时停止，使 system/task 和较早消息保持稳定；已经提交的压缩不再反向展开。模型请求末尾会附一份
当前仍完整可见的 path/range/角色清单，既帮助模型复用已有源码，也作为 `read_files` 覆盖判断的同一
事实来源。

目标是降低后续 prompt 的注意力噪声，而不是为了压缩再增加一轮昂贵 LLM summary。

`read_files` 需要区分两个信号，不能合成一个“重复率”：

工具默认只提供批量形状；这样减少 tool call / 模型往返，但每个成员仍独立参与覆盖判断、typed
compaction 与轨迹统计。

- **已覆盖读取**：请求范围此刻仍完整存在于初始源码消息或先前工具结果中。Harness 直接返回复用提示，
  避免再次装入同一份内容；若范围只部分覆盖或内容已被淘汰，仍正常执行读取。
- **同路径重复读取**：一个 Unit 内多次读取同一路径。它用于发现探索回环，但不同调用可能读取不同
  行范围，不能仅凭路径相同判定为浪费。

Session debrief 同时记录实际预载的源码，以及 Unit 按 caller/callee/project 等关系
静态知道的路径。Viewer 将二者分别与 `read_files` 对比：前者判断预载是否命中，后者回答“静态分析
本可提前提供多少读取目标”，为后续扩大 caller/callee 预载范围提供数据，而不是先拍脑袋全量预载。

Initial Context 进一步把静态关系投影成独立 `File` source 消息与 `outline / reference` 导航目录：Unit 和已解析的直接调用
邻居优先给源码，其余 Language Outline 与 RepositoryIndex 相关路径按预算降级；`outline/reference`
只负责导航，绝不冒充源码覆盖或拦截读取。每项材料同时保留“为何进入 Initial Context”的结构化来源。

后续 trajectory 中的工具调用、工具结果和判断产物都可以由 eval 算子解释为信息需求：`read_files` 与
`search_code` 只是文件内容和仓库检索的两个例子，不是协议特例。需求命中 `outline/reference` 或完全
缺席的材料，说明候选或档位值得在跨 case 统计后提升；已经投放但没有显式需求的材料保持中性，因为
它也可能正是避免工具调用的原因，只通过策略 A/B 比较 token、轮次、完成率和 Finding 质量。这样
trajectory 才能反向演进 Initial Context，用可控的初始 token 减少后续工具轮次、时间和总 token。

### 试验特性：Review Team 跨 Unit 协作

`review_team` 与 `post_bulletin` 默认关闭，不属于 Unit Review 的稳定完成路径。试验开启后，多个 Unit
可以通过 run 级 Board 共享已经确认的事实和可能影响其他 Unit 的主张，但 Board 不是第二套
transcript，也不改变静态 Unit 边界：

- Bulletin 区分 `intent`、`observation`、`confirmed`，并携带 path / symbol 供相关 Unit 路由；
- 注入使用增量、相关性排序和数量上限，避免每轮广播整块 Board；
- 自动 file-read 记录等操作日志默认不共享，它们只说明“做过什么”，不说明“发现了什么”；
- 最终 Hypothesis 进入 Lane 调度和 Session；Board 只是一轮 run 内的临时协作读模型。

Board 的语义属于 Runner Review 扩展；Harness 只提供通用 event 和 turn-context provider。这样既能
让 Unit 像队友一样交换材料，又不把“代码评审团队”固化进执行内核。

### 谨慎扩展 Unit 的关系轴

本次“一文件一 Unit”说明 call-chain 无法覆盖所有行为关系。可以在已有 usage/reference 事实上
增加 changed-symbol reference 候选轴：一个 changed symbol 被另一个 changed file 使用时，允许
它们组成有界行为簇。

先通过 directly-related changed files 验证收益，再决定是否真正 merge Unit。不能把整个
ChangeSet 合成一个巨型 Unit，否则只是把重复探索换成超大 prompt 和更差的覆盖公平性。

### 路由以 Execution 为单位保持连续性

同一个 Unit 的不同 turn 若轮流由不同模型服务，会削弱推理连续性。可在 Execution admission 时
分配 primary model，执行内保持身份，失败时允许 failover；不同 Unit 之间继续 round-robin。
先用 Session 的 per-response alias 验证收益，优先级低于终态协议、ToolGate 和 Plan 消融。

## R2 的调度与证据复用

调用时将 Unit、当前 Hypothesis 和前案状态投影为 `ReviewInput`。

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

### Lane 只拥有运行连续性

Lane 的存在依据是独立生命周期：它有稳定 ID、串行队列、LoopSession、证据账本和前案判断。它不拥有
Hypothesis 真伪，也不把目录接近直接升级为业务相关。这样调度和判断保持分离。

Unit 才拥有领域事实和阶段结果；Lane 不复制或接管这些状态。相同 claim 出现在不同 Unit 时保留不同
Hypothesis ID，Lane / Trial 使用 Fingerprint 识别底层同一问题，从而兼顾来源可追踪与交付去重。

#### R1 / R2 衔接：调度效率与上下文复用

R1 持续产生 Hypothesis，R2 增量接续复核。最初考虑的“一个 Lane 一个 queue + Worker”
侧重上下文复用：相关 Hypothesis 交给同一个执行者，沿用 message list、已读取的证据和前案判断。
但上下文需要长期保留，并不意味着 Worker 也要长期绑定该 Lane；各 Lane 的候选数量、到达时间和
复核耗时不同，执行容量应能在它们之间流动。

当前采用全局就绪队列和共享 Worker 池，侧重缩短跨 Lane 的排队等待、提高有界并发容量的利用率，
同时保留上下文复用。Lane 持有自己的 Hypothesis 队列和 LoopSession，Worker 每次只处理一个
Hypothesis，完成后释放执行容量；仍有候选的 Lane 回到全局就绪队列尾部，让其它就绪 Lane 获得
执行机会。下一次接手的 Worker 继续使用该 Lane 的 Session，追加当前 Hypothesis 的消息即可。

这里的全局队列以就绪 Lane 为调度单位，同一 Lane 仍串行访问同一份上下文。因此，Hypothesis 2
若在同 Lane 的 Hypothesis 1 完成后到达，可以直接复用已有上下文；若在其运行期间到达，仍需等待。
这个取舍改善跨 Lane 的调度效率，保留同 Lane 的复用收益，也保留了同 Lane 排队消耗 Unit 期限的代价。

### Review 2 只收敛

如果 Review 2 可以不断新造问题，它会重新变成第二个 Unit Review，完成契约和预算都会失控。发现材料
暗示另一个问题时，只能作为当前 Hypothesis 的证据或不足理由；新问题仍应由 Unit Review 产生。

Review 2 是可替换的验证策略。若未来模型能在一次 Unit Review 中稳定完成发现与验证，可以缩短或
移除 Review 2，而不改变 Hypothesis、Assessment、Trial 和 Finding 的语义。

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

## 评测与验收

### 跨阶段观测

Session 在 Hypothesis 解析、Lane 分配、每次 Assessment 提交和随后的 Trial 决策时追加 artifact。固定
Hypothesis 可独立重放 Review 2，不必每次重跑昂贵的 Unit Review。评测至少观察：

- Hypothesis 数、Unit 完成率、未评估数，以及首个 Hypothesis / Assessment / Trial decision 的耗时；
- Lane 数、每个 Lane 的 Hypothesis 数、排队时间、Review 2 轮次和耗时；
- 每次 R2 Execution 的 Session/Run 关联和上下文复用情况；
- 四轴拦截分布及 receipt 缺失数；
- 被拦截样本中的 missed，以及穿过 Trial 的 wrong / repeat。

Review 1 的效果不能用 Hypothesis 数量单独衡量。固定 workload 至少记录：

### 健壮性

- completed / truncated / timeout Unit 比例；
- 首个 / 各 Hypothesis 的提交 turn 与耗时；
- wrap-up 最终 flush 成功率；
- 未提交结果的 Unit 数；
- clean Unit 与有 Hypothesis Unit 的终态是否都可解释。

### 成本

- p50 / p95 turns per Unit；
- prompt tokens per completed Unit；
- prompt tokens per retained Hypothesis；
- 第 10 轮之后的 token 占比；
- no-Hypothesis Unit 的平均轮数；
- search 无命中率、同一目标跨 Unit 重读率；
- Review 1 wall time 与 aggregate LLM time。

### 效果

- 人工 `important/minor` 对应 Hypothesis 的召回率；
- `wrong`、`repeat` 和 `low_value` 进入 Review 2 的比例；
- Review 2 对 Review 1 Hypothesis 的 supported / contradicted / insufficient 分布；
- Trial 保留真问题的比例；
- 被早停 Unit 的 missed 抽样。

目标是：在 important/minor 召回不下降的前提下，提高 Unit 完成率，显著降低 clean-path 轮次、
后半程 token 和传给 Review 2 的低价值负担。

## 优化与试验

### R1 优化顺序

1. **无代码基线**：固定 corpus 对比 `plan=on/off`，记录 Review 1 分阶段成本。
2. **增量协议验证**：观察单数 `submit_hypothesis` 的首次产出时间、完成率和召回。
3. **有界探索调参**：基于硬 ToolGate 和终态预留逐步下调 turn budget。
4. **上下文收窄**：只展示 directly-related changed files 和 Unit-scoped repo map。
5. **历史淘汰**：按 lead/evidence 生命周期压缩旧工具结果。
6. **Unit / routing 实验**：changed-reference 轴和 execution-level model lease 分别消融。

前 3 步应放在同一 candidate arm 中验证。只降轮次而不改变提交时机，会制造不可接受的漏报。

### R2 试验方向

大型、跨模块 Hypothesis 可能需要分别核查语法/API、局部行为、跨模块影响或业务契约。未来可让多个
聚焦 execution 读取同一 Hypothesis，各自提交局部判断，再合成完整 Assessment。

这仍是试验方向：固定开销、冲突合并和业务背景缺失可能抵消收益。当前默认仍由一个 Lane execution
完成四轴判断，先用 labeled corpus 证明拆分能降低 wrong 且不增加 missed，再扩展模型。

## 基线回放与设计依据

一次 21 Unit 的真实回放暴露了下面的基线。数字只用于说明问题形状，不作为长期固定阈值：

| 指标 | 结果 |
|------|-----:|
| Unit | 21 |
| completed / truncated | 15 / 6 |
| Main LLM 请求 | 504 |
| Review 1 输入 token | 约 1250 万 |
| 只读调查工具调用 | 598 |
| Hypothesis | 21，来自 9 个 Unit |
| 无 Hypothesis 的 Unit | 12，仍消耗约 540 万 token、254 轮 |
| Hypothesis 首次提交 | 全部发生在第 22～30 轮 |
| `search_code` | 300 次，其中 161 次无命中或近空 |
| `read_files` | 239 次 |

第 1～10、11～20、21～30 轮分别消耗约 307 万、467 万、472 万输入 token；第 10 轮之后占
Review 1 输入成本约 75%。这不是“开局初始上下文太大”单独造成的，而是工具历史和静态任务内容
随着对话被反复发送。

一个典型 clean-path Unit 只修改了 `finding.Finding` 的注释。模型第一轮已经判断变更很小，之后
仍检查 scan runner、finding hook、resolver 和 collector，直到第 28 轮才结束，最终没有产生
Hypothesis。说明模型具备早期判断能力，但当前执行协议没有给它明确、可执行的停止标准。

### 基线样本的解释边界

- **不是当前 Unit 源码没给够。** 239 次 `read_files` 中只有少量是在重复读取当前 Unit；typed
  File 消息已基本解决“先把评审对象再读一遍”。
- **不是工具经常失败。** 这次主要调查工具没有执行错误，成本来自成功但过度的探索。
- **不能简单归因于模型能力。** 模型多次早已得到“没有具体问题”的结论，却继续执行
  “再检查一项”；优先要修的是控制协议。
- **不能把 0 Finding 当成效果好。** incomplete Unit 和未进入后续 Assessment 的 Hypothesis
  都会造成静默漏报。

### 基线中的根因

#### 1. Review 1 仍承担一阶段终审式调查

system prompt 要求跟随多条 plausible path，独立 Plan 又先生成一批风险 lead。模型自然倾向于
把每条路径查到底，甚至在已经没有具体怀疑时继续理解整个架构。Review 2 建立后，这种重复求证
已不再是正确分工。

#### 2. 轮次是总上限，不是调查预算

当前一个 Unit 最多 30 轮，但没有“一个 lead 可以花多少轮”“何时必须停止新增调查”的约束。
wrap-up 只在接近上限时以文本提示注入，工具仍然可用；模型可以忽略提示继续搜索。

#### 3. 成熟结果被囤到最后提交

此前终态批量提交解决了“提交后还缺一次 task_done”的问题，却让模型倾向于先查完所有 lead、
最后一次性交卷。一个 Unit 中已经成熟的问题因此无法提前进入 Review 2；若最难的 lead 耗尽 deadline，
此前已经做出的 Hypothesis 也会一起丢失。

#### 4. 文件不是硬边界，但提示仍暴露全量 ChangeSet

真实回放中 21 个可评审文件形成 21 个 Unit，没有产生跨文件行为 Unit。每个 Unit 又看到完整的
`other_changed_files`，于是分别重建同一功能的全局架构，重复读取 `runner.go`、session、viewer
和 review 包。call-chain 只能表达调用邻接，无法覆盖类型引用、配置绑定和协议/schema 关系。

#### 5. 上下文只在窗口压力下治理

原始搜索列表、文件内容和推理历史会在后续轮次反复进入 prompt。上下文治理主要等到接近窗口
上限才动作，无法解决“内容仍可放入窗口，但继续携带已无价值”的成本和注意力噪声。

#### 6. Review 1 接收了过多低价值主张

样本中的 21 个 Hypothesis 有 14 个是 low severity，且多条属于 documentation / maintainability。
典型 trigger 是“未来维护者阅读注释可能困惑”或“模型违反 tool schema 返回畸形数据”。它们会
占用 Review 2 预算，却很少形成值得交付的 Finding。

### 基线中排除的做法

- **只增加 timeout 或工具轮次**：扩大已经失控的探索。
- **只把 30 轮改成 10 轮**：当前结果提交太晚，会直接损失召回。
- **继续预载更多整文件**：当前主要问题不是重复读取评审对象，更多静态内容会被每轮重放。
- **依赖 Review 2 清理无限 Hypothesis**：Review 2 自己有预算和完成边界，Review 1 必须控制负载。
- **把所有 changed files 合成一个 Unit**：会破坏相关上下文密度和覆盖公平。
- **用 finding 数下降证明效果提升**：可能只是 incomplete 或漏报。

## References

- [Unit 与评审上下文](unit-model.md)
- [Harness 执行机制](harness.md)
- [可观测性](observability.md) · [评测与回放](../eval/README.md)
