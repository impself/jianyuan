# SPEC-012：冻结报告多格式导出、Windows 安装包与独立质量评测

- **状态**：`draft`
- **里程碑**：M3 最终交付与验收（第 4 / 4 步 —— **P1 完整交付达标**）
- **前置依赖**：[SPEC-008](SPEC-008.md)、[SPEC-011](SPEC-011.md)
- **对应总规格**：[规格 02 第 5.3 节](../specs/02-专业安全分析内核与审计流水线.md) · [规格 05](../specs/05-桌面界面与质量验收标准.md) · [完整开发计划](../outputs/完整开发计划.md)

---

## 1. 最小闭环目标

完成产品化发布闭环与 P1 硬指标独立实测：
- **不可变冻结报告与 5 格式导出**：发布时将当前快照的「正式问题区（仅 `E2+` 且人工已接受）/ 未决事项区 / 覆盖与限制区」冻结为不可变 JSON Manifest 写入 `reports` 并锁定引用 `artifacts.protected=1`；导出前提供**脱敏预览**，支持从同一冻结快照输出 **JSON、SARIF 2.1.0、Markdown、HTML（开发/管理双视图）与 PDF（Wails WebView2 打印同一 HTML）**；
- **Windows 11 x64 候选安装包**：打包 Wails v3 静态链接主程序 + 内嵌便携 Node.js & `pi-runner` + 内嵌 MinGit，生成安装包 SHA-256 与依赖许可清单；
- **独立验收集最终评测与六组对照（`cmd/yuanjian-eval`）**：使用**同一候选安装包**及提前冻结、物理隔离、从未参与调参的 **独立验收集（`eval_data/heldout/`，每语言 ≥ 12 任务：4 常规 + 8 复杂遗留）**，**重新运行 G0 及全部实验组（`G0/G1/G2/G2R/G3-R/G3`）**消除版本漂移，跑通 C、C++、Python 三语言组 M01–M06 全部量化门槛并登记真实证据到 [PROGRESS.md](../PROGRESS.md)。

## 2. 严格越界清单

- 不实现 P2 功能（外部 SARIF 导入、双快照对比视图、企业自定义品牌封面、图形化空间清理器）。

---

## 3. 精确文件与接口契约

```text
internal/reports/
├── publisher.go         # PublishReport(): 冻结三区 Manifest、标记 artifacts.protected=1
├── redactor.go          # PreviewRedaction(): 脱敏本机绝对路径、受限源码片段、敏感标识
├── exporters.go         # 同一冻结快照生成 JSON / SARIF 2.1.0 / Markdown / HTML(dev & exec 双视图)
├── pdf_webview.go       # 调用 Wails WebView2 PrintToPDF 打印同一份 HTML（中文分页清晰）
└── reports_test.go      # 核验历史报告不被后续状态修改污染、五格式条目数一致、PDF 导出失败不损坏原报告

cmd/yuanjian-eval/
└── main.go              # 离线评测 CLI：读取隔离 eval.db、复算 M01–M06、导出核对表

build/windows/
└── package.ps1          # 构建静态 .exe + 打包便携 Node.js / pi-runner / MinGit + 生成安装包与 SHA-256
```

---

## 4. 关键边界条件

1. **历史报告绝对冻结**：发布 v1 报告后，把其中某条漏洞状态改为 `resolved` 或 `excluded`，重新导出 v1 报告时其条目与状态必须与发布瞬间 **100% 一致**，变化只出现在新发布的 v2 报告中。
2. **导出失败不损坏原报告**：模拟目标 PDF 路径无写入权限导出失败，`reports.exports_json` 记录本次失败原因，原报告及 JSON/SARIF/MD/HTML 导出仍完全正常。
3. **评测答案物理隔离**：运行在线审计任务期间，验证工作区、知识库和工具均无权访问 `eval_data/` 目录。
4. **中文与空格安装路径**：将候选安装包安装到 `C:\Program Files\远见 测试\Yuanjian\` 启动并跑通全套核心动作。

---

## 5. 原子任务拆解

- **T1**：实现 `internal/reports`（冻结发布、脱敏预览、JSON/SARIF/MD/HTML 双视图、WebView2 PDF 导出）及前端报告导出弹窗。
- **T2**：编写 `build/windows/package.ps1` 构建并产出含便携 Node.js + MinGit 的完整 Windows 11 候选安装包与 SHA-256。
- **T3**：实现 `cmd/yuanjian-eval` 离线评测工具，按 [规格 05](../specs/05-桌面界面与质量验收标准.md) 准备物理隔离的 C / C++ / Python 评测数据集。
- **T4**：使用同一候选安装包在干净环境逐项跑通 A01–A12 功能验收与 M01–M06 独立评测。
- **T5**：将全部实测数据、命令行输出与证据路径登记到 [PROGRESS.md](../PROGRESS.md)。

---

## 6. 验收命令与通过条件（DoD）

```powershell
# 1. 报告导出单测
$env:CGO_ENABLED="1"
go test -v -race -tags "sqlite_fts5 sqlite_json" ./internal/reports/...

# 2. 构建候选安装包并校验 SHA-256
.\build\windows\package.ps1

# 3. 离线独立评测复算
go run -tags "sqlite_fts5 sqlite_json" ./cmd/yuanjian-eval --eval-dir <ISOLATED_EVAL_DIR> --report-out <OUT_JSON>
```
- [ ] 5 种格式（JSON/SARIF/MD/HTML 双视图/PDF）均能正常打开，正式/未决/覆盖三区数量与编号完全一致，PDF 中文无乱码、脱敏生效；
- [ ] 干净 Windows 11 中文空格路径安装与卸载无残留；
- [ ] C / C++ / Python 三语言组在提前冻结的**独立验收集**上、使用同一候选安装包重跑 G0 及六组对照后全部达到量化门槛：**M01 ≥ 90%、M02 ≤ 5%、M03 ≥ 98%、M04（联合合格率 ≥ G0 且 ≥ 90%、满足支配优势、Token 增幅 ≤ 35% 且端到端耗时增幅 ≤ 40%、各保留机制满足净收益条件）、M05/M06 = 100%**，全部证据登记至 [PROGRESS.md](../PROGRESS.md)。
