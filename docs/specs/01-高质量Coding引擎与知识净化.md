# 规格 01：高质量 Coding 引擎与知识净化

本规格定义 Yuanjian **编码模式（高质量 Coding Agent）** 的核心工程实现，覆盖「读前过滤 → 写时复用与伴随清理 → 合入前独立把关 → 定期大扫除」四步正反馈闭环，以及服务于双模式的 **L1–L4 知识净化引擎**。

---

## 1. 设计目标与正反馈闭环

常规 Coding Agent 随着迭代会陷入 **“AI 快速堆砌重复与死代码 → 死代码污染检索和上下文 → AI 准确率下降、继续写错”** 的熵增循环。Yuanjian 通过 Go 确定性静态底座（Tree-sitter 调用图 + 活跃度）与独立评审，把流程反转为**低熵正反馈**：

```mermaid
flowchart TD
    Q[用户需求 / 修复单] --> F1["1. 读前上下文净化\n屏蔽死代码 · 注入活跃源码与 L2 规则"]
    F1 --> F2["2. Worktree 受控编码\n先检索复用现有模块 · 改完顺手清废弃代码"]
    F2 --> F3["3. 合入前硬把关\n容器静态检查(Build/Test/Lint/Semgrep) + 独立评审Agent"]
    F3 -->|发现重复/冗余/越层| F2
    F3 -->|命中高风险改动| Audit["提醒确认 / 一键转入安全审计"]
    F3 -->|通过| Approve["4. Monaco 逐 Hunk 审批落盘"]
    Approve -.-> Clean["5. 定期/按需代码库大扫除\n扫描无调用接口与死分支"]
    Clean -.->|上下文更纯净| F1
```

---

## 2. 步骤一：读前过滤（上下文净化器 `internal/coding/contextfilter`）

在将任何项目文件送入 Pi 会话之前，Go 先完成**活跃度判定与上下文裁剪**，绝不把死代码原封不动灌进模型上下文。

### 2.1 代码活跃度判定模型
对每个已索引文件与顶层符号，结合 **静态调用图** 与 **可选外部活跃信号** 赋予活跃状态：

| 活跃状态 | 判定规则 | 默认上下文策略 |
| --- | --- | --- |
| `entry` | 识别为外部入口（`main`、HTTP/RPC 路由注册、CLI 命令、导出库 API、C/C++ `extern`/导出符号、Python `__all__` 或框架装饰器入口） | **优先保留** |
| `active` | 从任一 `entry` 沿 Tree-sitter 调用图可达，或命中外部导入的运行时/线上流量/覆盖率记录 | **正常进入检索与上下文** |
| `cold` | 仅被测试代码引用，或超过配置阈值无外部流量命中但仍有静态引用 | **降权**（仅在显式关联时召回） |
| `dead` | 非入口、非导出、静态入度为 0、无外部流量命中，或带显式废弃标记（`@deprecated` / `DEPRECATED` / 归档目录） | **默认屏蔽**，不参与自动检索与 RepoMap |

- **可选线上/运行时活跃信号导入**：支持用户导入轻量 JSON 活跃度清单（兼容 `go test -coverprofile`、`lcov`、`pytest-cov` 或自定义线上接口/函数命中 JSON），格式归一化为 `{file_path, symbol_name?, hit_count, captured_at}`，写入本地缓存并叠加到静态活跃度表上；**无外部信号时纯靠静态调用图也能独立工作**。
- **用户完全知情且可覆盖**：编码输入框上方始终显示 `已过滤 N 个死代码文件 / M 个禁读目录`。用户通过 `@` 显式点名某个 `dead` 文件时允许读入（禁读目录 `denied_paths` 除外）。

### 2.2 上下文装配优先级（Token 预算防爆）
每次向编码 Pi Session 发送轮次输入时，Go 按固定优先级装配结构化上下文，严格遵守会话上下文上限：
1. **P0（必保留）**：用户本轮输入 + 显式 `@` 引用的文件/行号/问题片段（单段超长自动截断并附 Artifact 引用）；
2. **P1（活跃规范）**：与目标模块匹配的 **L2 生效架构规则**（分层依赖约束、命名与错误处理规范）；
3. **P2（活跃代码骨架）**：目标文件及其在调用图上的 1 跳活跃上下游（屏蔽 `dead` 分支与函数体细节，仅保留活跃函数签名，借鉴 Aider RepoMap 思路）；
4. **P3（按需背景）**：与当前模块相关的 **L3 业务规则** 与 **L4 避坑经验**（经 FTS5 召回，仅选 `status = 'active'` 条目）。

