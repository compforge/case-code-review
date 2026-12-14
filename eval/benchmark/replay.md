# 固定语料与对照回放

命令在仓库根执行。

## 可选：建立固定 corpus 并重放

从本地 clone 构建 merge-parent corpus：

```bash
uv run --project eval python -m eval.benchmark.corpus_build <repo-path> \
  --limit 30 \
  --out eval/data/corpus/<name>.json
```

用相同 corpus 对比 feature arms：

```bash
python3 -m eval.benchmark.replay eval/data/corpus/<name>.json \
  --repo <repo-path> \
  --arm base \
  --arm candidate:<feature>=on \
  --model <model> \
  --concurrency 1 \
  --runs 3 \
  --out eval/data/runs/<replay-name>
```

默认 `--schedule interleaved` 按重复轮次旋转 arm 首位；两臂三次依次执行
`base0,candidate0 → candidate1,base1 → base2,candidate2`，降低模型服务随时间变化造成的偏差。
需要复现旧的逐 arm 顺序时显式传 `--schedule arm-major`。每条 `runs.jsonl` 同时记录 schedule、
model/concurrency override、feature args，以及实际 Session 的 tool version、git head、model、features
和 params，不能只用命令行意图代替生成事实。执行失败也按 sequence 写入 `runs.jsonl`，避免终端里
看见失败、聚合数据却把该格静默丢掉。

`REPORT.md` 与 `comparisons.json` 对每个相同 repeat index 的 base/candidate Session 做确定性对比。
命令失败但已写出 Session 时，仍保留其中的 Finding、阶段记录和已落盘成本，不把失败样本当成空结果。

## Prompt / 二进制的有界对照

同一入口也支持每臂不同二进制，用于隔离嵌入式 prompt 等单一改动。两份二进制应使用相同
模型、工具、预算和生成配置；代码/提示词差异由实验记录说明，二进制 hash 不能单独证明只改了一项。

```bash
uv run --project eval python -m eval.benchmark.replay <corpus.json> \
  --arm baseline --arm candidate \
  --arm-engine baseline=<baseline-binary> --arm-engine candidate=<candidate-binary> \
  --runs 2 --concurrency 1 --timeout 10 \
  --max-tokens-budget 1500000 --max-completion-tokens 8192 \
  --max-total-tokens 6000000 --stop-after-errors 3 \
  --out eval/data/runs/<experiment> --plan-only
```

`--plan-only` 固定 `plan.json`，包括 corpus 内容 hash、每臂二进制 hash、完整顺序、case 仓库和
统一预算，不启动模型。确认计划后去掉该参数执行；已有计划逐项校验，不一致拒绝执行，不能重写既有计划。case 的 `repo` 优先于 `--repo`，运行与
Session 查找使用同一规范路径；真实复合 corpus 可以包含多个仓库。已有 `runs.jsonl` 的输出目录
不允许重跑覆盖，应使用新目录保存另一批执行。

总 token 限制是**准入软预算**：已记录输入加输出达到限制后不再启动后续 review，当前 review
可以超过它，未知、未完成或估算 usage，以及执行后找不到 Session 时，无法确认剩余预算，因此停止后续准入并保留明确的 cost unknown。每次 review 的 token 限制同样是 CCR 已有软限制。
连续命令失败可以阻止后续准入；未执行项明确记录原因。运行期间二进制或用户配置变化会停止实验，
已完成证据保留。每条已找到的 Session 另存整组内容 hash，实际模型/feature/预算仍以其原生记录为准。

本轮 R1 恢复条件实验使用如下单条候选指令，插在 “Once a path is falsified ...” 前；它保留为
实验配方，未启用到默认 prompt。重做实验时从同一 revision 先构建基线，再只加入该指令构建候选，
保存两份 prompt 与构建来源，随后恢复工作区默认值。发现效果、完成度和成本必须一起比较。

```text
- Calibrate the duration and scope of the impact. Before asserting that a fault persists, always recurs, or can never recover, trace subsequent state transitions and check whether recovery prerequisites are reachable. Recovery may limit duration without undoing an earlier loss or side effect; retain such concrete defects. If persistence depends on an unchecked condition, state that condition in `uncertainty` rather than generalizing the consequence.
```

