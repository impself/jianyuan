# Yuanjian 系统架构设计

## 1. 架构总原则（低熵设计）

Yuanjian 追求**最少进程数、单一真相源、清晰权责边界**：

1. **单主控进程**：采用 **Wails v3** 把桌面窗口（Windows WebView2）与 Go 主控合并为**同一个本机进程**，应用关闭时同步销毁子进程与容器，彻底消除孤儿后端问题。
2. **单一在线 Agent 内核**：所有在线对话和后台 Agent 循环全部交由官方 **Pi SDK**（`@earendil-works/pi-coding-agent` v1.10.0），由随附便携 Node.js 运行极薄的 `pi-runner`。禁止在 Go 或 Python 中另写第二套 Agent 循环。
3. **Go 独占控制面与确定性引擎**：文件读写权限、Git Worktree 串行写锁、模型 API 密钥、轻量用量熔断、ScanFlow 调度、Tree-sitter 静态分析（调用图/可达性/污点）、Docker/Podman 容器调度、SQLite 持久化全由 Go 掌握。Pi 只负责思考与发起工具请求。
4. **单一业务数据库**：所有结构化状态存入本地 **SQLite（WAL 模式 + FTS5）**，由 Go 的单一写通道（Single-Writer）串行提交；大文件输出、源码快照片段和知识原件落本地文件系统，SQLite 只存路径与 SHA-256 摘要。
5. **非核心能力做轻**：费用/预算只保留轻量账目与任务级熔断上限，把工程复杂度集中在 **高质量 Coding 引擎** 与 **Clearwing 式专业安全分析内核** 上。

---

## 2. 系统进程拓扑与数据流

```mermaid
flowchart TD
    subgraph Desktop["Yuanjian 主进程 (Wails v3 · Go 1.24+)"]
        UI["React 19 前端\n(WebView2 · Tailwind · shadcn/ui · Monaco · xterm.js)"]
        UI <-->|"Wails Bindings / 本地 HTTP+SSE"| API["Go 应用层 & API 门面"]

        API --> Coding["高质量 Coding 引擎\n(上下文净化 · 复用引导 · 独立评审 · 大扫除)"]
        API --> Audit["Clearwing 安全分析内核\n(阶段0静态底座 → 切片 → 狩猎 → 盲复核 → 补丁判据 → 变体)"]
        API --> Knowledge["L1–L4 知识引擎\n(Markdown 原件 + FTS5)"]

        Coding --> Static["Tree-sitter 静态引擎\n(AST · 调用图 · 活跃度 · 可达性 · C/Py污点)"]
        Audit --> Static
        Knowledge --> Static

        Coding --> Flow["ScanFlow 本地调度器\n(只读 8 并发 · 写入项目级串行)"]
        Audit --> Flow

        Flow --> PiMgr["Pi Worker 管理器\n(进程池 · 双向 JSONL · 工具全接管)"]
        Flow --> Gate["Go 权限与隔离执行入口"]

        Gate --> Proxy["本地回环 ModelProxy\n(托管 API Key · 轻量用量熔断)"]
        Gate --> GitWS["MinGit & Worktree 管理\n(写锁 · 影子基线 · Hunk 应用)"]
        Gate --> Sandbox["容器执行器\n(Docker Desktop / Podman)"]

        API --> DB[("SQLite WAL + FTS5\n(Go 单写通道)")]
        Flow --> DB
        Gate --> DB
    end

    PiMgr <-->|"stdin/stdout JSONL (≤4MiB)"| PiProc["pi-runner 子进程\n(便携 Node.js 22+ · 官方 Pi SDK)"]
    PiProc -->|"LLM 请求 (仅带临时 run_token)"| Proxy
    Proxy -->|"HTTPS (注入真实 Key)"| LLM["外部 / 本地 LLM 服务"]
    Sandbox -->|"docker/podman run\n(断网 · 挂载屏蔽 · 资源限额)"| Container["一次性隔离容器\n(编译 · 测试 · PoC · Semgrep · 命令型MCP)"]
```

---

## 3. 技术栈定型

