# SPEC-007：高质量 Coding 前半程（读前过滤、写前复用与伴随清理）

- **状态**：`draft`
- **里程碑**：M2 高质量 Coding 闭环（第 1 / 2 步）
- **前置依赖**：[SPEC-004](SPEC-004.md)、[SPEC-005](SPEC-005.md)
- **对应总规格**：[规格 01 第 2–3 节](../specs/01-高质量Coding引擎与知识净化.md)

---

## 1. 最小闭环目标

把「读前净化 → 写前复用 → 改后顺手清垃圾」正式接入编码工作台：
- **读前上下文净化**：结合 `SPEC-004` 的 `liveness` 标签与可选导入的运行时/覆盖率 JSON（`lcov`/`go cover`/`pytest-cov`/自定义活跃清单），自动屏蔽 `dead` 文件和禁读目录，按 P0–P3 优先级装配精简活跃上下文，在输入框顶部展示 `已过滤 N 个死代码 / M 个禁读目录`（支持展开查看与单项临时放行）；
- **写前复用引导**：给编码 Pi 注册 `find_reusable_symbols` 工具并在系统提示中强制要求新增抽象前先检索现有模块；
- **改后增量伴随清理**：AI 每次改完 Worktree，Go 自动对 Diff 跑增量 Tree-sitter 引用分析，列出“本次改动导致入度归零的内部符号与无用导入”，提示在同一 Worktree 中顺手清理。

## 2. 严格越界清单

- 不做独立只读评审 Agent 与代码库定期大扫除（留给 `SPEC-008`）；
- 不做 L2–L4 Markdown 知识库批量审批 UI（留给 `SPEC-008`，本步仅留好 L2 规则插槽）。

---

## 3. 精确文件与接口契约

```text
internal/coding/
├── runtime_signal.go    # 导入外部活跃度/覆盖率 JSON 并叠加更新 symbols.liveness
├── context_filter.go    # BuildContext(): P0–P3 Token 预算装配、屏蔽 dead/denied、返回过滤明细
├── reuse_finder.go      # find_reusable_symbols() 基于 L1 符号表召回现有可复用函数/组件签名
├── companion_clean.go   # Diff 增量分析：仅识别“本次改动致死”的内部符号与无用 import/include
└── coding_test.go       # 端到端测试死代码不进入上下文、复用召回命中、精准识别本次致死符号
```

---

## 4. 关键边界条件

1. **绝不误删历史遗留代码**：仓库原本就有一个 0 引用的旧函数 `legacyFoo()`，本次改动只替换了 `bar()`；`companion_clean` 只能报 `bar()` 废弃，**严禁**把原本就死的 `legacyFoo()` 混进伴随清理清单。
2. **用户显式 `@` 覆盖**：如果用户明确 `@` 点名了一个被标为 `dead` 的文件，上下文净化器必须放行该文件（但 `denied_paths` 禁读目录依然绝对拒绝）。
3. **无外部流量信号零退化**：未导入线上流量/覆盖率文件时，纯靠静态调用图正常工作。

---

## 5. 原子任务拆解

- **T1**：实现 `runtime_signal.go` 解析主流覆盖率/活跃 JSON 并叠加 `liveness`。
- **T2**：实现 `context_filter.go` 接入编码主会话，前端上线输入框顶部上下文净化状态条与展开弹窗。
- **T3**：实现 `reuse_finder.go` 并注册为编码 Pi 代理工具。
- **T4**：实现 `companion_clean.go` 在 Worktree 改完后自动产出本次致死符号清单并反馈给编码 Agent 清理。
- **T5**：真实样本测试验证整条编码净化链路。

---

## 6. 验收命令与通过条件（DoD）

```powershell
$env:CGO_ENABLED="1"
go test -v -race -tags "sqlite_fts5 sqlite_json" ./internal/coding/...
```
- [ ] 在含死代码文件的测试项目提问，检查实际发给 Pi 的上下文载荷：`dead` 文件零出现，UI 状态条准确显示屏蔽数量；
- [ ] 在含既有工具函数的项目里要求新增类似功能，验证 Agent 调用 `find_reusable_symbols` 并复用现有实现；
- [ ] 替换旧函数后 `companion_clean` 精准检出被替换的旧函数、不误报历史遗留死函数。