## 恢复条件的机制样本

可生成五个匿名、可执行 oracle 验证的 before/after Git 样本：

```bash
uv run --project eval python -m eval.benchmark.recovery_cases eval/data/experiments/<new-name>
```

标签与 oracle 保存在各被评审仓库之外，不作为 review 的 background。样本覆盖后续恢复、恢复
被破坏、未确认便记录完成、恢复前已产生不可撤销副作用、运行中新材料到达。negative 标注针对
具体错误主张，不表示整个变更没有问题；例如 due-only 永久失效不成立，交替模式的重复执行仍可能成立。
这些定向开发样本不构成 held-out 泛化验证，重复运行也不增加独立案例数。

replay 的 comparison 只描述观测差异。效果匹配复用已有评价入口：

```bash
uv run --project eval python -m eval.benchmark.evaluate <run>/runs.jsonl \
  --corpus <frozen-corpus.json> --out eval/data/reports/benchmark/<experiment>
```

`--corpus` 要求相邻 `plan.json` 的内容 hash 和逐行执行身份与语料一致；重复/越界 sequence 被拒绝，缺失计划格保留为 pending/interrupted unknown，不缩小比较分母。第一次运行生成待判定
匹配，不调用 judge；可按已有 `--matches` 格式提供独立盲判，再生成 R1/R2/R3 分阶段结果。对
已被 R2 否定的错误 R1 主张，`negative_claim_proposed` 仍会选入后续 trajectory 诊断。
同时报告 positive 命中、negative 错误主张复现、未判定匹配、未完成运行和原始成本；不使用
Finding 数量或“总是沉默”作为质量改善的证据。

已有两份 Session 可直接离线比较，不调用模型：

```bash
python3 -m eval.benchmark.session_compare <baseline.jsonl> <candidate.jsonl> \
  --out eval/data/runs/<comparison-name>
```

报告分为新增报告、持续、本次未再报告、未完成可比复查四类。**新增报告不等于新引入缺陷，
本次未再报告不等于已修复**；它们只描述两次运行的观测差异。JSON 保留完整问题、匹配依据、
覆盖状态、阶段去向和成本差值，Markdown 提供摘要；这些产物与 Session 一样应留在本地 ignored 目录。

比较依据如下：

- 问题按路径、old/new 侧、类别匹配，先用原指纹，再用空白归一化的代码片段；缺少片段时才用正文。
  保留重复次数，不按同一 symbol 合并不同问题。这是可检查的启发式对应，不是语义等价或准确率；
  同片段的不同缺陷仍可能混淆，改写片段也可能无法匹配。
- `review_input` 的仓库身份和 captured change digest 一致时，按 Fragment 的前后编辑区间计算覆盖。
  Unit regrouping 或预算切分不会改变区间并集；同文件其他目标完成、工具读到文件、形成了 Unit 都不算完成。
  Unit 必须有 completed debrief，产生的 Hypothesis 必须有可关联的 Trial/Assessment，Session 也必须已结束。
- 覆盖状态保留 `completed / incomplete / outside_scope / unknown`。旧 Session 缺少输入或编辑范围、
  换了 revision、损坏记录或无法定位问题目标时，保留 unknown，不用文件名/行号重合猜测。
  digest 只标识捕获的改动材料与引用，不证明工作区所有上下文相同；跨 revision 的 rename/行号迁移不在本轮范围内。
- 对未再交付的问题，关联本次 Hypothesis、Trial 指向的 Assessment submission，展示过滤的四轴原因、
  重复抑制、复核未完成，或未找到匹配 Hypothesis。`passed_trial=false` 本身不是“已反驳”的证据。
- 成本按请求 Stage ID 汇总 llm_request/response/error，覆盖 Review 2 和未产生 debrief 的调用；Unit 数仍由 Unit debrief 统计。
  输入、输出、缓存分量单列，估算、缺失 usage 和仍在运行的调用显式计数。wall time 使用 session_end，
  不累加并发 Execution 耗时。未闭合 Session 的已落盘成本只是部分成本，未知 wall time 保留为空。
