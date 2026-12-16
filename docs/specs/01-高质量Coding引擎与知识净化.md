# 规格 01：高质量 Coding 引擎与知识净化

本规格定义 Yuanjian **编码模式（高质量 Coding Agent）** 的核心工程实现，覆盖「读前过滤 → 写时复用与伴随清理 → 合入前独立把关 → 定期大扫除」四步正反馈闭环，以及服务于双模式的 **L1–L4 知识净化引擎**。

---

## 1. 设计目标与证据驱动原则

常规 Coding Agent 随着迭代会陷入 **“AI 快速堆砌重复与死代码 → 死代码污染检索和上下文 → AI 准确率下降、继续写错”** 的熵增循环。Yuanjian 通过 Go 确定性静态底座（Tree-sitter 调用图 + 活跃度）与分级评审，把流程反转为**低熵正反馈**。

> **核心工程铁律（证据驱动 + 防过拟合）**：本规格中的 4 项智能干预机制（上下文排序、知识注入、复用引导、分级 AI 评审）均在评测配置中保留独立开关（Feature Flag，不向普通用户界面暴露复杂选项），并须通过同平台、同模型、同预算的六组对照实验（对比原生 Pi 基线 G0）证明增量收益。调参仅允许在**开发基准集**进行，最终收益证明必须在提前冻结的**独立验收集**上一次复算，严禁评测过拟合。

```mermaid
flowchart TD
    Q[用户需求 / 修复单] --> F1["1. 读前排序降权 (零误杀硬屏蔽)\n按静态可达性排序 · @deprecated仅抑制复用 · 仅屏蔽禁区与用户忽略"]
    F1 --> F2["2. Worktree 受控编码\n先检索复用现有模块 · 同Worktree区分功能与伴随清理"]
    F2 --> F3["3. 合入前分级把关 (Highest-Tier-Wins)\n确定性检查必跑 + Tier3→Tier2→Tier1 短路判定"]
    F3 -->|发现重复/冗余/越层| F2
    F3 -->|命中高风险改动| Audit["提醒确认 / 一键转入安全审计"]
    F3 -->|通过| Approve["4. Monaco 独立勾选审批 (功能/清理分栏 · 支持暂存草案释放锁)"]
    Approve -.-> Clean["5. 定期/按需代码库大扫除\n输出未引用/不可达线索供人工核验"]
    Clean -.->|上下文更纯净| F1
```

---

## 2. 步骤一：读前排序降权与正交状态模型（`internal/coding/contextfilter`）

纯静态调用图在面对 **Python 动态调用（`getattr`/反射/插件注册）、C++ 函数指针与虚函数回调** 时无法可靠证明代码已死；同时 `@deprecated` 只表示“不建议新代码复用”（线上老业务仍可能调用），用户忽略列表只代表检索偏好。为杜绝概念混淆与误屏蔽，系统严格将 **四个维度正交解耦**：

1. **`symbols.reachability`（纯静态图论事实）**：只描述静态分析可证的图连接状态；
2. **`symbols.is_deprecated`（源码废弃声明）**：读代码时**绝不隐藏**（AI 必须能读懂老逻辑），但在写前「复用推荐」中降权/禁止推荐新代码复用；
3. **`projects.context_ignore_paths`（用户检索偏好）**：用户手工排除出自动检索的路径（与代码死活无关）；
4. **`projects.denied_paths`（安全禁读红线）**：绝对禁止读取与进入容器的敏感目录（如 `.env`、`secrets/`）。

> **硬红线**：系统**绝不因静态可达性推断而默认硬屏蔽任何业务代码**；任何静态可达性结论都不能单独授权删除代码。

### 2.1 五档静态可达性模型（`symbols.reachability`）

| 可达性值 | 严格语义（涵盖孤岛循环与解析受限） | 默认上下文与检索策略 |
| --- | --- | --- |
| `entry` | 已识别的外部或模块入口（`main`、HTTP/RPC 路由、CLI 命令、导出库 API、`extern`、`__all__`） | **检索高权，优先保留** |
| `reachable` | 从至少一个已知 `entry` 沿静态调用图可达 | **正常权重，正常进入检索与 RepoMap** |
| `unknown` | 存在动态调用特征（反射/`getattr`/函数指针表）、宏展开或局部语法解析失败，无法可靠判断 | **保持正常检索能力**（轻微降权或不降权，防误杀） |
| `unreferenced` | 静态入度为 0，未发现任何静态调用者 | **自动 RepoMap 排序降权，但保留完整显式搜索/精准召回能力** |
| `unreachable` | 存在静态引用（如 `LegacyService ⇄ LegacyHelper` 互相调用形成的孤岛），但与所有已知 `entry` 无连通路径 | **自动 RepoMap 排序降权，但保留完整显式搜索/精准召回能力**，并作为大扫除人工核验线索 |

