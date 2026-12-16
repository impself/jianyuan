# SPEC-008：分级评审、大扫除、L1–L4 知识库、Git 门禁与消融对照

- **状态**：`draft`
- **里程碑**：M2 高质量 Coding 闭环（第 2 / 2 步 —— **高质量 Coding 模式完整可用并完成对照实证**）
- **前置依赖**：[SPEC-006](SPEC-006.md)、[SPEC-007](SPEC-007.md)
- **对应总规格**：[规格 01 第 4–6 节](../specs/01-高质量Coding引擎与知识净化.md) · [规格 03 第 7 节](../specs/03-运行时协议与隔离执行.md) · [规格 05 第 2.2 节](../specs/05-桌面界面与质量验收标准.md)

---

## 1. 最小闭环目标

补齐高质量 Coding 模式的后半程闭环，并通过对照实验实证整体净收益：
- **合入前分级把关（Highest-Tier-Wins 短路判定，消除条件重叠）**：
  - 确定性检查（容器内 Build / Test / Lint / 变更 Semgrep）**始终必跑**；
  - 有效改动行数排除纯空白/纯格式/纯注释与自动生成文件，并以用户最终选中 Diff 为准；按 **Tier 3 → Tier 2 → Tier 1** 依次短路判定：**Tier 3（高风险/修复单/>200 行/≥4 文件）执行完整独立评审（优先异构模型）**；**Tier 2（改公共签名/新增或≥2 文件/>30 行/或确定性检查未执行或失败）执行单轮轻量评审**；仅其余小改且确定性检查全绿才入 **Tier 1（默认跳过 AI 评审）**；
- **定期/按需代码库大扫除**：输出 `unreferenced` / `unreachable`（含循环孤岛）与重复函数的人工待审线索，任何静态可达性结论绝不自动删代码，须人勾选进 Worktree 审批；
- **L1–L4 Markdown 知识库**：Markdown 原件 + SQLite `knowledge_fts` 离线重建、代码变更自动标 `stale` 退出检索、侧边待办批量确认、跨项目脱敏提升；
- **Git 交付与三档轻量门禁**：Stage/Commit/Push/PR 分步授权，三档门禁与一次一用具名豁免；
- **开发基准集六组补全对照**：在 **开发基准集（`eval/dev-bench/`）** 上完成 **G1 vs G0（单独知识）**、**G3-R vs G2R（叠加知识）** 与 **G3 vs G3-R（AI 评审边际收益）**，严禁触碰最终独立验收集。

## 2. 严格越界清单

- 不实现 Clearwing 六阶段安全分析内核（留给 `SPEC-009` ~ `011`，本步高风险按钮先路由至安全审计入口）。

---

## 3. 精确文件与接口契约

```text
internal/coding/
├── reviewer.go          # ClassifyReviewTier() + RunGradedReview(): Tier1跳过 / Tier2轻量 / Tier3完整(优先异构)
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

1. **Highest-Tier-Wins 确定性边界**：① 单文件改 15 行但改了导出函数签名 → 必命中 `Tier2`（不落入 `Tier1`）；② 单文件改 5 行但容器未启用导致确定性检查未运行 → **禁止进入 `Tier1` 自动免评审**；③ 单文件改 5 行非高风险且确定性全绿 → 命中 `Tier1`（评审 AI 调用增量为 `0`）。
2. **高风险完整评审独立隔离**：`Tier3` 评审必须新建独立 `session_id`（`role='reviewer'`），优先异构模型，绝不复用编码主会话历史。
3. **知识断网离线重建与即时失效**：清空 `knowledge_fts` 在断网下可 100% 从 Markdown 重建；修改绑定文件后对应知识立刻标 `stale` 退出检索。
4. **豁免一次一用**：对 Push 签发具名豁免后，修改提交导致 `diff_hash` 变化，旧豁免立即失效。

---

## 5. 原子任务拆解

- **T1**：实现 `internal/knowledge`（Markdown 解析、FTS5 离线重建、变更自动 `stale`、跨项目脱敏提升）及侧边批量待办卡。
- **T2**：实现 `internal/coding/reviewer.go`（`ClassifyReviewTier` + Tier1/Tier2/Tier3 分级执行）并接入 `DiffApprovalPanel`。
- **T3**：实现 `internal/coding/cleanup.go` 及项目页「代码大扫除」交互面板。
- **T4**：实现 `internal/gitws/delivery.go`（Stage/Commit/Push/PR 分步确认 + 三档门禁 + 具名豁免）。
- **T5**：在 **开发基准集（`eval/dev-bench/`）** 上运行 **G1、G3-R、G3**，与 `SPEC-006/007` 留档的 **G0、G2、G2R** 合并成完整 6 组开发期对照表，决定每项智能机制是否保留或默认关闭（严禁触碰独立验收集）。

---

## 6. 验收命令与通过条件（DoD）

```powershell
$env:CGO_ENABLED="1"
go test -v -race -tags "sqlite_fts5 sqlite_json" ./internal/knowledge/... ./internal/coding/... ./internal/gitws/...
```
- [ ] 单文件小改且确定性检查通过命中 `Tier1`（零 AI 评审调用）；单文件 15 行改公共签名或无容器跳过检查必入 `Tier2`；认证改动必入 `Tier3`；
- [ ] 断网重建 FTS5 正常，修改绑定文件后对应条目自动 `stale` 退出检索；
- [ ] 三档门禁拦截高危未解决提交，具名豁免在改动 Diff 后自动失效；
- [ ] 已在开发基准集完成 6 组（`G0/G1/G2/G2R/G3-R/G3`）增量对照分析并留档：每项保留机制均满足净收益保留条件（**质量改善，或质量持平且平均 Token/返工降 ≥ 15%**），否则已明确记录默认关闭（且未触碰独立验收集）。
