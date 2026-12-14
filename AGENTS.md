# AGENTS.md — case-code-review (`ccr`)

## 项目定位与边界

CCR 是以 Unit 为评审边界、检查改动是否守住既有契约的 AI code review CLI。它基于
[open-code-review](https://github.com/alibaba/open-code-review) 重写并独立演进，衍生归属见 [NOTICE](NOTICE)。

## 从 Diff 到 Finding

```text
Git diff → Fragments → 局部图 → 关系查询 → 容量约束图划分 → Unit 列表
                                                         ├─ Unit A → Review Pipeline → 0..N Findings
                                                         └─ Unit B → Review Pipeline → 0..N Findings

每个 Unit 的流水线
R1 调查 ── Hypothesis ──▶ R2 复核 ── Assessment ──▶ R3 裁决 ──▶ Finding
```

每个获准执行的 Unit 有独立的时间预算和一条 [Review Pipeline](docs/review-pipeline.md)。
R1 每提交一条成熟假设，R2 就能开始复核。R1、R2 通过 Harness 运行 PiG Agent，R3 按确定性规则裁决。
同一条 R2 Lane 可以连续处理来自多个 Unit 的假设，证据与结果归来源 Unit。
全仓扫描走独立的 `scan file → Harness execution → Finding` 路径。

## 职责边界

| 项目 | 负责什么 |
|---|---|
| RepoKit | 捕获变更，识别 Repository、Component 和文件角色，拆分 Fragment 并校验编辑覆盖 |
| CodeGraph | 在同一快照上提供 Symbol、Document、Directory 三层图、关系查询和诊断 |
| PiG | 运行 Agent Loop，处理模型协议、消息轮次和工具调度 |
| Agent Ledger | 提供 SessionView、JobView 等共享观测模型和构建能力 |
| CCR | 选择评审目标，按图证据和容量组装 Unit，组织 Clue，编排评审、记录结果并评估效果 |

## 按任务定位代码与文档

除 CLI 和评测目录外，代码路径均相对 `internal/`。命令参数、模板与规则从 `cmd/ccr/` 和 `config/` 进入。

| 要回答的问题 | 改动入口 | 设计依据 |
|---|---|---|
| 哪些文件需要评审，项目声明了哪些契约？ | `project/`、`material/` | [Repository](docs/repository.md) |
| 哪个版本的声明或使用点能支持这条关系？ | `language/` | [Language](docs/language.md) |
| 哪些编辑一起审，附带什么上下文？ | `runner/formation/grouping/`、`runner/formation/`、`unit/` | [Unit 与评审上下文](docs/unit-model.md) |
| 假设如何复核、裁决和交付？ | `runner/` 下的 `unitreview/`、`hypothesisreview/`、`trial/` | [评审流程](docs/review-pipeline.md) |
| 一次 Agent 执行如何调用模型、使用工具和收卷？ | `harness/`、`transcript/`、`llm/` | [Harness](docs/harness.md) |
| 怎样追踪一次判断、定位失败或比较成本？ | `recording/`、`session/`、`viewer/`、仓库根的 `eval/` | [可观测性](docs/observability.md) · [评测](eval/README.md) |

## 跨模块约定

- 源码、图与仓库契约都要绑定到对应的 before 或 after 快照。无法绑定的身份保留为 unknown。契约定义、`spec.json` 和 `specgen` 由 [spec-case](https://github.com/compforge/spec-case) 维护。
- 评审领域通过消息、工具、hook 和事件接入 Harness。领域判断留在阶段包。评审只读，Finding 是否发布由调用方决定。
- 容量不足时保留目标并报告边界。退出前汇合在途工作，保留已接受的结果，最终排序独立于完成顺序。未完成 Unit 和未复核假设必须可见，判定 clean 需要完成证据。
- Review 日志保存业务结果和 Operation，CCR Session 保存模型与工具事实。Viewer、export、stats 和 eval 按明确身份关联同一批记录。

## 开发与验证

- 改动代码后，递增 `VERSION`。
- Go 通用操作优先使用标准库或 `go-stdx`。提交 Go 改动前运行 `go build ./...` 和 `go test ./...`。
- 修改 Knowledge、Unit 组装或 Clue 时，核对项目或源码事实的来源、目标改动覆盖和证据相关性。
- 修改 Execution 时，验证终态、资源边界和失败可见性。修改评审策略时，用 Session 和人工标签核对具体判断，
  同时比较 wrong、missed、完成度与成本。
