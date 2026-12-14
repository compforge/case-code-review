# Language：从评审快照到源码证据

评审先固定版本，再查询声明和依赖。`internal/language` 提供源码输入，把 [CodeGraph](https://github.com/compforge/codegraph) 的查询结果适配成 CCR 的源码身份、范围和导航信息。每份快照共享一张只读图，按问题选择观察层次。

## 同一份快照的三层图

| 层次 | 能回答的问题 | 证据边界 |
|---|---|---|
| Symbol | 哪个声明调用、引用、实现或覆写了另一个声明？ | 具体关系及其置信度。需要确认改动是否触及依赖时，回到使用位置 |
| Document | 哪个文件依赖哪个文件？ | 文件之间的有向 `depends_on` 汇总原始关系，文件内的具体编辑仍需绑定声明 |
| Directory | 哪个目录依赖另一个目录？ | 跨目录 `depends_on` 表示依赖。`in_directory` 只表示归属 |

例如 `api.go` 里的 `Entry` 调用 `lib/work.go` 里的 `Work`。同一条调用可以同时支持三种查询。

```text
Symbol       Entry   ── calls ──────▶ Work
Document     api.go  ── depends_on ─▶ lib/work.go
Directory    .       ── depends_on ─▶ lib
```

Document 和 Directory 的聚合边携带 `SourceRelationIDs`。需要确认具体操作、位置或置信度时，按 ID 回查同一快照的原始关系。
如果 diff 改的是这两个文件里的其他函数，文件之间的依赖仍然存在，但它没有证明两处编辑相关。
[Formation](unit-model.md) 决定如何用这些事实组装 Unit。`internal/unit/sourcecontext` 据此查找和排序 Clue。

作者声明的 `spec / case / link / rule / doc` 属于 [Project Knowledge](repository.md)。Language 提供声明身份和导入绑定，作者契约解释该身份应当满足的业务条件。

## 分析流程

### 单文件与仓库共用解析产物

Analyzer 把明确的路径和内容交给 CodeGraph Extractor，并发布图后再生成评审视图。Facts 只在提取和
构图入口传递，消费侧以 Node + Relation 为唯一代码事实来源。源码使用按具体 occurrence kind 识别，
通过 `binds_to` 与 `aliases` 导航到目标；`calls / reads / writes / uses_type / captures / uses_resource`
等声明依赖用于相关性排序。发生点不成为独立评审目标，也不重复计入声明依赖。单文件导航与仓库图共享有界
ExtractionCache，缓存按路径与内容区分版本。声明、导入、使用角色和文档均从图投影。

RepositoryIndex 在一次 review 中延迟构建并共享。CCR 将同一只读快照和评审优先级交给 RepoKit 的
`GraphFromSource`，由它枚举和选择材料、应用该快照的 ignore 规则并构图。`go.mod` 作为 Document
交给 CodeGraph 提取模块身份，CCR 不再单独解析 module path 或扫描文件系统。测试源码可以提供 caller/usage 证据，但不进入 repo map
的定义候选集；过大的文件不参与分析。

仓库构图通过 RepoKit 的按目录 `GraphSource` 接口读取材料。捕获视图使用内存 `SourceTree`，
工作目录及变更 overlay 按直接子项提供路径；目录准入与 Git ignore 在进入子目录前由 RepoKit 执行。
CCR 显式排除 dependency、test_fixture、generated、tooling、cache 和 build_output 标签，
并用 review 支持的格式选择 Document；`IsSourceMaterial` 只作为格式识别，不承担排除策略。

材料分类与 Diff、Scan 共用 `internal/material.TagRules`。显式 include 可以提升评审目标，分析准入仍按 Language 策略处理。

Git provider 固定比较基线与目标 commit，捕获改动文件的前后内容。工作区以固定基线叠加捕获的改动内容，
未改文件按需从基线读取；commit/range 模式从固定的目标 commit 读取。graph、源码预加载、读取与搜索工具、
仓库内契约共用这一输入视图，保留删除、重命名和捕获失败，运行中的编辑不会改变已选输入。全局契约和
显式 `--spec` 是单独加载的外部输入。删除或重命名涉及的旧侧关系从基线
单独构图。同一侧的调用关系、usage 行文本、owner/used 契约和声明文档共享一次发布，新旧侧保留版本标识。
改动文件优先进入有界的源码集合，Go module 元数据先于源码读取。新的源码版本需要新的 review 实例。

读取、解析与构图受文件数、字节数和时间预算限制。CodeGraph 的 BuildReport 保留分析诊断，CCR
另记录输入加载缺口。Session 的 `codegraph` / `codegraph_before` artifact 保存构建耗时、规模、诊断计数与有界样本，图不可用或局部覆盖
不足时仍继续评审已有源码，不能把空关系解释成“没有调用者”。源码量相同也可能产生不同的图密度；
CCR 显式开启 RepoKit 的 `RetryOnBudget`：构图触发节点或关系预算时，按既定优先级缩小输入并在原时限内重试，记录被省略的文档数量。严格消费者仍保留预算失败。

### 评审身份与源码范围

源码关联使用 `(snapshot, node_id)`：CCR 在对应侧将 Fragment 绑定到声明，self、owner、caller/callee 和 usage
沿同一 publication 的节点与关系读取，文档不经名称查回。`path::qualifiedName` 用于展示、spec 和历史反馈的
地址匹配；只有目录地址能唯一绑定声明时才关联作者契约。同名声明可以分别保留图事实，缺失节点不能靠名称补猜。Occurrence、Import、Export
是源码项，不能转换为声明 join key。owner 沿 contains 优先、encloses 补充查找，支持跨文件 Go
接收者；qualified name 的分隔符只用于身份展示，不证明归属。

CodeGraph location 的行号从 1 开始、字节结束位置不包含在范围中；Language 转换为 CCR 的闭区间
行范围。声明头读取 Node.Signature；CCR 只压缩展示空白、限制长度。缺少签名时以符号名展示。

### Namespace 查询

RepositoryIndex 将带 snapshot 的源码 Anchor 或 Document ID 交给 CodeGraph 的 `CommonNamespaces`。
语言相关的 package/module 归属、嵌套规则和查询预算由上游负责；CCR 只选择允许参与分组的
Package、Module、Namespace 种类与 Exact 置信度，并保留上游的距离和证明路径。
不在 Language 层通过目录、同名或自写 BFS 补出组织关系；查询错误与缺少归属分别处理。

### Outline 是导航投影

FileOutline 负责源码消息的展示。CCR 将当前评审版本的文档图交给 RepoKit 的 `OutlineFromGraph`，按评审行段调用 `EntriesInRange` 保留命中声明及其祖先。结构来自 Graph 的 Node 与 Relation：
encloses 提供词法结构，contains 可将 Go 方法归到同文件接收者类型下，节点提供签名和位置。
Python 赋值绑定（Field、Variable、Constant）的 outline 只展示上游提供的符号名，省略类型注解和初始值。
评审 Definition 保留上游声明头，例如 `token: str`。函数和方法的 outline 同样使用上游声明头。
JSON key 和 Markdown 标题由 CCR 的文档展示逻辑处理。

Outline 不能代替读取源码验证行为。上游拒绝输出或解析失败时，保留已有的源码/路径回退；初始 outline
尝试仍记录成功、失败与预算淘汰原因。展示层的取舍不会反向改变 symbol graph。

## 关系的消费规则

不同用途承担不同的错误成本：

- Repo map 对 CodeGraph 关系做按 diff 个性化的排序，可以使用低置信候选；它只是后续阅读的提示。
- caller/callee 契约消费声明间的 `Exact/Scoped` calls；CCR Formation 使用同一版本的依赖和源码位置生成 Unit 分组证据。
  Repo map 消费 `IsDependency()` 关系，保留读写、类型、捕获、资源、别名与继承语义；occurrence 和 `binds_to` 导航不重复计入排名。
- used 契约按 diff 对应版本的增加行或删除行定位具体 occurrence，沿 `binds_to` 与 `aliases` 读取声明或显式导入绑定；
  usage 反向遍历同一链路，并按源码行去重。必要环节均须达到 `Scoped`，不按裸名字匹配 catalog。
- 删除行只在旧侧快照中绑定；没有 hunk 坐标的内部 Fragment 只可使用已知声明范围。
  未解析使用仍在图中，但不作为确定的契约或邻接关系。
- 多个声明落到同一个 CCR 身份时，需要避免把候选集合解释成唯一目标。

这些置信度表示上游支持的静态证据强度，不表示完整编译器类型检查。Go 接口实现的启发式关系、动态
分派和未解析调用，不自动成为 Unit 合并依据。Git 文本搜索仍是 review 工具，搜索结果不写回源码图。

## 文档与外部契约

Documentation 的归属由 CodeGraph 确定，CCR 只处理注释定界符、首段和展示空白。同名方法使用
声明身份区分；单文件展示消费局部图，关系上下文消费共享 RepositoryIndex 的节点文档。

已证明的 Python 具名导入可用公开名称关联外部 contract catalog，即使目标源码不在图内。工作区
模式可从依赖根补读文档材料，仍交给 CodeGraph 分析；历史 ref 模式不读取当前 venv 文档。
外部 Go selector 缺少图中的目标绑定时，接收者拼写和导入路径不足以证明 used 契约，不再猜包名
或补做绑定。源码覆盖缺口应交给 CodeGraph 改进，CCR 保留本轮分析限制。

## 依赖源码材料

Language 同时负责把评审快照中的依赖声明映射到本机已安装的材料。`GoDependencyReader` 从同一
review snapshot 按当前 Hypothesis 的源码路径选择最近的 go.mod 与同目录 go.sum，选择声明版本，并校验本地 module cache 的完整源码与
锁定 checksum 一致；不下载依赖，也不执行被评审项目。它提供文件发现和有界源码读取，不补做
符号绑定或调用关系。需要分析这些材料时，仍通过 Document 交给 CodeGraph。

读取结果保留模块、版本、内容摘要和行范围，作为 dependency snapshot 进入 Unit，避免与仓库
current / baseline 源码混淆。标准库来自 CCR 实际运行的工具链，明确记录工具链版本与项目声明的
Go 版本；它不证明部署环境使用同一版本。缺少锁定版本、checksum 或本地材料时返回 unavailable。

## 能力边界

语言覆盖随依赖版本演进，使用 CodeGraph 的实际产物和 diagnostics 判断，不能用“有 grammar”推断
“有完整语义关系”。当前接入有以下边界：

- Go、Python、JavaScript/TypeScript 有专用静态分析；其他语言可能仅有声明和 outline。
- JavaScript/TypeScript 的箭头函数绑定以变量声明提供，其改动保留在文件级 residual 中；对象字面量
  中的 callable 不承诺独立符号或调用边。
- 有歧义的扩展名沿用 CodeGraph 的语言选择。外部依赖未提供源码时，不承诺解析其真实包名或关系。
- 普通文档摘要属于评审展示；依赖材料发现和外部 contract catalog 查找由 CCR 负责。

单份源码即可确定的语法事实归 gotreesitter。跨声明绑定、图关系和置信度归 CodeGraph。CCR 补充评审需要的输入、展示与消费策略，并通过集成测试验证快照、身份和缺口。

## References

- [CodeGraph](https://github.com/compforge/codegraph) — Document 分析、图模型与语言能力
- [`AGENTS.md`](../AGENTS.md) — Language 的全局职责
- [`unit-model.md`](unit-model.md) — 源码关系如何参与 Unit 与 Clue
- [`harness.md`](harness.md) — 只读源码工具与执行边界