- **可选线上/运行时活跃信号导入**：支持用户导入轻量 JSON 活跃度清单（`go test -coverprofile`、`lcov`、`pytest-cov` 或线上接口命中 JSON），仅作为检索排序的**正向加权信号**，零命中不代表代码已死。
- **用户完全知情且可覆盖**：编码输入框上方展示 `已降权 N 个未引用/不可达符号 · 已排除 M 个忽略路径 / K 个禁读目录`，点击可展开明细并调整 `context_ignore_paths`。

### 2.2 上下文装配优先级（Token 预算防爆）
每次向编码 Pi Session 发送轮次输入时，Go 按固定优先级装配结构化上下文，严格遵守会话上下文上限：
1. **P0（必保留）**：用户本轮输入 + 显式 `@` 引用的文件/行号/问题片段（除 `denied_paths` 外均可直接读入）；
2. **P1（活跃规范）**：与目标模块匹配的 **L2 生效架构规则**（分层依赖约束、命名与错误处理规范）；
3. **P2（排序后的代码骨架）**：目标文件及其 1 跳上下游，按 `entry > reachable > unknown > unreferenced/unreachable` 排序截取紧凑签名骨架（仅排除 `denied_paths` 与用户配置的 `context_ignore_paths`）；
4. **P3（按需背景）**：与当前模块相关的 **L3 业务规则** 与 **L4 避坑经验**（经 FTS5 召回，仅选 `status = 'active'` 条目）。

---

## 3. 步骤二：写时先复用再清理（`internal/coding/editor`）

所有代码修改必须在项目独占的 **Git Worktree** 中完成（详见 [规格 03](03-运行时协议与隔离执行.md)），并通过两项机制控制代码产出质量：

### 3.1 写前复用检索
- 在编码 Agent 提出修改方案前，Go 自动提供受控只读工具 `find_reusable_symbols(intent, target_dir)`，基于 L1 符号表与 FTS5 返回目标模块及公共目录下已有的同类函数、类型与工具封装签名。
- 编码 Prompt 硬性要求：新增任何工具函数、数据访问逻辑或公共抽象前，先比对已有实现；修改方案须简述复用决策，避免重复造轮子。

### 3.2 伴随清理（同 Worktree 分组展示、独立审批，防扩大风险）
为避免伴随清理混入业务 Diff 导致评审范围扩大和回归风险上升，Go 将修改明确切分为**两个独立审批分组**（仍共享同一个 Worktree，不增加额外锁复杂度）：
1. 编码 Agent 先完成业务功能修改（记为 `group: "feature"` 的基线 Hunk 集）；
2. Go 对该 Diff 运行增量 Tree-sitter 影响分析，找出 **“改动前仍有引用、改动后在全仓静态入度降为 0”** 的私有函数、局部类型、变量与 `import`/`#include`，生成精确的废弃清单并交由编码 Agent 在同一 Worktree 清理，将清理产生的 Hunk 独立标记为 `group: "cleanup"`；
3. **独立选择与防误删红线**：前端 Monaco Diff 面板将「功能修改（feature）」与「伴随清理（cleanup）」**分别展示、分别勾选、各自可独立批准落盘**（用户可只批准功能修改而暂不删除旧代码，也可一并批准）；禁止顺手清理与本次改动无关的历史死代码（No Drive-by Edits）。

---

## 4. 步骤三：合入前分级把关（`internal/coding/reviewer`）

为避免简单修改承受重复的模型费用与等待延迟（以及同模型独立会话仍犯相同判断错误的边际收益递减），合入前检查采用 **「确定性检查始终必跑 + AI 评审按风险分级」** 策略：

### 4.1 确定性检查（所有改动必跑，零 LLM 成本）
Go 按项目配置或自动探测的命令，在容器隔离环境中依次执行：
1. **编译/类型检查**（C/C++ `cmake`/`make`、Go `go build`、Python `py_compile`/`mypy` 等）；
2. **相关单元测试与回归测试**；
3. **Linter、规则化死代码/导入检查与可选 Semgrep 快速安全规则**（仅针对本次变更文件，秒级返回）。

> 若本机未开启容器，跳过外部执行并明确标注「静态检查未运行（无容器）」，不伪造通过。

### 4.2 按改动影响分级的 AI 评审策略（Highest-Tier-Wins 短路判定）

为消除多条件重叠时的判定歧义，统一采用 **自高向低短路判定（从 Tier 3 依次向下检查，命中最高档即止）**：

