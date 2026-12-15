# Unit 与评审上下文

Runner 依据 [仓库事实](repository.md) 选出评审目标，[Language](language.md) 提供源码证据。
CCR 的 Formation 决定哪些编辑交给同一次 R1 调查，以及它需要哪些初始线索。每个获准执行的 Unit 对应一条 [Review Pipeline](review-pipeline.md)。

## 1. 从 Change 到 Unit

CCR 的 Unit 是一次 run 的评审聚合根，围绕一组相关变更保存 Clue、实际读取的事实和各阶段结果。
RepoKit 捕获 Diff，提供 Change 和 Fragment 的源码范围、两侧身份与覆盖校验。
Formation 先筛选 Change，再把同一份 Diff 的入选记录交给 `repokit.SplitDiff`。RepoKit 校验每条编辑恰好出现一次，保留快照身份和源码缺口。
`internal/runner/formation/grouping` 对 Fragment 进行有容量约束的图划分，决定哪些编辑进入同一次 R1。
Language 负责源码绑定，Formation 在范围确定后收集 Clue。
多个 Unit 可以共享 import 上下文。校验编辑覆盖时，每个 Fragment 只计一次。

```text
Diff → Fragments → Build Local Graph → Query Relations → Communities → Constrained Graph Partitioning → Review Units

Git Change ─▶ Component / FileRole
                   ├─ source ─▶ Fragment ─────────────▶ Unit{Fragments, Clues, Review State}
                   │     └─ entrypoint / handler ─▶ project Clue ─────▲
                   ├─ manifest / lock ────────────▶ project Clue ─────▲
                   └─ version ─▶ no Unit Review
```

| 对象 | 语义 |
|---|---|
| `Change` | Git 层的一份文件变更 |
| `Fragment` | Change 中可独立定位的改动片段，对应声明、导入/导出绑定或残余文件区段 |
| `Unit` | 一次 run 的评审聚合根：稳定行为范围，以及逐阶段追加的事实快照、Hypothesis、Assessment 和 Trial decision |
| `Clue` | 与 Unit 有关系、可用于判断契约的事实或线索 |

Component 描述稳定的工程边界，Unit 描述本次 diff 中一起评审的行为范围。一个 Component 可以产生多个 Unit。存在直接依赖时，来自不同 Component 的改动也可能进入同一个 Unit。

## 2. 分组与上下文

### 2.1 先区分 Unit target 与项目上下文

每个 Change 先由 Project Knowledge 解析所属 Component 与可组合 FileRole。当前策略把 source 作为
target，把同 Component 中变化的 manifest / lock 作为 project Clue；entrypoint / handler 等角色作为
Unit 自身的项目先验。用户显式 include 仍可提升文件，未被 Component 认领的文件继续走全局规则。

Project 分类完成后才进入 formation；Clue 在 Unit scope 最终确定后挂载，避免静态 Component 边界
替代动态行为边界。Project 只提供事实，是否形成 Unit 仍由 formation 决定。

### 2.2 按关系和预算组装 Unit

把分组看作有容量约束的图划分。顶点是有源码范围的 Fragment，边是同一快照内能连接两处编辑的证据。
目标是在保留编辑覆盖的前提下，让强相关改动尽量由同一次 R1 调查，减少多条流水线重复读取同一批材料。
`internal/runner/formation/grouping` 先依据代码关系发现社区，再按容量和数量约束逐步收拢。优先保留能解释改动的最细粒度，数量上限不要求凑满。

#### 局部图的边界

[局部图](../internal/runner/formation/grouping/graph_binding.go) 是共享快照图上以 Fragment 为入口的视图。
before 和 after 分别绑定。每侧在分组阶段扫描一次已发布节点，只为入选路径保留声明候选，
建立 Fragment 和节点之间的双向索引。依赖查询和 namespace 合并复用同一份绑定。
这样可保留经未改动文件解析的别名，也避免大量未改动声明耗尽关系查询的返回行数。

文件模式、空选择都跳过分组构图。纯新增只取 after，纯删除只取 before。
Clue 和其他评审步骤仍可按需访问同一份仓库索引。

#### 什么关系能触发合并

Formation 分别在 before 和 after 图中按路径、声明范围和身份绑定编辑。这样删除的调用仍可在旧侧提供证据。
参数化 Cypher 查询保留声明依赖和导入导出绑定。使用位置通过 `occurs_in` 和 `binds_to` 定位，别名可继续沿 `aliases` 解析。
分组接受 `exact`、`constrained` 关系。两个函数仅仅调用同一个未修改的函数时，缺少直接连接改动的边。

#### 先找一起评审的理由

例如，改动的 `api/entry.go` 调用了同样改动的 `storage/save.go`，旁边还有一份无关的 `api/list.go`。如果一个 Unit 只能容纳两份改动，先把调用双方放在一起。跨目录的继承、实现和覆写关系同样优先于目录邻近。

