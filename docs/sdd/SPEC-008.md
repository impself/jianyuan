# SPEC-008：合入前独立评审、大扫除、L1–L4 知识库与 Git 门禁

- **状态**：`draft`
- **里程碑**：M2 高质量 Coding 闭环（第 2 / 2 步 —— **高质量 Coding 模式完整可用**）
- **前置依赖**：[SPEC-006](SPEC-006.md)、[SPEC-007](SPEC-007.md)
- **对应总规格**：[规格 01 第 4–6 节](../specs/01-高质量Coding引擎与知识净化.md) · [规格 03 第 7 节](../specs/03-运行时协议与隔离执行.md)

---

## 1. 最小闭环目标

补齐高质量 Coding 模式的后半程闭环与双模式共享的知识底座：
- **合入前双重把关**：Worktree 改动自动执行容器静态检查（Build/Test/Lint/可选 Semgrep）+ 启动**全新独立只读评审 Agent（独立 Pi Session）** 输出结构化评审 JSON（重复轮子/架构越层/遗留死代码/高风险改动触发器），支持最多 2 轮自动返工、高风险改动一键转安全审计；
- **定期/按需代码库大扫除**：扫描孤儿文件、零入度内部符号、废弃分支与高相似度重复函数，给出带调用图证据的置信度分级清单，用户勾选后生成单个 Worktree 清理任务；
- **L1–L4 Markdown 知识库**：Markdown 原件 + SQLite `knowledge_fts` 离线重建、代码变更自动将受影响条目置 `stale` 退出检索、侧边待办一键批量接受/忽略、跨项目隔离与脱敏提升至全局目录；
- **Git 交付与三档轻量门禁**：Stage/Commit/Push/PR 分别授权确认，个人轻量/团队协作/严格交付三档门禁拦截高危未解决与未覆盖高风险变更，支持一次一用的具名临时豁免。

## 2. 严格越界清单

- 不实现 Clearwing 六阶段安全分析内核（留给 `SPEC-009` ~ `011`，本步高风险按钮先路由至安全审计入口）。

---

## 3. 精确文件与接口契约

```text
internal/coding/
├── reviewer.go          # RunIndependentReview(): 新建只读 Pi Session + 联合容器检查输出结构化评审
└── cleanup.go           # ScanDeadCode(): 四类技术债扫描、置信度分级与保护规则

internal/knowledge/
├── store.go             # Markdown Frontmatter 读写、bindings_json 校验、全局目录脱敏提升
├── fts.go               # RebuildFTSIndex() / SearchActive() (仅检索 status='active')
└── invalidate.go        # Revision 变更自动对比 file_hash，标记 stale

internal/gitws/
└── delivery.go          # Stage/Commit/Push/PR 分步操作 + 三档门禁判定 + approvals 具名豁免记录
```

---

## 4. 关键边界条件

1. **评审会话物理独立**：独立变更评审必须使用全新 `session_id`（`role='reviewer'`），绝不复用编码主会话历史，防止“自己夸自己”。
2. **知识断网离线重建**：清空 `knowledge_fts` 并在完全断网下调用 `RebuildFTSIndex`，必须 100% 从 Markdown 原件恢复可检索结果。
3. **代码变更即时失效**：修改某源码文件生成新 Revision 后，绑定该文件的 L2/L3 知识必须立刻变为 `stale` 且从 `SearchActive` 消失。
4. **豁免一次一用**：对某次 Push 签发具名豁免后，只要重新修改提交导致 `diff_hash` 变化，旧豁免立即失效并重新拦截。

---

## 5. 原子任务拆解

- **T1**：实现 `internal/knowledge`（Markdown Frontmatter 解析、FTS5 离线重建、变更自动 `stale`、跨项目脱敏提升）及前端侧边批量待办卡。
- **T2**：实现 `internal/coding/reviewer.go`（容器检查 + 独立只读评审 Pi Session + 返工计数上限 2）并挂入 `DiffApprovalPanel`。
- **T3**：实现 `internal/coding/cleanup.go` 及项目页「代码大扫除」交互面板。
- **T4**：实现 `internal/gitws/delivery.go`（Stage/Commit/Push/PR 分步确认 + 三档门禁 + 具名豁免）。
- **T5**：在真实测试 Git 仓库跑通完整高质量 Coding 端到端闭环。

---

## 6. 验收命令与通过条件（DoD）

```powershell
$env:CGO_ENABLED="1"
go test -v -race -tags "sqlite_fts5 sqlite_json" ./internal/knowledge/... ./internal/coding/... ./internal/gitws/...
```
- [ ] 故意写一个重复工具函数并修改认证代码，独立评审准确报出 `duplication_findings` 与 `security_risk_triggers`；
- [ ] 断网重建 FTS5 正常召回，修改绑定文件后对应条目自动 `stale` 退出检索；
- [ ] 大扫除列出死函数及调用链证据，勾选后生成 Worktree 审批落地；
- [ ] 三档门禁拦截高危未解决提交，具名豁免在改动 Diff 后自动失效。