**统一计数与前置定义**：
- **有效改动行数**：基于 Unified Diff 统计增删的非空且非纯注释、非纯空白/纯格式调整的代码行，排除自动生成文件与锁文件（如 `*.pb.go`、`package-lock.json`、`go.sum`、`dist/`）；
- **计数依据**：评审阶段基于当前候选 Diff，最终落盘前若用户改选 Hunk，以**用户最终选中的 Diff** 重新判定档位；
- **确定性检查前置门槛**：当确定性检查（Build/Test/Lint）**未执行（如无容器）或执行失败**时，**禁止进入 Tier 1 自动免评审路径**（至少进入 Tier 2 或等待人工核验）。

| 判定顺序 | 评审档位 | 短路触发条件（满足任一条即命中） | AI 评审执行方式 |
| --- | --- | --- | --- |
| **第 1 判** | **Tier 3：完整独立评审** | ① 命中高风险路径/安全触发器（auth/crypto/payment/sql/exec/C-C++ 内存操作）；② 来源为安全漏洞修复单（`kind='repair'`）；③ 有效改动 > 200 行或涉及 ≥ 4 个源码文件 | 新建独立只读 Pi Session（**优先异构模型**；同模型显式要求列举反证），传完整 Diff + 上下游调用链 + 检查日志，提供一键转安全审计入口 |
| **第 2 判** | **Tier 2：轻量评审** | ① 改动涉及导出/公共函数签名或跨文件接口；② 新增文件或涉及 ≥ 2 个源码文件；③ 有效改动 > 30 行；④ 确定性检查未执行或失败 | 新建独立只读 Pi Session，仅传 Diff + 复用候选 + L2 规则，**单轮紧凑核查**（复用/分层/遗留死代码） |
| **兜底** | **Tier 1：免 AI 评审（仅确定性）** | 未命中 Tier 3 / Tier 2（单文件、有效改动 ≤ 30 行、未改公共签名、非高风险）**且确定性检查已真实执行并全绿** | **默认跳过独立 AI 评审**，零额外模型成本，直接进入用户 Diff 审批（界面保留「手动触发评审」按钮） |

Tier 2 / Tier 3 评审统一输出固定 JSON 结构（存入任务 Artifact）：
```json
{
  "tier": "lightweight | full",
  "verdict": "approve | warn | request_changes",
  "duplication_findings": [
    {"path": "pkg/util/hash.go", "hunk": 1, "existing_symbol": "internal/crypto.SHA256Hex", "reason": "重复实现已有哈希封装"}
  ],
  "architecture_violations": [
    {"path": "internal/ui/handler.go", "rule_id": "L2-003", "reason": "界面层直接访问 SQLite，违背分层规范"}
  ],
  "leftover_dead_code": [
    {"path": "pkg/auth/old.go", "symbol": "legacyParseToken", "reason": "本次替换后已零引用且未清理"}
  ],
  "security_risk_triggers": [
    {"category": "auth | crypto | payment | sql | cmd_exec | memory_unsafe", "path": "pkg/auth/jwt.go", "line": 42, "reason": "修改了 JWT 验签逻辑"}
  ]
}
```

### 4.3 返工上限与转审计
- 若 `verdict == "request_changes"` 且自动返工次数未达上限（默认最多 **2 轮**），可退回编码 Agent 修正；超限则携带原始分歧交由人工处理。
- 命中 `security_risk_triggers` 时，审批界面弹出高风险提示，支持用户 **一键将本次 Diff 转入「专业安全审计 → 变更审计」** 做深度污点分析与盲复核。

---

## 5. 步骤四：定期/按需代码库大扫除（`internal/coding/cleanup`）

用户可在项目页手动发起，或按周期提醒发起**代码库大扫除**（纯只读分析，不自动改文件）：

| 扫描类别 | 检测手段 | 置信度与默认保护规则 |
| --- | --- | --- |
| 孤儿文件 | 文件内所有符号均无跨文件静态引用且非入口/非脚本/非配置 | 高置信（保护构建脚本、测试文件、资源文件） |
| 零入度内部函数/类型 | Tree-sitter 调用图入度为 0 且为非导出/内部可见符号 | 高置信（保护反射注册、C/C++ 回调函数指针、Python 动态 `getattr` 所在模块降为中置信） |
| 废弃接口与死分支 | 显式 `@deprecated`/`TODO(remove)` 标记、常量恒假条件分支 | 中~高置信，结合可选线上流量清单辅助佐证 |
| 明显重复轮子 | AST 规范化哈希 / Token 序列高相似度函数簇 | 中置信，仅展示对比建议，交人决定是否合并 |

- **审批落地**：大扫除输出按置信度分组的清理清单（每项附带调用图核对依据），用户勾选确认的条目会生成单个独立 Worktree 清理任务，照常走编译测试与 Diff 审批，绝不静默删代码。

---

## 6. L1–L4 知识净化引擎（`internal/knowledge`）

