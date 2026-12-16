# Yuanjian Spec 驱动开发（SDD）总控台

本目录存放面向编码执行的 **原子化迭代规格（`SPEC-001` ~ `SPEC-012`）**。
宏观架构与全局设计基准见 [docs/specs/01–05](../specs/01-高质量Coding引擎与知识净化.md)；日常编码严格以本目录的原子 Spec 为唯一施工单，**一次只做一张 Spec，严禁跨 Spec 越界开发**。

---

## 1. SDD 标准工作流与证据驱动铁律

> **证据驱动与防过拟合原则**：每增加一种智能干预机制（上下文排序、知识注入、复用引导、分级 AI 评审），必须内置评测用 Feature Flag（不向普通用户界面暴露）并在 **开发基准集（`eval/dev-bench/`）** 上对照 M1 留档的 G0 基线验证净收益；**单机制仅在「质量改善（且成本不超限）」或「质量持平且效率改善（Token/返工降 ≥ 15%）」时方可保留**，否则默认关闭。最终验收必须在提前冻结、物理隔离且**严禁用于调参的独立验收集（`eval_data/heldout/`）**上使用同一候选安装包重新运行 G0 与全部保留实验组（`G0/G1/G2/G2R/G3-R/G3`）。

每张 Spec 必走 4 步（**单张 Spec 仅验证本 Spec 职责范围内的真实实现；跨模块完整验收由对应里程碑与最终发布承担**）：
1. **锁定 Spec（Lock）**：开工前通读对应 `SPEC-XXX.md`，结合上一步实际落地的代码微调路径/签名（如有），确认「不做什么（Out of Scope）」后将状态改为 `in_progress`。
2. **原子实施（Build）**：按 Spec 内的 `T1 → Tn` 顺序实现，每个原子任务保持最小 diff，同步编写对应单元测试/集成测试。
3. **真实闭环验证（Verify）**：在终端或真实桌面窗口**逐条跑通** Spec 中列出的验证命令与对照评测（如适用），严禁口头“应该没问题”。
4. **签收解锁（Sign-off）**：验证全绿后将本 Spec 状态更新为 `done`，按 [HANDOFF.md](../../HANDOFF.md) 记录证据到 [PROGRESS.md](../PROGRESS.md)，再解锁下一张 Spec。

---

## 2. MVP → P1 原子迭代路线图（12 张垂直切片）

```mermaid
flowchart LR
    subgraph M0["M0：最小闭环 MVP (能打开、能聊、受控、落库)"]
        S1["SPEC-001\nGo骨架 + SQLite单写"] --> S2["SPEC-002\nPi Runner + ModelProxy"] --> S3["SPEC-003\nWails桌面 + 双模式MVP"]
    end
    subgraph M1["M1：硬核底座 (静态图 + Worktree/Shelve + 容器 + 开发G0基线)"]
        S3 --> S4["SPEC-004\nTree-sitter五档可达性"]
        S3 --> S5["SPEC-005\nMinGit Worktree/Shelve"]
        S3 --> S6["SPEC-006\nDocker容器 + 留档开发G0"]
    end
    subgraph M2["M2：高质量 Coding 闭环 (开发集六组增量对照)"]
        S4 --> S7["SPEC-007\n排序降权/分组清理 + G2/G2R"]
        S5 --> S7
        S6 --> S7
        S6 --> S8["SPEC-008\n分级评审/知识/门禁 + G1/G3-R/G3"]
        S7 --> S8
    end
    subgraph M3["M3：Clearwing 安全分析内核闭环"]
        S4 --> S9["SPEC-009\n阶段0污点 + 阶段1 A/B/C切片"]
        S6 --> S9
        S9 --> S10["SPEC-010\n8并发Hunter + 对抗盲复核"]
        S10 --> S11["SPEC-011\nPoC补丁判据 + 变体循环"]
        S5 --> S11
        S11 --> S12["SPEC-012\n冻结报告 + 安装包 + 评测"]
    end
```