| 模块 | 选型与版本策略 | 选型理由 |
| --- | --- | --- |
| **桌面框架** | **Wails v3（Stable）** + Windows WebView2 | Go 原生单进程集成、自动生成 TypeScript 绑定、体积 ~15–20MB、原生支持 WebView2 打印 PDF |
| **前端框架** | **React 19 + TypeScript + Vite + Tailwind CSS + shadcn/ui + Zustand** | 轻量现代开发者工作台质感，状态清晰，适合双模式无缝切换 |
| **专业前端组件** | **Monaco Editor**（代码浏览与 Diff 逐 Hunk 审阅）+ **xterm.js**（容器终端输出） | 专业 Coding 与安全代码核对的刚需组件 |
| **Go 后端** | **Go 1.24+**（编译期 `CGO_ENABLED=1`，开发/CI 使用 MinGW-w64；成品为独立静态 `.exe`） | 强类型、高并发 Goroutine 天然适配 8 路 Hunter 调度与流式转发 |
| **SQLite 驱动** | **`github.com/mattn/go-sqlite3`**（构建开启 `sqlite_fts5`、`sqlite_json`） | 已启用 CGO，直接对接官方 C 版 SQLite，性能与 WAL/FTS5 兼容性封顶 |
| **静态分析内核** | **官方 `github.com/tree-sitter/go-tree-sitter`** + C / C++ / Python 等官方语法包 | 官方直营 C 运行时，C++ 复杂语法解析准确度与速度最高；增量缓存按文件 SHA-256 |
| **规则旁路** | **Semgrep（容器化镜像按需执行）** | 彻底规避 Semgrep 在 Windows 原生安装与维护的坑，同时自带沙箱隔离 |
| **在线 AI 内核** | **`@earendil-works/pi-coding-agent` v1.10.0** + 内嵌便携 **Node.js ≥ 22.19.0** | 严格锁定官方 SDK 版本；`openCode/pi/` 仅作阅读参考，不参与构建 |
| **Git 引擎** | **内嵌 MinGit（Git for Windows 便携版）** | 完整支持 Windows Worktree、符号链接与大仓，规避纯 Go Git 库边界 Bug |
| **隔离后端** | **Windows 本机 Docker Desktop 或 Podman** | Go 统一抽象 `ContainerRuntime` 接口自动探测；未启用时优雅降级保留只读与编辑 |

---

## 4. 仓库目录结构与模块职责

所有 Go 业务代码全部位于 `internal/`，且**核心服务不强耦合 Wails UI 窗口**，确保 CLI 测试与离线评测可直接复用同一套应用层。

```text
yuanjian/
├── cmd/
│   ├── yuanjian/          # Wails v3 桌面应用入口（窗口、原生菜单、PDF 导出、绑定注册）
│   └── yuanjian-eval/     # 离线独立评测 CLI 入口（复用 internal/，评测数据物理隔离）
├── frontend/              # React 19 + Vite + Tailwind + shadcn/ui + Monaco + xterm.js
│   ├── src/
│   │   ├── views/         # 五大视图：projects / coding / audit / tasks / settings
│   │   ├── components/    # Diff 审批器、证据阶梯卡片、盲复核对比、任务时间线、终端面板
│   │   └── stores/        # Zustand 双模式独立状态（草稿、版本、会话互不串台）
├── pi-runner/             # 极薄 TypeScript 包装器（~300 行），封装官方 Pi SDK
│   ├── package.json       # 精确锁定 @earendil-works/pi-coding-agent 版本
│   └── src/               # JSONL 协议循环、禁用内置直连工具、注册 Go 代理工具
├── internal/
│   ├── app/               # 用例编排门面（对外暴露给 Wails 绑定与本地 HTTP/SSE）
│   ├── store/             # SQLite 连接管理（单写通道 + 读池）、Schema 迁移、Artifact 文件仓
│   ├── workspace/         # 打开文件夹、禁读目录过滤、Revision 文件清单（SHA-256）
│   ├── gitws/             # MinGit 封装、普通目录影子 Git 仓、独占写锁 Worktree、Hunk 应用
│   ├── analyzer/          # 确定性静态分析底座（正则/AST、Tree-sitter 调用图、活跃度、可达性、C/Py 污点、Semgrep 旁路）
│   ├── knowledge/         # L1–L4 知识引擎（Markdown 原件管理、FTS5 索引重建、代码变更失效）
│   ├── coding/            # 高质量 Coding 引擎（读前上下文净化、复用提示、独立变更评审、定期大扫除）
│   ├── audit/             # Clearwing 6 阶段审计引擎（打分切片、Hunter 编排、对抗盲复核、补丁判据、机制记忆、变体循环）
│   ├── reports/           # 冻结报告快照、脱敏预览、JSON/SARIF/MD/HTML/PDF 导出器
│   ├── scanflow/          # 本机任务调度器（DAG 依赖、只读 8 并发、写入排队、断点恢复）
│   ├── piworker/          # `pi-runner` 子进程生命周期、JSONL 双向通信、工具调用路由
│   ├── modelproxy/        # 本机回环 LLM 反向代理、Windows 凭据管理、轻量用量统计与熔断
│   └── sandbox/           # Docker/Podman 容器抽象、禁读目录遮罩、资源限额、命令型 MCP 透传
├── eval/                  # 离线评测脚本与指标复算（独立数据库目录，在线 Agent 无权访问）
├── docs/                  # 工程规格（01~05）、开发计划与验收状态
└── openCode/              # 第三方开源参考源码快照（仅供阅读，严禁进入构建与运行路径）
```