知识库坚持 **Markdown 为唯一原件、SQLite FTS5 仅为可离线重建索引** 的低熵架构，同时服务 Coding 模式（防踩坑/守规范）与安全审计模式（提供业务背景与机制记忆）。

### 6.1 四层知识分工与存储位置

| 层级 | 名称 | 内容与来源 | 存储位置与更新时机 |
| --- | --- | --- | --- |
| **L1** | 代码结构与活跃度 | 文件清单、Tree-sitter 符号表、调用图、活跃度标签（`entry/active/cold/dead`） | SQLite `symbols` + `symbol_edges` 表；打开项目及文件变更时按 SHA-256 **增量重建** |
| **L2** | 架构与编码规范 | 模块分层边界、禁止跨层依赖、公共抽象清单、错误处理/并发规则 | Markdown 文件（如 `.yuanjian/knowledge/L2-*.md` 或项目已有规范文档）；自动提取的规则先为 `candidate`，经人确认生效 |
| **L3** | 业务语义与信任边界 | 业务需求说明、权限角色矩阵、资金/状态不变量、外部输入信任边界 | 用户挂载的 Markdown / 纯文本业务资料或对话提炼；支持标记「仅本次任务临时有效」或转正为长期条目 |
| **L4** | 项目演进与安全机制记忆 | 关键架构决策（ADR）、已证实漏洞的根因模式、项目特有安全校验机制、常见误报模式 | Markdown 文件；从已解决的高价值修复与安全审计阶段 5 自动沉淀为 `candidate`，批量确认后转正 |

### 6.2 Markdown 原件格式约定（带标准 Frontmatter）
每条长期知识原件（L2/L3/L4）均为人类可读、可直接纳入 Git 管理的普通 Markdown：
```markdown
---
id: kn_01JXYZ...
layer: L2            # L2 | L3 | L4
scope: project       # project | global
title: 业务层禁止直接执行原始 SQL 拼接
bindings:
  - path: internal/order/repo.go
    symbol: OrderRepo
    file_hash: sha256:9f86d081...
updated_at: 2026-12-16T08:00:00Z
---

所有订单查询必须通过 `internal/store` 的参数化查询接口完成，禁止使用 `fmt.Sprintf` 拼接 SQL 条件。
```

### 6.3 自动失效、批量审批与跨项目隔离
1. **代码变更自动失效**：当项目生成新 `revision_id` 时，Go 比对 `knowledge_bindings` 中的 `file_hash`；任一绑定文件发生修改或删除，对应知识条目立即标为 `stale`（待核对）并**自动退出正常 FTS5 检索**，彻底防止过期文档污染 AI 上下文。
2. **零打扰批量审批**：任务运行中生成的知识候选集中进入侧边待办卡片，支持「全选接受 / 批量忽略 / 单条编辑」，不弹窗打断工作流。
3. **严格项目隔离**：不同项目的知识默认物理隔离。用户可将高价值通用经验（如某类 C++ 内存审计技巧或通用编码原则）显式「提升到全局目录（`<DATA_DIR>/knowledge/`）」，提升前展示脱敏预览，强制剥离原项目路径与 `bindings`。

---

## 7. 核心 Go 模块接口

```go
// internal/coding/contextfilter
type ContextBundle struct {
    ActiveFiles        []FileSlice
    DeprioritizedItems []FilteredItem // unreferenced / unreachable 排序降权清单（仍可检索）
    IgnoredByUser      []string       // projects.context_ignore_paths 命中的用户偏好忽略路径
    FilteredDenied     []string       // projects.denied_paths 安全禁读路径
    L2Rules            []KnowledgeSnippet
    L3L4Snippets       []KnowledgeSnippet
    TotalEstTokens     int
}
func BuildContext(ctx context.Context, req ContextRequest) (*ContextBundle, error)

// internal/coding/reviewer
func ClassifyReviewTier(diff ParsedDiff, checks CheckSummary, policy RiskPathPolicy) ReviewTier // Highest-Tier-Wins: Tier3 -> Tier2 -> Tier1
func RunGradedReview(ctx context.Context, req ReviewRequest) (*ReviewReport, error)

// internal/coding/cleanup
func ScanDeadCode(ctx context.Context, projectID, revisionID string, runtimeSignalsPath string) (*CleanupReport, error)

// internal/knowledge
func RefreshL1AndInvalidate(ctx context.Context, projectID, revisionID string, changedPaths []string) (*RefreshResult, error)
func SearchActive(ctx context.Context, projectID string, layers []string, query string, limit int) ([]KnowledgeSnippet, error)
func BatchDecide(ctx context.Context, decisions []KnowledgeDecisionInput) error
func RebuildFTSIndex(ctx context.Context, projectID string) error
```