---

## 3. 步骤二：写时先复用再清理（`internal/coding/editor`）

所有代码修改必须在项目独占的 **Git Worktree** 中完成（详见 [规格 03](03-运行时协议与隔离执行.md)），并通过两项机制控制代码产出质量：

### 3.1 写前复用检索
- 在编码 Agent 提出修改方案前，Go 自动提供受控只读工具 `find_reusable_symbols(intent, target_dir)`，基于 L1 符号表与 FTS5 返回目标模块及公共目录下已有的同类函数、类型与工具封装签名。
- 编码 Prompt 硬性要求：新增任何工具函数、数据访问逻辑或公共抽象前，先比对已有实现；修改方案须简述复用决策，避免重复造轮子。

### 3.2 伴随清理（精确边界，防误删）
当编码 Agent 在 Worktree 完成一轮修改后，Go 自动对比基线 `revision_id` 与 Worktree 当前差异，运行一次 **增量 Tree-sitter 影响分析**：
1. 找出 **“改动前仍有引用、改动后在全仓静态入度降为 0”** 的私有函数、局部类型、变量与 `import`/`#include`；
2. 将这份精确的 **本次废弃清单** 反馈给编码 Agent，要求在同一 Worktree 中顺手清理干净，同时扫描是否残留被注释掉的大段死代码；
3. **防误删红线**：只允许自动清理**本次改动直接导致废弃**的内部符号；历史遗留的无调用代码留给「大扫除」流程人工确认，禁止顺手大范围重构无关文件（No Drive-by Edits）。

---

## 4. 步骤三：合入前硬规则把关（`internal/coding/reviewer`）

修改草案提交给用户审批前，必须经过 **确定性静态检查 + 独立只读评审 Agent** 双重核验：

### 4.1 确定性检查（容器内执行）
Go 按项目配置或自动探测的命令，在容器隔离环境中依次执行：
1. **编译/类型检查**（C/C++ `cmake`/`make`、Go `go build`、Python `py_compile`/`mypy` 等）；
2. **相关单元测试与回归测试**；
3. **Linter 与可选 Semgrep 快速安全规则**（仅针对本次变更文件，秒级返回）。

> 若本机未开启容器，跳过外部执行并明确标注「静态检查未运行（无容器）」，不伪造通过。

### 4.2 独立只读变更评审 Agent
为避免“自己写的代码自己夸”，Go 启动一个**全新的只读 Pi Session**（独立系统提示词，不继承编码会话历史），仅喂入：
- Worktree 完整 Diff（按文件与 Hunk 编号）；
- 改动涉及的直接调用上下游签名与 L1 复用候选；
- 适用的 L2 架构规则；
- 上述确定性检查的真实退出码与日志摘要。

独立评审输出固定 JSON 结构（存入任务 Artifact）：
```json
{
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

### 4.3 高风险改动拦截与转审计
- 若 `verdict == "request_changes"` 且自动返工次数未达上限（默认最多 **2 轮**，防死循环），可由用户确认或自动退回编码 Agent 修正；超限则携带原始分歧交由人工处理。
- 若命中 `security_risk_triggers`（或修改路径命中项目高风险目录表，如鉴权、加解密、资金、底层内存解析、命令执行），审批界面弹出高风险提示，支持用户 **一键将本次 Diff 转入「专业安全审计 → 变更审计」** 做深度污点分析与盲复核。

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
    ActiveFiles    []FileSlice
    FilteredDead   []FilteredItem // 被屏蔽的死代码清单（展示给前端）
    FilteredDenied []string       // 被禁读目录屏蔽的路径
    L2Rules        []KnowledgeSnippet
    L3L4Snippets   []KnowledgeSnippet
    TotalEstTokens int
}
func BuildContext(ctx context.Context, req ContextRequest) (*ContextBundle, error)

// internal/coding/reviewer
func RunIndependentReview(ctx context.Context, req ReviewRequest) (*ReviewReport, error)

// internal/coding/cleanup
func ScanDeadCode(ctx context.Context, projectID, revisionID string, runtimeSignalsPath string) (*CleanupReport, error)

// internal/knowledge
func RefreshL1AndInvalidate(ctx context.Context, projectID, revisionID string, changedPaths []string) (*RefreshResult, error)
func SearchActive(ctx context.Context, projectID string, layers []string, query string, limit int) ([]KnowledgeSnippet, error)
func BatchDecide(ctx context.Context, decisions []KnowledgeDecisionInput) error
func RebuildFTSIndex(ctx context.Context, projectID string) error
```
