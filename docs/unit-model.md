# Unit 与评审上下文

## 1. 理念 / 概念

CCR 的 Unit 是一次 run 的评审聚合根，围绕一组相关变更保存 Clue、实际读取的事实和各阶段结果。
RepoKit 捕获 Diff，提供 Change 和 Fragment 的源码范围、两侧身份与覆盖校验。
CCR 的 Formation 选择评审目标，调用 `repokit.SplitChange` 拆分每个入选 Change。
`internal/runner/formation/grouping` 对 Fragment 进行有容量约束的图划分，决定哪些编辑进入同一次 R1。
Language 负责源码绑定，Formation 在范围确定后收集 Clue。
共享 import 可以出现在多个评审 Unit 中，目标编辑在唯一 Fragment 目录中校验覆盖。

Project Knowledge 先用 Repository / Component / FileRole 解释文件的稳定项目职责，再把 source 交给
Unit formation，把 manifest / lock 等项目事实投影为 Clue。Component 是静态项目边界，Unit 是一次
diff 动态形成的行为边界；具体分类与 snapshot 约束见 [`project.md`](project.md)。

```text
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

Project、Unit 和上下文回答三个不同问题：文件在项目中是什么、哪些目标改动一起审、审它时带哪些
事实。Project 事实可被不同 Review 阶段复用；Unit 只保存与当前行为范围有关的投影。

## 2. 流程

### 2.1 先区分 Unit target 与项目上下文

每个 Change 先由 Project Knowledge 解析所属 Component 与可组合 FileRole。当前策略把 source 作为
target，把同 Component 中变化的 manifest / lock 作为 project Clue；entrypoint / handler 等角色作为
Unit 自身的项目先验。用户显式 include 仍可提升文件，未被 Component 认领的文件继续走全局规则。

Project 分类完成后才进入 formation；Clue 在 Unit scope 最终确定后挂载，避免静态 Component 边界
替代动态行为边界。Project 只提供事实，是否形成 Unit 仍由 formation 决定。

### 2.2 按关系和预算组装 Unit

每个 Fragment 在 before 和 after 各自的 CodeGraph 中绑定，匹配路径、声明范围和身份。
分组只在同一版本内取证。Formation 用参数化 Cypher 查询改动声明之间的 Symbol 直接关系，
保留导入和导出绑定。文件或目录间的 `depends_on` 不能证明两段编辑直接相关。
查询超时或超出结果预算时，丢弃本轮不完整的依赖证据，保留编辑并记录 `grouping_query_budget`。
发生点通过 `occurs_in` 和 `binds_to` 定位依赖，触及改动行的证据优先。
独立调用同一个未变更函数的两处编辑各自保留，只有实际连接两个编辑的关系才支持依赖合并。

1. 文件内先聚合同一声明的编辑，再处理包含关系和直接依赖。import 按证据附到使用者，允许多个 Unit 共享。
2. 跨文件按包含、调用和引用等关系合并。容量不足时保留跨 Unit 证据。
   同类依赖先比较是否触及改动行和 Symbol 置信度。多个文件竞争容量时，再依次比较同快照、同方向的 Document 和 Directory `depends_on` 原始关系条数。
   两层可能引用同一事实，分别排序，不相加。聚合关系只对已有 Symbol 连接排序。只有两个文件时跳过这项查询。
   在 dry-run 和评审记录的分组证据中，`document_support`、`directory_support` 保留用于排序的非零计数。
   聚合查询超出预算时，保留完整的 Symbol 证据并记录 `grouping_support_budget`。
3. 继续合并同文件中的组，优先考虑源码距离近的声明。
4. 数量仍超限时按最具体的共同 namespace 归并，保留版本和证明路径。目录相邻本身不构成语义归属。

CCR 提供 diff token 计量和合并预算，保留分阶段数量、namespace 证明、预算边界与解析缺口。
CCR 默认以进入 formation 的不同文件数作为数量软上限；`--max-units` 为正数时取两者的较小值，
为零时沿用文件数。用户配置可以收紧上限，不能把默认上限抬高。
同一声明、caller/callee 等明确关系在容量允许时尽量合并，不因数量低于上限而停止；同文件小组继续归并，
数量上限只决定是否需要 namespace 等更弱的兜底归并。大小预算可能使结果超限，此时保留全部改动并报告边界。
Session 的 grouping 阶段记录片段拆分和分组耗时，后续 review 状态仍由 CCR 管理。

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
- **Kind**：事实的来源或契约种类，如 `spec`、`case`、`rule`、`link`、`doc`、`project`。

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

任务指令、目标 diff、源码和文档分别装配为类型化消息。目标 diff 保留完整增删与前后路径语义，并在
所属任务活跃期间作为必要材料保留；文件正文可复用 diff 中精确的快照、路径和行内容覆盖。
文档的正文身份与 Snapshot / Ref / Relation 分离，相同正文可以共用展开，来源各自保留。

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

### 3.2 图事实按置信度消费

CodeGraph 负责产出 definition、reference、call edge 等源码事实；Unit 层决定这些事实能否参与合并
和上下文组织。

- repo map 可使用图已提供的低置信候选排序；它不从裸名匹配重新生成符号关系。
- `Exact/Scoped` 调用边可用于 caller/callee；分组也消费引用、类型和绑定关系，不宣称完整编译器语义。
- owner 沿图的语义归属或词法嵌套查找；used 按改动行选择 Reference，并沿 references / aliases 查找声明或显式公开绑定。
- 同一版本的 caller/callee、owner、used、usage 和声明文档共享图快照；新旧侧分别解释。源码项边与声明依赖边按用途选择，不重复计数。
- 无法判定的边保持 unknown，不升级成“确定调用”；contract catalog 提供作者的含义，不能通过同名命中证明源码绑定。

图是 Unit formation 和 Clue 的证据来源，
其错误成本取决于消费位置：展示错一个候选影响有限，错误合并 Unit 则会改变整个评审边界。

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

### 3.4 效果评估不能只看 comment 数

Unit 设计同时影响召回、准确率和成本，至少应观察：

- 原始 diff file 数、实际 review file 数与 Review 1 loop 数，区分文件过滤和 Unit formation 各自
  节省的 loop；
- 目标编辑覆盖率、Fragment 到 Unit 的合并比例、错误合并和预算切断样本；
- 每个 Unit 的预载字节、工具调用、token 和完成状态；
- 有真实 finding 的 Unit 是否获得了足够契约和邻域；
- 被合并或被拆开的 Unit 是否改变 wrong / missed；
- partial Unit 是否被单独统计，而非混入 clean。

## References

- [RepoKit Fragment](https://github.com/compforge/repokit/blob/main/docs/fragments.md) — 变更拆分与编辑覆盖

- [`AGENTS.md`](../AGENTS.md) — CCR 总体主链路与领域边界
- [`project.md`](project.md) — Repository、Component、FileRole 与项目事实投影
- [`language.md`](language.md) — symbol、definition、reference 与图事实的生产边界
- [评审流程](review-pipeline.md) — Unit 中的证据与阶段结果如何支撑侦查、复核和裁决