1. 将两侧已绑定的 Symbol 关系投影到 Fragment。CCR 按评审语义设置基础权重，包含关系取 5，实现和覆写取 4，调用和继承取 3，读写取 2，其余依赖取 1。CodeGraph 按证据精度折算，`exact` 取原值，`constrained` 乘 0.75。同一对 Fragment 的重复和反向证据取最大有效权重。原始方向和证据仍保留给 R1。孤立点分别保留，import 只作为有证据的共享上下文。
2. CodeGraph 执行加权 Leiden。每个文件的 Fragment 构成一个 net，在不增加跨社区总权重的前提下尽量减少同文件分散。仅在 `2 × InternalWeight > BoundaryWeight` 时采用社区，内部加权度最大的成员提供调查入口，并列按 ID 选择。一个 Unit 最多向 Plan 和 R1 提供 8 个可绑定的代表 Symbol。文件内优先合并同一声明的编辑，再处理包含关系和直接依赖。
3. 跨文件优先合并社区内部的直接依赖。候选竞争容量时，先保留包含关系，同类候选按有效权重排序，再比较是否触及改动行、置信度、文件对和目录对的依赖支持。两层聚合边可能引用相同事实，分别用于打破平局。容量拆开的组中，未保留代表的部分仍可沿直接关系归组。
4. 同文件的剩余片段优先就近归组。含不同社区代表的两组在此保留各自边界。

#### 数量仍超限时怎么收拢

每次合并前校验容量，满足数量上限就停止收拢。例如 100 个文件形成 8 个可容纳的社区，`--max-units 10` 保留 8 组，改为 7 时只需成功合并一对。

- 使用 CodeGraph 的 `ContractCommunities` 将已有组收缩成节点，累加不同 Fragment 对的有效权重，重新发现社区。先在社区内按组间权重从高到低尝试合并。若本轮无法合并，再按同一顺序尝试跨社区的直接关系。收缩后的权重比例可能超出当前 Leiden 适配范围。若重新发现失败，记录 `grouping_contracted_partition` 诊断，保留原始组间权重继续合并。取消请求仍直接退出。
- 再尝试同文件归组。按快照分别对 Document、Directory 的 `depends_on` 运行社区发现。组内所有成员必须指向同一个社区才参与该轮归并。
- 最后使用 Component 内的目录邻近性。先看同一目录，再将最深的目录逐层提升至父目录。仅凭路径不会跨 Component 或给归属未知的文件指定根。共同 namespace 仍可通过独立的语义证明提供归组依据。以上收拢均不生成新的 Symbol 证据。

例如 `Entry` 同时调用改动过的 `Left` 和 `Right`，三个声明分别位于三个文件。假设预算只够合并两个文件，两个调用都触及改动行且置信度相同。
若入口文件到左侧文件有两条原始依赖，到右侧只有一条，优先合并 `Entry` 与 `Left`。`Right` 保留在另一组，跨 Unit 的调用作为边界证据。
即使右侧目录依赖更多，文件级差异已经决定顺序。

#### 容量、覆盖与降级

| 约束 | 处理方式 |
|---|---|
| 合并容量 | 数量上限低于入选文件数时，允许每组超过 5 个文件，否则每组最多 5 个文件。两种情况都限制 300 行增删和 diff token 预算。候选超限时保留分组和跨组证据。单个不可再拆的超限目标保留并标记 `budget_exceeded` |
| 数量目标 | `--max-units` 默认为 10。正值与入选文件数取较小值，显式传入 0 时使用入选文件数。强关系和同文件合并可继续低于这个值。无法满足时记录 `limit_exceeded` |
| 关闭 `callchain` | 直接按文件聚合，跳过关系分组查询。大文件仍可能超过预算 |
| Symbol 查询预算耗尽 | 丢弃不完整的关系集合，保留编辑并记录 `grouping_query_budget` |
| 聚合查询预算耗尽 | 保留完整的 Symbol 关系，舍弃两侧的聚合排序数据，记录 `grouping_support_budget`。收拢阶段单侧查询超限时跳过该侧，记录 `grouping_document_budget` 或 `grouping_directory_budget` |

在 `ccr review --dry-run --format json` 中查看 `grouping.steps` 的分组数量与预算阻挡，再用每个 Unit 的 `grouping` 和 `boundaries` 比较合并与切断的关系。非零的 `document_support`、`directory_support` 表示聚合排序依据。字段缺省也可能是跳过了查询。

聚合完成后，CCR 跳过前后两侧 element counts 满足 `import count == total count` 的 Unit，包含空 counts；
混有代码、unknown 或 whitespace 的 Unit 保留。RepoKit 的完整编辑覆盖不变，过滤数量记录在
`skip_import_only` 步骤中，最终 Unit 数与超限标记以实际评审范围为准。

