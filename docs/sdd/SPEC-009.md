# SPEC-009：安全阶段 0 污点分析与阶段 1 风险打分 / A-B-C 切片

- **状态**：`draft`
- **里程碑**：M3 Clearwing 专业安全分析内核（第 1 / 4 步）
- **前置依赖**：[SPEC-004](SPEC-004.md)、[SPEC-006](SPEC-006.md)
- **对应总规格**：[规格 02 阶段 0 与阶段 1](../specs/02-专业安全分析内核与审计流水线.md)

---

## 1. 最小闭环目标

完成整个 Clearwing 流水线的 **纯代码确定性前端（零 LLM 调用！）** 与安全审计工作台入口：
- **阶段 0 补全**：在 `SPEC-004` 调用图与可达性基础上，补齐 **正则 + AST 危险 Sink 扫描**、**C/C++ 与 Python 过程内污点分析（Source → Sanitizer → Sink）**，并整合 `SPEC-006` 容器化 Semgrep 旁路输出；
- **阶段 1 打分与切片**：结合攻击者可达跳数、未净化污点、危险 Sink 密度、Semgrep 高危与挂载的 L3 业务文档敏感区，按透明公式算出 `RiskScore`；以文件为单位切分 `work_items`，**超大文件（> 400 行或 > 6 个入口）按入口点 + 局部调用簇二次切分**，划为 **A / B / C 三档** 并生成每项的阶段 0 静态简报 Artifact；
- **审计工作台入口与六阶段看板**：上线四大审计入口（变更/业务专项/全项目/历史复查）启动预览页与顶部 6 阶段进度条，阶段 0–1 跑完即可直观看到所有 A/B/C 工作项、污点链路和风险分构成。

## 2. 严格越界清单

- 不启动阶段 2 并行 ReAct Hunter 与模型调用（留给 `SPEC-010`）；
- 不实现盲复核与补丁判据（留给 `SPEC-010` / `SPEC-011`）。

---

## 3. 精确文件与接口契约

```text
internal/analyzer/
├── patterns.go          # C / C++ / Python 危险 Sink AST 查询 + 正则硬编码密钥/TLS 扫描
├── taint_c.go           # C / C++ 函数级过程内污点追踪 (形参/recv/getenv → 赋值/指针/拼接 → memcpy/strcpy/system)
├── taint_py.go          # Python 函数级过程内污点追踪 (request/input/argv → 赋值/f-string → eval/subprocess/SQL/open)
└── pipeline.go          # AnalyzeRevision(): 汇总文件画像 + Semgrep 旁路结果并按 file_hash 缓存

internal/audit/
├── planner.go           # BuildWorkItems(): 透明 RiskScore 计算、大文件入口二次切片、A/B/C 分档与 Brief Artifact 生成
└── planner_test.go      # C / C++ / Python 漏洞靶场样本测试：验证零LLM调用、污点精准命中、大文件正确切片

frontend/src/views/
└── AuditView.tsx        # 升级为完整审计首页：四类场景启动预览、6阶段进度条、A/B/C工作项列表与风险明细抽屉
```

---

## 4. 关键边界条件

1. **严格零 LLM 调用**：跑完阶段 0 + 阶段 1 后核对 `model_calls` 表增量必须严格为 `0`。
2. **大文件二次切片不遗漏入口**：构造一个 650 行含 8 个入口函数的 C 文件，必须自动切为多个子 `work_items` 且 `entry_symbol` 非空、覆盖全部 8 个入口。
3. **净化识别区分**：在污点路径上加明确边界校验（如 `if (len >= sizeof(buf)) return;`）或参数化 SQL，污点记录须标 `sanitized=true`（降低误报分但仍留线索供 Hunter 复核）。
4. **Semgrep 不可用不阻断**：未开启容器或关闭 Semgrep 时，阶段 0 正常产出其余全部信号，并在缺项中如实记录“Semgrep 未运行”。

---

## 5. 原子任务拆解

- **T1**：实现 `patterns.go`（C/C++/Python 危险 Sink 与正则快速扫描）。
- **T2**：实现 `taint_c.go` 与 `taint_py.go` 过程内污点分析及单元靶场测试。
- **T3**：实现 `internal/audit/planner.go`（透明打分公式、大文件二次切片、A/B/C 分档与 `work_items` 落库）。
- **T4**：上线 `AuditService.PreviewAudit` / `ListWorkItems` 与前端 `AuditView` 六阶段看板与 A/B/C 列表。
- **T5**：用真实 C、C++、Python 开源小项目跑通阶段 0→1 性能与准确率验证。

---

## 6. 验收命令与通过条件（DoD）

```powershell
$env:CGO_ENABLED="1"
go test -v -race -tags "sqlite_fts5 sqlite_json" ./internal/analyzer/... ./internal/audit/...
```
- [ ] C 靶场（`recv → memcpy` 无界拷贝）与 Python 靶场（`request.args → subprocess(shell=True)`）均在零 LLM 调用下命中未净化 `TaintPath` 并自动排入 **A 档**；
- [ ] 600+ 行大文件按入口点正确二次切分；
- [ ] 审计前端直观展示阶段 0 入口数、污点数、风险分明细与 A/B/C 工作项。