---

## 3. 原子 Spec 索引与状态看板

| Spec | 里程碑 | 最小闭环产出（做完能亲眼看到什么） | 前置依赖 | 对应计划 | 状态 |
| --- | --- | --- | --- | --- | --- |
| [SPEC-001](SPEC-001.md) | **M0 MVP** | Go 模块骨架、SQLite WAL/FTS5 18 表迁移与单写通道 `WriteTx` 压测通过 | 无 | D01 | `ready` |
| [SPEC-002](SPEC-002.md) | **M0 MVP** | `pi-runner` 跑通官方 Pi SDK（禁用内置工具）、JSONL 工具回调与回环 `ModelProxy` 轻量记账/防重发 | SPEC-001 | D01 | `ready` |
| [SPEC-003](SPEC-003.md) | **M0 MVP** | Wails v3 + React 桌面壳：打开文件夹/禁读过滤/版本清单、编码与审计独立会话流式对话（**M0 底座闭环**） | SPEC-002 | D01 | `ready` |
| [SPEC-004](SPEC-004.md) | M1 底座 | 官方 `go-tree-sitter` 增量解析 C/C++/Python 符号、调用图、五档 `reachability`（含循环孤岛/未知）与 `@deprecated` | SPEC-003 | D02 | `draft` |
| [SPEC-005](SPEC-005.md) | M1 底座 | 内嵌 MinGit（含普通目录影子裸仓）、`worktree_leases` 写锁、**草案暂存释放写锁（Shelve）**与 Monaco 分组 Hunk 审批 | SPEC-003 | D02 | `draft` |
| [SPEC-006](SPEC-006.md) | M1 底座 | Windows Docker/Podman 五重隔离、Semgrep/MCP 透传、`xterm.js`；**M1 齐备后在开发基准集留档 G0 基线** | SPEC-003 | D02 | `draft` |
| [SPEC-007](SPEC-007.md) | M2 Coding | 读前正交排序降权（零误杀硬屏蔽）、复用召回、同 Worktree 功能/清理独立审批 + **开发集 G2/G2R 对照** | SPEC-004, 005, 006 | D03 | `draft` |
| [SPEC-008](SPEC-008.md) | M2 Coding | 确定性检查 + **Highest-Tier-Wins 分级评审**、大扫除、L1–L4 知识库、门禁 + **开发集 G1/G3-R/G3 对照** | SPEC-006, 007 | D03 | `draft` |
| [SPEC-009](SPEC-009.md) | M3 安全 | C/C++/Python 过程内污点分析 + 正则/AST Sink 扫描 + 透明打分 + A/B/C 切片（大文件按入口再切）与六阶段看板 | SPEC-004, 006 | D04 | `draft` |
| [SPEC-010](SPEC-010.md) | M3 安全 | ScanFlow 默认 8 并发 ReAct Hunter + 对抗独立盲复核（剥离推理/异构/2 轮上限/`E0→E2`）+ 轻量熔断与断点恢复 | SPEC-009 | D04 | `draft` |
| [SPEC-011](SPEC-011.md) | M3 安全 | 容器 PoC 触发（`E3`）→ 最小补丁重编双回归（`E4`）→ L4 机制记忆 + 最多 3 轮变体狩猎 + 修复单交 Coding 闭环 | SPEC-005, 010 | D05 | `draft` |
| [SPEC-012](SPEC-012.md) | M3 交付 | 不可变三区冻结报告 + 5 格式导出（含 PDF/脱敏）、候选安装包、**独立验收集重跑 G0 及六组对照与 M01–M06** | SPEC-008, 011 | D05–D06 | `draft` |

> **并行提示**：进入 M1 后，`SPEC-004`、`SPEC-005`、`SPEC-006` 彼此模块正交，可依次推进也可独立开发；但 M0 的 `SPEC-001 → SPEC-002 → SPEC-003` 必须严格串行打通。
