# SPEC-010：ScanFlow 8 并发 ReAct Hunter 与对抗独立盲复核（`E0→E2`）

- **状态**：`draft`
- **里程碑**：M3 Clearwing 专业安全分析内核（第 2 / 4 步）
- **前置依赖**：[SPEC-009](SPEC-009.md)
- **对应总规格**：[规格 02 阶段 2–3](../specs/02-专业安全分析内核与审计流水线.md) · [规格 03 第 4 节](../specs/03-运行时协议与隔离执行.md) · [规格 04 状态机](../specs/04-数据模型与核心状态机.md)

---

## 1. 最小闭环目标

打通安全分析最核心的 **多 Agent 并发狩猎 + 对抗式盲复核** 闭环：
- **ScanFlow 调度器**：按 `A → B → C` 优先级以默认 **8 并发**（可配 `1..16`）调度 `work_items`，支持任务暂停、取消、调整待执行优先级、轻量费用/步数/时长上限熔断与崩溃断点续跑；
- **阶段 2 并行 ReAct Hunter**：每个 `work_item` 启动独立只读 Pi Session，喂入阶段 0 静态简报 + L3 业务规则，通过受控只读工具（`read_code_slice`/`get_callers`/`get_callees`/`find_symbol`/`search_code`）最多 15 步深挖，输出结构化 `CandidateFinding`（Go 核实文件路径/行号/哈希有效后晋升 `E1`）；
- **阶段 3 对抗独立盲复核**：每条候选发现自动新建**全新只读 Verifier Pi Session**，严格构造中性盲复核材料包（剥离 Hunter 推理、置信度、历史意见），优先异构模型从证伪视角找反证；默认 1 轮，分歧或高危最多追加第 2 轮，两轮仍分歧交人工裁决，通过则升至 **`E2`**；
- **问题管理与盲复核 UI**：上线问题列表、7 种处置状态操作（`approvals` 留痕）、五维真实覆盖统计（分子/分母 + 缺项原因）与盲复核对比抽屉。

## 2. 严格越界清单

- 不实现容器 PoC 编写与补丁判据（留给 `SPEC-011`）；
- 不实现机制记忆沉淀、变体循环与冻结多格式报告导出（留给 `SPEC-011` / `SPEC-012`）。

---

## 3. 精确文件与接口契约

```text
internal/scanflow/
├── scheduler.go         # 8并发只读池 + 优先级动态调整 + Pause/Resume/Cancel + RecoverOnStartup()
└── scheduler_test.go    # 并发度压测、暂停释放进程、重启从已完成 work_items 续跑不重做

internal/audit/
├── hunter.go            # 单 WorkItem ReAct Hunter 编排（Pre-Analysis Brief 装配、15 步/4 步无进展护栏、JSON Schema 解析）
├── verifier.go          # BlindReviewPackage 构造(隔离审计留证)、异构模型选择、1-2 轮对抗复核、E0→E2 晋级
├── findings_service.go  # 7 种处置状态机强校验、三轨状态管理、五维覆盖计算 (coverage summary)
└── hunt_verify_test.go  # 核验盲复核材料包绝对不含 Hunter 推理、异构模型不可用不静默降级、断网/重开恢复

frontend/src/components/
├── FindingsBoard.tsx    # 问题列表（7状态 / 证据阶梯徽章 / 跨版本变化 / 真实覆盖分子分母）
└── BlindReviewDrawer.tsx # 源码高亮 + 盲复核对比（人工首次提交前折叠已有意见）+ 裁决按钮
```

---

## 4. 关键边界条件

1. **盲复核严格防泄漏**：编写自动化断言检查落盘的 `finding_reviews.package_art_id` 内容——绝对不能出现 Hunter 的推理文本、置信度数字、其他 Verifier 结论或历史人工判断。
2. **禁止多数票自动接受**：第 1 轮与第 2 轮结论分歧时，必须标为待人工裁决（停留在未决），绝不自动设为 `confirmed`。
3. **断点续跑零重复**：8 并发跑完 10 个中的 4 个工作项后强杀应用重开，已完成的 4 个保持 `completed` 不重跑，遗留 `sending` 调用标为 `unknown` 不重发，点击恢复仅继续剩余 6 个。
4. **覆盖率绝不造假**：仅读过文件但 Hunter 中途超时/取消的 WorkItem，计入缺项原因，绝不计入已完成分子。

---

## 5. 原子任务拆解

- **T1**：实现 `internal/scanflow` 并发池、轻量熔断暂停、崩溃启动自检与断点恢复。
- **T2**：实现 `internal/audit/hunter.go` 并发 ReAct 狩猎与 Go 侧 `E0→E1` 源码引用哈希核实。
- **T3**：实现 `internal/audit/verifier.go` 盲复核材料包隔离、异构模型调度、2 轮上限与 `E1→E2` 晋级。
- **T4**：实现 `internal/audit/findings_service.go`（7 种状态机、五维真实覆盖计算）与前端 `FindingsBoard` / `BlindReviewDrawer`。
- **T5**：全流程联调测试（含模拟并发中断与重启恢复）。

---

## 6. 验收命令与通过条件（DoD）

```powershell
$env:CGO_ENABLED="1"
go test -v -race -tags "sqlite_fts5 sqlite_json" ./internal/scanflow/... ./internal/audit/...
```
- [ ] 16 个工作项在 8 并发下平稳跑完，任意时刻并发 `pi-runner` 数 ≤ 8；
- [ ] 随机抽检盲复核 `package_art_id` 原件，确认 100% 剥离 Hunter 推理与历史意见；
- [ ] 强杀重启后已完成工作项不重跑、`unknown` 调用不重发；
- [ ] 前端准确展示 `E0..E2` 证据阶梯、7 种状态及五维分子/分母与缺项原因。