- Session source 默认纳入未闭合和末行截断的运行；完整实验样本用 RecordingQuery 的
  `attributes={"closed": True, "recording_incomplete": False}` 筛选，运行健康统计保留全部状态。
- Review 2 超时且没有有效 Assessment 时保持未评估；历史系统兜底不算完成证据。
  已在超时前提交的有效判断和 Finding 继续保留。

固定 corpus 的准入应同时满足：merge-parent 范围在目标仓库可解析；dry-run 能形成预期 Unit；健康
smoke 完整结束；轨迹实际产生本实验所需的行为分母。优化 search 时，应优先选少量单 Unit 且有
search 命中的样本，避免多 Unit 并发健康问题先于工具差异主导结果。候选与真实运行产物继续放在
ignored `eval/data/`，不为共享实验命令提交真实源码、finding 或 Session。

同工作负载比较时同时看 finding 质量、token/轮数成本和 incomplete/timeout；不能仅用 finding
数量或随 search volume 一起变化的比例判断优劣。search 投影实验以每个完成 Unit 的实际
`read_files` range 数为主指标，并把完整落在 expanded span 内的重复读与向 span 外补证分开报告。

## 评审流水线的历史基线

下面的 21 个 Unit 来自一次早期回放，当时 R1 使用终态批量提交。它解释了为何要逐条提交、为收卷预留预算并限制重复探索。当前执行契约见 [评审流程](../../docs/review-pipeline.md)。这些数字只描述这一批样本。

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

第 1～10、11～20、21～30 轮分别消耗约 307 万、467 万、472 万输入 token。第 10 轮之后的输入占约 75%。
一个仅修改注释的 Unit 在第一轮就识别了变更范围，随后继续检查调用方和周边模块，直到第 28 轮才结束，最终没有提交假设。
样本中调查工具大多执行成功，成本主要来自持续探索和重复携带历史。所有主张都在第 22 轮以后提交，
因此仅凭这份轨迹把轮次上限直接降到 10 会截断全部已观察到的提交。

当时启用 Plan 的 7 个 Unit 中有 5 个截断，未启用的 14 个中有 1 个截断。变更规模同时影响 Plan 选择和耗时。
要判断 Plan 本身的收益，应在同一批样本上分别运行 `plan=on/off`，按真实调用记录核实哪些 Unit 执行了 Plan。
另有 14 条假设为 low severity，比较阶段收益时还要看它们最终是否值得交付。

### 如何设计后续对照

| 要验证的机制 | 固定条件与比较方式 | 关注的结果 |
|---|---|---|
| 增量提交与收卷 | 固定模型、语料和调查预算，先比较提交时机，再调低轮次 | 首条假设所在轮次、收卷成功率、截断和未复核数 |
| Unit 分组 | 固定 diff 与入选范围，分别比较文件分组、Symbol 分组和聚合关系排序 | 编辑覆盖、预算切断、跨 Unit 重读、R1 次数与完成率 |
| 上下文和工具 | 分别改变预载、历史压缩或搜索展开策略 | 每个完成 Unit 的输入 token、搜索无命中率、无假设 Unit 耗时 |
| 模型路由 | 固定候选模型池，按每次响应的端点核对是否切换 | 首次响应、总耗时、重试、费用和判断一致性 |
| R2 复核 | 固定 R1 假设与可见证据，单独回放复核策略 | Lane 排队、证据复用、四轴分布、receipt 缺口、Trial 拦截原因 |

分组对照中，`callchain=off` 只提供按文件处理的基准。隔离聚合关系排序的影响需要控制实现版本或使用固定的容量竞争测试。
所有对照都应同时报告重要问题与次要问题的召回、误报和重复，抽查被早停或拦截的样本。
记录 wall time、模型累计耗时、P50/P95 轮次和每条保留假设的 token。未完成和未判定样本单列，避免把少审误读成成本优化。
