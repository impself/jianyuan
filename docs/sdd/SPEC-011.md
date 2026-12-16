# SPEC-011：容器 PoC 与补丁判据（`E3→E4`）、机制记忆与 3 轮变体循环

- **状态**：`draft`
- **里程碑**：M3 Clearwing 专业安全分析内核（第 3 / 4 步）
- **前置依赖**：[SPEC-005](SPEC-005.md)、[SPEC-006](SPEC-006.md)、[SPEC-010](SPEC-010.md)
- **对应总规格**：[规格 02 阶段 4 与阶段 5](../specs/02-专业安全分析内核与审计流水线.md)

---

## 1. 最小闭环目标

完成 Clearwing 最具含金量的 **动态实证闭环（补丁判据）** 与 **自我进化收尾（机制记忆 + 变体循环 + 修复单）**：
- **阶段 4 容器 PoC 与补丁判据**：
  1. 在 Docker/Podman 容器中真实构建基线版本（记录产物 SHA-256），跑通 PoC 触发崩溃/异常 → 证据升至 **`E3`**；
  2. 在独立 Worktree 编写**最小防御性补丁**；
  3. 容器内重新编译并重跑 PoC + 正常功能回归——**仅当原 PoC 漏洞彻底消失且正常功能未受损（无偷删断言/吞异常），才升至 `E4（补丁判据证实：根因已解释）`**；
  4. 无容器环境时明确 `blocked` 并停留在 `E2`，支持人工「受限关闭（接受残余风险）」。
- **阶段 5 机制记忆与变体循环（最多 3 轮）**：
  - 将 `E2+` 漏洞根因模式与典型误报模式沉淀为 L4 机制记忆候选；
  - 用已证实漏洞的 AST/关键词指纹全仓搜索同源变体 → 派发 Variant Hunter → **新变体强制走 `SPEC-010` 对抗独立盲复核**，最多循环 **3 轮**（新增为 0 或满 3 轮立即终止）。
- **修复单跨模式交接**：对已确认漏洞一键生成结构化 `RepairTicket`（带入根因、证据清单、功能回归标准及阶段 4 已验证的最小补丁），交 Coding 模式在独占 Worktree 中走人工逐 Hunk 审批，落盘后核对最终版本一致才标 `resolved`。

## 2. 严格越界清单

- 不实现 5 格式冻结报告导出与 Windows 安装包打包（留给 `SPEC-012`）。

---

## 3. 精确文件与接口契约

```text
internal/audit/
├── patch_proof.go       # RunPatchProof(): 四步容器验证(基线构建→PoC→最小补丁→重编双回归) + E3/E4 晋级校验
├── mechanism_memory.go  # ExtractMechanismMemory(): 提取漏洞/误报模式写入 knowledge_entries (L4 candidate)
├── variant_loop.go      # RunVariantHunting(): AST/文本指纹检索 → Variant Hunter → 强制回流盲复核 (硬上限 3 轮)
├── repair_bridge.go     # CreateRepairTicket() / AcceptRepair(): 跨模式交接、落盘版本一致性核验 → resolved
└── closure_test.go      # C 内存越界靶场与 Python 注入靶场端到端测试 E2→E3→E4 + 变体循环上限测试
```

---

## 4. 关键边界条件

1. **构建产物失配拦截**：若重编译失败或产物 SHA-256 与基线未变化（或拿旧产物顶替），必须直接标 `failed` 禁止晋升 `E4`。
2. **反作弊回归检查**：补丁若删除原有功能测试断言、吞掉异常或导致正常业务输出缺失，禁止标 `E4` 或 `resolved`。
3. **变体循环防发散**：人工构造持续产出相似模式的代码，验证循环在第 3 轮结束时强制停止（`variant_round <= 3`），且每条变体均有独立 `finding_reviews` 记录。
4. **应用后内容不一致防误关**：审批前原文件被改或最终应用结果与回归验证选区不一致时，状态保持 `verifying` 不得标为 `resolved`。

---

## 5. 原子任务拆解

- **T1**：实现 `patch_proof.go`（对接 `SPEC-005` Worktree 与 `SPEC-006` 容器执行器，严格记录 `executions` 与构建产物 SHA-256）。
- **T2**：实现 `mechanism_memory.go` 与 `variant_loop.go`（硬上限 3 轮 + 强制盲复核）。
- **T3**：实现 `repair_bridge.go` 打通「安全审计已确认问题 → Coding Worktree 审批 → 核对最终版 → `resolved`」。
- **T4**：前端在问题详情抽屉接入「运行补丁判据」「生成修复单交编码」与变体轮次标记。
- **T5**：在有/无容器两种环境下对 C 与 Python 靶场项目跑通实测。

---

## 6. 验收命令与通过条件（DoD）

```powershell
$env:CGO_ENABLED="1"
go test -v -race -tags "sqlite_fts5 sqlite_json" ./internal/audit/...
```
- [ ] C 靶场（含真实缓冲区溢出 + 同源变体函数）：完整观察到 `E2 → E3(ASan崩溃日志) → E4(最小补丁重编后PoC通过且功能测试全绿)`，随后变体循环自动挖出同源变体并过盲复核；
- [ ] Python 靶场（含真实命令注入）：完整跑通 `E3 → E4` 与 `RepairTicket` 交 Coding 审批落盘标 `resolved`；
- [ ] 变体循环验证严格不超过 3 轮；无容器时优雅降级为 `blocked` 保持 `E2`。