> 警告：import-only 跳过是评审范围取舍，不代表行为不变。副作用导入、初始化注册以及依赖替换
> 可能因此不被评审；`skip_import_only` 表示策略跳过，不能作为无风险或已完成评审的证据。

最终范围确定后才创建评审 Unit 并运行 ClueFinder。大小超限不等于跳过评审；Harness 的上下文、
时间和 token 预算控制执行，无法完成时报告 incomplete。分属不同 Unit 的图关系可投影为有界的
跨 Unit 线索，支持模型按需补证。

### 2.3 为 Unit 组织上下文

Clue 用两个正交维度表达上下文：

- **Relation**：事实与 Unit 的关系，如 `self`、`owner`、`caller`、`callee`、`used`、`project`。
- **Kind**：事实的来源或契约种类，如 `spec`、`case`、`rule`、`link`、`doc`、`project`、`dependency`。

`self/dependency` 给出组内联系，`used/dependency` 给出跨组边界。两组各保留最多 8 条去重后的关系，
标明版本侧、文件、可用的声明名、方向、类型和置信度。更多关系只展示余量，完整证据留在 `grouping` 和 `boundaries`。
边界指向的代码可以用于核实前提，不能据此扩大提交范围。

其中 `spec / case / link / rule / doc` 是 Project Knowledge 中作者声明的 Biz Knowledge：它们表达项目
希望代码守住的业务契约、具体场景、关系和说明。Language Knowledge 负责识别注释、装饰器、
symbol-id / fqn 等语法与身份，把这些声明绑定到 definition / relation；Project Knowledge 负责声明
内容本身。两者分开后，新增语言只需实现可靠绑定，不必复制业务契约模型。

因此“caller 的 spec”和“self 的 doc”无需新增专用字段。ClueFinder 只负责发现并挂载事实，
不决定 prompt 排版；Unit 保存完整的 Fragments 与 Clues，Runner 再按预算、优先级和消息形状投影为
Review Messages。

```text
Unit
  └─ ClueFinder[]
       └─ Clue{Relation, Kind, Ref, Content}
            └─ Unit.Clues
                 └─ Review Messages
```

每个 Unit 都按自己的符号集合寻找 self / owner / used / caller / callee，上下文查询不依赖 file、func
或 related 的展示标签。邻域搜索有独立深度、数量和访问预算；改动总量变大不会关闭整批 Unit 的上下文。
已归入 Unit 的成员提供自身契约与文档，避免合并后因排除“内部邻居”而丢失证据。旧侧线索带基线标识，
旧的仓库契约从基线版本读取；删除侧 finding 保留旧路径和旧行号。

### 2.4 初始消息与按需工具

初始消息只预载高确定性、高复用的信息：Unit 自身 diff、必要源码、直接契约和少量高价值邻域。
未知路径和低概率细节由 Review loop 通过只读工具按需获取。实际进入上下文或由工具成功读取的仓库
事实按其真实形状追加到 Unit：文件内容是 `FileSnapshot`，额外变更切片是 `DiffSnapshot`，检索输出是
`SearchResult`；Unit 自身目标 diff 仍只来自 Fragment，避免重复事实源。Review Messages 是这些完整
事实到 Execution 的投影。Artifact 为运行中的材料及业务数据提供独立身份，消息表达出现位置与用途；
具体关联和使用策略由 CCR 决定，Unit 继续持有评审事实与结果。Harness 在 LoopSession 内维护 Artifact 的生命周期。

Review 2 先复用形成 Hypothesis 时 Unit 已保留的事实，只为缺失事实继续读取。
Trial 从同一 Unit 取得 Hypothesis、Assessment、receipt 和必要快照。

默认 R1 的首轮输入按下列顺序组装，跳过缺失的材料。

| 消息 | 选取和保留方式 |
|---|---|
| System、Instruction | 评审要求、全部目标路径、需求背景和可选 Plan。 |
| Diff、Rule、Spec | 保留全部 Fragment 的增删与前后路径、按文件适用的规则和契约。活跃任务压缩时保留这些消息。 |
| 图关系与导航 | 组内和跨组关系、项目上下文、引用、其他改动路径、Repo Map、Usage Sites 独立成消息。预算紧张时先缩减导航，再缩减关系和目标源码。 |
| FileContext、File | 关联文件先给签名或路径。目标源码按当前版本的声明范围和新增行取并集，合并重叠及相邻区间。每段独立保留原始行号和可识别的外层声明。 |
| 文档和 PR 讨论 | 文档的正文身份与 Snapshot、Ref、Relation 分开，重复正文只需展开一次。 |
| 可见范围清单 | 每次按实际投影重新生成。缺少的正文用 `read_files` 读取，基线证据用 `read_base_files`。 |

