# SPEC-007：高质量 Coding 前半程（正交排序降权、复用引导与分组伴随清理）

- **状态**：`draft`
- **里程碑**：M2 高质量 Coding 闭环（第 1 / 2 步）
- **前置依赖**：[SPEC-004](SPEC-004.md)、[SPEC-005](SPEC-005.md)、[SPEC-006](SPEC-006.md)（含 M1 开发基准集 G0）
- **对应总规格**：[规格 01 第 2–3 节](../specs/01-高质量Coding引擎与知识净化.md)

---

## 1. 最小闭环目标

把「正交排序降权 → 写前复用 → 同 Worktree 功能/清理分组审批」接入编码工作台，并在**开发基准集**上做单变量增量验证：
- **读前正交排序降权（绝不因静态可达性硬屏蔽业务代码）**：结合 `SPEC-004` 的五档 `reachability`、`is_deprecated` 与可选运行时覆盖率正向加权——仅对 `unreferenced` / `unreachable` 做 RepoMap 自动排序降权（**保留完整显式搜索与精准召回能力**）；`is_deprecated=1` 不屏蔽阅读、仅在复用推荐中抑制；硬屏蔽严格限定在 `projects.denied_paths`（安全禁区）与 `projects.context_ignore_paths`（用户手工检索偏好）；
- **写前复用引导**：给编码 Pi 注册 `find_reusable_symbols` 工具，新增逻辑前先检索现有活跃模块（自动降权/过滤 `is_deprecated=1` 的旧接口）；
- **同 Worktree 分组伴随清理**：改完功能（`group: "feature"`）后，Go 跑增量 Tree-sitter 影响分析找出本次致死的内部符号，清理改动归入同一 Worktree 的独立分组（`group: "cleanup"`），前端分栏展示并允许用户**分别勾选、独立批准**；
- **内部 Feature Flag 与开发集增量验证**：为「上下文排序」与「复用引导」内置评测配置开关（不暴露给普通用户 UI），在**开发基准集（`eval/dev-bench/`）**上运行 **G2（仅排序）vs G0** 与 **G2R（排序+复用）vs G2**（**严禁触碰最终独立验收集**）。

## 2. 严格越界清单

- 不做分级 AI 评审与代码库定期大扫除（留给 `SPEC-008`）；
- 不做 L2–L4 Markdown 知识库批量审批 UI（留给 `SPEC-008`）；
- **严禁使用最终独立验收集（`eval_data/heldout/`）进行参数调试或反复重跑**。

---

## 3. 精确文件与接口契约

```text
internal/coding/
├── flags.go             # 内部评测 Feature Flag: EnableContextRanking / EnableKnowledge / EnableReuseGuide / EnableAIReview
├── runtime_signal.go    # 导入外部活跃度/覆盖率 JSON，仅作排序正向加权信号（零命中不判死）
├── context_filter.go    # BuildContext(): 按五档 reachability 排序降权；仅硬屏蔽 denied_paths 与 context_ignore_paths
├── reuse_finder.go      # find_reusable_symbols() 基于 L1 符号表召回可复用签名，排除/降权 is_deprecated=1
├── companion_clean.go   # Diff 增量分析：仅识别“本次改动致死”的内部符号，标记清理 Hunk 为 group="cleanup"
└── coding_test.go       # 测试动态调用/函数指针/循环孤岛不被误屏蔽、@deprecated可读但不推荐复用、功能与清理分组独立勾选
```

---

## 4. 关键边界条件

1. **动态调用、函数指针与 `@deprecated` 零误杀**：Python `getattr` 插件、C++ 函数指针、互相调用孤岛（`unreachable`）及带 `@deprecated` 标记的老业务函数，全部保留完整可读取与搜索能力；`@deprecated` 仅在 `find_reusable_symbols` 推荐中被抑制。
2. **功能与清理互不绑架**：用户可只勾选 `feature` 分组应用落盘，放弃 `cleanup` 分组；两者共用同一个 Worktree 但独立计算 `selection_hash`。
3. **绝不误删历史遗留代码**：仓库原本就无引用的旧函数不得混入本次伴随清理。
4. **防评测过拟合与保留门槛**：排序权重调试仅允许在 `eval/dev-bench/`（开发基准集）中进行；某项机制仅在开发集实证 **「质量改善（且成本不超限）」或「质量持平且效率改善（Token/返工降 ≥ 15%）」** 时保留，否则默认关闭，绝不碰 `eval_data/heldout/`。

---

## 5. 原子任务拆解

- **T1**：实现 `flags.go` 与 `runtime_signal.go`（正向覆盖率加权）。
- **T2**：实现 `context_filter.go`（五档可达性排序降权 + 仅硬屏蔽禁区与用户忽略路径）及前端上下文净化状态条。
- **T3**：实现 `reuse_finder.go`（抑制 `is_deprecated`）并注册为编码 Pi 代理工具。
- **T4**：实现 `companion_clean.go` 将伴随清理 Hunk 标记为 `cleanup` 分组，与 `SPEC-005` 双栏独立审批对接。
- **T5**：在 **开发基准集（`eval/dev-bench/`）** 上执行 **G2 vs G0** 与 **G2R vs G2** 单变量增量实测并记录分析。

---

## 6. 验收命令与通过条件（DoD）

```powershell
$env:CGO_ENABLED="1"
go test -v -race -tags "sqlite_fts5 sqlite_json" ./internal/coding/...
```
- [ ] Python 动态插件、C++ 函数指针、循环孤岛与 `@deprecated` 函数均不被误屏蔽；`@deprecated` 在复用推荐中被抑制；
- [ ] 功能修改与伴随清理在同一 Worktree 内分栏展示，实证可“仅应用功能修改、跳过清理”；
- [ ] 已在 **开发基准集（`eval/dev-bench/`）** 跑完 `G2 vs G0` 与 `G2R vs G2` 对照并留存数据，核实每项保留机制均满足净收益保留条件（质量改善，或质量持平且 Token/返工降 ≥ 15%；且未触碰独立验收集）。