---

## 5. 本地数据目录布局

用户数据统一保存在 `%LOCALAPPDATA%\Yuanjian\`（支持命令行 `--data-dir` 覆盖，方便隔离测试与评测）：

```text
<DATA_DIR>/
├── yuanjian.db            # SQLite 主库（WAL 模式下伴随 -wal / -shm）
├── artifacts/             # 按 SHA-256 前两位分桶存放的大输出、PoC 日志、报告冻结清单
├── sessions/              # Pi SDK 会话 JSONL 历史文件（按 session_id 隔离）
├── knowledge/             # 全局通用经验 Markdown 目录（项目专属知识默认保存在项目内或独立子目录）
├── shadow-git/            # 普通（非 Git）工作区的隐藏影子 Git 仓库（绝不污染用户原目录）
├── worktrees/             # 活跃修改任务的临时 Git Worktree 目录（审批应用或取消后回收）
└── tmp/                   # 可随时按配额清理的临时缓存
```

---

## 6. 核心横切约束（跨模块共同遵守）

1. **安全控权铁律**：`pi-runner` 启动时通过 Pi SDK 的 `resourceLoader` 与显式工具列表，**完全禁用 Pi 内置直连本机文件系统和 Shell 的工具**；所有工具请求一律经 JSONL 发给 Go，由 Go 校验当前任务的 `revision_id`、`allowed_paths`、`denied_paths` 和用户授权后再执行。
2. **模型密钥零泄漏**：供应商 API Key 使用 Windows DPAPI 加密存储在本地配置中，仅在 Go `modelproxy` 转发 HTTPS 请求的瞬间注入请求头，绝不进入环境变量、`pi-runner` 进程、SQLite 表或诊断日志。
3. **写操作全局串行**：无论来源是 Coding 日常修改、大扫除清理还是安全漏洞修复单，同一个 `project_id` 同一时间只能持有一把 `worktree_leases` 独占写锁；在用户完成 Diff 审批并落盘（或取消）前，后续写入任务排队等待。
4. **只读并发与优雅降级**：只读审计任务默认 8 并发执行；当用户本机未安装或未启动 Docker/Podman 时，自动禁止一切外部命令/构建/PoC/命令型 MCP，但阅读代码、对话、只读静态/AI 审计、Worktree 出补丁草案等核心能力保持 100% 可用。

详细协议与接口见 [01-高质量Coding引擎与知识净化](docs/specs/01-高质量Coding引擎与知识净化.md)、[02-专业安全分析内核与审计流水线](docs/specs/02-专业安全分析内核与审计流水线.md)、[03-运行时协议与隔离执行](docs/specs/03-运行时协议与隔离执行.md) 和 [04-数据模型与核心状态机](docs/specs/04-数据模型与核心状态机.md)。