只有旧侧坐标的删除由 Diff 提供证据。小文件（最多 40 行且不超过 4 KiB）、缺少可用定位或坐标越界时
预载整个当前文件。`ranged_preload=off` 可关闭范围选择，`neighbor_source` 控制 caller/callee 的导航线索。
同一请求中，源码只复用快照、路径、行号和内容都相同的证据。`source_preloads` 记录实际读取结果。

`review --dry-run` 和执行共用初始消息装配及请求投影。JSON 提供原始输入消息、Artifact 身份、投影消息、
ContextItems 和消息 token 估算；估算不包含工具 schema，也不是 provider usage。预览不执行模型计划或
压缩，所需但未执行的步骤显式列出，因此超过上下文阈值的预览不是压缩后的最终请求。

这条边界同时控制两个风险：

- 全量预载会让每个 Unit 重复携带仓库材料，成本随 Unit 数放大；
- 完全依赖工具会浪费轮次重新寻找本可确定注入的事实。

当内容超预算时，应先降级为范围、摘要或可重取指针，而不是静默丢掉整个 Unit。无法完成的 Unit
必须显式标为 partial/incomplete，不能伪装成 clean。

## 3. 关键设计

### 3.1 稳定身份连接 diff、源码和契约

路径和短函数名不足以跨文件、重命名和依赖建立关系。语言层提供稳定 `symbol-id`；作者声明的
契约另保留可跨仓匹配的 `fqn`。Fragment ID 由 RepoKit 根据版本、源码范围与补丁派生。CCR 使用排序后的 Fragment ID 生成 Unit ID。
Clue 按源码身份连接；PR comments 按 PR 归属共享给 R1/R2，评论 anchor 只作为导航线索，不决定可见范围。

身份解析失败表示 `unknown`，不能用猜测的同名符号替代。这是防止“上下文看似丰富、实际属于
另一个函数”的基本准确性边界。

### 3.2 组装依据和导航提示

[Language 的关系消费规则](language.md#关系的消费规则)区分能用于声明绑定的依赖和仅供导航的候选。
一条 repo map 提示可以引导模型查找源码。只有通过分组条件的关系才能改变 Unit 范围，低置信提示仍可用于后续调查。

### 3.3 Unit 在一次 run 内是追加式聚合根

Unit 在 formation 后保持稳定身份和 Fragment 边界，并沿主链路追加四类状态：Review 实际读取的
文件/diff/搜索快照、Review 1 提出的 Hypothesis、Review 2 接受的 Assessment，以及 Trial decision。阶段包拥有
“如何产生”的逻辑，Unit 只保存“关于这个行为范围已经知道什么”，不吸收 Lane conversation、turn、
token 等执行状态；后者仍属于 Harness Session。

一次 Review 1 通常为一个 Unit 启动一个 Execution。Review 2 可通过 Lane 为同一 Unit 产生更多 Execution。
重试、并行证据核查或固定 Hypothesis 重放可以改变 Execution 数量，Unit 的语义和身份保持稳定。

快照始终保存完整 raw 内容；Runner 为不同 Execution 投影独立的 File/Diff/Search AgentMessage，由消息
类型定义压缩方式，并按当前 Review 阶段赋予保留优先级。消息压缩不会反向修改 Unit，因此 Review 2
和 Trial 看到的领域事实不受某次 prompt 投影影响。

Hypothesis `ID` 标识来源 Unit 中的一次主张，`Fingerprint` 标识跨 Unit / revision 的同一底层 claim。
因此每个 Unit 都能保留自己的完整轨迹，而 Trial 仍可按 Fingerprint 去重交付。并发调度只改变执行
时机，不改变状态的语义归属。默认关闭的 Review Team 试验可以通过 Board / Bulletin 交换跨 Unit
主张，但同样不得反向修改已确定的静态 Unit 边界。

### 3.4 验证分组变化

固定同一 diff 与模板，对照 `--feature callchain=on` 和 `--feature callchain=off` 的 dry-run。
先检查入选文件、编辑覆盖和 import 过滤，再比较 Unit 数、跨文件边界和各 Unit 的估算输入。
这个对照包含整套分组机制。单独验证排序规则时，使用 [容量竞争用例](../internal/runner/formation/grouping/priority_test.go)。
评审效果还需要结合 [完成度、成本和标注](observability.md) 判断。

## References

- [RepoKit Fragment](https://github.com/compforge/repokit/blob/main/docs/fragments.md) — 变更拆分与编辑覆盖

- [`AGENTS.md`](../AGENTS.md) — CCR 总体主链路与领域边界
- [`repository.md`](repository.md) — Repository、Component、FileRole 与项目事实投影
- [`language.md`](language.md) — symbol、definition、reference 与图事实的生产边界
- [评审流程](review-pipeline.md) — Unit 中的证据与阶段结果如何支撑侦查、复核和裁决
