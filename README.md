# Yuanjian

面向开发人员与安全工程师的 **Windows 11 本地桌面 AI 工作台**。底层统一复用官方 **Pi SDK**，提供两个平等的核心模式：

- **高质量 Coding Agent（默认模式）**：通过「读前过滤死代码 → 写时复用与伴随清理 → 合入前独立评审与静态把关 → 定期代码大扫除」四步闭环，打破“AI 越写垃圾越多、上下文越脏代码越差”的恶性循环。
- **专业安全审计 Agent（主打模式）**：采用类 **Clearwing 六阶段安全分析流水线**（纯代码确定性预处理 → A/B/C 风险切片 → 8 并发 ReAct 狩猎 → 对抗独立盲复核 → 容器 PoC 与补丁判据验证 → 机制记忆与变体循环），结合业务背景挖真漏洞，用真实运行与补丁判据替代 AI 盲猜。

**当前仓库状态：架构与工程规格定稿阶段。** 产品源码、构建脚本与安装包按 [完整开发计划](docs/outputs/完整开发计划.md) 分阶段实施，真实完成度以 [验收状态](docs/PROGRESS.md) 为准。

## 核心技术栈

| 层次 | 选型 | 说明 |
| --- | --- | --- |
| 桌面壳与控制面 | **Wails v3 + Go 1.24+ + WebView2** | 单进程承载窗口与 Go 主控，退出无僵尸后端，原生支持 PDF 打印 |
| 前端工作台 | **React 19 + TypeScript + Vite + Tailwind + shadcn/ui + Monaco Editor + xterm.js** | 专业代码阅读、逐 Hunk Diff 审批、容器终端流 |
| 本地存储 | **SQLite（WAL + FTS5，`mattn/go-sqlite3`）+ 本地文件目录** | Go 单写通道串行写，无外部数据库或消息队列依赖 |
| 静态分析底座 | **官方 `tree-sitter/go-tree-sitter` + 容器化 Semgrep 旁路** | 零 LLM 消耗完成 C/C++/Python AST、调用图、攻击者可达性与过程内污点分析 |
| 在线 AI 内核 | **官方 `@earendil-works/pi-coding-agent`（便携 Node.js + 薄 `pi-runner`）** | 唯一在线 Agent 循环；所有工具与模型调用经 Go 拦截控权 |
| 隔离与版本 | **内嵌 MinGit + 本机 Docker Desktop / Podman** | 独立 Git Worktree 串行改代码；编译、PoC、测试、命令型 MCP 强容器隔离 |

## 文档地图

所有文档按职责分层，避免重复叙述与互相跳转：

| 阅读目的 | 文档 |
| --- | --- |
| 产品定位、双模式场景与 P1/P2 范围 | [产品需求 (prd.md)](prd.md) |
| 系统总架构、进程拓扑、目录分工与技术选型 | [架构设计 (arch.md)](arch.md) |
| 双模式工作台布局与核心交互设计 | [界面设计 (DESIGN.md)](DESIGN.md) |
| **规格 01**：四板斧 Coding 闭环、死代码过滤与 L1–L4 知识库 | [01-高质量Coding引擎与知识净化](docs/specs/01-高质量Coding引擎与知识净化.md) |
| **规格 02**：Clearwing 六阶段安全分析内核、证据阶梯与冻结报告 | [02-专业安全分析内核与审计流水线](docs/specs/02-专业安全分析内核与审计流水线.md) |
| **规格 03**：Go ↔ Pi 协议、模型代理、ScanFlow 调度与容器/Worktree 隔离 | [03-运行时协议与隔离执行](docs/specs/03-运行时协议与隔离执行.md) |
| **规格 04**：完整 SQLite DDL（16 张核心表 + FTS5）与状态机矩阵 | [04-数据模型与核心状态机](docs/specs/04-数据模型与核心状态机.md) |
| **规格 05**：界面组件契约与 C/C++/Python 独立质量评测标准 | [05-桌面界面与质量验收标准](docs/specs/05-桌面界面与质量验收标准.md) |
| **SDD 原子开发施工单（5 阶段 × ~500 行任务）** | [SDD 总控台 (S1-01 ~ S5-04)](docs/sdd/README.md) |
| 开发阶段、通过条件与实测进度 | [完整开发计划](docs/outputs/完整开发计划.md) · [验收状态](docs/PROGRESS.md) |
| 开源参考源码索引（仅供阅读，不参与构建） | [源码参考](docs/源码参考.md) · [openCode 清单](openCode/README.md) |
| 工程协作规范与交接模板 | [AGENTS.md](AGENTS.md) · [HANDOFF.md](HANDOFF.md) |
| 本地开发配置模板（`.env` 已被 Git 忽略；密钥只进 DPAPI 密钥库，不落明文） | [.env.example](.env.example) |
